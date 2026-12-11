package main

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/devcxl/agent-mesh/internal/db"
)

const (
	defaultQueueMetricsInterval = 30 * time.Second
	defaultQueueMetricsTimeout  = 5 * time.Second
)

// queueMetricsSink is the subset of obs.Instruments used by the collector. It is
// an interface so tests can assert what the collector reports without a meter.
type queueMetricsSink interface {
	RecordQueueBacklog(ctx context.Context, queue, state string, size int64)
	RecordHubUp(ctx context.Context, up int64)
}

// queueDepthSnapshot is one scrape of the durable queues. Counts are
// instantaneous row counts, not rates, so they can be exported as gauges.
type queueDepthSnapshot struct {
	tagQueued            int64
	tagRunning           int64
	tagFailed            int64
	memoryQueued         int64
	memoryRunning        int64
	memoryFailed         int64
	memoryDeadLetter     int64
	sessionsQueued       int64
	delegationDeadLetter int64
}

// queueDepthCollector periodically refreshes DB-backed queue gauges. The
// workers report what they claimed, but a stalled or scaled-down worker cannot
// report what it never saw, so the real backlog must come from the tables.
//
// Scrape failures are logged and swallowed: observability must never take the
// Hub down, and the next tick retries.
type queueDepthCollector struct {
	pool     *pgxpool.Pool
	sink     queueMetricsSink
	logger   *slog.Logger
	interval time.Duration
	timeout  time.Duration
	scrape   func(context.Context) (queueDepthSnapshot, error)
}

func newQueueDepthCollector(pool *pgxpool.Pool, sink queueMetricsSink, logger *slog.Logger) *queueDepthCollector {
	c := &queueDepthCollector{
		pool:     pool,
		sink:     sink,
		logger:   logger,
		interval: defaultQueueMetricsInterval,
		timeout:  defaultQueueMetricsTimeout,
	}
	c.scrape = func(ctx context.Context) (queueDepthSnapshot, error) {
		return queryQueueDepth(ctx, pool)
	}
	return c
}

// Run refreshes the gauges until ctx is cancelled. A nil/disabled collector is a
// no-op so callers do not need to branch on configuration.
func (c *queueDepthCollector) Run(ctx context.Context) error {
	if c == nil || c.sink == nil || c.interval <= 0 {
		return nil
	}
	if c.pool == nil && c.scrape == nil {
		return nil
	}
	if c.scrape == nil {
		c.scrape = func(ctx context.Context) (queueDepthSnapshot, error) {
			return queryQueueDepth(ctx, c.pool)
		}
	}
	if c.logger == nil {
		c.logger = slog.Default()
	}

	c.collectOnce(ctx)

	ticker := time.NewTicker(c.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			c.collectOnce(ctx)
		}
	}
}

func (c *queueDepthCollector) collectOnce(ctx context.Context) {
	if c == nil || c.sink == nil || c.scrape == nil {
		return
	}
	// A panic in a scrape must never crash the Hub.
	defer func() {
		if r := recover(); r != nil {
			c.logger.Error("queue depth collector panicked", slog.Any("panic", r))
		}
	}()

	scrapeCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	// Heartbeat first: it proves the process loop is alive even when the DB is
	// degraded. /readyz owns the DB dependency signal.
	c.sink.RecordHubUp(scrapeCtx, 1)

	snapshot, err := c.scrape(scrapeCtx)
	if err != nil {
		if !errors.Is(ctx.Err(), context.Canceled) {
			c.logger.Warn("queue depth scrape failed", slog.Any("error", err))
		}
		return
	}
	c.record(scrapeCtx, snapshot)
}

func (c *queueDepthCollector) record(ctx context.Context, s queueDepthSnapshot) {
	points := []struct {
		queue string
		state string
		value int64
	}{
		{"tag_classification", "queued", s.tagQueued},
		{"tag_classification", "running", s.tagRunning},
		{"tag_classification", "failed", s.tagFailed},
		{"memory_extraction", "queued", s.memoryQueued},
		{"memory_extraction", "running", s.memoryRunning},
		{"memory_extraction", "failed", s.memoryFailed},
		{"memory_extraction", "dead_letter", s.memoryDeadLetter},
		{"session_dispatch", "queued", s.sessionsQueued},
		{"delegation", "dead_letter", s.delegationDeadLetter},
	}
	for _, point := range points {
		c.sink.RecordQueueBacklog(ctx, point.queue, point.state, point.value)
	}
}

// queryQueueDepth reads all queue depths in one system transaction. System mode
// bypasses tenant RLS, which is required for a cross-workspace operational view;
// no user input reaches this query.
func queryQueueDepth(ctx context.Context, pool *pgxpool.Pool) (queueDepthSnapshot, error) {
	var s queueDepthSnapshot
	if pool == nil {
		return s, db.ErrNilPool
	}
	err := db.WithSystemTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT
				(SELECT count(*) FROM tag_classification_runs WHERE status = 'queued'),
				(SELECT count(*) FROM tag_classification_runs WHERE status = 'running'),
				(SELECT count(*) FROM tag_classification_runs WHERE status = 'failed'),
				(SELECT count(*) FROM memory_extraction_runs WHERE status = 'queued'),
				(SELECT count(*) FROM memory_extraction_runs WHERE status = 'running'),
				(SELECT count(*) FROM memory_extraction_runs WHERE status = 'failed'),
				(SELECT count(*) FROM memory_extraction_runs WHERE status = 'dead_letter'),
				(SELECT count(*) FROM sessions WHERE status = 'queued'),
				(SELECT count(*) FROM agent_delegations WHERE status IN ('failed', 'timed_out'))
		`).Scan(
			&s.tagQueued,
			&s.tagRunning,
			&s.tagFailed,
			&s.memoryQueued,
			&s.memoryRunning,
			&s.memoryFailed,
			&s.memoryDeadLetter,
			&s.sessionsQueued,
			&s.delegationDeadLetter,
		)
	})
	return s, err
}
