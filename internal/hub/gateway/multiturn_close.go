package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/encoding/protojson"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/connectx"
	"github.com/devcxl/agent-mesh/internal/hub/idempotency"
	"github.com/devcxl/agent-mesh/internal/hub/taskboard"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

// CloseSession terminally closes an idle interactive session from the public
// plane. It reuses the task-aware finish path (lease release, board automation,
// task events) but does not require a fencing token from the user: active or
// approval-waiting sessions must end their turn (or be aborted by the node)
// first, so no live epoch is ever forced out from under a node.
func (s *Server) CloseSession(
	ctx context.Context,
	req *connect.Request[hubv1.CloseSessionRequest],
) (*connect.Response[hubv1.CloseSessionResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	scope, err := s.requireWriteWorkspaceScope(ctx, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	sessionID, err := uuid.Parse(strings.TrimSpace(req.Msg.GetSessionId()))
	if err != nil || sessionID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid session_id"))
	}

	idemKey := strings.TrimSpace(req.Msg.GetIdempotencyKey())
	if idemKey == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("idempotency_key is required"))
	}
	if err := idempotency.ValidateKey(idemKey); err != nil {
		return nil, err
	}

	terminalStatus := "completed"
	if req.Msg.GetAbort() {
		terminalStatus = "aborted"
	}
	reason := strings.TrimSpace(req.Msg.GetReason())
	if reason == "" {
		if terminalStatus == "aborted" {
			reason = "closed_by_user"
		} else {
			reason = "completed_by_user"
		}
	}
	redactedReason, _ := protocol.RedactText(reason)

	reqHash := connectx.HashPipeStrings("CloseSession", sessionID.String(), terminalStatus, redactedReason,
		uuidPtrStr(scope.DeviceID), uuidPtrStr(scope.UserID))

	var (
		resp          *hubv1.CloseSessionResponse
		previous      string
		pendingEvents []taskboard.PendingBoardEvent
		publishEvent  bool
	)
	err = db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		cached, hit, err := s.claimIdempotency(ctx, tx, *scope.WorkspaceID, idemKey, "hub.CloseSession", reqHash)
		if err != nil {
			return err
		}
		if hit {
			var out hubv1.CloseSessionResponse
			if err := protojson.Unmarshal(cached, &out); err != nil {
				return err
			}
			resp = &out
			return nil
		}

		var status string
		if err := tx.QueryRow(ctx, `
			SELECT status FROM sessions
			WHERE id = $1 AND workspace_id = $2
			FOR UPDATE`,
			sessionID, *scope.WorkspaceID,
		).Scan(&status); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("session not found"))
			}
			return err
		}

		if isTerminalSessionStatus(status) {
			resp = &hubv1.CloseSessionResponse{
				Transitioned:    false,
				Status:          dbSessionStatusToProto(status),
				AlreadyTerminal: true,
			}
			return completeCloseIdempotency(ctx, s, tx, scope, idemKey, resp)
		}

		switch status {
		case "active", "waiting_approval":
			return connect.NewError(connect.CodeFailedPrecondition,
				errors.New("stop the running turn before closing the session"))
		case "paused":
			return connect.NewError(connect.CodeFailedPrecondition,
				errors.New("session is paused; resume or abort it from the node before closing"))
		case "queued":
			if !req.Msg.GetAbort() {
				return connect.NewError(connect.CodeFailedPrecondition,
					errors.New("queued session has no running node; abort it to cancel"))
			}
			live, err := sessionHasLiveExecutionTx(ctx, tx, sessionID, *scope.WorkspaceID)
			if err != nil {
				return err
			}
			if live {
				return connect.NewError(connect.CodeFailedPrecondition,
					errors.New("queued session already holds an execution lease; stop the node first"))
			}
		case "waiting_input":
			// Idle interactive session: safe to close.
		default:
			return connect.NewError(connect.CodeFailedPrecondition,
				fmt.Errorf("session status %s cannot be closed", status))
		}

		// Clear any leftover lease pointer for this session before finishing. The
		// terminal finish path only clears the lease when the epoch still matches;
		// an idle session has no epoch, so a crashed node's dangling pointer would
		// otherwise survive. The session row is locked, so a concurrent acquire is
		// serialized and will observe the terminal status.
		leaseReleased, err := clearSessionLeaseTx(ctx, tx, sessionID, *scope.WorkspaceID)
		if err != nil {
			return err
		}

		var (
			transitioned  bool
			newStatus     string
			alreadyTerm   bool
			taskReleased  bool
			reasonOut     string
			terminalAt    *time.Time
			finishLeaseRl bool
		)
		if s.board != nil {
			res, events, err := s.board.FinishTaskSessionTx(ctx, tx, *scope.WorkspaceID, sessionID,
				terminalStatus, redactedReason, nil, nil)
			if err != nil {
				return err
			}
			transitioned = res.Transitioned
			newStatus = res.Status
			alreadyTerm = res.AlreadyTerminal
			taskReleased = res.TaskReleased
			finishLeaseRl = res.LeaseReleased
			reasonOut = res.Reason
			terminalAt = res.TerminalAt
			pendingEvents = events
		} else {
			var (
				prevPtr *string
				outPtr  *string
			)
			if err := tx.QueryRow(ctx, `
				SELECT transitioned, previous_status, status, already_terminal,
				       lease_released, task_released, terminal_at, reason
				FROM session_execution_finish($1::uuid, $2::varchar, $3::text, NULL, NULL)`,
				sessionID, terminalStatus, redactedReason,
			).Scan(&transitioned, &prevPtr, &outPtr, &alreadyTerm,
				&finishLeaseRl, &taskReleased, &terminalAt, &reasonOut); err != nil {
				return err
			}
			if outPtr != nil {
				newStatus = *outPtr
			}
		}
		switch reasonOut {
		case "session_not_found":
			return connect.NewError(connect.CodeNotFound, errors.New(reasonOut))
		case "actor_device_mismatch":
			return connect.NewError(connect.CodePermissionDenied, errors.New(reasonOut))
		case "epoch_required", "stale_fencing_token":
			return connect.NewError(connect.CodeFailedPrecondition, errors.New(reasonOut))
		}

		if transitioned {
			// No turn is pending on a closed session.
			if _, err := tx.Exec(ctx, `
				UPDATE sessions SET pending_turn_at = NULL
				WHERE id = $1 AND workspace_id = $2`,
				sessionID, *scope.WorkspaceID,
			); err != nil {
				return err
			}
			previous = status
			publishEvent = true
		}

		if err := deleteApprovalWaiterTx(ctx, tx, sessionID); err != nil {
			return err
		}
		out := &hubv1.CloseSessionResponse{
			Transitioned:    transitioned,
			Status:          dbSessionStatusToProto(newStatus),
			AlreadyTerminal: alreadyTerm,
			LeaseReleased:   leaseReleased || finishLeaseRl,
			TaskReleased:    taskReleased,
		}
		if out.Status == hubv1.SessionStatus_SESSION_STATUS_UNSPECIFIED {
			out.Status = dbSessionStatusToProto(terminalStatus)
		}
		resp = out
		return completeCloseIdempotency(ctx, s, tx, scope, idemKey, resp)
	})
	if err != nil {
		return nil, mapGatewayDBError(err, "close session")
	}

	if publishEvent {
		if s.board != nil && len(pendingEvents) > 0 {
			s.board.PublishEvents(ctx, *scope.WorkspaceID, pendingEvents)
		}
		_, _ = s.broker.PublishSessionStatus(sessionID.String(), &hubv1.SessionStatusEvent{
			PreviousStatus: dbSessionStatusToProto(previous),
			NewStatus:      dbSessionStatusToProto(terminalStatus),
			Reason:         redactedReason,
		})
		if resp.GetTaskReleased() {
			raw, _ := json.Marshal(struct {
				SessionID string `json:"session_id"`
				Status    string `json:"status"`
			}{
				SessionID: sessionID.String(),
				Status:    terminalStatus,
			})
			_, _ = s.broker.PublishWorkspaceBoardEvent(scope.WorkspaceID.String(), "session_"+terminalStatus, raw)
		}
		if s.onSessionCompleted != nil {
			s.onSessionCompleted(ctx, sessionID)
		}
	}
	return connect.NewResponse(resp), nil
}

