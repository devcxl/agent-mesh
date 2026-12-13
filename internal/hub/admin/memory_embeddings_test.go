package admin_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	"github.com/devcxl/agent-mesh/internal/hub/admin"
	"github.com/devcxl/agent-mesh/internal/hub/memory"
)

type fakeQueryEmbedder struct {
	modelID   uuid.UUID
	modelCode string
	err       error
	calls     int
}

func (f *fakeQueryEmbedder) Embed(_ context.Context, texts []string) (memory.EmbeddingResult, error) {
	f.calls++
	if f.err != nil {
		return memory.EmbeddingResult{}, f.err
	}
	vectors := make([][]float32, len(texts))
	for i := range vectors {
		v := make([]float32, memory.EmbeddingDimensions)
		v[0] = 0.01
		vectors[i] = v
	}
	return memory.EmbeddingResult{Vectors: vectors, ModelID: f.modelID, ModelCode: f.modelCode}, nil
}

func (f *fakeQueryEmbedder) Binding(context.Context) (uuid.UUID, string, error) {
	if f.err != nil {
		return uuid.Nil, "", f.err
	}
	return f.modelID, f.modelCode, nil
}

func (f *fixture) serviceWithEmbedder(t *testing.T, embedder memory.Embedder) *admin.Service {
	t.Helper()
	svc, err := admin.NewService(f.app, admin.WithEmbedder(embedder))
	if err != nil {
		t.Fatalf("admin service: %v", err)
	}
	return svc
}

func (f *fixture) embeddingModelCode() string {
	return "phase-a-model-" + f.modelID.String()
}

func TestSearchMemoriesQueryEmbeddingAndFallback(t *testing.T) {
	f := newFixture(t)

	t.Run("hybrid when embedder succeeds", func(t *testing.T) {
		embedder := &fakeQueryEmbedder{modelID: f.modelID, modelCode: f.embeddingModelCode()}
		svc := f.serviceWithEmbedder(t, embedder)
		resp, err := svc.SearchMemories(f.ctxFor(f.member, &f.ws), connect.NewRequest(&adminv1.SearchMemoriesRequest{
			WorkspaceId: f.ws.String(),
			Query:       "postgres backup",
		}))
		if err != nil {
			t.Fatalf("SearchMemories: %v", err)
		}
		if resp.Msg.GetSearchMode() != adminv1.MemorySearchMode_MEMORY_SEARCH_MODE_HYBRID {
			t.Fatalf("search_mode = %s, want HYBRID", resp.Msg.GetSearchMode())
		}
		if resp.Msg.GetDegradedReason() != "" {
			t.Fatalf("degraded_reason = %q, want empty", resp.Msg.GetDegradedReason())
		}
		findScoredMemory(t, resp.Msg.GetMemories(), f.memoryVerified)
		if embedder.calls != 1 {
			t.Fatalf("embedder calls = %d, want 1", embedder.calls)
		}
	})

	t.Run("text fallback on embedder failure with redacted reason", func(t *testing.T) {
		embedder := &fakeQueryEmbedder{err: errors.New("provider down token=ghp_abcdefghijklmnopqrst")}
		svc := f.serviceWithEmbedder(t, embedder)
		resp, err := svc.SearchMemories(f.ctxFor(f.member, &f.ws), connect.NewRequest(&adminv1.SearchMemoriesRequest{
			WorkspaceId: f.ws.String(),
			Query:       "postgres backup",
		}))
		if err != nil {
			t.Fatalf("SearchMemories should degrade, not fail: %v", err)
		}
		if resp.Msg.GetSearchMode() != adminv1.MemorySearchMode_MEMORY_SEARCH_MODE_TEXT {
			t.Fatalf("search_mode = %s, want TEXT", resp.Msg.GetSearchMode())
		}
		reason := resp.Msg.GetDegradedReason()
		if !strings.Contains(reason, "query embedding unavailable") {
			t.Fatalf("degraded_reason = %q", reason)
		}
		if strings.Contains(reason, "ghp_") {
			t.Fatalf("degraded_reason leaked a secret: %q", reason)
		}
		// Text modality still answers the query.
		findScoredMemory(t, resp.Msg.GetMemories(), f.memoryVerified)
	})

	t.Run("text when no embedder is configured", func(t *testing.T) {
		resp, err := f.adminSvc.SearchMemories(f.ctxFor(f.member, &f.ws), connect.NewRequest(&adminv1.SearchMemoriesRequest{
			WorkspaceId: f.ws.String(),
			Query:       "postgres backup",
		}))
		if err != nil {
			t.Fatalf("SearchMemories: %v", err)
		}
		if resp.Msg.GetSearchMode() != adminv1.MemorySearchMode_MEMORY_SEARCH_MODE_TEXT || resp.Msg.GetDegradedReason() != "" {
			t.Fatalf("mode=%s reason=%q, want TEXT/empty", resp.Msg.GetSearchMode(), resp.Msg.GetDegradedReason())
		}
	})

	t.Run("tenant isolation still holds in hybrid mode", func(t *testing.T) {
		embedder := &fakeQueryEmbedder{modelID: f.modelID, modelCode: "foreign-model-code"}
		svc := f.serviceWithEmbedder(t, embedder)
		resp, err := svc.SearchMemories(f.ctxFor(f.outsider, &f.otherWS), connect.NewRequest(&adminv1.SearchMemoriesRequest{
			WorkspaceId: f.otherWS.String(),
			Query:       "postgres backup",
		}))
		if err != nil {
			t.Fatalf("SearchMemories other workspace: %v", err)
		}
		findScoredMemory(t, resp.Msg.GetMemories(), f.memoryOther)
		if leaked := findScoredMemoryOptional(resp.Msg.GetMemories(), f.memoryVerified); leaked != nil {
			t.Fatalf("cross-tenant memory leaked into hybrid search: %+v", leaked)
		}
	})
}

