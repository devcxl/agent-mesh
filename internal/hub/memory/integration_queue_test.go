package memory

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/builtin"
)

func TestMemoryExtractionQueueClaimReapAndDeadLetter(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedMemoryFixtures(t, sysPool)
	ctx := context.Background()

	worker, err := NewWorker(WorkerConfig{
		Pool:        appPool,
		Extractor:   NoopExtractor{},
		WorkerID:    "mem-it-" + uuid.NewString()[:8],
		Lease:       time.Minute,
		MaxAttempts: 2,
		BatchSize:   1,
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	runID, enqueued, err := worker.Enqueue(ctx, f.sessionAID)
	if err != nil || !enqueued {
		t.Fatalf("Enqueue: id=%s enqueued=%v err=%v", runID, enqueued, err)
	}
	if _, enqueued, err := worker.Enqueue(ctx, f.sessionAID); err != nil || enqueued {
		t.Fatalf("duplicate Enqueue must dedupe: enqueued=%v err=%v", enqueued, err)
	}

	store := &pgWorkerStore{pool: appPool}
	claimed, err := store.ClaimExtractionRuns(ctx, ClaimParams{WorkerID: "mem-it-direct", BatchSize: 1, LeaseSeconds: 90})
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim: n=%d err=%v", len(claimed), err)
	}
	token := pgToUUID(claimed[0].ClaimToken)
	if token == uuid.Nil || claimed[0].AttemptCount != 1 {
		t.Fatalf("unexpected claim state: %+v", claimed[0])
	}

	// A stale/forged claim token can never complete the run.
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := db.New(tx).MemoryCompleteExtractionRun(ctx, db.MemoryCompleteExtractionRunParams{
			ExtractedMemoryIds: []pgtype.UUID{},
			TokenUsage:         []byte(`{}`),
			CostUsd:            pgtype.Numeric{},
			ID:                 uuidToPG(runID),
			ClaimToken:         uuidToPG(uuid.New()),
		})
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("forged claim token should not match, got %v", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("forged token check: %v", err)
	}

	// Expire the lease; the reaper must requeue (attempt_count=1 < max_attempts=2).
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE memory_extraction_runs
			SET claimed_at = clock_timestamp() - interval '2 minutes',
			    claim_expires_at = clock_timestamp() - interval '1 minute'
			WHERE id = $1`, runID)
		return err
	}); err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	if reaped, err := worker.Reap(ctx); err != nil || reaped < 1 {
		t.Fatalf("reap: n=%d err=%v", reaped, err)
	}
	if status := systemRunStatus(t, ctx, sysPool, runID); status != "queued" {
		t.Fatalf("expected queued after reap, got %s", status)
	}
	// The reaper applies exponential backoff; make the retry immediately due.
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE memory_extraction_runs SET next_retry_at = clock_timestamp() - interval '1 second' WHERE id = $1`, runID)
		return err
	}); err != nil {
		t.Fatalf("make retry due: %v", err)
	}

	// Second attempt fails extraction and must dead-letter.
	failing, err := NewWorker(WorkerConfig{
		Pool: appPool,
		Extractor: ExtractorFunc(func(context.Context, ExtractionInput) (ExtractionResult, error) {
			return ExtractionResult{}, errors.New("deterministic failure")
		}),
		WorkerID:    "mem-it-fail",
		Lease:       time.Minute,
		MaxAttempts: 2,
		BatchSize:   1,
	})
	if err != nil {
		t.Fatalf("NewWorker(failing): %v", err)
	}
	stats, err := failing.ProcessOnce(ctx)
	if err != nil {
		t.Fatalf("ProcessOnce: %v", err)
	}
	if stats.Claimed != 1 || stats.DeadLettered != 1 {
		t.Fatalf("expected dead letter on second failure, got %+v", stats)
	}
	if status := systemRunStatus(t, ctx, sysPool, runID); status != "dead_letter" {
		t.Fatalf("expected dead_letter, got %s", status)
	}
}

