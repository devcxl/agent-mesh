package reaper

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/devcxl/agent-mesh/internal/db"
)

func TestNewReaperValidationAndBounds(t *testing.T) {
	if _, err := New(nil); !errors.Is(err, ErrNilPool) {
		t.Fatalf("nil pool error = %v, want ErrNilPool", err)
	}

	pool := &pgxpool.Pool{}
	defaults, err := New(pool)
	if err != nil {
		t.Fatalf("defaults: %v", err)
	}
	if defaults.interval != DefaultInterval || defaults.limit != DefaultLimit || defaults.leaseGraceSeconds != DefaultLeaseGraceSeconds {
		t.Fatalf("unexpected defaults: %+v", defaults)
	}
	if defaults.logger == nil {
		t.Fatal("default logger must be set")
	}

	tests := []struct {
		name string
		opts []Option
		want error
	}{
		{name: "limit zero", opts: []Option{WithLimit(0)}, want: ErrInvalidBound},
		{name: "limit negative", opts: []Option{WithLimit(-5)}, want: ErrInvalidBound},
		{name: "limit too high", opts: []Option{WithLimit(1001)}, want: ErrInvalidBound},
		{name: "grace negative", opts: []Option{WithLeaseGraceSeconds(-1)}, want: ErrInvalidBound},
		{name: "grace too high", opts: []Option{WithLeaseGraceSeconds(3601)}, want: ErrInvalidBound},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := New(pool, tc.opts...); !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}

	clamped, err := New(pool,
		WithInterval(time.Second),
		WithLimit(1),
		WithLeaseGraceSeconds(0),
	)
	if err != nil {
		t.Fatalf("boundary values: %v", err)
	}
	if clamped.interval != time.Second || clamped.limit != 1 || clamped.leaseGraceSeconds != 0 {
		t.Fatalf("options not applied: %+v", clamped)
	}

	// Non-positive intervals fall back to the default and nil options are ignored.
	fallback, err := New(pool, WithInterval(0), nil, WithLogger(nil))
	if err != nil {
		t.Fatalf("default fallback: %v", err)
	}
	if fallback.interval != DefaultInterval {
		t.Fatalf("interval = %v, want %v", fallback.interval, DefaultInterval)
	}
}

