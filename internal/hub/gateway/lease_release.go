package gateway

import (
	"context"
	"errors"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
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

	var resp *hubv1.ReleaseWorktreeLeaseResponse
	err = db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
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
			worktreeID, *scope.WorkspaceID,
		).Scan(&leaseSession, &leaseDevice, &currentFence); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("worktree not found"))
			}
			return err
		}

		// Session ownership is verified independently of the lease pointer so a
		// stale/mismatched caller can never clear another session's lease.
		if err := tx.QueryRow(ctx, `
			SELECT worktree_id FROM sessions WHERE id = $1 AND workspace_id = $2`,
			sessionID, *scope.WorkspaceID,
		).Scan(&sessionWorktreeID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("session not found"))
			}
			return err
		}
		if sessionWorktreeID == nil || *sessionWorktreeID != worktreeID {
			resp = &hubv1.ReleaseWorktreeLeaseResponse{Reason: "session_worktree_mismatch"}
			return nil
		}

		if leaseSession == nil {
			resp = &hubv1.ReleaseWorktreeLeaseResponse{
				AlreadyReleased: true,
				Reason:          "already_released",
			}
			return nil
		}
		if *leaseSession != sessionID {
			resp = &hubv1.ReleaseWorktreeLeaseResponse{Reason: "session_mismatch"}
			return nil
		}
		if currentFence != fencingToken {
			resp = &hubv1.ReleaseWorktreeLeaseResponse{Reason: "fencing_token_mismatch"}
			return nil
		}
		if leaseDevice != nil && *leaseDevice != *scope.DeviceID {
			resp = &hubv1.ReleaseWorktreeLeaseResponse{Reason: "device_mismatch"}
			return nil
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
			worktreeID, *scope.WorkspaceID, sessionID, fencingToken,
		)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			resp = &hubv1.ReleaseWorktreeLeaseResponse{Reason: "lease_changed"}
			return nil
		}
		if _, err := tx.Exec(ctx, `
			UPDATE sessions
			SET lease_owner_id = NULL, last_heartbeat_at = now()
			WHERE id = $1 AND workspace_id = $2`,
			sessionID, *scope.WorkspaceID,
		); err != nil {
			return err
		}

		resp = &hubv1.ReleaseWorktreeLeaseResponse{
			Released: true,
			Reason:   "released",
		}
		return nil
	})
	if err != nil {
		return nil, mapGatewayDBError(err, "release worktree lease")
	}
	return connect.NewResponse(resp), nil
}
