package db

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	// ErrNilPool is returned when a nil *pgxpool.Pool is passed to a transaction wrapper.
	ErrNilPool = errors.New("db: pool must not be nil")
	// ErrNilTxFunc is returned when a nil callback is passed to a transaction wrapper.
	ErrNilTxFunc = errors.New("db: transaction callback must not be nil")
	// ErrMissingPrincipal is returned when Scope has neither UserID nor DeviceID set.
	ErrMissingPrincipal = errors.New("db: scope requires non-nil UserID or DeviceID")
	// ErrMissingWorkspaceID is returned when a required WorkspaceID is nil.
	ErrMissingWorkspaceID = errors.New("db: scope requires non-nil WorkspaceID")
	// ErrNilUUID is returned when a non-nil pointer in Scope holds uuid.Nil.
	ErrNilUUID = errors.New("db: scope UUID must not be nil UUID")
)

// Scope identifies the authenticated actor and workspace boundary for PostgreSQL RLS.
type Scope struct {
	UserID      *uuid.UUID
	DeviceID    *uuid.UUID
	WorkspaceID *uuid.UUID
}

const setScopeGUCsSQL = `SELECT
	set_config('app.rls_mode', $1, true),
	set_config('app.current_user_id', $2, true),
	set_config('app.current_device_id', $3, true),
	set_config('app.current_workspace_id', $4, true)`

func validateScope(scope Scope, allowEmptyWorkspaceForUser bool) error {
	if scope.UserID == nil && scope.DeviceID == nil {
		return ErrMissingPrincipal
	}
	if scope.UserID != nil && *scope.UserID == uuid.Nil {
		return fmt.Errorf("%w: UserID", ErrNilUUID)
	}
	if scope.DeviceID != nil && *scope.DeviceID == uuid.Nil {
		return fmt.Errorf("%w: DeviceID", ErrNilUUID)
	}
	if scope.WorkspaceID != nil && *scope.WorkspaceID == uuid.Nil {
		return fmt.Errorf("%w: WorkspaceID", ErrNilUUID)
	}
	if scope.WorkspaceID == nil {
		if !(allowEmptyWorkspaceForUser && scope.UserID != nil) {
			return ErrMissingWorkspaceID
		}
	}
	return nil
}

func uuidPtrString(id *uuid.UUID) string {
	if id == nil {
		return ""
	}
	return id.String()
}

// WithScopeTx executes fn inside a read-write transaction with fail-closed RLS GUCs injected.
// It rejects any Scope missing both UserID and DeviceID, or missing WorkspaceID.
func WithScopeTx(ctx context.Context, pool *pgxpool.Pool, scope Scope, fn func(ctx context.Context, tx pgx.Tx) error) error {
	if err := validateScope(scope, false); err != nil {
		return err
	}
	return runTx(ctx, pool, pgx.TxOptions{}, "", scope, fn)
}

// WithScopeReadOnlyTx executes fn inside a PostgreSQL READ ONLY transaction with fail-closed RLS GUCs injected.
// WorkspaceID may be omitted only when UserID is set (for cross-workspace inbox aggregation).
func WithScopeReadOnlyTx(ctx context.Context, pool *pgxpool.Pool, scope Scope, fn func(ctx context.Context, tx pgx.Tx) error) error {
	if err := validateScope(scope, true); err != nil {
		return err
	}
	return runTx(ctx, pool, pgx.TxOptions{AccessMode: pgx.ReadOnly}, "", scope, fn)
}

// WithSystemTx executes fn inside a transaction with app.rls_mode = 'system' and cleared actor/workspace GUCs.
// Restricted to internal background workers, bootstrap, auth lookup, and startup reconciliation.
func WithSystemTx(ctx context.Context, pool *pgxpool.Pool, fn func(ctx context.Context, tx pgx.Tx) error) error {
	return runTx(ctx, pool, pgx.TxOptions{}, "system", Scope{}, fn)
}

func runTx(
	ctx context.Context,
	pool *pgxpool.Pool,
	opts pgx.TxOptions,
	rlsMode string,
	scope Scope,
	fn func(ctx context.Context, tx pgx.Tx) error,
) error {
	if pool == nil {
		return ErrNilPool
	}
	if fn == nil {
		return ErrNilTxFunc
	}

	tx, err := pool.BeginTx(ctx, opts)
	if err != nil {
		return fmt.Errorf("db: begin tx: %w", err)
	}

	committed := false
	defer func() {
		if !committed {
			rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			_ = tx.Rollback(rbCtx)
		}
	}()

	if _, err := tx.Exec(
		ctx,
		setScopeGUCsSQL,
		rlsMode,
		uuidPtrString(scope.UserID),
		uuidPtrString(scope.DeviceID),
		uuidPtrString(scope.WorkspaceID),
	); err != nil {
		return fmt.Errorf("db: set local rls context: %w", err)
	}

	if err := fn(ctx, tx); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("db: commit tx: %w", err)
	}
	committed = true
	return nil
}
