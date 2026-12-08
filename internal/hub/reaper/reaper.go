package reaper

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/trace"

	"github.com/devcxl/agent-mesh/internal/db"
)

const (
	DefaultLimit             int32         = 200
	DefaultLeaseGraceSeconds int32         = 30
	DefaultInterval          time.Duration = 20 * time.Second
)

var (
	ErrNilPool      = errors.New("reaper: database pool must not be nil")
	ErrInvalidBound = errors.New("reaper: invalid reconciliation bounds")
)

// ReconcileStats summarizes the converged records from a single hub_startup_reconcile pass.
type ReconcileStats struct {
	SessionsReconciled    int32
	DelegationsReconciled int32
	MemoryRunsReconciled  int32
	ApprovalsExpired      int32
	ApprovalsCancelled    int32
	IdempotencyPruned     int32
}

// Total returns the sum of all converged items in this pass.
func (s ReconcileStats) Total() int32 {
	return s.SessionsReconciled +
		s.DelegationsReconciled +
		s.MemoryRunsReconciled +
		s.ApprovalsExpired +
		s.ApprovalsCancelled +
		s.IdempotencyPruned
}

// Option customizes a Reaper instance.
type Option func(*Reaper)

// WithInterval overrides the periodic reconciliation interval (defaults to 20s).
func WithInterval(d time.Duration) Option {
	return func(r *Reaper) {
		if d > 0 {
			r.interval = d
		}
	}
}

// WithLimit overrides the batch limit passed to hub_startup_reconcile (1..1000, default 200).
func WithLimit(limit int32) Option {
	return func(r *Reaper) {
		r.limit = limit
	}
}

// WithLeaseGraceSeconds overrides the lease grace window passed to hub_startup_reconcile (0..3600, default 30).
func WithLeaseGraceSeconds(grace int32) Option {
	return func(r *Reaper) {
		r.leaseGraceSeconds = grace
	}
}

// WithLogger overrides the structured logger used by Reaper.
func WithLogger(logger *slog.Logger) Option {
	return func(r *Reaper) {
		if logger != nil {
			r.logger = logger
		}
	}
}

// WithOnReconcile registers an optional hook invoked after each successful reconciliation pass.
func WithOnReconcile(fn func(ctx context.Context, stats ReconcileStats)) Option {
	return func(r *Reaper) {
		r.onReconcile = fn
	}
}

// WithTracer overrides the tracer used for reconciliation spans.
func WithTracer(tracer trace.Tracer) Option {
	return func(r *Reaper) {
		r.tracer = tracer
	}
}

// WithReconcileFunc overrides reconciliation execution. It is intended for deterministic
// unit tests that exercise Start/interval/cancellation without a database.
func WithReconcileFunc(fn func(ctx context.Context) (ReconcileStats, error)) Option {
	return func(r *Reaper) {
		r.reconcileFn = fn
	}
}

// Reaper runs hub_startup_reconcile(200, 30) on startup and periodically inside db.WithSystemTx.
type Reaper struct {
	pool              *pgxpool.Pool
	interval          time.Duration
	limit             int32
	leaseGraceSeconds int32
	logger            *slog.Logger
	onReconcile       func(ctx context.Context, stats ReconcileStats)
	reconcileFn       func(ctx context.Context) (ReconcileStats, error)
	tracer            trace.Tracer
}

// New constructs a Reaper backed by pool.
func New(pool *pgxpool.Pool, opts ...Option) (*Reaper, error) {
	if pool == nil {
		return nil, ErrNilPool
	}
	r := &Reaper{
		pool:              pool,
		interval:          DefaultInterval,
		limit:             DefaultLimit,
		leaseGraceSeconds: DefaultLeaseGraceSeconds,
		logger:            slog.Default(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}
	if r.limit < 1 || r.limit > 1000 {
		return nil, fmt.Errorf("%w: limit %d must be between 1 and 1000", ErrInvalidBound, r.limit)
	}
	if r.leaseGraceSeconds < 0 || r.leaseGraceSeconds > 3600 {
		return nil, fmt.Errorf("%w: leaseGraceSeconds %d must be between 0 and 3600", ErrInvalidBound, r.leaseGraceSeconds)
	}
	return r, nil
}

// ReconcileOnce executes hub_startup_reconcile(limit, leaseGraceSeconds) inside db.WithSystemTx.
func (r *Reaper) ReconcileOnce(ctx context.Context) (ReconcileStats, error) {
	if r.tracer != nil {
		var span trace.Span
		ctx, span = r.tracer.Start(ctx, "hub.reaper.reconcile")
		defer span.End()
	}
	if r.reconcileFn != nil {
		stats, err := r.reconcileFn(ctx)
		if err != nil {
			return ReconcileStats{}, fmt.Errorf("reaper: reconcile: %w", err)
		}
		r.afterReconcile(ctx, stats)
		return stats, nil
	}

	var stats ReconcileStats
	err := db.WithSystemTx(ctx, r.pool, func(ctx context.Context, tx pgx.Tx) error {
		const q = `
			SELECT
				sessions_reconciled,
				delegations_reconciled,
				memory_runs_reconciled,
				approvals_expired,
				approvals_cancelled,
				idempotency_pruned
			FROM hub_startup_reconcile($1, $2)`
		return tx.QueryRow(ctx, q, r.limit, r.leaseGraceSeconds).Scan(
			&stats.SessionsReconciled,
			&stats.DelegationsReconciled,
			&stats.MemoryRunsReconciled,
			&stats.ApprovalsExpired,
			&stats.ApprovalsCancelled,
			&stats.IdempotencyPruned,
		)
	})
	if err != nil {
		return ReconcileStats{}, fmt.Errorf("reaper: hub_startup_reconcile: %w", err)
	}

	r.afterReconcile(ctx, stats)
	return stats, nil
}

func (r *Reaper) afterReconcile(ctx context.Context, stats ReconcileStats) {
	if stats.Total() > 0 {
		r.logger.InfoContext(ctx, "reaper reconciled stale execution state",
			slog.Int("sessions_reconciled", int(stats.SessionsReconciled)),
			slog.Int("delegations_reconciled", int(stats.DelegationsReconciled)),
			slog.Int("memory_runs_reconciled", int(stats.MemoryRunsReconciled)),
			slog.Int("approvals_expired", int(stats.ApprovalsExpired)),
			slog.Int("approvals_cancelled", int(stats.ApprovalsCancelled)),
			slog.Int("idempotency_pruned", int(stats.IdempotencyPruned)),
		)
	}
	if r.onReconcile != nil {
		r.onReconcile(ctx, stats)
	}
}

// Start executes an immediate startup reconciliation and then polls periodically until ctx is cancelled.
func (r *Reaper) Start(ctx context.Context) error {
	if _, err := r.ReconcileOnce(ctx); err != nil {
		return err
	}

	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if _, err := r.ReconcileOnce(ctx); err != nil && ctx.Err() == nil {
				r.logger.WarnContext(ctx, "reaper periodic reconciliation failed", slog.Any("error", err))
			}
		}
	}
}