func TestReaperStartRunsImmediatelyAndStopsOnContext(t *testing.T) {
	var calls atomic.Int64
	first := make(chan struct{}, 1)
	r, err := New(&pgxpool.Pool{}, WithInterval(time.Millisecond), WithReconcileFunc(
		func(ctx context.Context) (ReconcileStats, error) {
			n := calls.Add(1)
			if n == 1 {
				first <- struct{}{}
			}
			return ReconcileStats{SessionsReconciled: 1}, nil
		}))
	if err != nil {
		t.Fatalf("new reaper: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Start(ctx) }()

	select {
	case <-first:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("startup reconciliation did not run")
	}

	deadline := time.Now().Add(100 * time.Millisecond)
	for calls.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if calls.Load() < 2 {
		t.Fatalf("periodic reconciliation calls = %d, want >= 2", calls.Load())
	}

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Start returned %v, want context.Canceled", err)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("Start did not stop after context cancellation")
	}

	// Starting again on an already-cancelled context is safe: one immediate pass, then exit.
	start := time.Now()
	if err := r.Start(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("second Start returned %v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("cancelled Start took %v", elapsed)
	}
}

func TestReaperStartPropagatesStartupError(t *testing.T) {
	want := errors.New("boom")
	r, err := New(&pgxpool.Pool{}, WithReconcileFunc(
		func(context.Context) (ReconcileStats, error) { return ReconcileStats{}, want }))
	if err != nil {
		t.Fatalf("new reaper: %v", err)
	}
	if err := r.Start(context.Background()); !errors.Is(err, want) {
		t.Fatalf("Start error = %v, want %v", err, want)
	}
}

func TestReaperOnReconcileHookAndStatsTotal(t *testing.T) {
	var got ReconcileStats
	r, err := New(&pgxpool.Pool{},
		WithReconcileFunc(func(context.Context) (ReconcileStats, error) {
			return ReconcileStats{
				SessionsReconciled:    1,
				DelegationsReconciled: 2,
				MemoryRunsReconciled:  3,
				ApprovalsExpired:      4,
				ApprovalsCancelled:    5,
				IdempotencyPruned:     6,
			}, nil
		}),
		WithOnReconcile(func(_ context.Context, stats ReconcileStats) { got = stats }),
	)
	if err != nil {
		t.Fatalf("new reaper: %v", err)
	}
	stats, err := r.ReconcileOnce(context.Background())
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if stats.Total() != 21 {
		t.Fatalf("Total = %d, want 21", stats.Total())
	}
	if got.Total() != stats.Total() {
		t.Fatalf("hook stats = %+v, want %+v", got, stats)
	}
}

type reaperFixture struct {
	userID     uuid.UUID
	wsID       uuid.UUID
	deviceID   uuid.UUID
	providerID uuid.UUID
	modelID    uuid.UUID
	agentID    uuid.UUID

	expired      uuid.UUID
	leaseExpired uuid.UUID
	grace        uuid.UUID
	healthy      uuid.UUID

	expiredWT uuid.UUID
	leaseWT   uuid.UUID
	graceWT   uuid.UUID
	healthyWT uuid.UUID
}

func seedReaperFixture(t *testing.T, sysPool *pgxpool.Pool) reaperFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	f := reaperFixture{
		userID: uuid.New(), wsID: uuid.New(), deviceID: uuid.New(),
		providerID: uuid.New(), modelID: uuid.New(), agentID: uuid.New(),
		expired: uuid.New(), leaseExpired: uuid.New(), grace: uuid.New(), healthy: uuid.New(),
		expiredWT: uuid.New(), leaseWT: uuid.New(), graceWT: uuid.New(), healthyWT: uuid.New(),
	}
	err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO users (id, email, display_name, system_role)
			VALUES ($1, $2, 'Reaper Owner', 'owner')`, f.userID, "reaper-"+f.userID.String()+"@example.invalid"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO workspaces (id, name) VALUES ($1, 'reaper-ws')`, f.wsID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO workspace_members (workspace_id, user_id, role)
			VALUES ($1, $2, 'owner')`, f.wsID, f.userID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO devices (id, device_fingerprint, name, device_type, status, owner_user_id)
			VALUES ($1, $2, 'reaper-node', 'server_node', 'online', $3)`,
			f.deviceID, "fp-"+f.deviceID.String(), f.userID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO device_workspaces (device_id, workspace_id, access_mode)
			VALUES ($1, $2, 'execute')`, f.deviceID, f.wsID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO model_providers (id, name, provider_type, base_url)
			VALUES ($1, $2, 'openai_compatible', 'https://example.invalid')`,
			f.providerID, "reaper-prov-"+f.providerID.String()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO models (id, provider_id, model_code, display_name, context_window, max_output_tokens)
			VALUES ($1, $2, 'reaper-model', 'Reaper Model', 8192, 2048)`, f.modelID, f.providerID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO agents (id, workspace_id, name, model_id, is_default)
			VALUES ($1, $2, 'reaper-agent', $3, true)`, f.agentID, f.wsID, f.modelID); err != nil {
			return err
		}

		worktrees := []struct {
			id    uuid.UUID
			name  string
			lease *uuid.UUID
			exp   time.Time
			token int64
		}{
			{f.expiredWT, "wt-expired", &f.expired, time.Now().Add(-time.Minute), 11},
			{f.leaseWT, "wt-lease", &f.leaseExpired, time.Now().Add(-time.Minute), 12},
			{f.graceWT, "wt-grace", &f.grace, time.Now().Add(-5 * time.Second), 13},
			{f.healthyWT, "wt-healthy", &f.healthy, time.Now().Add(time.Hour), 14},
		}
		// Worktrees reference sessions through lease_session_id, while sessions reference
		// worktrees through worktree_id; insert worktrees first without the lease, then
		// link the lease after sessions exist.
		for _, wt := range worktrees {
			if _, err := tx.Exec(ctx, `INSERT INTO worktrees
				(id, workspace_id, device_id, name, local_path, branch_name, base_branch, base_commit_sha,
				 status, lease_device_id, lease_expires_at, fencing_token)
				VALUES ($1, $2, $3, $4, $5, 'main', 'main', 'deadbeef', 'active', $3, $6, $7)`,
				wt.id, f.wsID, f.deviceID, wt.name, "/tmp/"+wt.name, wt.exp, wt.token); err != nil {
				return err
			}
		}

		sessions := []struct {
			id       uuid.UUID
			wt       uuid.UUID
			deadline *time.Time
			token    int64
		}{
			{f.expired, f.expiredWT, ptrTime(time.Now().Add(-time.Minute)), 11},
			{f.leaseExpired, f.leaseWT, nil, 12},
			{f.grace, f.graceWT, nil, 13},
			{f.healthy, f.healthyWT, ptrTime(time.Now().Add(time.Hour)), 14},
		}
		for _, s := range sessions {
			if _, err := tx.Exec(ctx, `INSERT INTO sessions
				(id, workspace_id, worktree_id, agent_id, device_id, max_budget_usd, status,
				 execution_started_at, execution_deadline_at, execution_fencing_token)
				VALUES ($1, $2, $3, $4, $5, 5.000000, 'active', $6, $7, $8)`,
				s.id, f.wsID, s.wt, f.agentID, f.deviceID,
				time.Now().Add(-time.Hour), s.deadline, s.token); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE worktrees SET lease_session_id = $2 WHERE id = $1`, s.wt, s.id); err != nil {
				return err
			}
		}

		if _, err := tx.Exec(ctx, `INSERT INTO hub_idempotency_keys
			(workspace_id, idempotency_key, operation, request_hash, status, expires_at)
			VALUES ($1, 'reaper-expired-key', 'test', $2, 'completed', $3)`,
			f.wsID, "hash", time.Now().Add(-time.Hour)); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed reaper fixture: %v", err)
	}

	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM workspaces WHERE id = $1`, f.wsID)
			_, _ = tx.Exec(ctx, `DELETE FROM agents WHERE id = $1`, f.agentID)
			_, _ = tx.Exec(ctx, `DELETE FROM models WHERE id = $1`, f.modelID)
			_, _ = tx.Exec(ctx, `DELETE FROM model_providers WHERE id = $1`, f.providerID)
			_, _ = tx.Exec(ctx, `DELETE FROM devices WHERE id = $1`, f.deviceID)
			_, _ = tx.Exec(ctx, `DELETE FROM users WHERE id = $1`, f.userID)
			return nil
		})
	})
	return f
}

