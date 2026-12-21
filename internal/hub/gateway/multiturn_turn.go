package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/connectx"
	"github.com/devcxl/agent-mesh/internal/hub/idempotency"
)

const (
	defaultWaitForTurnSeconds int32 = 30
	maxWaitForTurnSeconds     int32 = 60
	waitForTurnPollInterval         = 500 * time.Millisecond
)

// SessionTurnEnd retires the current execution epoch at the end of a turn: it
// releases the worktree lease, clears the fencing token/deadline/start time and
// parks the session in waiting_input. It never touches the task, board column or
// terminal fields, so the same session can run another turn later.
func (s *Server) SessionTurnEnd(
	ctx context.Context,
	req *connect.Request[hubv1.SessionTurnEndRequest],
) (*connect.Response[hubv1.SessionTurnEndResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	scope, err := s.requireWriteWorkspaceScope(ctx, "")
	if err != nil {
		return nil, err
	}
	if scope.DeviceID == nil {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("device actor required to end a turn"))
	}

	sessionID, err := uuid.Parse(strings.TrimSpace(req.Msg.GetSessionId()))
	if err != nil || sessionID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid session_id"))
	}
	expectedToken := req.Msg.GetExpectedFencingToken()
	if expectedToken <= 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("expected_fencing_token is required"))
	}

	idemKey := strings.TrimSpace(req.Msg.GetIdempotencyKey())
	if err := idempotency.ValidateKey(idemKey); err != nil {
		return nil, err
	}
	turnMessageID, err := connectx.ParseOptionalUUID(req.Msg.GetTurnMessageId(), "turn_message_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	reqHash := connectx.HashPipeStrings("SessionTurnEnd", sessionID.String(), fmt.Sprintf("%d", expectedToken),
		uuidPtrStr(turnMessageID), scope.DeviceID.String())

	var (
		resp          *hubv1.SessionTurnEndResponse
		previous      string
		headMessage   *uuid.UUID
		leaseReleased bool
		publishEvent  bool
	)
	err = db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		if idemKey != "" {
			cached, hit, err := s.claimIdempotency(ctx, tx, *scope.WorkspaceID, idemKey, "hub.SessionTurnEnd", reqHash)
			if err != nil {
				return err
			}
			if hit {
				var out hubv1.SessionTurnEndResponse
				if err := protojson.Unmarshal(cached, &out); err != nil {
					return err
				}
				resp = &out
				return nil
			}
		}

		var (
			status     string
			deviceID   *uuid.UUID
			worktreeID *uuid.UUID
			fence      *int64
			head       *uuid.UUID
		)
		if err := tx.QueryRow(ctx, `
			SELECT status, device_id, worktree_id, execution_fencing_token, head_message_id
			FROM sessions
			WHERE id = $1 AND workspace_id = $2
			FOR UPDATE`,
			sessionID, *scope.WorkspaceID,
		).Scan(&status, &deviceID, &worktreeID, &fence, &head); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("session not found"))
			}
			return err
		}
		headMessage = head

		// Terminal sessions and sessions already parked between turns are
		// successful no-ops: a node retrying after a lost response must not fail
		// and must not release the next epoch's lease.
		if isTerminalSessionStatus(status) {
			resp = &hubv1.SessionTurnEndResponse{
				Transitioned: false,
				Status:       dbSessionStatusToProto(status),
				Reason:       "already_terminal",
			}
			return completeTurnEndIdempotency(ctx, s, tx, scope, idemKey, resp)
		}
		if status == "waiting_input" {
			resp = &hubv1.SessionTurnEndResponse{
				Transitioned: false,
				Status:       hubv1.SessionStatus_SESSION_STATUS_WAITING_INPUT,
				Reason:       "already_idle",
			}
			return completeTurnEndIdempotency(ctx, s, tx, scope, idemKey, resp)
		}
		if status != "active" {
			return connect.NewError(connect.CodeFailedPrecondition,
				fmt.Errorf("session must be active to end a turn (status %s)", status))
		}
		if deviceID == nil || *deviceID != *scope.DeviceID {
			return connect.NewError(connect.CodePermissionDenied, errors.New("device does not own session"))
		}
		if fence == nil || *fence != expectedToken {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("stale or missing fencing_token"))
		}
		if turnMessageID != nil && (head == nil || *head != *turnMessageID) {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("turn_message_id is not the session head"))
		}

		// The session epoch and the worktree epoch must agree; a mismatched
		// worktree means another turn already took over.
		if worktreeID != nil {
			var worktreeFence int64
			if err := tx.QueryRow(ctx, `
				SELECT fencing_token FROM worktrees
				WHERE id = $1 AND workspace_id = $2
				FOR UPDATE`,
				*worktreeID, *scope.WorkspaceID,
			).Scan(&worktreeFence); err != nil {
				if !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
				return connect.NewError(connect.CodeFailedPrecondition, errors.New("session worktree is missing"))
			}
			if worktreeFence != expectedToken {
				return connect.NewError(connect.CodeFailedPrecondition, errors.New("stale_fencing_token"))
			}
			released, err := releaseWorktreeLeaseTx(ctx, tx, *scope.WorkspaceID, *worktreeID, sessionID, expectedToken, scope.DeviceID)
			if err != nil {
				return err
			}
			if released.GetReason() != "released" && released.GetReason() != "already_released" {
				// Keep the turn-end valid: the session still parks, but surface the
				// unexpected lease state for diagnosis.
				s.logger.WarnContext(ctx, "session turn end could not release worktree lease",
					"session_id", sessionID.String(),
					"worktree_id", worktreeID.String(),
					"reason", released.GetReason(),
				)
			} else {
				leaseReleased = true
			}
		}

		if _, err := tx.Exec(ctx, `
			UPDATE sessions
			SET status = 'waiting_input',
			    execution_fencing_token = NULL,
			    execution_deadline_at = NULL,
			    execution_started_at = NULL,
			    lease_owner_id = NULL,
			    pending_turn_at = NULL
			WHERE id = $1 AND workspace_id = $2`,
			sessionID, *scope.WorkspaceID,
		); err != nil {
			return err
		}

		if err := deleteApprovalWaiterTx(ctx, tx, sessionID); err != nil {
			return err
		}
		previous = status
		publishEvent = true
		resp = &hubv1.SessionTurnEndResponse{
			Transitioned:  true,
			Status:        hubv1.SessionStatus_SESSION_STATUS_WAITING_INPUT,
			LeaseReleased: leaseReleased,
			Reason:        "turn_end",
		}
		return completeTurnEndIdempotency(ctx, s, tx, scope, idemKey, resp)
	})
	if err != nil {
		return nil, mapGatewayDBError(err, "session turn end")
	}

	if publishEvent {
		_, _ = s.broker.PublishSessionStatus(sessionID.String(), &hubv1.SessionStatusEvent{
			PreviousStatus: dbSessionStatusToProto(previous),
			NewStatus:      hubv1.SessionStatus_SESSION_STATUS_WAITING_INPUT,
			Reason:         "turn_end",
			HeadMessageId:  uuidPtrStr(headMessage),
		})
	}
	return connect.NewResponse(resp), nil
}

