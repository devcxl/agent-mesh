package memory

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

type stubEmbedder struct {
	fn func(ctx context.Context, texts []string) (EmbeddingResult, error)
}

func (s stubEmbedder) Embed(ctx context.Context, texts []string) (EmbeddingResult, error) {
	return s.fn(ctx, texts)
}

func vectorOf(dims int, value float32) []float32 {
	out := make([]float32, dims)
	if dims > 0 {
		out[0] = value
	}
	return out
}

// runEmbeddingExtraction drives one queue run through the worker so the test
// observes exactly what would be persisted.
func runEmbeddingExtraction(t *testing.T, embedder Embedder) Candidate {
	t.Helper()
	store := newFakeStore()
	wsID, sessionID := uuid.New(), uuid.New()
	messageID := uuid.New()
	store.sessions[sessionID] = SessionSnapshot{ID: sessionID, WorkspaceID: wsID, AgentID: uuid.New(), Status: "completed"}
	store.input = ExtractionInput{
		WorkspaceID: wsID,
		SessionID:   sessionID,
		Blocks:      []MessageBlock{{MessageID: messageID, Role: "user", BlockType: "text", Content: "remember: deploy on friday"}},
	}
	store.addRun(sessionID, wsID, "hash-embed-"+uuid.NewString(), 3)

	extractor := ExtractorFunc(func(context.Context, ExtractionInput) (ExtractionResult, error) {
		return ExtractionResult{Candidates: []Candidate{{
			MemoryType:      MemoryTypeFact,
			Content:         "deploy window is friday",
			Importance:      5,
			Confidence:      0.9,
			TrustLevel:      TrustAgentInferred,
			SourceMessageID: &messageID,
		}}}, nil
	})
	worker, err := NewWorker(WorkerConfig{
		Store: store, Extractor: extractor, Embedder: embedder,
		WorkerID: "embed-status-worker", Lease: time.Minute,
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}
	stats, err := worker.ProcessOnce(context.Background())
	if err != nil {
		t.Fatalf("ProcessOnce: %v", err)
	}
	// Embedding failures must never fail extraction.
	if stats.Succeeded != 1 {
		t.Fatalf("extraction did not succeed: %+v", stats)
	}
	if len(store.persisted) != 1 || len(store.persisted[0].Candidates) != 1 {
		t.Fatalf("persisted candidates = %+v", store.persisted)
	}
	return store.persisted[0].Candidates[0]
}

func TestAttachEmbeddingsRecordsDurableStatus(t *testing.T) {
	modelID := uuid.New()
	modelCode := "test-embedding-model"

	t.Run("ready", func(t *testing.T) {
		got := runEmbeddingExtraction(t, stubEmbedder{fn: func(_ context.Context, texts []string) (EmbeddingResult, error) {
			vectors := make([][]float32, len(texts))
			for i := range vectors {
				vectors[i] = vectorOf(EmbeddingDimensions, 0.5)
			}
			return EmbeddingResult{Vectors: vectors, ModelID: modelID, ModelCode: modelCode}, nil
		}})
		if got.EmbeddingStatus != EmbeddingStatusReady {
			t.Fatalf("status = %q, want ready", got.EmbeddingStatus)
		}
		if got.EmbeddingErrorRedacted != "" || got.EmbeddingAttemptedAt == nil {
			t.Fatalf("ready candidate error=%q attempted=%v", got.EmbeddingErrorRedacted, got.EmbeddingAttemptedAt)
		}
		if len(got.Embedding) != EmbeddingDimensions || got.EmbeddingModelCode != modelCode ||
			got.EmbeddingModelID == nil || *got.EmbeddingModelID != modelID {
			t.Fatalf("ready candidate binding = %+v", got)
		}
	})

	t.Run("provider error is redacted", func(t *testing.T) {
		got := runEmbeddingExtraction(t, stubEmbedder{fn: func(context.Context, []string) (EmbeddingResult, error) {
			return EmbeddingResult{}, errors.New("upstream 401 token=ghp_abcdefghijklmnopqrst")
		}})
		if got.EmbeddingStatus != EmbeddingStatusFailed {
			t.Fatalf("status = %q, want failed", got.EmbeddingStatus)
		}
		if got.EmbeddingAttemptedAt == nil {
			t.Fatal("failed candidate has no attempted_at")
		}
		if strings.Contains(got.EmbeddingErrorRedacted, "ghp_") {
			t.Fatalf("provider error was not redacted: %q", got.EmbeddingErrorRedacted)
		}
		if !strings.Contains(got.EmbeddingErrorRedacted, "401") {
			t.Fatalf("redacted error lost diagnostic context: %q", got.EmbeddingErrorRedacted)
		}
		if len(got.Embedding) != 0 {
			t.Fatal("failed candidate persisted a vector")
		}
	})

	t.Run("timeout", func(t *testing.T) {
		got := runEmbeddingExtraction(t, stubEmbedder{fn: func(context.Context, []string) (EmbeddingResult, error) {
			return EmbeddingResult{}, context.DeadlineExceeded
		}})
		if got.EmbeddingStatus != EmbeddingStatusFailed || !strings.Contains(got.EmbeddingErrorRedacted, "deadline") {
			t.Fatalf("timeout status=%q reason=%q", got.EmbeddingStatus, got.EmbeddingErrorRedacted)
		}
	})

	t.Run("count mismatch", func(t *testing.T) {
		got := runEmbeddingExtraction(t, stubEmbedder{fn: func(_ context.Context, texts []string) (EmbeddingResult, error) {
			return EmbeddingResult{Vectors: nil, ModelID: modelID, ModelCode: modelCode}, nil
		}})
		if got.EmbeddingStatus != EmbeddingStatusFailed || !strings.Contains(got.EmbeddingErrorRedacted, "0 vectors") {
			t.Fatalf("count mismatch status=%q reason=%q", got.EmbeddingStatus, got.EmbeddingErrorRedacted)
		}
	})

	t.Run("dimension mismatch", func(t *testing.T) {
		got := runEmbeddingExtraction(t, stubEmbedder{fn: func(_ context.Context, texts []string) (EmbeddingResult, error) {
			vectors := make([][]float32, len(texts))
			for i := range vectors {
				vectors[i] = []float32{0.1, 0.2}
			}
			return EmbeddingResult{Vectors: vectors, ModelID: modelID, ModelCode: modelCode}, nil
		}})
		if got.EmbeddingStatus != EmbeddingStatusFailed || !strings.Contains(got.EmbeddingErrorRedacted, "dimension mismatch") {
			t.Fatalf("dimension mismatch status=%q reason=%q", got.EmbeddingStatus, got.EmbeddingErrorRedacted)
		}
		if len(got.Embedding) != 0 {
			t.Fatal("dimension-mismatched vector was persisted")
		}
	})

	t.Run("no embedder is skipped", func(t *testing.T) {
		got := runEmbeddingExtraction(t, nil)
		if got.EmbeddingStatus != EmbeddingStatusSkipped || got.EmbeddingAttemptedAt != nil {
			t.Fatalf("status=%q attempted=%v, want skipped/nil", got.EmbeddingStatus, got.EmbeddingAttemptedAt)
		}
	})
}

func TestEmbedQueryValidation(t *testing.T) {
	modelID := uuid.New()
	ok := stubEmbedder{fn: func(_ context.Context, texts []string) (EmbeddingResult, error) {
		if len(texts) != 1 || texts[0] != "hello" {
			t.Fatalf("unexpected texts: %+v", texts)
		}
		return EmbeddingResult{
			Vectors: [][]float32{vectorOf(EmbeddingDimensions, 0.1)}, ModelID: modelID, ModelCode: "m",
		}, nil
	}}
	got, err := EmbedQuery(context.Background(), ok, " hello ")
	if err != nil {
		t.Fatalf("EmbedQuery: %v", err)
	}
	if got.ModelID != modelID || got.ModelCode != "m" || len(got.Vector) != EmbeddingDimensions {
		t.Fatalf("query embedding = %+v", got)
	}

	if _, err := EmbedQuery(context.Background(), nil, "x"); !errors.Is(err, ErrEmbeddingDisabled) {
		t.Fatalf("nil embedder error = %v", err)
	}
	if _, err := EmbedQuery(context.Background(), ok, "   "); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("empty query error = %v", err)
	}
	badDims := stubEmbedder{fn: func(context.Context, []string) (EmbeddingResult, error) {
		return EmbeddingResult{Vectors: [][]float32{{0.1}}, ModelID: modelID, ModelCode: "m"}, nil
	}}
	if _, err := EmbedQuery(context.Background(), badDims, "x"); err == nil {
		t.Fatal("dimension mismatch was accepted")
	}
	noBinding := stubEmbedder{fn: func(context.Context, []string) (EmbeddingResult, error) {
		return EmbeddingResult{Vectors: [][]float32{vectorOf(EmbeddingDimensions, 0.1)}}, nil
	}}
	if _, err := EmbedQuery(context.Background(), noBinding, "x"); err == nil {
		t.Fatal("missing model binding was accepted")
	}
}
