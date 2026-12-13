package memory

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/devcxl/agent-mesh/internal/db"
)

// pgWorkerStore is the production WorkerStore. Every queue mutation runs inside
// db.WithSystemTx: memory_extraction_runs is FORCE RLS and a background worker
// has no actor, so it intentionally uses system mode (never user input).
type pgWorkerStore struct {
	pool *pgxpool.Pool
}

func (s *pgWorkerStore) SessionSnapshot(ctx context.Context, sessionID uuid.UUID) (SessionSnapshot, error) {
	var out SessionSnapshot
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		row, qErr := db.New(tx).MemorySessionSnapshot(ctx, uuidToPG(sessionID))
		if qErr != nil {
			return qErr
		}
		out = SessionSnapshot{
			ID:          pgToUUID(row.ID),
			WorkspaceID: pgToUUID(row.WorkspaceID),
			AgentID:     pgToUUID(row.AgentID),
			Status:      row.Status,
		}
		return nil
	})
	return out, err
}

func (s *pgWorkerStore) LatestSessionMessage(ctx context.Context, sessionID uuid.UUID) (*MessageRef, error) {
	var out *MessageRef
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		row, qErr := db.New(tx).MemoryLatestSessionMessage(ctx, uuidToPG(sessionID))
		if qErr != nil {
			return qErr
		}
		out = &MessageRef{ID: pgToUUID(row.ID)}
		if row.CreatedAt.Valid {
			out.CreatedAt = row.CreatedAt.Time
		}
		return nil
	})
	return out, err
}

func (s *pgWorkerStore) CountSessionMessages(ctx context.Context, sessionID uuid.UUID) (int64, error) {
	var count int64
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		got, qErr := db.New(tx).MemoryCountSessionMessages(ctx, uuidToPG(sessionID))
		if qErr != nil {
			return qErr
		}
		count = got
		return nil
	})
	return count, err
}

// TerminalSessionsMissingExtraction lists terminal sessions updated since the
// window whose latest completed message has no extraction run. It backfills the
// window between the finish transaction and the post-commit enqueue hook.
func (s *pgWorkerStore) TerminalSessionsMissingExtraction(ctx context.Context, since time.Time, limit int) ([]uuid.UUID, error) {
	if limit <= 0 {
		limit = 100
	}
	var out []uuid.UUID
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, qErr := db.New(tx).MemoryTerminalSessionsMissingExtraction(ctx, db.MemoryTerminalSessionsMissingExtractionParams{
			UpdatedSince: pgtype.Timestamptz{Time: since, Valid: true},
			LimitCount:   int32(limit),
		})
		if qErr != nil {
			return qErr
		}
		out = make([]uuid.UUID, 0, len(rows))
		for _, id := range rows {
			out = append(out, pgToUUID(id))
		}
		return nil
	})
	return out, err
}

func (s *pgWorkerStore) EnqueueExtractionRun(ctx context.Context, params EnqueueParams) (*db.MemoryExtractionRun, error) {
	var run *db.MemoryExtractionRun
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		row, qErr := db.New(tx).MemoryEnqueueExtractionRun(ctx, db.MemoryEnqueueExtractionRunParams{
			WorkspaceID:   uuidToPG(params.WorkspaceID),
			SessionID:     uuidToPG(params.SessionID),
			UpToMessageID: uuidPtrToPG(params.UpToMessageID),
			InputHash:     params.InputHash,
			MaxAttempts:   params.MaxAttempts,
		})
		if qErr != nil {
			if errors.Is(qErr, pgx.ErrNoRows) {
				// uq_mem_runs_active_dedup suppressed a duplicate active run.
				return nil
			}
			return qErr
		}
		run = &row
		return nil
	})
	return run, err
}

func (s *pgWorkerStore) ClaimExtractionRuns(ctx context.Context, params ClaimParams) ([]db.MemoryExtractionRun, error) {
	var runs []db.MemoryExtractionRun
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, qErr := db.New(tx).MemoryClaimExtractionRuns(ctx, db.MemoryClaimExtractionRunsParams{
			WorkerID:     params.WorkerID,
			BatchSize:    int32(params.BatchSize),
			LeaseSeconds: int32(params.LeaseSeconds),
		})
		if qErr != nil {
			return qErr
		}
		runs = rows
		return nil
	})
	return runs, err
}

func (s *pgWorkerStore) HeartbeatExtractionRun(ctx context.Context, params HeartbeatParams) (bool, error) {
	ok := false
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		_, qErr := db.New(tx).MemoryHeartbeatExtractionRun(ctx, db.MemoryHeartbeatExtractionRunParams{
			LeaseSeconds: int32(params.LeaseSeconds),
			ID:           uuidToPG(params.RunID),
			ClaimToken:   uuidToPG(params.ClaimToken),
		})
		if qErr != nil {
			if errors.Is(qErr, pgx.ErrNoRows) {
				return nil
			}
			return qErr
		}
		ok = true
		return nil
	})
	return ok, err
}