func completeTurnEndIdempotency(
	ctx context.Context,
	s *Server,
	tx pgx.Tx,
	scope db.Scope,
	idemKey string,
	resp *hubv1.SessionTurnEndResponse,
) error {
	if idemKey == "" {
		return nil
	}
	payload, err := protojson.Marshal(resp)
	if err != nil {
		return err
	}
	return s.completeIdempotency(ctx, tx, *scope.WorkspaceID, idemKey, payload)
}

// WaitForTurn long-polls the session state for a follow-mode node. It returns
// ready once AppendUserMessage has queued a turn, closed once the session is
// terminal, or ready=false when the timeout elapses.
func (s *Server) WaitForTurn(
	ctx context.Context,
	req *connect.Request[hubv1.WaitForTurnRequest],
) (*connect.Response[hubv1.WaitForTurnResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	scope, err := s.requireWriteWorkspaceScope(ctx, "")
	if err != nil {
		return nil, err
	}
	sessionID, err := uuid.Parse(strings.TrimSpace(req.Msg.GetSessionId()))
	if err != nil || sessionID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid session_id"))
	}
	afterMessageID, err := connectx.ParseOptionalUUID(req.Msg.GetAfterMessageId(), "after_message_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	timeout := req.Msg.GetTimeoutSeconds()
	if timeout <= 0 {
		timeout = defaultWaitForTurnSeconds
	}
	if timeout > maxWaitForTurnSeconds {
		timeout = maxWaitForTurnSeconds
	}

	if err := s.verifyTurnActor(ctx, scope, sessionID); err != nil {
		return nil, err
	}

	deadline := time.Now().Add(time.Duration(timeout) * time.Second)
	for {
		out, err := s.readTurnState(ctx, scope, sessionID, afterMessageID)
		if err != nil {
			return nil, err
		}
		if out.GetReady() || out.GetClosed() {
			return connect.NewResponse(out), nil
		}

		remaining := time.Until(deadline)
		if remaining <= 0 {
			return connect.NewResponse(out), nil
		}
		wait := waitForTurnPollInterval
		if remaining < wait {
			wait = remaining
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// verifyTurnActor binds a device caller to the session it is allowed to poll:
// the executing device, or the worktree host when the session has no device yet.
// Workspace writers (no device) may poll for debugging; RLS still scopes reads.
func (s *Server) verifyTurnActor(ctx context.Context, scope db.Scope, sessionID uuid.UUID) error {
	if scope.DeviceID == nil {
		return nil
	}
	var (
		deviceID   *uuid.UUID
		worktreeID *uuid.UUID
	)
	err := db.WithScopeReadOnlyTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			SELECT device_id, worktree_id FROM sessions
			WHERE id = $1 AND workspace_id = $2`,
			sessionID, *scope.WorkspaceID,
		).Scan(&deviceID, &worktreeID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("session not found"))
			}
			return err
		}
		if deviceID != nil {
			return nil
		}
		if worktreeID == nil {
			return connect.NewError(connect.CodePermissionDenied, errors.New("session is not bound to this device"))
		}
		var worktreeDevice *uuid.UUID
		if err := tx.QueryRow(ctx, `
			SELECT device_id FROM worktrees
			WHERE id = $1 AND workspace_id = $2`,
			*worktreeID, *scope.WorkspaceID,
		).Scan(&worktreeDevice); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeFailedPrecondition, errors.New("session worktree is missing"))
			}
			return err
		}
		if worktreeDevice == nil || *worktreeDevice != *scope.DeviceID {
			return connect.NewError(connect.CodePermissionDenied, errors.New("session is not bound to this device"))
		}
		return nil
	})
	if err != nil {
		return mapGatewayDBError(err, "wait for turn")
	}
	if deviceID != nil && *deviceID != *scope.DeviceID {
		return connect.NewError(connect.CodePermissionDenied, errors.New("session is not bound to this device"))
	}
	return nil
}

// readTurnState performs one non-blocking poll. It never holds a transaction
// across the wait between polls.
func (s *Server) readTurnState(
	ctx context.Context,
	scope db.Scope,
	sessionID uuid.UUID,
	afterMessageID *uuid.UUID,
) (*hubv1.WaitForTurnResponse, error) {
	var out *hubv1.WaitForTurnResponse
	err := db.WithScopeReadOnlyTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		var (
			status        string
			head          *uuid.UUID
			pendingTurnAt *time.Time
		)
		if err := tx.QueryRow(ctx, `
			SELECT status, head_message_id, pending_turn_at
			FROM sessions
			WHERE id = $1 AND workspace_id = $2`,
			sessionID, *scope.WorkspaceID,
		).Scan(&status, &head, &pendingTurnAt); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("session not found"))
			}
			return err
		}

		out = &hubv1.WaitForTurnResponse{
			Status:        dbSessionStatusToProto(status),
			HeadMessageId: uuidPtrStr(head),
		}
		if pendingTurnAt != nil {
			out.PendingTurnAt = timestamppb.New(*pendingTurnAt)
		}
		switch {
		case isTerminalSessionStatus(status):
			out.Closed = true
		case status == "waiting_input" && pendingTurnAt != nil:
			// A queued turn is only news when it is not the head the caller has
			// already consumed.
			out.Ready = afterMessageID == nil || head == nil || *head != *afterMessageID
		}
		return nil
	})
	if err != nil {
		return nil, mapGatewayDBError(err, "wait for turn")
	}
	return out, nil
}