func TestReembedMemoriesBatchesAndIdempotence(t *testing.T) {
	f := newFixture(t)
	embedder := &fakeQueryEmbedder{modelID: f.modelID, modelCode: f.embeddingModelCode()}
	svc := f.serviceWithEmbedder(t, embedder)
	ctx := f.ctxFor(f.wsAdmin, &f.ws)

	resp, err := svc.ReembedMemories(ctx, connect.NewRequest(&adminv1.ReembedMemoriesRequest{
		WorkspaceId: f.ws.String(),
	}))
	if err != nil {
		t.Fatalf("ReembedMemories: %v", err)
	}
	if resp.Msg.GetProcessed() != 1 || resp.Msg.GetReady() != 1 || resp.Msg.GetFailed() != 0 {
		t.Fatalf("reembed response = %+v, want one ready row (NULL vector only)", resp.Msg)
	}

	list, err := f.adminSvc.ListMemories(f.ctxFor(f.member, &f.ws), connect.NewRequest(&adminv1.ListMemoriesRequest{
		WorkspaceId: f.ws.String(), IncludeGlobal: boolPtr(false), Query: "deploy window",
	}))
	if err != nil {
		t.Fatalf("ListMemories: %v", err)
	}
	if len(list.Msg.GetMemories()) != 1 {
		t.Fatalf("listed memories = %+v", list.Msg.GetMemories())
	}
	m := list.Msg.GetMemories()[0]
	if !m.GetHasEmbedding() || m.GetEmbeddingStatus() != "ready" || m.GetEmbeddingAttemptedAt() == nil {
		t.Fatalf("reembedded projection = %+v", m)
	}

	// Idempotent: nothing eligible remains in the same model space.
	again, err := svc.ReembedMemories(ctx, connect.NewRequest(&adminv1.ReembedMemoriesRequest{
		WorkspaceId: f.ws.String(),
	}))
	if err != nil {
		t.Fatalf("second ReembedMemories: %v", err)
	}
	if again.Msg.GetProcessed() != 0 || again.Msg.GetReady() != 0 {
		t.Fatalf("second reembed = %+v, want no rows", again.Msg)
	}
}

func TestReembedMemoriesFailureKeepsRowEligible(t *testing.T) {
	f := newFixture(t)
	embedder := &fakeQueryEmbedder{modelID: f.modelID, modelCode: f.embeddingModelCode(), err: errors.New("provider 500")}
	svc := f.serviceWithEmbedder(t, embedder)
	ctx := f.ctxFor(f.wsAdmin, &f.ws)

	resp, err := svc.ReembedMemories(ctx, connect.NewRequest(&adminv1.ReembedMemoriesRequest{WorkspaceId: f.ws.String()}))
	if err != nil {
		t.Fatalf("ReembedMemories: %v", err)
	}
	if resp.Msg.GetProcessed() != 1 || resp.Msg.GetFailed() != 1 || resp.Msg.GetReady() != 0 {
		t.Fatalf("reembed response = %+v, want one failed", resp.Msg)
	}

	list, err := f.adminSvc.ListMemories(f.ctxFor(f.member, &f.ws), connect.NewRequest(&adminv1.ListMemoriesRequest{
		WorkspaceId: f.ws.String(), IncludeGlobal: boolPtr(false), Query: "deploy window",
	}))
	if err != nil {
		t.Fatalf("ListMemories: %v", err)
	}
	m := list.Msg.GetMemories()[0]
	if m.GetEmbeddingStatus() != "failed" || m.GetEmbeddingErrorRedacted() == "" || m.GetHasEmbedding() {
		t.Fatalf("failed projection = %+v", m)
	}

	// Failed rows remain in the selection set for a later retry.
	again, err := svc.ReembedMemories(ctx, connect.NewRequest(&adminv1.ReembedMemoriesRequest{WorkspaceId: f.ws.String()}))
	if err != nil {
		t.Fatalf("retry ReembedMemories: %v", err)
	}
	if again.Msg.GetProcessed() != 1 || again.Msg.GetFailed() != 1 {
		t.Fatalf("retry reembed = %+v, want the same row retried", again.Msg)
	}
}