func TestMemoryBuiltinSearchQueryEmbeddingFallback(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedMemoryFixtures(t, sysPool)
	ctx := context.Background()

	modelID := f.modelID
	embedding := make([]float32, EmbeddingDimensions)
	embedding[0] = 0.01
	if err := db.WithScopeTx(ctx, appPool, scopeFor(f.aliceID, f.wsAID), func(ctx context.Context, tx pgx.Tx) error {
		_, err := insertMemoryTx(ctx, tx, f.wsAID, "builtin vector memory memo", embedding, &modelID, f.modelCode, nil)
		return err
	}); err != nil {
		t.Fatalf("insert embedded memory: %v", err)
	}

	hybrid := NewService(ServiceConfig{Embedder: stubEmbedder{fn: func(_ context.Context, texts []string) (EmbeddingResult, error) {
		vectors := make([][]float32, len(texts))
		for i := range vectors {
			vectors[i] = embedding
		}
		return EmbeddingResult{Vectors: vectors, ModelID: f.modelID, ModelCode: f.modelCode}, nil
	}}})

	var hybridResp searchResponse
	if err := db.WithScopeTx(ctx, appPool, scopeFor(f.aliceID, f.wsAID), func(ctx context.Context, tx pgx.Tx) error {
		res, err := hybrid.handleSearch(ctx, builtin.HandlerContext{
			Tx: tx, Scope: scopeFor(f.aliceID, f.wsAID), SessionID: f.sessionAID,
			WorkspaceID: f.wsAID, AgentID: f.agentAID,
		}, json.RawMessage(`{"query":"builtin vector memory","limit":5}`))
		if err != nil {
			return err
		}
		return json.Unmarshal(res.ResultJSON, &hybridResp)
	}); err != nil {
		t.Fatalf("hybrid builtin search: %v", err)
	}
	if hybridResp.SearchMode != "HYBRID" || hybridResp.DegradedReason != "" || hybridResp.Count == 0 {
		t.Fatalf("hybrid builtin response = %+v", hybridResp)
	}

	degraded := NewService(ServiceConfig{Embedder: stubEmbedder{fn: func(context.Context, []string) (EmbeddingResult, error) {
		return EmbeddingResult{}, errors.New("provider down")
	}}})
	var fallbackResp searchResponse
	if err := db.WithScopeTx(ctx, appPool, scopeFor(f.aliceID, f.wsAID), func(ctx context.Context, tx pgx.Tx) error {
		res, err := degraded.handleSearch(ctx, builtin.HandlerContext{
			Tx: tx, Scope: scopeFor(f.aliceID, f.wsAID), SessionID: f.sessionAID,
			WorkspaceID: f.wsAID, AgentID: f.agentAID,
		}, json.RawMessage(`{"query":"builtin vector memory","limit":5}`))
		if err != nil {
			return err
		}
		return json.Unmarshal(res.ResultJSON, &fallbackResp)
	}); err != nil {
		t.Fatalf("fallback builtin search: %v", err)
	}
	if fallbackResp.SearchMode != "TEXT" || !strings.Contains(fallbackResp.DegradedReason, "query embedding unavailable") {
		t.Fatalf("fallback builtin response = %+v", fallbackResp)
	}
	if fallbackResp.Count == 0 {
		t.Fatal("text fallback lost the matching memory")
	}
}

func TestMemoryBuiltinWriteAndSearch(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedMemoryFixtures(t, sysPool)
	ctx := context.Background()

	svc := NewService(ServiceConfig{})
	if err := db.WithScopeTx(ctx, appPool, scopeFor(f.aliceID, f.wsAID), func(ctx context.Context, tx pgx.Tx) error {
		hctx := builtin.HandlerContext{
			Tx:          tx,
			Scope:       scopeFor(f.aliceID, f.wsAID),
			SessionID:   f.sessionAID,
			WorkspaceID: f.wsAID,
			AgentID:     f.agentAID,
		}
		res, err := svc.handleWrite(ctx, hctx, json.RawMessage(`{"content":"remember: builtin writes work","memory_type":"fact","importance":7}`))
		if err != nil {
			return err
		}
		var write writeResponse
		if err := json.Unmarshal(res.ResultJSON, &write); err != nil {
			return err
		}
		if write.MemoryID == "" || write.TrustLevel != TrustVerified {
			t.Fatalf("unexpected write response: %+v", write)
		}

		searchRes, err := svc.handleSearch(ctx, hctx, json.RawMessage(`{"query":"builtin writes","limit":5}`))
		if err != nil {
			return err
		}
		var search searchResponse
		if err := json.Unmarshal(searchRes.ResultJSON, &search); err != nil {
			return err
		}
		if search.Count == 0 || len(search.Hits) == 0 {
			t.Fatalf("builtin search returned no hits: %s", string(searchRes.ResultJSON))
		}
		hit := search.Hits[0]
		if hit.RRFScore <= 0 || (hit.VectorRank == 0 && hit.TextRank == 0) {
			t.Fatalf("missing score breakdown: %+v", hit)
		}
		return nil
	}); err != nil {
		t.Fatalf("builtin write/search: %v", err)
	}
}
