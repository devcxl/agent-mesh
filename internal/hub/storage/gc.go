package storage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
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
	Logger          *slog.Logger
}

// SweepResult summarizes one garbage collection sweep pass.
type SweepResult struct {
	ExpiredAttachments int
	OrphanedBlobs      int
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
	logger          *slog.Logger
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
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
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
		logger:          logger,
	}, nil
}

// Run executes SweepOnce periodically until ctx is cancelled. Sweep failures are
// logged and retried on the next tick instead of terminating the loop.
func (gc *GarbageCollector) Run(ctx context.Context) error {
	gc.sweepLogged(ctx)
	ticker := time.NewTicker(gc.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			gc.sweepLogged(ctx)
		}
	}
}

func (gc *GarbageCollector) sweepLogged(ctx context.Context) {
	res, err := gc.SweepOnce(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		gc.logger.WarnContext(ctx, "storage GC sweep failed", "error", err)
		return
	}
	// Log every pass so operators can distinguish "idle" from "stalled".
	gc.logger.InfoContext(ctx, "storage GC sweep",
		"expired_attachments", res.ExpiredAttachments,
		"orphaned_blobs", res.OrphanedBlobs,
		"deleted_objects", res.DeletedObjects)
}

// SweepOnce expires stale pending uploads and deletes eligible pending_delete blobs while holding row locks.
func (gc *GarbageCollector) SweepOnce(ctx context.Context) (SweepResult, error) {
	var res SweepResult
	now := gc.now().UTC()

	// 1. Mark expired pending attachments as failed and collect the physical
	//    objects they may have uploaded before ConfirmUpload.
	var expired []expiredUpload
	if err := db.WithSystemTx(ctx, gc.pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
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
			)
			RETURNING a.id, a.workspace_id, a.storage_backend, a.sha256, a.storage_uri`,
			now, gc.batchSize,
		)
		if err != nil {
			return fmt.Errorf("storage/gc: expire pending attachments: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var item expiredUpload
			if err := rows.Scan(&item.ID, &item.WorkspaceID, &item.StorageBackend, &item.SHA256, &item.StorageURI); err != nil {
				return err
			}
			expired = append(expired, item)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		res.ExpiredAttachments = len(expired)
		return nil
	}); err != nil {
		return res, err
	}

	// 1b. Best-effort removal of physical blobs uploaded for now-failed rows.
	// A blob shared with any other attachment or a tracked storage_object row is
	// never deleted here; normal refcount GC owns that lifecycle.
	for _, item := range expired {
		deleted, err := gc.deleteOrphanedUpload(ctx, item)
		if err != nil {
			gc.logger.WarnContext(ctx, "storage GC orphan cleanup failed",
				"attachment_id", item.ID.String(), "error", err)
			continue
		}
		if deleted {
			res.OrphanedBlobs++
		}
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

type expiredUpload struct {
	ID             uuid.UUID
	WorkspaceID    uuid.UUID
	StorageBackend string
	SHA256         string
	StorageURI     string
}

func (gc *GarbageCollector) deleteOrphanedUpload(ctx context.Context, item expiredUpload) (bool, error) {
	if item.StorageURI == "" {
		return false, nil
	}
	backend := gc.resolveBackend(item.StorageBackend)
	if backend == nil {
		return false, fmt.Errorf("storage/gc: no backend configured for %q", item.StorageBackend)
	}

	deleted := false
	err := db.WithSystemTx(ctx, gc.pool, func(ctx context.Context, tx pgx.Tx) error {
		// Hold the attachment row so a racing ConfirmUpload observes 'failed'
		// after we release the lock instead of resurrecting the upload.
		var status string
		if err := tx.QueryRow(ctx, `SELECT upload_status FROM attachments WHERE id = $1 FOR UPDATE`, item.ID).Scan(&status); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		if status != "failed" {
			return nil
		}

		// Any other attachment (verified or still pending) sharing this URI owns
		// the same content-addressed blob; only delete when this failed row is
		// its sole reference.
		var otherRefs int
		if err := tx.QueryRow(ctx, `
			SELECT count(*) FROM attachments
			WHERE workspace_id = $1 AND storage_backend = $2 AND storage_uri = $3
			  AND id <> $4`,
			item.WorkspaceID, item.StorageBackend, item.StorageURI, item.ID,
		).Scan(&otherRefs); err != nil {
			return err
		}
		if otherRefs > 0 {
			return nil
		}

		var objectID uuid.UUID
		err := tx.QueryRow(ctx, `
			SELECT id FROM storage_objects
			WHERE workspace_id = $1 AND storage_backend = $2 AND sha256 = $3
			FOR UPDATE`,
			item.WorkspaceID, item.StorageBackend, item.SHA256,
		).Scan(&objectID)
		if err == nil {
			// Tracked object (active or pending_delete): refcount GC owns it.
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		if err := backend.DeleteObject(ctx, item.StorageURI); err != nil {
			if errors.Is(err, ErrObjectNotFound) {
				return nil
			}
			return err
		}
		deleted = true
		return nil
	})
	return deleted, err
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