func (s *pgWorkerStore) FailExtractionRun(ctx context.Context, params FailParams) (*db.MemoryExtractionRun, error) {
	var run *db.MemoryExtractionRun
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		row, qErr := db.New(tx).MemoryFailExtractionRun(ctx, db.MemoryFailExtractionRunParams{
			ErrorCode:  params.ErrorCode,
			Error:      params.Error,
			ID:         uuidToPG(params.RunID),
			ClaimToken: uuidToPG(params.ClaimToken),
		})
		if qErr != nil {
			return qErr
		}
		run = &row
		return nil
	})
	return run, err
}

func (s *pgWorkerStore) ReapExtractionClaims(ctx context.Context, limit int) (int, error) {
	var reaped int
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		got, qErr := db.New(tx).MemoryReapExtractionClaims(ctx, int32(limit))
		if qErr != nil {
			return qErr
		}
		reaped = int(got)
		return nil
	})
	return reaped, err
}

func (s *pgWorkerStore) LoadExtractionInput(ctx context.Context, run db.MemoryExtractionRun, maxBlocks int) (ExtractionInput, error) {
	if maxBlocks <= 0 {
		maxBlocks = 200
	}
	var out ExtractionInput
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		q := db.New(tx)
		snapshot, qErr := q.MemorySessionSnapshot(ctx, run.SessionID)
		if qErr != nil {
			return qErr
		}
		workspaceID := pgToUUID(run.WorkspaceID)
		if pgToUUID(snapshot.WorkspaceID) != workspaceID {
			return fmt.Errorf("%w: run session workspace mismatch", ErrWorkspaceMismatch)
		}
		rows, qErr := q.MemoryExtractionBlocks(ctx, db.MemoryExtractionBlocksParams{
			SessionID:     run.SessionID,
			UpToMessageID: run.UpToMessageID,
			LimitCount:    int32(maxBlocks),
		})
		if qErr != nil {
			return qErr
		}
		blocks := make([]MessageBlock, 0, len(rows))
		for _, row := range rows {
			blocks = append(blocks, MessageBlock{
				MessageID: pgToUUID(row.MessageID),
				Role:      row.Role,
				SeqIndex:  row.SeqIndex,
				BlockType: row.BlockType,
				Content:   row.Content,
			})
		}
		// The query returns the newest maxBlocks rows first so a truncated
		// long session keeps recent context; extractors expect chronological order.
		for left, right := 0, len(blocks)-1; left < right; left, right = left+1, right-1 {
			blocks[left], blocks[right] = blocks[right], blocks[left]
		}
		out = ExtractionInput{
			RunID:         pgToUUID(run.ID),
			WorkspaceID:   workspaceID,
			SessionID:     pgToUUID(run.SessionID),
			AgentID:       pgToUUIDPtr(snapshot.AgentID),
			Blocks:        blocks,
			UpToMessageID: pgToUUIDPtr(run.UpToMessageID),
		}
		return nil
	})
	return out, err
}

