package admin_test

import (
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
)

func TestListMemoriesFiltersAndIsolation(t *testing.T) {
	f := newFixture(t)

	// Default workspace listing includes active workspace rows plus global rows;
	// the superseded row is hidden.
	resp, err := f.adminSvc.ListMemories(f.ctxFor(f.member, &f.ws), connect.NewRequest(&adminv1.ListMemoriesRequest{
		WorkspaceId: f.ws.String(), Query: "admin fixture",
	}))
	if err != nil {
		t.Fatalf("ListMemories as member: %v", err)
	}
	if resp.Msg.GetTotalCount() != 3 || len(resp.Msg.GetMemories()) != 3 {
		t.Fatalf("memories = %d total=%d, want 3 (2 workspace + global)", len(resp.Msg.GetMemories()), resp.Msg.GetTotalCount())
	}
	byID := map[string]*adminv1.MemoryProjection{}
	for _, m := range resp.Msg.GetMemories() {
		byID[m.GetId()] = m
	}
	verified := byID[f.memoryVerified.String()]
	if verified == nil {
		t.Fatalf("verified memory missing: %+v", resp.Msg.GetMemories())
	}
	if !verified.GetHasEmbedding() || verified.GetEmbeddingModelCode() == "" ||
		verified.GetTrustLevel() != adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_VERIFIED ||
		verified.GetMemoryType() != adminv1.MemoryType_MEMORY_TYPE_PROCEDURAL {
		t.Fatalf("verified memory projection = %+v", verified)
	}
	unverified := byID[f.memoryUnverified.String()]
	if unverified == nil || unverified.GetHasEmbedding() ||
		unverified.GetTrustLevel() != adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_UNVERIFIED {
		t.Fatalf("unverified memory projection = %+v", unverified)
	}
	global := byID[f.memoryGlobal.String()]
	if global == nil || global.GetWorkspaceId() != "" || global.GetContent() == "" {
		t.Fatalf("global memory projection = %+v", global)
	}
	if byID[f.memorySuperseded.String()] != nil {
		t.Fatal("superseded memory leaked into the active listing")
	}
	if byID[f.memoryOther.String()] != nil {
		t.Fatal("foreign workspace memory leaked into the listing")
	}

	// include_global=false, include_superseded=true, and exact filters.
	workspaceOnly, err := f.adminSvc.ListMemories(f.ctxFor(f.member, &f.ws), connect.NewRequest(&adminv1.ListMemoriesRequest{
		WorkspaceId: f.ws.String(), IncludeGlobal: boolPtr(false), Query: "admin fixture",
	}))
	if err != nil {
		t.Fatalf("ListMemories workspace only: %v", err)
	}
	if workspaceOnly.Msg.GetTotalCount() != 2 {
		t.Fatalf("workspace-only total = %d, want 2", workspaceOnly.Msg.GetTotalCount())
	}
	withSuperseded, err := f.adminSvc.ListMemories(f.ctxFor(f.member, &f.ws), connect.NewRequest(&adminv1.ListMemoriesRequest{
		WorkspaceId: f.ws.String(), IncludeSuperseded: true, Query: "admin fixture",
	}))
	if err != nil {
		t.Fatalf("ListMemories include superseded: %v", err)
	}
	if withSuperseded.Msg.GetTotalCount() != 4 {
		t.Fatalf("include-superseded total = %d, want 4", withSuperseded.Msg.GetTotalCount())
	}
	for _, m := range withSuperseded.Msg.GetMemories() {
		if m.GetId() == f.memorySuperseded.String() && m.GetSupersededBy() != f.memoryVerified.String() {
			t.Fatalf("superseded projection = %+v", m)
		}
	}
	facts, err := f.adminSvc.ListMemories(f.ctxFor(f.viewer, &f.ws), connect.NewRequest(&adminv1.ListMemoriesRequest{
		WorkspaceId: f.ws.String(), MemoryType: adminv1.MemoryType_MEMORY_TYPE_FACT, Query: "admin fixture",
	}))
	if err != nil {
		t.Fatalf("ListMemories memory_type filter: %v", err)
	}
	if facts.Msg.GetTotalCount() != 2 {
		t.Fatalf("fact total = %d, want unverified + global", facts.Msg.GetTotalCount())
	}
	verifiedOnly, err := f.adminSvc.ListMemories(f.ctxFor(f.viewer, &f.ws), connect.NewRequest(&adminv1.ListMemoriesRequest{
		WorkspaceId: f.ws.String(), TrustLevel: adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_VERIFIED, Query: "admin fixture",
	}))
	if err != nil {
		t.Fatalf("ListMemories trust filter: %v", err)
	}
	if verifiedOnly.Msg.GetTotalCount() != 2 {
		t.Fatalf("verified total = %d, want workspace verified + global", verifiedOnly.Msg.GetTotalCount())
	}
	query, err := f.adminSvc.ListMemories(f.ctxFor(f.viewer, &f.ws), connect.NewRequest(&adminv1.ListMemoriesRequest{
		WorkspaceId: f.ws.String(), Query: "backup",
	}))
	if err != nil {
		t.Fatalf("ListMemories query: %v", err)
	}
	if query.Msg.GetTotalCount() != 1 || query.Msg.GetMemories()[0].GetId() != f.memoryVerified.String() {
		t.Fatalf("query result = %+v", query.Msg.GetMemories())
	}

	// Tenant isolation: the outsider's workspace has exactly its own row + global.
	other, err := f.adminSvc.ListMemories(f.ctxFor(f.outsider, &f.otherWS), connect.NewRequest(&adminv1.ListMemoriesRequest{
		WorkspaceId: f.otherWS.String(), Query: "admin fixture",
	}))
	if err != nil {
		t.Fatalf("ListMemories other workspace: %v", err)
	}
	if other.Msg.GetTotalCount() != 2 {
		t.Fatalf("other workspace total = %d, want own + global", other.Msg.GetTotalCount())
	}
	for _, m := range other.Msg.GetMemories() {
		if m.GetId() == f.memoryVerified.String() || m.GetId() == f.memoryUnverified.String() {
			t.Fatal("cross-tenant memory leaked")
		}
	}
	if _, err := f.adminSvc.ListMemories(f.ctxFor(f.outsider, &f.otherWS), connect.NewRequest(&adminv1.ListMemoriesRequest{
		WorkspaceId: f.ws.String(),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("foreign workspace memory list = %v, want PermissionDenied", err)
	}

	// Global-only listing is a system admin surface.
	globalOnly, err := f.adminSvc.ListMemories(f.ctxFor(f.owner, nil), connect.NewRequest(&adminv1.ListMemoriesRequest{Query: "admin fixture"}))
	if err != nil {
		t.Fatalf("ListMemories global as owner: %v", err)
	}
	if globalOnly.Msg.GetTotalCount() != 1 || globalOnly.Msg.GetMemories()[0].GetId() != f.memoryGlobal.String() {
		t.Fatalf("global-only listing = %+v", globalOnly.Msg.GetMemories())
	}
	if _, err := f.adminSvc.ListMemories(f.ctxFor(f.wsAdmin, &f.ws), connect.NewRequest(&adminv1.ListMemoriesRequest{})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("workspace admin global listing = %v, want PermissionDenied", err)
	}

	// A system owner may inspect a workspace's memories cross-workspace.
	systemView, err := f.adminSvc.ListMemories(f.ctxFor(f.owner, nil), connect.NewRequest(&adminv1.ListMemoriesRequest{
		WorkspaceId: f.ws.String(), Query: "admin fixture",
	}))
	if err != nil {
		t.Fatalf("system owner workspace memories: %v", err)
	}
	if systemView.Msg.GetTotalCount() != 3 {
		t.Fatalf("system owner workspace total = %d, want 3", systemView.Msg.GetTotalCount())
	}
}

func TestSearchMemoriesScopedAndScored(t *testing.T) {
	f := newFixture(t)

	resp, err := f.adminSvc.SearchMemories(f.ctxFor(f.member, &f.ws), connect.NewRequest(&adminv1.SearchMemoriesRequest{
		WorkspaceId: f.ws.String(),
		Query:       "postgres backup",
	}))
	if err != nil {
		t.Fatalf("SearchMemories as member: %v", err)
	}
	hit := findScoredMemory(t, resp.Msg.GetMemories(), f.memoryVerified)
	if hit.GetScore() <= 0 {
		t.Fatalf("search hit has no score: %+v", hit)
	}
	if hit.GetMemory().GetWorkspaceId() != f.ws.String() {
		t.Fatalf("search hit workspace = %q", hit.GetMemory().GetWorkspaceId())
	}
	// Other workspaces' rows never appear, even when global rows are allowed.
	if foreign := findScoredMemoryOptional(resp.Msg.GetMemories(), f.memoryOther); foreign != nil {
		t.Fatalf("foreign workspace memory leaked into search: %+v", foreign)
	}

	// Global rows are included by default and excluded on request. Unrelated
	// global rows from other tests may rank nearby, so assert presence/absence
	// by id rather than the total hit count.
	globalHit, err := f.adminSvc.SearchMemories(f.ctxFor(f.viewer, &f.ws), connect.NewRequest(&adminv1.SearchMemoriesRequest{
		WorkspaceId: f.ws.String(),
		Query:       "fixture global policy",
	}))
	if err != nil {
		t.Fatalf("SearchMemories global: %v", err)
	}
	findScoredMemory(t, globalHit.Msg.GetMemories(), f.memoryGlobal)
	noGlobal, err := f.adminSvc.SearchMemories(f.ctxFor(f.viewer, &f.ws), connect.NewRequest(&adminv1.SearchMemoriesRequest{
		WorkspaceId:   f.ws.String(),
		Query:         "fixture global policy",
		IncludeGlobal: boolPtr(false),
	}))
	if err != nil {
		t.Fatalf("SearchMemories without global: %v", err)
	}
	if findScoredMemoryOptional(noGlobal.Msg.GetMemories(), f.memoryGlobal) != nil {
		t.Fatalf("global memory returned when include_global=false: %+v", noGlobal.Msg.GetMemories())
	}

	// Trust filter is applied in SQL before ranking.
	unverified, err := f.adminSvc.SearchMemories(f.ctxFor(f.viewer, &f.ws), connect.NewRequest(&adminv1.SearchMemoriesRequest{
		WorkspaceId: f.ws.String(),
		Query:       "deploy window",
		TrustLevel:  adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_UNVERIFIED,
	}))
	if err != nil {
		t.Fatalf("SearchMemories trust filter: %v", err)
	}
	findScoredMemory(t, unverified.Msg.GetMemories(), f.memoryUnverified)
	for _, hit := range unverified.Msg.GetMemories() {
		if hit.GetMemory().GetTrustLevel() != adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_UNVERIFIED {
			t.Fatalf("trust-filtered search returned %s: %+v", hit.GetMemory().GetTrustLevel(), hit)
		}
	}
	verifiedMismatch, err := f.adminSvc.SearchMemories(f.ctxFor(f.viewer, &f.ws), connect.NewRequest(&adminv1.SearchMemoriesRequest{
		WorkspaceId: f.ws.String(),
		Query:       "deploy window",
		TrustLevel:  adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_VERIFIED,
	}))
	if err != nil {
		t.Fatalf("SearchMemories verified filter: %v", err)
	}
	if findScoredMemoryOptional(verifiedMismatch.Msg.GetMemories(), f.memoryUnverified) != nil {
		t.Fatalf("unverified memory returned by verified filter: %+v", verifiedMismatch.Msg.GetMemories())
	}

	// Cross-tenant isolation: the same query in another workspace must not see
	// the runbook, and foreign callers cannot search this workspace.
	other, err := f.adminSvc.SearchMemories(f.ctxFor(f.outsider, &f.otherWS), connect.NewRequest(&adminv1.SearchMemoriesRequest{
		WorkspaceId: f.otherWS.String(),
		Query:       "postgres backup",
	}))
	if err != nil {
		t.Fatalf("SearchMemories other workspace: %v", err)
	}
	findScoredMemory(t, other.Msg.GetMemories(), f.memoryOther)
	if leaked := findScoredMemoryOptional(other.Msg.GetMemories(), f.memoryVerified); leaked != nil {
		t.Fatalf("cross-tenant memory leaked into search: %+v", leaked)
	}
	if _, err := f.adminSvc.SearchMemories(f.ctxFor(f.outsider, &f.otherWS), connect.NewRequest(&adminv1.SearchMemoriesRequest{
		WorkspaceId: f.ws.String(),
		Query:       "postgres",
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("foreign workspace search = %v, want PermissionDenied", err)
	}

	if _, err := f.adminSvc.SearchMemories(f.ctxFor(f.member, &f.ws), connect.NewRequest(&adminv1.SearchMemoriesRequest{
		WorkspaceId: f.ws.String(),
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("empty search query = %v, want InvalidArgument", err)
	}
}

func findScoredMemory(t *testing.T, hits []*adminv1.ScoredMemory, id uuid.UUID) *adminv1.ScoredMemory {
	t.Helper()
	hit := findScoredMemoryOptional(hits, id)
	if hit == nil {
		t.Fatalf("memory %s not found in search hits %+v", id, hits)
	}
	return hit
}

func findScoredMemoryOptional(hits []*adminv1.ScoredMemory, id uuid.UUID) *adminv1.ScoredMemory {
	for _, hit := range hits {
		if hit.GetMemory().GetId() == id.String() {
			return hit
		}
	}
	return nil
}

func TestDeleteAndVerifyMemoryRBAC(t *testing.T) {
	f := newFixture(t)

	// Members and viewers cannot mutate memories.
	if _, err := f.adminSvc.DeleteMemory(f.ctxFor(f.member, &f.ws), connect.NewRequest(&adminv1.DeleteMemoryRequest{
		WorkspaceId: f.ws.String(), MemoryId: f.memoryUnverified.String(),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("member delete = %v, want PermissionDenied", err)
	}
	if _, err := f.adminSvc.VerifyMemory(f.ctxFor(f.viewer, &f.ws), connect.NewRequest(&adminv1.VerifyMemoryRequest{
		WorkspaceId: f.ws.String(), MemoryId: f.memoryUnverified.String(),
		TrustLevel: adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_VERIFIED,
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("viewer verify = %v, want PermissionDenied", err)
	}
	if _, err := f.adminSvc.VerifyMemory(f.ctxFor(f.wsAdmin, &f.ws), connect.NewRequest(&adminv1.VerifyMemoryRequest{
		WorkspaceId: f.ws.String(), MemoryId: f.memoryUnverified.String(),
		TrustLevel: adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_AGENT_INFERRED,
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("agent_inferred verify = %v, want InvalidArgument", err)
	}

	// Workspace admin soft-deletes with an idempotency key; replay is stable.
	deleted, err := f.adminSvc.DeleteMemory(f.ctxFor(f.wsAdmin, &f.ws), connect.NewRequest(&adminv1.DeleteMemoryRequest{
		WorkspaceId: f.ws.String(), MemoryId: f.memoryUnverified.String(), IdempotencyKey: "del-memory-1",
	}))
	if err != nil {
		t.Fatalf("workspace admin delete: %v", err)
	}
	if !deleted.Msg.GetDeleted() {
		t.Fatal("first delete reported deleted=false")
	}
	replay, err := f.adminSvc.DeleteMemory(f.ctxFor(f.wsAdmin, &f.ws), connect.NewRequest(&adminv1.DeleteMemoryRequest{
		WorkspaceId: f.ws.String(), MemoryId: f.memoryUnverified.String(), IdempotencyKey: "del-memory-1",
	}))
	if err != nil {
		t.Fatalf("idempotent delete replay: %v", err)
	}
	if !replay.Msg.GetDeleted() {
		t.Fatal("idempotent replay lost the original deleted=true response")
	}
	again, err := f.adminSvc.DeleteMemory(f.ctxFor(f.wsAdmin, &f.ws), connect.NewRequest(&adminv1.DeleteMemoryRequest{
		WorkspaceId: f.ws.String(), MemoryId: f.memoryUnverified.String(),
	}))
	if err != nil {
		t.Fatalf("second delete: %v", err)
	}
	if again.Msg.GetDeleted() {
		t.Fatal("second delete reported deleted=true")
	}
	active, err := f.adminSvc.ListMemories(f.ctxFor(f.member, &f.ws), connect.NewRequest(&adminv1.ListMemoriesRequest{
		WorkspaceId: f.ws.String(), IncludeGlobal: boolPtr(false), Query: "admin fixture",
	}))
	if err != nil {
		t.Fatalf("ListMemories after delete: %v", err)
	}
	if active.Msg.GetTotalCount() != 1 || active.Msg.GetMemories()[0].GetId() != f.memoryVerified.String() {
		t.Fatalf("active memories after delete = %+v", active.Msg.GetMemories())
	}
	audit, err := f.adminSvc.ListMemories(f.ctxFor(f.member, &f.ws), connect.NewRequest(&adminv1.ListMemoriesRequest{
		WorkspaceId: f.ws.String(), IncludeGlobal: boolPtr(false), IncludeSuperseded: true, Query: "admin fixture",
	}))
	if err != nil {
		t.Fatalf("ListMemories audit after delete: %v", err)
	}
	var softDeleted *adminv1.MemoryProjection
	for _, m := range audit.Msg.GetMemories() {
		if m.GetId() == f.memoryUnverified.String() {
			softDeleted = m
		}
	}
	if softDeleted == nil || softDeleted.GetContent() == "" || softDeleted.GetExpiresAt() == nil {
		t.Fatalf("soft-deleted memory not preserved for audit: %+v", softDeleted)
	}

	// Verify is allowed for a workspace admin and is idempotent per key.
	verified, err := f.adminSvc.VerifyMemory(f.ctxFor(f.wsAdmin, &f.ws), connect.NewRequest(&adminv1.VerifyMemoryRequest{
		WorkspaceId: f.ws.String(), MemoryId: f.memoryVerified.String(),
		TrustLevel: adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_UNVERIFIED, IdempotencyKey: "verify-memory-1",
	}))
	if err != nil {
		t.Fatalf("workspace admin verify: %v", err)
	}
	if verified.Msg.GetMemory().GetTrustLevel() != adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_UNVERIFIED {
		t.Fatalf("verified projection = %+v", verified.Msg.GetMemory())
	}
	verifyReplay, err := f.adminSvc.VerifyMemory(f.ctxFor(f.wsAdmin, &f.ws), connect.NewRequest(&adminv1.VerifyMemoryRequest{
		WorkspaceId: f.ws.String(), MemoryId: f.memoryVerified.String(),
		TrustLevel: adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_UNVERIFIED, IdempotencyKey: "verify-memory-1",
	}))
	if err != nil {
		t.Fatalf("verify replay: %v", err)
	}
	if verifyReplay.Msg.GetMemory().GetId() != f.memoryVerified.String() {
		t.Fatalf("verify replay projection = %+v", verifyReplay.Msg.GetMemory())
	}

	// A system owner may verify workspace memories and manage global memories.
	if _, err := f.adminSvc.VerifyMemory(f.ctxFor(f.owner, nil), connect.NewRequest(&adminv1.VerifyMemoryRequest{
		WorkspaceId: f.ws.String(), MemoryId: f.memoryVerified.String(),
		TrustLevel: adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_VERIFIED,
	})); err != nil {
		t.Fatalf("system owner workspace verify: %v", err)
	}
	globalDeleted, err := f.adminSvc.DeleteMemory(f.ctxFor(f.owner, nil), connect.NewRequest(&adminv1.DeleteMemoryRequest{
		MemoryId: f.memoryGlobal.String(),
	}))
	if err != nil {
		t.Fatalf("system owner global delete: %v", err)
	}
	if !globalDeleted.Msg.GetDeleted() {
		t.Fatal("global delete reported deleted=false")
	}
	globalAfter, err := f.adminSvc.ListMemories(f.ctxFor(f.owner, nil), connect.NewRequest(&adminv1.ListMemoriesRequest{
		IncludeSuperseded: true, Query: "admin fixture",
	}))
	if err != nil {
		t.Fatalf("ListMemories global after delete: %v", err)
	}
	if globalAfter.Msg.GetTotalCount() != 1 || globalAfter.Msg.GetMemories()[0].GetExpiresAt() == nil {
		t.Fatalf("global audit listing = %+v", globalAfter.Msg.GetMemories())
	}

	// A workspace admin cannot touch global memories or foreign workspaces.
	if _, err := f.adminSvc.DeleteMemory(f.ctxFor(f.wsAdmin, &f.ws), connect.NewRequest(&adminv1.DeleteMemoryRequest{
		MemoryId: f.memoryGlobal.String(),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("workspace admin global delete = %v, want PermissionDenied", err)
	}
	if _, err := f.adminSvc.DeleteMemory(f.ctxFor(f.wsAdmin, &f.ws), connect.NewRequest(&adminv1.DeleteMemoryRequest{
		WorkspaceId: f.otherWS.String(), MemoryId: f.memoryOther.String(),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("cross-workspace delete = %v, want PermissionDenied", err)
	}
	if _, err := f.adminSvc.DeleteMemory(f.ctxFor(f.outsider, &f.otherWS), connect.NewRequest(&adminv1.DeleteMemoryRequest{
		WorkspaceId: f.ws.String(), MemoryId: f.memoryVerified.String(),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("foreign workspace delete = %v, want PermissionDenied", err)
	}

	// Unknown IDs are idempotent no-ops for delete and NotFound for verify.
	unknown := uuid.New()
	noop, err := f.adminSvc.DeleteMemory(f.ctxFor(f.wsAdmin, &f.ws), connect.NewRequest(&adminv1.DeleteMemoryRequest{
		WorkspaceId: f.ws.String(), MemoryId: unknown.String(),
	}))
	if err != nil {
		t.Fatalf("delete unknown memory: %v", err)
	}
	if noop.Msg.GetDeleted() {
		t.Fatal("delete unknown memory reported deleted=true")
	}
	if _, err := f.adminSvc.VerifyMemory(f.ctxFor(f.wsAdmin, &f.ws), connect.NewRequest(&adminv1.VerifyMemoryRequest{
		WorkspaceId: f.ws.String(), MemoryId: unknown.String(),
		TrustLevel: adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_VERIFIED,
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("verify unknown memory = %v, want NotFound", err)
	}

	// Reusing an idempotency key for a different memory is a conflict.
	if _, err := f.adminSvc.DeleteMemory(f.ctxFor(f.wsAdmin, &f.ws), connect.NewRequest(&adminv1.DeleteMemoryRequest{
		WorkspaceId: f.ws.String(), MemoryId: f.memoryVerified.String(), IdempotencyKey: "del-memory-1",
	})); connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Fatalf("conflicting idempotency key = %v, want AlreadyExists", err)
	}
}
