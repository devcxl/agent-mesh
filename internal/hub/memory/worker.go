package memory

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

// WorkerConfig configures the extraction worker.
type WorkerConfig struct {
	Pool      *pgxpool.Pool
	Store     WorkerStore // optional override (unit tests)
	Extractor Extractor   // defaults to DeterministicExtractor
	Redactor  TextRedactor

	WorkerID     string
	Lease        time.Duration
	BatchSize    int
	Interval     time.Duration
	ReapInterval time.Duration
	MaxAttempts  int16
	MaxBlocks    int

	Logger *slog.Logger

	EmbeddingModelID   *uuid.UUID
	EmbeddingModelCode string
	Embedder           Embedder

	SupersedeThreshold float32
	MaxSupersedes      int
}

// Worker drains the durable extraction queue with lease-based claims.
type Worker struct {
	store        WorkerStore
	extractor    Extractor
	redactor     TextRedactor
	workerID     string
	lease        time.Duration
	batchSize    int
	interval     time.Duration
	reapInterval time.Duration
	maxAttempts  int16
	maxBlocks    int
	logger       *slog.Logger

	embeddingModelID   *uuid.UUID
	embeddingModelCode string
	embedder           Embedder
	supersedeThreshold float32
	maxSupersedes      int
}

// ProcessStats summarizes one drain iteration.
type ProcessStats struct {
	Claimed      int
	Succeeded    int
	Failed       int
	DeadLettered int
	LeaseLost    int
}

// NewWorker validates and builds a Worker. When Store is nil a PostgreSQL-backed
// store is created from Pool.
func NewWorker(cfg WorkerConfig) (*Worker, error) {
	store := cfg.Store
	if store == nil {
		if cfg.Pool == nil {
			return nil, fmt.Errorf("%w: pool or store is required", ErrInvalidInput)
		}
		store = &pgWorkerStore{pool: cfg.Pool}
	}
	extractor := cfg.Extractor
	if extractor == nil {
		extractor = DeterministicExtractor{}
	}
	redactor := cfg.Redactor
	if redactor == nil {
		redactor = protocol.DefaultRedactor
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
	if lease < time.Second {
		lease = time.Second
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
		interval = DefaultExtractionStep
	}
	reapInterval := cfg.ReapInterval
	if reapInterval <= 0 {
		reapInterval = DefaultReapInterval
	}
	if reapInterval < interval {
		reapInterval = interval
	}

	maxAttempts := cfg.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = DefaultMaxAttempts
	}
	if maxAttempts > 20 {
		maxAttempts = 20
	}

	maxBlocks := cfg.MaxBlocks
	if maxBlocks <= 0 {
		maxBlocks = 200
	}

	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	threshold := cfg.SupersedeThreshold
	if threshold <= 0 || threshold > 1 {
		threshold = DefaultSupersedeThreshold
	}
	maxSupersedes := cfg.MaxSupersedes
	if maxSupersedes <= 0 {
		maxSupersedes = DefaultMaxSupersedes
	}

	return &Worker{
		store:              store,
		extractor:          extractor,
		redactor:           redactor,
		workerID:           workerID,
		lease:              lease,
		batchSize:          batchSize,
		interval:           interval,
		reapInterval:       reapInterval,
		maxAttempts:        maxAttempts,
		maxBlocks:          maxBlocks,
		logger:             logger,
		embeddingModelID:   cfg.EmbeddingModelID,
		embeddingModelCode: cfg.EmbeddingModelCode,
		embedder:           cfg.Embedder,
		supersedeThreshold: threshold,
		maxSupersedes:      maxSupersedes,
	}, nil
}

