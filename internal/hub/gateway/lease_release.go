package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/encoding/protojson"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/connectx"
	"github.com/devcxl/agent-mesh/internal/hub/idempotency"
)

// ReleaseWorktreeLease clears a worktree lease only when the caller is the
// recorded holder of the same session and fencing epoch. It is idempotent:
// releasing an already-released worktree reports already_released without
// claiming a false success.
func (s *Server) ReleaseWorktreeLease(
	ctx context.Context,
	req *connect.Request[hubv1.ReleaseWorktreeLeaseRequest],
) (*connect.Response[hubv1.ReleaseWorktreeLeaseResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	scope, err := s.requireWriteWorkspaceScope(ctx, "")
	if err != nil {
		return nil, err
	}
	if scope.DeviceID == nil {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("device actor required to release worktree lease"))
	}

	worktreeID, err := uuid.Parse(strings.TrimSpace(req.Msg.GetWorktreeId()))
	if err != nil || worktreeID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid worktree_id"))
	}
	sessionID, err := uuid.Parse(strings.TrimSpace(req.Msg.GetSessionId()))
	if err != nil || sessionID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid session_id"))
	}
	fencingToken := req.Msg.GetFencingToken()
	if fencingToken < 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("fencing_token must be non-negative"))
	}

	idemKey := strings.TrimSpace(req.Msg.GetIdempotencyKey())
	if err := idempotency.ValidateKey(idemKey); err != nil {
		return nil, err
	}
	reqHash := connectx.HashPipeStrings("ReleaseWorktreeLease", scope.DeviceID.String(), sessionID.String(), worktreeID.String(), fmt.Sprintf("%d", fencingToken))

	var resp *hubv1.ReleaseWorktreeLeaseResponse
	err = db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		if idemKey != "" {
			cached, hit, err := s.claimIdempotency(ctx, tx, *scope.WorkspaceID, idemKey, "hub.ReleaseWorktreeLease", reqHash)
			if err != nil {
				return err
			}
			if hit {
				var out hubv1.ReleaseWorktreeLeaseResponse
				if err := protojson.Unmarshal(cached, &out); err != nil {
					return err
				}
				resp = &out
				return nil
			}
		}

		out, err := releaseWorktreeLeaseTx(ctx, tx, *scope.WorkspaceID, worktreeID, sessionID, fencingToken, scope.DeviceID)
		if err != nil {
			return err
		}
		resp = out
		if idemKey != "" {
			payload, err := protojson.Marshal(resp)
			if err != nil {
				return err
			}
			if err := s.completeIdempotency(ctx, tx, *scope.WorkspaceID, idemKey, payload); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, mapGatewayDBError(err, "release worktree lease")
	}
	return connect.NewResponse(resp), nil
}

// releaseWorktreeLeaseTx applies the release decision for one worktree row and
// returns the caller-visible outcome. It never returns a non-nil response
// alongside an error.
func releaseWorktreeLeaseTx(
	ctx context.Context,
	tx pgx.Tx,
	workspaceID, worktreeID, sessionID uuid.UUID,
	fencingToken int64,
	deviceID *uuid.UUID,
) (*hubv1.ReleaseWorktreeLeaseResponse, error) {
	var (
		leaseSession      *uuid.UUID
		leaseDevice       *uuid.UUID
		currentFence      int64
		sessionWorktreeID *uuid.UUID
	)
	if err := tx.QueryRow(ctx, `
		SELECT lease_session_id, lease_device_id, fencing_token
		FROM worktrees
		WHERE id = $1 AND workspace_id = $2
		FOR UPDATE`,
		worktreeID, workspaceID,
	).Scan(&leaseSession, &leaseDevice, &currentFence); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("worktree not found"))
		}
		return nil, err
	}

	// Session ownership is verified independently of the lease pointer so a
	// stale/mismatched caller can never clear another session's lease.
	if err := tx.QueryRow(ctx, `
		SELECT worktree_id FROM sessions WHERE id = $1 AND workspace_id = $2`,
		sessionID, workspaceID,
	).Scan(&sessionWorktreeID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("session not found"))
		}
		return nil, err
	}
	if sessionWorktreeID == nil || *sessionWorktreeID != worktreeID {
		return &hubv1.ReleaseWorktreeLeaseResponse{Reason: "session_worktree_mismatch"}, nil
	}

	if leaseSession == nil {
		return &hubv1.ReleaseWorktreeLeaseResponse{
			AlreadyReleased: true,
			Reason:          "already_released",
		}, nil
	}
	if *leaseSession != sessionID {
		return &hubv1.ReleaseWorktreeLeaseResponse{Reason: "session_mismatch"}, nil
	}
	if currentFence != fencingToken {
		return &hubv1.ReleaseWorktreeLeaseResponse{Reason: "fencing_token_mismatch"}, nil
	}
	if deviceID == nil || (leaseDevice != nil && *leaseDevice != *deviceID) {
		return &hubv1.ReleaseWorktreeLeaseResponse{Reason: "device_mismatch"}, nil
	}

	tag, err := tx.Exec(ctx, `
		UPDATE worktrees
		SET lease_session_id = NULL,
		    lease_device_id = NULL,
		    lease_expires_at = NULL,
		    lease_owner_id = NULL,
		    last_heartbeat_at = now()
		WHERE id = $1 AND workspace_id = $2
		  AND lease_session_id = $3
		  AND fencing_token = $4`,
		worktreeID, workspaceID, sessionID, fencingToken,
	)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() != 1 {
		return &hubv1.ReleaseWorktreeLeaseResponse{Reason: "lease_changed"}, nil
	}
	if _, err := tx.Exec(ctx, `
		UPDATE sessions
		SET lease_owner_id = NULL, last_heartbeat_at = now()
		WHERE id = $1 AND workspace_id = $2`,
		sessionID, workspaceID,
	); err != nil {
		return nil, err
	}

	return &hubv1.ReleaseWorktreeLeaseResponse{
		Released: true,
		Reason:   "released",
	}, nil
}