func ptrTime(t time.Time) *time.Time { return &t }

func sessionStatus(t *testing.T, pool *pgxpool.Pool, sessionID uuid.UUID) string {
	t.Helper()
	var status string
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.WithSystemTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT status FROM sessions WHERE id = $1`, sessionID).Scan(&status)
	}); err != nil {
		t.Fatalf("query session status: %v", err)
	}
	return status
}

func worktreeLease(t *testing.T, pool *pgxpool.Pool, worktreeID uuid.UUID) *uuid.UUID {
	t.Helper()
	var lease *uuid.UUID
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.WithSystemTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT lease_session_id FROM worktrees WHERE id = $1`, worktreeID).Scan(&lease)
	}); err != nil {
		t.Fatalf("query worktree lease: %v", err)
	}
	return lease
}

func TestReaperReconcileOnceIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedReaperFixture(t, sysPool)

	r, err := New(appPool, WithLimit(1000), WithLeaseGraceSeconds(30))
	if err != nil {
		t.Fatalf("new reaper: %v", err)
	}
	stats, err := r.ReconcileOnce(context.Background())
	if err != nil {
		t.Fatalf("reconcile once: %v", err)
	}
	if stats.SessionsReconciled < 2 {
		t.Fatalf("SessionsReconciled = %d, want >= 2", stats.SessionsReconciled)
	}
	if stats.IdempotencyPruned < 1 {
		t.Fatalf("IdempotencyPruned = %d, want >= 1", stats.IdempotencyPruned)
	}

	if got := sessionStatus(t, sysPool, f.expired); got != "failed" {
		t.Fatalf("expired session status = %q, want failed", got)
	}
	if got := sessionStatus(t, sysPool, f.leaseExpired); got != "failed" {
		t.Fatalf("lease-expired session status = %q, want failed", got)
	}
	if got := sessionStatus(t, sysPool, f.grace); got != "active" {
		t.Fatalf("grace session status = %q, want active", got)
	}
	if got := sessionStatus(t, sysPool, f.healthy); got != "active" {
		t.Fatalf("healthy session status = %q, want active", got)
	}

	if lease := worktreeLease(t, sysPool, f.expiredWT); lease != nil {
		t.Fatalf("expired lease not released: %v", lease)
	}
	if lease := worktreeLease(t, sysPool, f.leaseWT); lease != nil {
		t.Fatalf("lease-expired lease not released: %v", lease)
	}
	if lease := worktreeLease(t, sysPool, f.graceWT); lease == nil || *lease != f.grace {
		t.Fatalf("grace lease should be preserved, got %v", lease)
	}
	if lease := worktreeLease(t, sysPool, f.healthyWT); lease == nil || *lease != f.healthy {
		t.Fatalf("healthy lease should be preserved, got %v", lease)
	}

	var idemCount int
	if err := db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM hub_idempotency_keys WHERE workspace_id = $1`, f.wsID).Scan(&idemCount)
	}); err != nil {
		t.Fatalf("count idempotency keys: %v", err)
	}
	if idemCount != 0 {
		t.Fatalf("expired idempotency keys = %d, want 0", idemCount)
	}

	// Second pass is idempotent for already-converged rows.
	second, err := r.ReconcileOnce(context.Background())
	if err != nil {
		t.Fatalf("second reconcile: %v", err)
	}
	if second.IdempotencyPruned != 0 {
		t.Fatalf("second IdempotencyPruned = %d, want 0", second.IdempotencyPruned)
	}
	if got := sessionStatus(t, sysPool, f.expired); got != "failed" {
		t.Fatalf("expired session status after second pass = %q", got)
	}
	if got := sessionStatus(t, sysPool, f.grace); got != "active" {
		t.Fatalf("grace session status after second pass = %q", got)
	}
}