// Enqueue records a durable extraction run for sessionID. It is idempotent while
// a matching (session_id, input_hash) run is queued/running thanks to
// uq_mem_runs_active_dedup; in that case enqueued is false.
func (w *Worker) Enqueue(ctx context.Context, sessionID uuid.UUID) (uuid.UUID, bool, error) {
	if sessionID == uuid.Nil {
		return uuid.Nil, false, fmt.Errorf("%w: session_id is required", ErrInvalidInput)
	}
	snapshot, err := w.store.SessionSnapshot(ctx, sessionID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, false, ErrSessionNotFound
		}
		return uuid.Nil, false, err
	}
	latest, err := w.store.LatestSessionMessage(ctx, sessionID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, false, ErrNoSessionMessages
		}
		return uuid.Nil, false, err
	}
	count, err := w.store.CountSessionMessages(ctx, sessionID)
	if err != nil {
		return uuid.Nil, false, err
	}
	if count <= 0 || latest == nil {
		return uuid.Nil, false, ErrNoSessionMessages
	}

	var upTo *uuid.UUID
	if latest.ID != uuid.Nil {
		id := latest.ID
		upTo = &id
	}
	hash := ComputeInputHash(snapshot.ID, upTo, count)
	run, err := w.store.EnqueueExtractionRun(ctx, EnqueueParams{
		WorkspaceID:   snapshot.WorkspaceID,
		SessionID:     snapshot.ID,
		UpToMessageID: upTo,
		InputHash:     hash,
		MaxAttempts:   w.maxAttempts,
	})
	if err != nil {
		return uuid.Nil, false, err
	}
	if run == nil {
		return uuid.Nil, false, nil
	}
	return pgToUUID(run.ID), true, nil
}

// Reap requeues expired claims and dead-letters exhausted runs.
func (w *Worker) Reap(ctx context.Context) (int, error) {
	return w.store.ReapExtractionClaims(ctx, DefaultReapLimit)
}

// DefaultReconcileWindow bounds the startup backfill window. It covers the
// enqueue-loss window after a Hub crash without rescanning the whole history.
const DefaultReconcileWindow = 7 * 24 * time.Hour

// Reconcile enqueues extraction for terminal sessions whose latest completed
// message has no run. The post-session hook is intentionally non-blocking, so a
// saturated hook or a crash between the finish transaction and the enqueue
// would otherwise leave memory permanently missing. Enqueue is idempotent.
func (w *Worker) Reconcile(ctx context.Context, since time.Time, limit int) (int, error) {
	sessions, err := w.store.TerminalSessionsMissingExtraction(ctx, since, limit)
	if err != nil {
		return 0, err
	}
	enqueued := 0
	for _, sessionID := range sessions {
		if ctx.Err() != nil {
			return enqueued, ctx.Err()
		}
		_, added, err := w.Enqueue(ctx, sessionID)
		if err != nil {
			if errors.Is(err, ErrNoSessionMessages) || errors.Is(err, ErrSessionNotFound) {
				continue
			}
			w.logger.WarnContext(ctx, "memory reconcile enqueue failed",
				"session_id", sessionID.String(), "error", err)
			continue
		}
		if added {
			enqueued++
		}
	}
	if len(sessions) > 0 {
		w.logger.InfoContext(ctx, "memory reconcile backfilled extraction runs",
			"candidates", len(sessions), "enqueued", enqueued)
	}
	return enqueued, nil
}

// Run drains the queue every Interval until ctx is canceled. It reconciles
// expired leases and missing enqueues on startup so a Hub restart never strands
// running runs or silently drops terminal sessions.
func (w *Worker) Run(ctx context.Context) error {
	if _, err := w.Reap(ctx); err != nil {
		w.logger.WarnContext(ctx, "memory extraction startup reap failed", "error", err)
	}
	if _, err := w.Reconcile(ctx, time.Now().Add(-DefaultReconcileWindow), 200); err != nil && ctx.Err() == nil {
		w.logger.WarnContext(ctx, "memory extraction startup reconcile failed", "error", err)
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
			w.logger.WarnContext(ctx, "memory extraction iteration failed", "error", err)
		} else if stats.Claimed > 0 {
			w.logger.InfoContext(ctx, "memory extraction iteration",
				"claimed", stats.Claimed, "succeeded", stats.Succeeded,
				"failed", stats.Failed, "dead_letter", stats.DeadLettered,
				"lease_lost", stats.LeaseLost)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		case <-reapTicker.C:
			if n, err := w.Reap(ctx); err != nil {
				if ctx.Err() == nil {
					w.logger.WarnContext(ctx, "memory extraction reap failed", "error", err)
				}
			} else if n > 0 {
				w.logger.InfoContext(ctx, "memory extraction reaped expired claims", "reaped", n)
			}
		}
	}
}