func TestReembedMemoriesStaleModelCodeAndLimit(t *testing.T) {
	f := newFixture(t)
	embedder := &fakeQueryEmbedder{modelID: f.modelID, modelCode: "rotated-embedding-model"}
	svc := f.serviceWithEmbedder(t, embedder)

	resp, err := svc.ReembedMemories(f.ctxFor(f.wsAdmin, &f.ws), connect.NewRequest(&adminv1.ReembedMemoriesRequest{
		WorkspaceId: f.ws.String(), Limit: 1,
	}))
	if err != nil {
		t.Fatalf("ReembedMemories limit=1: %v", err)
	}
	if resp.Msg.GetProcessed() != 1 || resp.Msg.GetReady() != 1 {
		t.Fatalf("limit batch = %+v, want exactly one row", resp.Msg)
	}

	// Both the embedded-but-old-code row and the NULL-vector row are stale; a
	// second batch picks up the remainder.
	second, err := svc.ReembedMemories(f.ctxFor(f.wsAdmin, &f.ws), connect.NewRequest(&adminv1.ReembedMemoriesRequest{
		WorkspaceId: f.ws.String(), Limit: 100,
	}))
	if err != nil {
		t.Fatalf("ReembedMemories second batch: %v", err)
	}
	if second.Msg.GetProcessed() != 1 || second.Msg.GetReady() != 1 {
		t.Fatalf("second stale batch = %+v, want one row", second.Msg)
	}
}

func TestReembedMemoriesRBACAndTenantIsolation(t *testing.T) {
	f := newFixture(t)
	embedder := &fakeQueryEmbedder{modelID: f.modelID, modelCode: f.embeddingModelCode()}
	svc := f.serviceWithEmbedder(t, embedder)

	for _, user := range []uuid.UUID{f.member, f.viewer} {
		if _, err := svc.ReembedMemories(f.ctxFor(user, &f.ws), connect.NewRequest(&adminv1.ReembedMemoriesRequest{
			WorkspaceId: f.ws.String(),
		})); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("reembed as non-admin = %v, want PermissionDenied", err)
		}
	}
	if _, err := svc.ReembedMemories(f.ctxFor(f.outsider, &f.otherWS), connect.NewRequest(&adminv1.ReembedMemoriesRequest{
		WorkspaceId: f.ws.String(),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("cross-workspace reembed = %v, want PermissionDenied", err)
	}

	// A system owner may reembed any workspace; assert the other tenant is
	// updated and this workspace's pending row is untouched.
	if _, err := svc.ReembedMemories(f.ctxFor(f.owner, nil), connect.NewRequest(&adminv1.ReembedMemoriesRequest{
		WorkspaceId: f.otherWS.String(),
	})); err != nil {
		t.Fatalf("system owner reembed other workspace: %v", err)
	}
	other, err := f.adminSvc.ListMemories(f.ctxFor(f.outsider, &f.otherWS), connect.NewRequest(&adminv1.ListMemoriesRequest{
		WorkspaceId: f.otherWS.String(), Query: "admin fixture other",
	}))
	if err != nil {
		t.Fatalf("ListMemories other: %v", err)
	}
	if len(other.Msg.GetMemories()) != 1 || other.Msg.GetMemories()[0].GetEmbeddingStatus() != "ready" {
		t.Fatalf("other workspace projection = %+v", other.Msg.GetMemories())
	}
	this, err := f.adminSvc.ListMemories(f.ctxFor(f.member, &f.ws), connect.NewRequest(&adminv1.ListMemoriesRequest{
		WorkspaceId: f.ws.String(), Query: "deploy window",
	}))
	if err != nil {
		t.Fatalf("ListMemories this: %v", err)
	}
	if len(this.Msg.GetMemories()) != 1 || this.Msg.GetMemories()[0].GetEmbeddingStatus() != "pending" {
		t.Fatalf("workspace row changed by foreign reembed: %+v", this.Msg.GetMemories())
	}
}
