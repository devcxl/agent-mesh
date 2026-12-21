package taskboard

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"time"
)

const (
	// DefaultQueueDispatchInterval is the background dispatch cadence. A zero
	// interval disables the loop at the composition root (cmd/agent-hub).
	DefaultQueueDispatchInterval = 15 * time.Second
	// DefaultQueueDispatchBatch bounds how many queued sessions one workspace
	// scan claims per pass.
	DefaultQueueDispatchBatch = 50
)

// QueuedDispatchRunner is the subset of TaskGraphService the dispatcher needs. It is
// an interface so the loop can be unit tested without a database.
type QueuedDispatchRunner interface {
	DispatchAllQueued(ctx context.Context, limit int) (DispatchReport, error)
}

// QueueDispatcherConfig configures the background queued-session dispatcher.
type QueueDispatcherConfig struct {
	// Interval between passes. Defaults to DefaultQueueDispatchInterval.
	Interval time.Duration
	// BatchSize bounds queued sessions claimed per workspace per pass.
	BatchSize int
	// Logger receives structured dispatch logs. Defaults to a discard logger.
	Logger *slog.Logger
}

// QueueDispatcher periodically claims queued task sessions whose target device
// came back online. It owns no state beyond configuration: session claiming and
// event publication happen inside TaskGraphService system transactions.
type QueueDispatcher struct {
	runner   QueuedDispatchRunner
	interval time.Duration
	batch    int
	logger   *slog.Logger
}

// NewQueueDispatcher constructs a dispatcher. It fails only when runner is nil.
func NewQueueDispatcher(runner QueuedDispatchRunner, cfg QueueDispatcherConfig) (*QueueDispatcher, error) {
	if runner == nil {
		return nil, errors.New("orchestrator: queue dispatcher runner is nil")
	}
	if cfg.Interval <= 0 {
		cfg.Interval = DefaultQueueDispatchInterval
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = DefaultQueueDispatchBatch
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &QueueDispatcher{
		runner:   runner,
		interval: cfg.Interval,
		batch:    cfg.BatchSize,
		logger:   cfg.Logger,
	}, nil
}

// Interval reports the configured dispatch cadence.
func (d *QueueDispatcher) Interval() time.Duration { return d.interval }

// Run dispatches once immediately, then on every tick, until ctx is canceled.
// Cancellation is a graceful stop and returns nil so shutdown does not surface
// as an error. Per-item claim failures are returned inside DispatchReport and
// never abort the loop.
func (d *QueueDispatcher) Run(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return nil
	}
	d.logger.Info("queue dispatcher started",
		slog.Duration("interval", d.interval),
		slog.Int("batch_size", d.batch),
	)
	ticker := time.NewTicker(d.interval)
	defer ticker.Stop()

	_, _ = d.DispatchOnce(ctx)
	for {
		select {
		case <-ctx.Done():
			d.logger.Info("queue dispatcher stopped")
			return nil
		case <-ticker.C:
			_, _ = d.DispatchOnce(ctx)
		}
	}
}

// DispatchOnce runs a single dispatch pass and logs its outcome. Returned
// errors are infrastructure-level (the pass could not list/claim at all);
// individual session failures are carried in report.Failures.
func (d *QueueDispatcher) DispatchOnce(ctx context.Context) (DispatchReport, error) {
	started := time.Now()
	report, err := d.runner.DispatchAllQueued(ctx, d.batch)
	attrs := []any{
		slog.Int("claimed", len(report.Claimed)),
		slog.Int("failures", len(report.Failures)),
		slog.Duration("elapsed", time.Since(started)),
	}
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			d.logger.Debug("queue dispatch pass interrupted", append(attrs, slog.Any("error", err))...)
		} else {
			d.logger.Error("queue dispatch pass failed", append(attrs, slog.Any("error", err))...)
		}
	} else if len(report.Claimed) > 0 || len(report.Failures) > 0 {
		d.logger.Info("queue dispatch pass", attrs...)
	}
	for _, failure := range report.Failures {
		d.logger.Warn("queued session dispatch failed",
			slog.String("session_id", failure.SessionID.String()),
			slog.String("task_id", failure.TaskID.String()),
			slog.String("reason", failure.Reason),
		)
	}
	return report, err
}