// ProcessOnce claims at most BatchSize runs and processes each of them.
func (w *Worker) ProcessOnce(ctx context.Context) (ProcessStats, error) {
	runs, err := w.store.ClaimExtractionRuns(ctx, ClaimParams{
		WorkerID:     w.workerID,
		BatchSize:    w.batchSize,
		LeaseSeconds: int(w.lease / time.Second),
	})
	if err != nil {
		return ProcessStats{}, err
	}
	stats := ProcessStats{Claimed: len(runs)}
	for _, run := range runs {
		outcome := w.processRun(ctx, run)
		switch outcome {
		case outcomeSucceeded:
			stats.Succeeded++
		case outcomeFailed:
			stats.Failed++
		case outcomeDeadLettered:
			stats.Failed++
			stats.DeadLettered++
		case outcomeLeaseLost:
			stats.LeaseLost++
		}
	}
	return stats, nil
}

type runOutcome int

const (
	outcomeSucceeded runOutcome = iota
	outcomeFailed
	outcomeDeadLettered
	outcomeLeaseLost
)

func (w *Worker) processRun(ctx context.Context, run db.MemoryExtractionRun) runOutcome {
	runID := pgToUUID(run.ID)
	claimToken := pgToUUID(run.ClaimToken)
	if runID == uuid.Nil || claimToken == uuid.Nil {
		return outcomeLeaseLost
	}

	input, err := w.store.LoadExtractionInput(ctx, run, w.maxBlocks)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return outcomeLeaseLost
		}
		return w.fail(ctx, runID, claimToken, "load_input_failed", err)
	}
	w.redactInput(&input)

	extractionCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var leaseLost atomic.Bool
	heartbeatDone := make(chan struct{})
	go func() {
		defer close(heartbeatDone)
		ticker := time.NewTicker(w.heartbeatInterval())
		defer ticker.Stop()
		for {
			select {
			case <-extractionCtx.Done():
				return
			case <-ticker.C:
				ok, hbErr := w.store.HeartbeatExtractionRun(extractionCtx, HeartbeatParams{
					RunID:        runID,
					ClaimToken:   claimToken,
					LeaseSeconds: int(w.lease / time.Second),
				})
				if hbErr != nil || !ok {
					leaseLost.Store(true)
					cancel()
					return
				}
			}
		}
	}()

	result, extractErr := w.extractor.Extract(extractionCtx, input)
	cancel()
	<-heartbeatDone

	if extractErr != nil {
		if leaseLost.Load() || ctx.Err() != nil {
			return outcomeLeaseLost
		}
		return w.fail(ctx, runID, claimToken, "extraction_failed", extractErr)
	}

	candidates := w.finalizeCandidates(input, result.Candidates)
	candidates = w.attachEmbeddings(ctx, candidates)
	_, persistErr := w.store.PersistExtraction(ctx, PersistParams{
		Run:                run,
		WorkspaceID:        input.WorkspaceID,
		SessionID:          input.SessionID,
		AgentID:            input.AgentID,
		Candidates:         candidates,
		TokenUsage:         ensureJSON(result.TokenUsage),
		CostUSD:            result.CostUSD,
		ModelID:            result.ModelID,
		EmbeddingModelID:   w.embeddingModelID,
		EmbeddingModelCode: w.embeddingModelCode,
		SupersedeThreshold: w.supersedeThreshold,
		MaxSupersedes:      w.maxSupersedes,
	})
	if persistErr != nil {
		if leaseLost.Load() || errors.Is(persistErr, pgx.ErrNoRows) {
			return outcomeLeaseLost
		}
		return w.fail(ctx, runID, claimToken, "persist_failed", persistErr)
	}
	return outcomeSucceeded
}