func (s *pgWorkerStore) PersistExtraction(ctx context.Context, params PersistParams) ([]uuid.UUID, error) {
	if params.WorkspaceID == uuid.Nil {
		return nil, fmt.Errorf("%w: workspace_id is required", ErrInvalidInput)
	}
	cost, err := costToNumeric(params.CostUSD)
	if err != nil {
		return nil, err
	}
	threshold := params.SupersedeThreshold
	if threshold <= 0 || threshold > 1 {
		threshold = DefaultSupersedeThreshold
	}
	maxSupersedes := params.MaxSupersedes
	if maxSupersedes <= 0 {
		maxSupersedes = DefaultMaxSupersedes
	}

	var ids []uuid.UUID
	err = db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		q := db.New(tx)
		for _, candidate := range params.Candidates {
			memoryID, pErr := persistCandidate(ctx, q, params, candidate, threshold, maxSupersedes)
			if pErr != nil {
				return pErr
			}
			if memoryID != uuid.Nil {
				ids = append(ids, memoryID)
			}
		}

		extracted := make([]pgtype.UUID, 0, len(ids))
		for _, id := range ids {
			extracted = append(extracted, uuidToPG(id))
		}
		_, cErr := q.MemoryCompleteExtractionRun(ctx, db.MemoryCompleteExtractionRunParams{
			ExtractedMemoryIds: extracted,
			TokenUsage:         ensureJSON(params.TokenUsage),
			CostUsd:            cost,
			ModelID:            uuidPtrToPG(params.ModelID),
			ID:                 params.Run.ID,
			ClaimToken:         params.Run.ClaimToken,
		})
		if cErr != nil {
			// pgx.ErrNoRows => lease lost; rolling back the whole tx keeps
			// memory inserts consistent with the queue state.
			return cErr
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return ids, nil
}

func persistCandidate(
	ctx context.Context,
	q *db.Queries,
	params PersistParams,
	candidate Candidate,
	threshold float32,
	maxSupersedes int,
) (uuid.UUID, error) {
	workspaceID := uuidToPG(params.WorkspaceID)

	dup, err := q.MemoryFindDuplicate(ctx, db.MemoryFindDuplicateParams{
		WorkspaceID: workspaceID,
		MemoryType:  candidate.MemoryType,
		Content:     candidate.Content,
	})
	if err == nil {
		// Extraction is at-least-once; identical content reuses the existing row
		// instead of duplicating it (no migrations may add a unique index here).
		return pgToUUID(dup.ID), nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, err
	}

	embedding := vectorFor(candidate.Embedding)
	modelID := candidate.EmbeddingModelID
	modelCode := candidate.EmbeddingModelCode
	if modelID == nil {
		modelID = params.EmbeddingModelID
	}
	if modelCode == "" {
		modelCode = params.EmbeddingModelCode
	}
	if embedding != nil && (modelID == nil || modelCode == "") {
		embedding = nil
	}

	inserted, err := q.MemoryInsert(ctx, db.MemoryInsertParams{
		WorkspaceID:        workspaceID,
		AgentID:            uuidPtrToPG(params.AgentID),
		SourceSessionID:    uuidToPG(params.SessionID),
		SourceMessageID:    uuidPtrToPG(candidate.SourceMessageID),
		MemoryType:         candidate.MemoryType,
		Content:            candidate.Content,
		Embedding:          embedding,
		Importance:         candidate.Importance,
		Confidence:         candidate.Confidence,
		Metadata:           ensureJSON(candidate.Metadata),
		EmbeddingModelID:   uuidPtrToPG(modelID),
		EmbeddingModelCode: stringPtr(modelCode),
		TrustLevel:         candidate.TrustLevel,
		ExpiresAt:          timePtrToPG(candidate.ExpiresAt),
	})
	if err != nil {
		return uuid.Nil, err
	}
	newID := pgToUUID(inserted.ID)
	if newID == uuid.Nil {
		return uuid.Nil, nil
	}

	// Record the durable embedding outcome in the same transaction as the insert.
	// Defaults keep legacy callers (and tests that insert directly) on 'pending'.
	status := candidate.EmbeddingStatus
	errorRedacted := candidate.EmbeddingErrorRedacted
	attemptedAt := timePtrToPG(candidate.EmbeddingAttemptedAt)
	if status == "" {
		if embedding != nil {
			status = EmbeddingStatusReady
			now := time.Now().UTC()
			attemptedAt = timePtrToPG(&now)
		} else {
			status = EmbeddingStatusPending
		}
	}
	if status == EmbeddingStatusReady {
		errorRedacted = ""
	}
	if _, err := q.MemorySetEmbeddingStatus(ctx, db.MemorySetEmbeddingStatusParams{
		ID:                     uuidToPG(newID),
		EmbeddingStatus:        status,
		EmbeddingErrorRedacted: errorRedacted,
		EmbeddingAttemptedAt:   attemptedAt,
	}); err != nil {
		return uuid.Nil, err
	}

	targets, err := q.MemoryFindSupersedeCandidates(ctx, db.MemoryFindSupersedeCandidatesParams{
		Content:       candidate.Content,
		WorkspaceID:   workspaceID,
		MemoryType:    candidate.MemoryType,
		ExcludeID:     uuidToPG(newID),
		MinSimilarity: threshold,
		LimitCount:    int32(maxSupersedes),
	})
	if err != nil {
		return uuid.Nil, err
	}
	for _, target := range targets {
		// Only active rows (superseded_by_id IS NULL) are updated; the 00008
		// cycle trigger is the final guard. Pointing active -> fresh leaf is
		// acyclic by construction.
		_, sErr := q.MemorySupersede(ctx, db.MemorySupersedeParams{
			SupersededByID: uuidToPG(newID),
			ID:             target.ID,
			WorkspaceID:    workspaceID,
		})
		if sErr != nil && !errors.Is(sErr, pgx.ErrNoRows) {
			return uuid.Nil, sErr
		}
	}
	return newID, nil
}

func stringPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
