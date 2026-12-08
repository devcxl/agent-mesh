package storage

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/devcxl/agent-mesh/internal/db"
)

const (
	// DefaultGCGracePeriod is the recommended grace period before deleting unreferenced blobs.
	DefaultGCGracePeriod = 15 * time.Minute
	defaultGCBatchSize   = 100
	defaultGCInterval    = 1 * time.Minute
)

// GCConfig configures the storage garbage collector.
type GCConfig struct {
	Pool            *pgxpool.Pool
	Backend         Backend
	BackendType     string // Optional filter: "local", "s3", "r2", "minio".
	BackendResolver func(storageBackend string) Backend
	GracePeriod     time.Duration
	BatchSize       int
	Interval        time.Duration
	Now             func() time.Time
}

// SweepResult summarizes one garbage collection sweep pass.
type SweepResult struct {
	ExpiredAttachments int
	DeletedObjects     int
}

// GarbageCollector sweeps expired pending attachments and unreferenced pending_delete storage_objects.
type GarbageCollector struct {
	pool            *pgxpool.Pool
	backend         Backend
	backendType     string
	backendResolver func(storageBackend string) Backend
	gracePeriod     time.Duration
	batchSize       int
	interval        time.Duration
	now             func() time.Time
}

// NewGarbageCollector constructs a GarbageCollector.
func NewGarbageCollector(cfg GCConfig) (*GarbageCollector, error) {
	if cfg.Pool == nil {
		return nil, errors.New("storage/gc: pool must not be nil")
	}
	if cfg.Backend == nil && cfg.BackendResolver == nil {
		return nil, errors.New("storage/gc: backend or backend_resolver is required")
	}
	if cfg.GracePeriod < 0 {
		return nil, errors.New("storage/gc: grace_period must be >= 0")
	}
	batchSize := cfg.BatchSize
	if batchSize <= 0 {
		batchSize = defaultGCBatchSize
	}
	interval := cfg.Interval
	if interval <= 0 {
		interval = defaultGCInterval
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	return &GarbageCollector{
		pool:            cfg.Pool,
		backend:         cfg.Backend,
		backendType:     strings.ToLower(strings.TrimSpace(cfg.BackendType)),
		backendResolver: cfg.BackendResolver,
		gracePeriod:     cfg.GracePeriod,
		batchSize:       batchSize,
		interval:        interval,
		now:             nowFn,
	}, nil
}

// Run executes SweepOnce periodically until ctx is cancelled.
func (gc *GarbageCollector) Run(ctx context.Context) error {
	if _, err := gc.SweepOnce(ctx); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	ticker := time.NewTicker(gc.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if _, err := gc.SweepOnce(ctx); err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return err
				}
				return err
			}
		}
	}
}

// SweepOnce expires stale pending uploads and deletes eligible pending_delete blobs while holding row locks.
func (gc *GarbageCollector) SweepOnce(ctx context.Context) (SweepResult, error) {
	var res SweepResult
	now := gc.now().UTC()

	// 1. Mark expired pending attachments as failed.
	if err := db.WithSystemTx(ctx, gc.pool, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE attachments a
			SET upload_status = 'failed'
			WHERE a.id IN (
				SELECT x.id
				FROM attachments x
				WHERE x.upload_status = 'pending'
				  AND x.expires_at IS NOT NULL
				  AND x.expires_at < $1
				ORDER BY x.expires_at, x.id
				FOR UPDATE SKIP LOCKED
				LIMIT $2
			)`,
			now, gc.batchSize,
		)
		if err != nil {
			return fmt.Errorf("storage/gc: expire pending attachments: %w", err)
		}
		res.ExpiredAttachments = int(tag.RowsAffected())
		return nil
	}); err != nil {
		return res, err
	}

	// 2. Collect candidate storage_objects past grace period.
	cutoff := now.Add(-gc.gracePeriod)
	var candidateIDs []uuid.UUID
	if err := db.WithSystemTx(ctx, gc.pool, func(ctx context.Context, tx pgx.Tx) error {
		var rows pgx.Rows
		var err error
		if gc.backendType != "" {
			rows, err = tx.Query(ctx, `
				SELECT id
				FROM storage_objects
				WHERE gc_status = 'pending_delete'
				  AND ref_count = 0
				  AND pending_delete_at IS NOT NULL
				  AND pending_delete_at <= $1
				  AND storage_backend = $2
				ORDER BY pending_delete_at, id
				LIMIT $3`,
				cutoff, gc.backendType, gc.batchSize,
			)
		} else {
			rows, err = tx.Query(ctx, `
				SELECT id
				FROM storage_objects
				WHERE gc_status = 'pending_delete'
				  AND ref_count = 0
				  AND pending_delete_at IS NOT NULL
				  AND pending_delete_at <= $1
				ORDER BY pending_delete_at, id
				LIMIT $2`,
				cutoff, gc.batchSize,
			)
		}
		if err != nil {
			return fmt.Errorf("storage/gc: list pending_delete objects: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			var id uuid.UUID
			if err := rows.Scan(&id); err != nil {
				return err
			}
			candidateIDs = append(candidateIDs, id)
		}
		return rows.Err()
	}); err != nil {
		return res, err
	}

	// 3. Re-acquire FOR UPDATE SKIP LOCKED inside a system tx around Backend.DeleteObject
	//    so a concurrent ConfirmUpload cannot race with physical deletion.
	for _, id := range candidateIDs {
		deleted, err := gc.deleteCandidate(ctx, id, cutoff)
		if err != nil {
			return res, err
		}
		if deleted {
			res.DeletedObjects++
		}
	}

	return res, nil
}

func (gc *GarbageCollector) deleteCandidate(ctx context.Context, id uuid.UUID, cutoff time.Time) (bool, error) {
	deleted := false
	err := db.WithSystemTx(ctx, gc.pool, func(ctx context.Context, tx pgx.Tx) error {
		var storageBackend, storageURI string
		var pendingDeleteAt time.Time
		err := tx.QueryRow(ctx, `
			SELECT storage_backend, storage_uri, pending_delete_at
			FROM storage_objects
			WHERE id = $1
			  AND gc_status = 'pending_delete'
			  AND ref_count = 0
			FOR UPDATE SKIP LOCKED`,
			id,
		).Scan(&storageBackend, &storageURI, &pendingDeleteAt)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				// Resurrected by ConfirmUpload or locked by another GC worker.
				return nil
			}
			return fmt.Errorf("storage/gc: lock storage_object %s: %w", id, err)
		}
		if pendingDeleteAt.After(cutoff) {
			return nil
		}

		backend := gc.resolveBackend(storageBackend)
		if backend == nil {
			return fmt.Errorf("storage/gc: no backend configured for %q", storageBackend)
		}

		if err := backend.DeleteObject(ctx, storageURI); err != nil {
			return fmt.Errorf("storage/gc: delete blob %q: %w", storageURI, err)
		}

		if _, err := tx.Exec(ctx, `
			UPDATE storage_objects
			SET gc_status = 'deleted',
			    pending_delete_at = NULL
			WHERE id = $1`,
			id,
		); err != nil {
			return fmt.Errorf("storage/gc: mark storage_object %s deleted: %w", id, err)
		}

		deleted = true
		return nil
	})
	return deleted, err
}

func (gc *GarbageCollector) resolveBackend(storageBackend string) Backend {
	if gc.backendResolver != nil {
		if b := gc.backendResolver(storageBackend); b != nil {
			return b
		}
	}
	return gc.backend
}