// sessionHasLiveExecutionTx reports whether an execution epoch or unexpired
// lease still exists for the session. Used to refuse aborting a queued session
// that a node is about to start.
func sessionHasLiveExecutionTx(ctx context.Context, tx pgx.Tx, sessionID, workspaceID uuid.UUID) (bool, error) {
	var live bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM sessions s
			WHERE s.id = $1 AND s.workspace_id = $2
			  AND (s.execution_fencing_token IS NOT NULL
			       OR EXISTS (SELECT 1 FROM worktrees w
			                  WHERE w.lease_session_id = s.id
			                    AND w.lease_expires_at IS NOT NULL
			                    AND w.lease_expires_at > clock_timestamp()))
		)`,
		sessionID, workspaceID,
	).Scan(&live); err != nil {
		return false, err
	}
	return live, nil
}

// clearSessionLeaseTx clears a dangling lease owned by this session regardless
// of epoch. Returns true when a lease pointer was actually removed.
func clearSessionLeaseTx(ctx context.Context, tx pgx.Tx, sessionID, workspaceID uuid.UUID) (bool, error) {
	tag, err := tx.Exec(ctx, `
		UPDATE worktrees w
		SET lease_session_id = NULL,
		    lease_device_id = NULL,
		    lease_expires_at = NULL,
		    lease_owner_id = NULL,
		    last_heartbeat_at = now()
		WHERE w.workspace_id = $2
		  AND w.lease_session_id = $1`,
		sessionID, workspaceID,
	)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	if _, err := tx.Exec(ctx, `
		UPDATE sessions SET lease_owner_id = NULL, last_heartbeat_at = now()
		WHERE id = $1 AND workspace_id = $2`,
		sessionID, workspaceID,
	); err != nil {
		return false, err
	}
	return true, nil
}

func completeCloseIdempotency(
	ctx context.Context,
	s *Server,
	tx pgx.Tx,
	scope db.Scope,
	idemKey string,
	resp *hubv1.CloseSessionResponse,
) error {
	payload, err := protojson.Marshal(resp)
	if err != nil {
		return err
	}
	return s.completeIdempotency(ctx, tx, *scope.WorkspaceID, idemKey, payload)
}