func (w *Worker) fail(ctx context.Context, runID, claimToken uuid.UUID, code string, cause error) runOutcome {
	msg := cause.Error()
	if len(msg) > 1024 {
		msg = msg[:1024]
	}
	updated, err := w.store.FailExtractionRun(ctx, FailParams{
		RunID:      runID,
		ClaimToken: claimToken,
		ErrorCode:  code,
		Error:      msg,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return outcomeLeaseLost
		}
		w.logger.WarnContext(ctx, "memory extraction fail transition failed", "run_id", runID, "error", err)
		return outcomeFailed
	}
	if updated != nil && updated.Status == "dead_letter" {
		w.logger.WarnContext(ctx, "memory extraction run dead-lettered", "run_id", runID, "error_code", code)
		return outcomeDeadLettered
	}
	return outcomeFailed
}

func (w *Worker) heartbeatInterval() time.Duration {
	interval := w.lease / 3
	if interval < time.Second {
		interval = time.Second
	}
	return interval
}

// redactInput is the mandatory pre-extraction redaction exit. Extractor
// implementations therefore never observe raw credentials.
func (w *Worker) redactInput(input *ExtractionInput) {
	for i := range input.Blocks {
		cleaned, findings := w.redactor.RedactText(input.Blocks[i].Content)
		if len(findings) > 0 {
			cleaned = strings.TrimSpace(cleaned)
		}
		input.Blocks[i].Content = cleaned
	}
}

// finalizeCandidates re-redacts and validates candidates, and enforces trust
// provenance: only statements sourced from a user-authored message may stay verified.
func (w *Worker) finalizeCandidates(input ExtractionInput, raw []Candidate) []Candidate {
	roles := make(map[uuid.UUID]string, len(input.Blocks))
	for _, block := range input.Blocks {
		roles[block.MessageID] = block.Role
	}
	out := make([]Candidate, 0, len(raw))
	for _, c := range raw {
		normalized, ok := normalizeCandidate(c, w.redactor)
		if !ok {
			continue
		}
		// A hallucinated or out-of-batch message id would violate the memories FK
		// and fail the whole run. Drop only the provenance, never the memory.
		if normalized.SourceMessageID != nil {
			if _, inBatch := roles[*normalized.SourceMessageID]; !inBatch {
				normalized.SourceMessageID = nil
			}
		}
		if normalized.TrustLevel == TrustVerified {
			verified := false
			if normalized.SourceMessageID != nil {
				verified = roles[*normalized.SourceMessageID] == "user"
			}
			if !verified {
				normalized.TrustLevel = TrustAgentInferred
			}
		}
		if len(normalized.Embedding) > 0 {
			if normalized.EmbeddingModelID == nil {
				normalized.EmbeddingModelID = w.embeddingModelID
			}
			if normalized.EmbeddingModelCode == "" {
				normalized.EmbeddingModelCode = w.embeddingModelCode
			}
			if normalized.EmbeddingModelID == nil || normalized.EmbeddingModelCode == "" {
				// Never persist a vector that cannot be model-bound: it would
				// poison later hybrid retrieval across vector spaces.
				normalized.Embedding = nil
			}
		}
		if len(normalized.Embedding) > 0 {
			attempted := time.Now().UTC()
			normalized.EmbeddingStatus = EmbeddingStatusReady
			normalized.EmbeddingErrorRedacted = ""
			normalized.EmbeddingAttemptedAt = &attempted
		} else if normalized.EmbeddingStatus == "" {
			normalized.EmbeddingStatus = EmbeddingStatusPending
		}
		out = append(out, normalized)
	}
	return out
}

// embeddingBatchSize bounds one provider request during extraction.
const embeddingBatchSize = 16

// markEmbeddingFailed records a durable failed status without ever failing the
// extraction run itself.
func markEmbeddingFailed(candidate *Candidate, reason string, attempted time.Time) {
	candidate.EmbeddingStatus = EmbeddingStatusFailed
	candidate.EmbeddingErrorRedacted = reason
	candidate.EmbeddingAttemptedAt = &attempted
}

