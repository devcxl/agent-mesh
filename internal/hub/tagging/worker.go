package tagging

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

// WorkerConfig configures the lease-based tagging worker.
type WorkerConfig struct {
	Service *Service
	// Store overrides Service's store (tests); defaults to the service store.
	Store Store

	WorkerID  string
	Lease     time.Duration
	BatchSize int
	Interval  time.Duration
	// ReapLimit bounds expired-lease reconciliation per call.
	ReapLimit int
	// ReapInterval bounds how often expired leases are reconciled while running.
	// Zero reuses Interval.
	ReapInterval time.Duration

	Logger  *slog.Logger
	Metrics Metrics
}

// Worker drains tag_classification_runs with claim tokens and per-run heartbeats.
type Worker struct {
	service      *Service
	store        Store
	workerID     string
	lease        time.Duration
	batchSize    int
	interval     time.Duration
	reapLimit    int
	reapInterval time.Duration
	logger       *slog.Logger
	metrics      Metrics
}

// ProcessStats summarises one drain iteration.
type ProcessStats struct {
	Claimed   int
	Succeeded int
	Skipped   int
	Failed    int
	Deferred  int
	LeaseLost int
}

// NewWorker validates cfg and applies queue-safe defaults.
func NewWorker(cfg WorkerConfig) (*Worker, error) {
	if cfg.Service == nil {
		return nil, fmt.Errorf("%w: service is required", ErrInvalidInput)
	}
	store := cfg.Store
	if store == nil {
		store = cfg.Service.store
	}
	if store == nil {
		return nil, ErrNilStore
	}
	workerID := strings.TrimSpace(cfg.WorkerID)
	if workerID == "" {
		host, _ := os.Hostname()
		workerID = fmt.Sprintf("%s-%d", host, os.Getpid())
	}
	if len(workerID) > MaxWorkerIDLen {
		workerID = workerID[:MaxWorkerIDLen]
	}
	lease := cfg.Lease
	if lease <= 0 {
		lease = DefaultLeaseSeconds * time.Second
	}
	if lease < MinLeaseSeconds*time.Second {
		lease = MinLeaseSeconds * time.Second
	}
	if lease > MaxLeaseSeconds*time.Second {
		lease = MaxLeaseSeconds * time.Second
	}
	batchSize := cfg.BatchSize
	if batchSize <= 0 {
		batchSize = DefaultBatchSize
	}
	if batchSize > MaxBatchSize {
		batchSize = MaxBatchSize
	}
	interval := cfg.Interval
	if interval <= 0 {
		interval = DefaultWorkerInterval
	}
	reapLimit := cfg.ReapLimit
	if reapLimit <= 0 {
		reapLimit = DefaultReapLimit
	}
	reapInterval := cfg.ReapInterval
	if reapInterval <= 0 {
		reapInterval = interval
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Worker{
		service:      cfg.Service,
		store:        store,
		workerID:     workerID,
		lease:        lease,
		batchSize:    batchSize,
		interval:     interval,
		reapLimit:    reapLimit,
		reapInterval: reapInterval,
		logger:       logger,
		metrics:      cfg.Metrics,
	}, nil
}

// Enqueue is a convenience wrapper around Service.Enqueue for event hooks.
func (w *Worker) Enqueue(ctx context.Context, taskID uuid.UUID, trigger Trigger) (EnqueueResult, error) {
	return w.service.Enqueue(ctx, taskID, trigger)
}

// Reap requeues expired claims and terminal-fails exhausted runs.
func (w *Worker) Reap(ctx context.Context) error {
	return w.store.ReapClaims(ctx, w.reapLimit)
}

// DefaultReconcileWindow bounds the startup backfill for task updates whose
// post-commit enqueue hook was dropped (saturation or crash after commit).
const DefaultReconcileWindow = 7 * 24 * time.Hour

// Reconcile re-enqueues recently updated tasks that have no run at or after the
// update. EnqueueRun remains the authority: it applies the policy trigger
// allow-list and the permanent input-hash key, so re-running this on every
// startup cannot duplicate a classification.
func (w *Worker) Reconcile(ctx context.Context, since time.Time, limit int) (int, error) {
	tasks, err := w.store.ReconcileCandidates(ctx, since, limit)
	if err != nil {
		return 0, err
	}
	enqueued := 0
	for _, taskID := range tasks {
		if ctx.Err() != nil {
			return enqueued, ctx.Err()
		}
		// Prefer the update trigger; installations whose policy only lists
		// task.created still recover a lost create hook.
		runID, err := w.store.EnqueueRun(ctx, taskID, string(TriggerTaskUpdated), DefaultMaxAttempts, false)
		if err == nil && runID == uuid.Nil {
			runID, err = w.store.EnqueueRun(ctx, taskID, string(TriggerTaskCreated), DefaultMaxAttempts, false)
		}
		if err != nil {
			w.logger.WarnContext(ctx, "tagging reconcile enqueue failed",
				"task_id", taskID.String(), "error", err)
			continue
		}
		if runID != uuid.Nil {
			enqueued++
		}
	}
	if len(tasks) > 0 {
		w.logger.InfoContext(ctx, "tagging reconcile backfilled runs",
			"candidates", len(tasks), "enqueued", enqueued)
	}
	return enqueued, nil
}

// Run drains the queue every Interval until ctx is cancelled. It reaps and
// backfills missing enqueues on startup so a Hub restart never strands an
// expired lease or drops a committed task update.
func (w *Worker) Run(ctx context.Context) error {
	if err := w.Reap(ctx); err != nil {
		w.logger.WarnContext(ctx, "tagging startup reap failed", "error", err)
	}
	if _, err := w.Reconcile(ctx, time.Now().Add(-DefaultReconcileWindow), 200); err != nil && ctx.Err() == nil {
		w.logger.WarnContext(ctx, "tagging startup reconcile failed", "error", err)
	}
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()
	reapTicker := time.NewTicker(w.reapInterval)
	defer reapTicker.Stop()
	for {
		stats, err := w.ProcessOnce(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			w.logger.WarnContext(ctx, "tagging iteration failed", "error", err)
		} else if stats.Claimed > 0 {
			w.logger.InfoContext(ctx, "tagging iteration",
				"claimed", stats.Claimed, "succeeded", stats.Succeeded,
				"skipped", stats.Skipped, "failed", stats.Failed,
				"deferred", stats.Deferred, "lease_lost", stats.LeaseLost)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-reapTicker.C:
			if err := w.Reap(ctx); err != nil && ctx.Err() == nil {
				w.logger.WarnContext(ctx, "tagging reap failed", "error", err)
			}
		case <-ticker.C:
		}
	}
}

// ProcessOnce claims at most BatchSize runs and settles each of them.
func (w *Worker) ProcessOnce(ctx context.Context) (ProcessStats, error) {
	runs, err := w.store.ClaimRuns(ctx, w.workerID, w.batchSize, int(w.lease/time.Second))
	if err != nil {
		return ProcessStats{}, err
	}
	if w.metrics != nil {
		w.metrics.RecordQueueBacklog(ctx, "tag_classification", "running", int64(len(runs)))
	}
	stats := ProcessStats{Claimed: len(runs)}
	for _, run := range runs {
		if ctx.Err() != nil {
			break
		}
		outcome, err := w.processRun(ctx, run)
		if err != nil {
			stats.Failed++
			if ctx.Err() != nil {
				continue
			}
			w.logger.WarnContext(ctx, "tagging run left for lease recovery",
				"run_id", run.ID.String(), "error", err)
			continue
		}
		switch outcome {
		case OutcomeSucceeded:
			stats.Succeeded++
		case OutcomeSkipped:
			stats.Skipped++
		case OutcomeDeferred:
			stats.Deferred++
		case OutcomeLeaseLost:
			stats.LeaseLost++
		default:
			stats.Failed++
		}
	}
	return stats, nil
}

func (w *Worker) processRun(ctx context.Context, run RunView) (Outcome, error) {
	if run.ID == uuid.Nil || run.ClaimToken == uuid.Nil {
		return OutcomeLeaseLost, nil
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var leaseLost atomic.Bool
	heartbeatDone := make(chan struct{})
	go func() {
		defer close(heartbeatDone)
		ticker := time.NewTicker(w.heartbeatInterval())
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				renewed, err := w.store.Heartbeat(runCtx, run.ID, run.ClaimToken, int(w.lease/time.Second))
				if err != nil || !renewed {
					leaseLost.Store(true)
					cancel()
					return
				}
			}
		}
	}()

	outcome, err := w.service.ClassifyRun(runCtx, run)
	cancel()
	<-heartbeatDone

	if leaseLost.Load() && err != nil {
		// The run ended without a durable transition; the reaper owns it now.
		return OutcomeLeaseLost, nil
	}
	return outcome, err
}

func (w *Worker) heartbeatInterval() time.Duration {
	interval := w.lease / 3
	if interval < time.Second {
		interval = time.Second
	}
	return interval
}
