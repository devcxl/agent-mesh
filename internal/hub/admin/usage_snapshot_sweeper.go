package admin

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/devcxl/agent-mesh/internal/db"
)

const (
	// DefaultUsageSnapshotSweepInterval is the idle-workspace sweep cadence. A
	// zero interval disables the loop at the composition root (cmd/agent-hub).
	DefaultUsageSnapshotSweepInterval = time.Hour
	// DefaultUsageSnapshotSweepBatch bounds workspaces scanned per query.
	DefaultUsageSnapshotSweepBatch = 100
	// DefaultUsageSnapshotSweepMaxBatches bounds work done by one pass so a
	// large deployment cannot spend an unbounded amount of time in a single
	// tick. Remaining workspaces are picked up on the next tick.
	DefaultUsageSnapshotSweepMaxBatches = 20
)

// UsageSnapshotSweeper captures closed budget periods for workspaces that never
// rolled over because they had no settlement/preflight traffic. It only reads
// and inserts snapshots; the live budget period and accumulator are untouched.
type UsageSnapshotSweeper struct {
	pool       *pgxpool.Pool
	interval   time.Duration
	batch      int
	maxBatches int
	logger     *slog.Logger
}

// UsageSnapshotSweeperConfig configures the background sweep.
type UsageSnapshotSweeperConfig struct {
	Interval time.Duration
	// BatchSize bounds workspaces scanned per query. Defaults to
	// DefaultUsageSnapshotSweepBatch.
	BatchSize int
	// MaxBatches bounds batches per pass. Defaults to
	// DefaultUsageSnapshotSweepMaxBatches.
	MaxBatches int
	Logger     *slog.Logger
}

// UsageSnapshotSweepReport summarizes one sweep pass.
type UsageSnapshotSweepReport struct {
	Scanned     int
	Snapshotted int
	Failures    int
}

// NewUsageSnapshotSweeper constructs a sweeper. It fails only when pool is nil.
func NewUsageSnapshotSweeper(pool *pgxpool.Pool, cfg UsageSnapshotSweeperConfig) (*UsageSnapshotSweeper, error) {
	if pool == nil {
		return nil, db.ErrNilPool
	}
	if cfg.Interval <= 0 {
		cfg.Interval = DefaultUsageSnapshotSweepInterval
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = DefaultUsageSnapshotSweepBatch
	}
	if cfg.MaxBatches <= 0 {
		cfg.MaxBatches = DefaultUsageSnapshotSweepMaxBatches
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &UsageSnapshotSweeper{
		pool:       pool,
		interval:   cfg.Interval,
		batch:      cfg.BatchSize,
		maxBatches: cfg.MaxBatches,
		logger:     cfg.Logger,
	}, nil
}

// Interval reports the configured sweep cadence.
func (s *UsageSnapshotSweeper) Interval() time.Duration { return s.interval }

// Run sweeps once immediately (startup backfill), then on every tick until ctx
// is canceled. Sweep errors are logged and never abort the loop.
func (s *UsageSnapshotSweeper) Run(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return nil
	}
	s.logger.Info("usage snapshot sweeper started",
		slog.Duration("interval", s.interval),
		slog.Int("batch_size", s.batch),
	)
	if report, err := s.SweepOnce(ctx); err != nil {
		if !errors.Is(err, context.Canceled) {
			s.logger.Error("usage snapshot startup sweep failed", slog.Any("error", err))
		}
	} else {
		s.logger.Info("usage snapshot startup sweep complete",
			slog.Int("scanned", report.Scanned),
			slog.Int("snapshotted", report.Snapshotted),
			slog.Int("failures", report.Failures),
		)
	}

	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			s.logger.Info("usage snapshot sweeper stopped")
			return nil
		case <-ticker.C:
			report, err := s.SweepOnce(ctx)
			if err != nil {
				if !errors.Is(err, context.Canceled) {
					s.logger.Error("usage snapshot sweep failed", slog.Any("error", err))
				}
				continue
			}
			if report.Scanned > 0 {
				s.logger.Info("usage snapshot sweep pass",
					slog.Int("scanned", report.Scanned),
					slog.Int("snapshotted", report.Snapshotted),
					slog.Int("failures", report.Failures),
				)
			}
		}
	}
}

// SweepOnce runs one bounded pass over workspaces that need a snapshot.
func (s *UsageSnapshotSweeper) SweepOnce(ctx context.Context) (UsageSnapshotSweepReport, error) {
	var report UsageSnapshotSweepReport
	for batch := 0; batch < s.maxBatches; batch++ {
		var rows []db.AdminWorkspacesNeedingUsageSnapshotRow
		err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
			var err error
			rows, err = db.New(tx).AdminWorkspacesNeedingUsageSnapshot(ctx, int32(s.batch))
			return err
		})
		if err != nil {
			return report, err
		}
		if len(rows) == 0 {
			break
		}

		progress := 0
		for _, row := range rows {
			report.Scanned++
			if err := s.captureWorkspace(ctx, row); err != nil {
				report.Failures++
				s.logger.Warn("usage snapshot capture failed",
					slog.String("workspace_id", pgUUIDString(row.ID)),
					slog.Any("error", err),
				)
				continue
			}
			report.Snapshotted++
			progress++
		}
		// Stop early when this batch made no progress (all rows failed) or the
		// scan was not full; the next tick retries failures.
		if progress == 0 || len(rows) < s.batch {
			break
		}
	}
	return report, nil
}

func (s *UsageSnapshotSweeper) captureWorkspace(ctx context.Context, row db.AdminWorkspacesNeedingUsageSnapshotRow) error {
	if !row.ID.Valid || !row.BudgetPeriodStart.Valid {
		return nil
	}
	start := row.BudgetPeriodStart.Time
	return db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		// Compute the window boundaries in the database session so the snapshot
		// matches rollover exactly (including session timezone).
		var end time.Time
		if err := tx.QueryRow(ctx, `
			SELECT LEAST($1::timestamptz + interval '1 month', date_trunc('month', now()))`,
			start,
		).Scan(&end); err != nil {
			return err
		}
		if !end.After(start) {
			return nil
		}
		_, err := db.New(tx).AdminCaptureUsageSnapshot(ctx, db.AdminCaptureUsageSnapshotParams{
			WorkspaceID:          row.ID,
			PeriodKind:           usagePeriodKindBudgetPeriod,
			PeriodStart:          row.BudgetPeriodStart,
			PeriodEnd:            pgtype.Timestamptz{Time: end, Valid: true},
			BudgetPeriodSpentUsd: row.BudgetPeriodSpentUsd,
		})
		return err
	})
}