// attachEmbeddings generates vectors for candidates that do not carry one and
// records the durable outcome on every candidate. It is fail-open: an embedding
// provider outage leaves candidates without vectors (status failed) rather than
// failing extraction, and no vector is persisted without a model binding.
// Provider errors are redacted and bounded before they reach the database.
func (w *Worker) attachEmbeddings(ctx context.Context, candidates []Candidate) []Candidate {
	var pending []int
	for i := range candidates {
		if len(candidates[i].Embedding) > 0 {
			continue
		}
		pending = append(pending, i)
		if w.embedder == nil {
			// No embedding model is configured: text-only extraction is expected,
			// so this is "skipped", not a failure or an unfulfilled promise.
			candidates[i].EmbeddingStatus = EmbeddingStatusSkipped
			candidates[i].EmbeddingErrorRedacted = ""
			candidates[i].EmbeddingAttemptedAt = nil
		}
	}
	if w.embedder == nil || len(pending) == 0 {
		return candidates
	}

	for start := 0; start < len(pending); start += embeddingBatchSize {
		attempted := time.Now().UTC()
		if ctx.Err() != nil {
			reason := "embedding provider unavailable: " + RedactEmbeddingError(ctx.Err())
			for _, idx := range pending[start:] {
				markEmbeddingFailed(&candidates[idx], reason, attempted)
			}
			return candidates
		}
		end := start + embeddingBatchSize
		if end > len(pending) {
			end = len(pending)
		}
		texts := make([]string, 0, end-start)
		for _, idx := range pending[start:end] {
			texts = append(texts, candidates[idx].Content)
		}
		result, err := w.embedder.Embed(ctx, texts)
		if err != nil {
			reason := "embedding provider failed: " + RedactEmbeddingError(err)
			for _, idx := range pending[start:] {
				markEmbeddingFailed(&candidates[idx], reason, attempted)
			}
			w.logger.WarnContext(ctx, "memory embedding generation failed; persisting without vectors",
				"error", reason, "candidate_count", len(pending[start:]))
			return candidates
		}
		if len(result.Vectors) != len(texts) {
			reason := fmt.Sprintf("embedding provider returned %d vectors for %d inputs", len(result.Vectors), len(texts))
			for _, idx := range pending[start:] {
				markEmbeddingFailed(&candidates[idx], reason, attempted)
			}
			w.logger.WarnContext(ctx, "memory embedding provider returned wrong result count; persisting without vectors",
				"want", len(texts), "got", len(result.Vectors))
			return candidates
		}
		modelID := result.ModelID
		modelCode := result.ModelCode
		if modelID == uuid.Nil && w.embeddingModelID != nil {
			modelID = *w.embeddingModelID
		}
		if modelCode == "" {
			modelCode = w.embeddingModelCode
		}
		if modelID == uuid.Nil || modelCode == "" {
			reason := "embedding result is missing a model binding"
			for _, idx := range pending[start:] {
				markEmbeddingFailed(&candidates[idx], reason, attempted)
			}
			w.logger.WarnContext(ctx, "memory embedding result has no model binding; dropping vectors")
			return candidates
		}
		for offset, idx := range pending[start:end] {
			vector := result.Vectors[offset]
			if len(vector) != EmbeddingDimensions {
				markEmbeddingFailed(&candidates[idx],
					fmt.Sprintf("embedding dimension mismatch: got %d, want %d", len(vector), EmbeddingDimensions), attempted)
				w.logger.WarnContext(ctx, "memory embedding has unexpected dimensions; dropping vector",
					"want", EmbeddingDimensions, "got", len(vector))
				continue
			}
			id := modelID
			candidates[idx].Embedding = vector
			candidates[idx].EmbeddingModelID = &id
			candidates[idx].EmbeddingModelCode = modelCode
			candidates[idx].EmbeddingStatus = EmbeddingStatusReady
			candidates[idx].EmbeddingErrorRedacted = ""
			candidates[idx].EmbeddingAttemptedAt = &attempted
		}
	}
	return candidates
}
