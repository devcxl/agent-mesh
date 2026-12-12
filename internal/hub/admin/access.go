package admin

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/devcxl/agent-mesh/internal/db"
)

// isActiveSystemAdmin reports whether the caller is an active system
// owner/admin. It is used only to choose the transaction mode: the chosen
// branch re-verifies the role inside the transaction before touching data.
func (s *Service) isActiveSystemAdmin(ctx context.Context, userID uuid.UUID) (bool, error) {
	var role, status string
	err := s.pool.QueryRow(ctx, `SELECT system_role, status FROM users WHERE id = $1`, userID).Scan(&role, &status)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, connect.NewError(connect.CodePermissionDenied, errors.New("user not found"))
		}
		return false, connect.NewError(connect.CodeInternal, fmt.Errorf("read caller role: %w", err))
	}
	return status == "active" && (role == "owner" || role == "admin"), nil
}

// withWorkspaceRead runs fn under a scope read-only transaction for ordinary
// members, or a system transaction for active system owner/admins so the admin
// console can read cross-workspace usage. Global reads are never served from
// this helper.
func (s *Service) withWorkspaceRead(
	ctx context.Context,
	userID, wsID uuid.UUID,
	fn func(ctx context.Context, tx pgx.Tx) error,
) error {
	isSystem, err := s.isActiveSystemAdmin(ctx, userID)
	if err != nil {
		return err
	}
	if isSystem {
		return db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
			if err := requireActiveSystemAdminTx(ctx, tx, userID); err != nil {
				return err
			}
			return fn(ctx, tx)
		})
	}
	scope := db.Scope{UserID: &userID, WorkspaceID: &wsID}
	return db.WithScopeReadOnlyTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		if err := requireActiveUserTx(ctx, tx, userID); err != nil {
			return err
		}
		if _, err := requireWorkspaceRoleTx(ctx, tx, wsID, userID, "owner", "admin", "member", "viewer"); err != nil {
			return err
		}
		return fn(ctx, tx)
	})
}

// withWorkspaceWrite mirrors withWorkspaceRead but requires owner/admin for
// non-system callers. System owner/admins may manage any workspace memory.
func (s *Service) withWorkspaceWrite(
	ctx context.Context,
	userID, wsID uuid.UUID,
	fn func(ctx context.Context, tx pgx.Tx) error,
) error {
	isSystem, err := s.isActiveSystemAdmin(ctx, userID)
	if err != nil {
		return err
	}
	if isSystem {
		return db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
			if err := requireActiveSystemAdminTx(ctx, tx, userID); err != nil {
				return err
			}
			return fn(ctx, tx)
		})
	}
	scope := db.Scope{UserID: &userID, WorkspaceID: &wsID}
	return db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		if err := requireActiveUserTx(ctx, tx, userID); err != nil {
			return err
		}
		if _, err := requireWorkspaceRoleTx(ctx, tx, wsID, userID, "owner", "admin"); err != nil {
			return err
		}
		return fn(ctx, tx)
	})
}

// withSystemAdmin runs fn under a system transaction after verifying an active
// system owner/admin. Used for global memory operations and global-only reads.
func (s *Service) withSystemAdmin(
	ctx context.Context,
	userID uuid.UUID,
	fn func(ctx context.Context, tx pgx.Tx) error,
) error {
	isSystem, err := s.isActiveSystemAdmin(ctx, userID)
	if err != nil {
		return err
	}
	if !isSystem {
		return connect.NewError(connect.CodePermissionDenied, errors.New("system owner or admin role required"))
	}
	return db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := requireActiveSystemAdminTx(ctx, tx, userID); err != nil {
			return err
		}
		return fn(ctx, tx)
	})
}

// adminTxError converts an internal transaction error to a Connect error
// without leaking SQL details.
func adminTxError(err error, action string) error {
	if err == nil {
		return nil
	}
	var connectErr *connect.Error
	if errors.As(err, &connectErr) {
		return connectErr
	}
	return connect.NewError(connect.CodeInternal, fmt.Errorf("%s: %w", action, err))
}
