package real_e2e

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	"github.com/devcxl/agent-mesh/gen/proto/auth/v1/authv1connect"
)

// testAdminPhaseB1 proves usage/cost reporting and memory management against
// the real Hub process. It provisions a dedicated workspace so exact totals do
// not depend on sessions created by other subtests, then reads/verifies/deletes
// memories and checks member/foreign-tenant denials over the public listener.
func testAdminPhaseB1(t *testing.T, f *e2eFixture) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	owner := newClients(f.publicURL, f.ownerCfg.AccessToken, f.boot.WorkspaceID)
	b1Workspace, err := owner.auth.CreateWorkspace(ctx, connect.NewRequest(&authv1.CreateWorkspaceRequest{
		Name:           "Real E2E Admin B1 " + uuid.NewString()[:8],
		WorkspaceMode:  authv1.WorkspaceMode_WORKSPACE_MODE_TEAM,
		IdempotencyKey: "real-e2e-admin-b1-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("create Phase B1 workspace: %v", err)
	}
	b1ID := b1Workspace.Msg.GetWorkspace().GetId()
	if _, err := uuid.Parse(b1ID); err != nil {
		t.Fatalf("created workspace id = %q: %v", b1ID, err)
	}
	b1 := newClients(f.publicURL, f.ownerCfg.AccessToken, b1ID)

	// Fixture rows: one workspace agent, one completed session with two settled
	// messages, one delegation, one embedded verified memory, one unverified
	// memory, plus a system-owned global memory.
	b1AgentID := uuid.New()
	usageSessionID, usageMessageA, usageMessageB := uuid.New(), uuid.New(), uuid.New()
	delegationID := uuid.New()
	memoryVerifiedID, memoryUnverifiedID, memoryGlobalID := uuid.New(), uuid.New(), uuid.New()
	var modelCode string
	if err := f.h.adminPool.QueryRow(ctx, `SELECT model_code FROM models WHERE id = $1`, f.modelID).Scan(&modelCode); err != nil {
		t.Fatalf("read seeded model code: %v", err)
	}
	if _, err := f.h.adminPool.Exec(ctx, `
		INSERT INTO agents (id, workspace_id, name, model_id, is_default)
		VALUES ($1, $2, $3, $4, false)`,
		b1AgentID, b1ID, "real-e2e-admin-b1-"+b1AgentID.String()[:8], f.modelID); err != nil {
		t.Fatalf("seed B1 agent: %v", err)
	}
	if _, err := f.h.adminPool.Exec(ctx, `
		INSERT INTO sessions (
			id, workspace_id, agent_id, title, max_budget_usd, spent_usd,
			reserved_budget_usd, status, created_at, updated_at
		) VALUES ($1, $2, $3, 'Real E2E Admin B1 usage', 5.000000, 2.500000, 0.250000,
			'completed', now() - interval '2 hours', now() - interval '1 hour')`,
		usageSessionID, b1ID, b1AgentID); err != nil {
		t.Fatalf("seed B1 session: %v", err)
	}
	for _, message := range []struct {
		id     uuid.UUID
		cost   string
		input  int
		output int
		ago    string
	}{
		{usageMessageA, "1.250000", 100, 50, "110 minutes"},
		{usageMessageB, "0.750000", 10, 5, "80 minutes"},
	} {
		if _, err := f.h.adminPool.Exec(ctx, `
			INSERT INTO messages (
				id, session_id, device_id, model_id, role, status, token_usage,
				cost_usd, created_at, settled_at
			) VALUES ($1, $2, $3, $4, 'assistant', 'completed',
				jsonb_build_object('input', $5::bigint, 'output', $6::bigint), $7,
				now() - $8::interval, now() - $8::interval)`,
			message.id, usageSessionID, f.device.DeviceID, f.modelID,
			message.input, message.output, message.cost, message.ago); err != nil {
			t.Fatalf("seed B1 message: %v", err)
		}
	}
	if _, err := f.h.adminPool.Exec(ctx, `
		INSERT INTO agent_delegations (
			id, workspace_id, parent_session_id, source_agent_id, source_device_id,
			target_agent_id, target_device_id, budget_limit_usd, spent_usd,
			reserved_budget_usd, status, created_at, completed_at
		) VALUES ($1, $2, $3, $4, $5, $4, $5, 2.000000, 0.300000, 0.050000,
			'completed', now() - interval '90 minutes', now() - interval '75 minutes')`,
		delegationID, b1ID, usageSessionID, b1AgentID, f.device.DeviceID); err != nil {
		t.Fatalf("seed B1 delegation: %v", err)
	}
	if _, err := f.h.adminPool.Exec(ctx, `
		INSERT INTO memories (
			id, workspace_id, memory_type, content, embedding, importance, confidence,
			embedding_model_id, embedding_model_code, trust_level, created_at, updated_at
		) VALUES ($1, $2, 'procedural', 'real e2e postgres backup runbook',
			array_fill(0.01::real, ARRAY[1536])::vector, 8, 0.95, $3, $4, 'unverified',
			now() - interval '3 hours', now() - interval '3 hours')`,
		memoryVerifiedID, b1ID, f.modelID, modelCode); err != nil {
		t.Fatalf("seed B1 embedded memory: %v", err)
	}
	if _, err := f.h.adminPool.Exec(ctx, `
		INSERT INTO memories (
			id, workspace_id, memory_type, content, importance, confidence, trust_level,
			created_at, updated_at
		) VALUES ($1, $2, 'fact', 'real e2e deploy window is friday', 5, 0.6, 'unverified',
			now() - interval '2 hours', now() - interval '2 hours')`,
		memoryUnverifiedID, b1ID); err != nil {
		t.Fatalf("seed B1 unverified memory: %v", err)
	}
	if _, err := f.h.adminPool.Exec(ctx, `
		INSERT INTO memories (
			id, workspace_id, memory_type, content, importance, confidence, trust_level,
			created_at, updated_at
		) VALUES ($1, NULL, 'fact', 'real e2e global policy: run tests before merge', 9, 0.9, 'verified',
			now() - interval '4 hours', now() - interval '4 hours')`,
		memoryGlobalID); err != nil {
		t.Fatalf("seed B1 global memory: %v", err)
	}

	// Usage summary: exact totals from the dedicated workspace.
	periodStart := time.Now().UTC().Add(-3 * time.Hour)
	periodEnd := time.Now().UTC().Add(5 * time.Minute)
	summary, err := b1.admin.GetUsageSummary(ctx, connect.NewRequest(&adminv1.GetUsageSummaryRequest{
		WorkspaceId: b1ID,
		PeriodStart: timestamppb.New(periodStart),
		PeriodEnd:   timestamppb.New(periodEnd),
		GroupBy:     adminv1.UsageGroupBy_USAGE_GROUP_BY_MODEL,
	}))
	if err != nil {
		t.Fatalf("public GetUsageSummary: %v", err)
	}
	if summary.Msg.GetTotalSpentUsd() != "2.500000" || summary.Msg.GetReservedUsd() != "0.250000" {
		t.Fatalf("usage total/reserved = %q/%q", summary.Msg.GetTotalSpentUsd(), summary.Msg.GetReservedUsd())
	}
	if summary.Msg.GetSessionCount() != 1 || summary.Msg.GetMessageCount() != 2 {
		t.Fatalf("usage sessions/messages = %d/%d", summary.Msg.GetSessionCount(), summary.Msg.GetMessageCount())
	}
	if summary.Msg.GetDelegationSpentUsd() != "0.300000" || summary.Msg.GetDelegationReservedUsd() != "0.050000" {
		t.Fatalf("delegation spend = %q/%q", summary.Msg.GetDelegationSpentUsd(), summary.Msg.GetDelegationReservedUsd())
	}
	if len(summary.Msg.GetSeries()) != 1 || summary.Msg.GetSeries()[0].GetSpentUsd() != "2.000000" ||
		summary.Msg.GetSeries()[0].GetInputTokens() != 110 || summary.Msg.GetSeries()[0].GetOutputTokens() != 55 {
		t.Fatalf("model series = %+v", summary.Msg.GetSeries())
	}
	rawSummary, err := protojson.Marshal(summary.Msg)
	if err != nil {
		t.Fatalf("marshal usage summary: %v", err)
	}
	if strings.Contains(string(rawSummary), "postgres backup") {
		t.Fatal("usage summary leaked memory or message content")
	}

	records, err := b1.admin.ListUsageRecords(ctx, connect.NewRequest(&adminv1.ListUsageRecordsRequest{
		WorkspaceId: b1ID,
		From:        timestamppb.New(periodStart),
		To:          timestamppb.New(periodEnd),
	}))
	if err != nil {
		t.Fatalf("public ListUsageRecords: %v", err)
	}
	if records.Msg.GetTotalCount() != 4 || len(records.Msg.GetRecords()) != 4 {
		t.Fatalf("usage records = %d total=%d, want 1 session + 2 messages + 1 delegation",
			len(records.Msg.GetRecords()), records.Msg.GetTotalCount())
	}
	var sawSession, sawMessage, sawDelegation bool
	for _, record := range records.Msg.GetRecords() {
		switch record.GetRecord().(type) {
		case *adminv1.UsageRecord_Session:
			sawSession = true
		case *adminv1.UsageRecord_Message:
			sawMessage = true
		case *adminv1.UsageRecord_Delegation:
			sawDelegation = true
		}
	}
	if !sawSession || !sawMessage || !sawDelegation {
		t.Fatalf("record kinds = session:%v message:%v delegation:%v", sawSession, sawMessage, sawDelegation)
	}

	// Memory listing and hybrid search over the real retriever.
	memories, err := b1.admin.ListMemories(ctx, connect.NewRequest(&adminv1.ListMemoriesRequest{WorkspaceId: b1ID}))
	if err != nil {
		t.Fatalf("public ListMemories: %v", err)
	}
	ids := map[string]*adminv1.MemoryProjection{}
	for _, m := range memories.Msg.GetMemories() {
		ids[m.GetId()] = m
	}
	if ids[memoryVerifiedID.String()] == nil || ids[memoryUnverifiedID.String()] == nil || ids[memoryGlobalID.String()] == nil {
		t.Fatalf("ListMemories missing seeded rows: %+v", memories.Msg.GetMemories())
	}
	if !ids[memoryVerifiedID.String()].GetHasEmbedding() || ids[memoryVerifiedID.String()].GetEmbeddingModelCode() == "" {
		t.Fatalf("embedded memory projection = %+v", ids[memoryVerifiedID.String()])
	}

	search, err := b1.admin.SearchMemories(ctx, connect.NewRequest(&adminv1.SearchMemoriesRequest{
		WorkspaceId: b1ID,
		Query:       "postgres backup",
	}))
	if err != nil {
		t.Fatalf("public SearchMemories: %v", err)
	}
	if len(search.Msg.GetMemories()) != 1 || search.Msg.GetMemories()[0].GetMemory().GetId() != memoryVerifiedID.String() ||
		search.Msg.GetMemories()[0].GetScore() <= 0 {
		t.Fatalf("search results = %+v", search.Msg.GetMemories())
	}
	globalOnly, err := b1.admin.ListMemories(ctx, connect.NewRequest(&adminv1.ListMemoriesRequest{}))
	if err != nil {
		t.Fatalf("public global ListMemories: %v", err)
	}
	sawGlobal := false
	for _, m := range globalOnly.Msg.GetMemories() {
		if m.GetId() == memoryGlobalID.String() && m.GetWorkspaceId() == "" {
			sawGlobal = true
		}
	}
	if !sawGlobal {
		t.Fatalf("global-only listing = %+v", globalOnly.Msg.GetMemories())
	}

	// Verify + soft-delete a workspace memory as the workspace owner.
	verified, err := b1.admin.VerifyMemory(ctx, connect.NewRequest(&adminv1.VerifyMemoryRequest{
		WorkspaceId: b1ID,
		MemoryId:    memoryVerifiedID.String(),
		TrustLevel:  adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_VERIFIED,
	}))
	if err != nil {
		t.Fatalf("public VerifyMemory: %v", err)
	}
	if verified.Msg.GetMemory().GetTrustLevel() != adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_VERIFIED {
		t.Fatalf("verified memory = %+v", verified.Msg.GetMemory())
	}
	deleted, err := b1.admin.DeleteMemory(ctx, connect.NewRequest(&adminv1.DeleteMemoryRequest{
		WorkspaceId: b1ID,
		MemoryId:    memoryUnverifiedID.String(),
	}))
	if err != nil {
		t.Fatalf("public DeleteMemory: %v", err)
	}
	if !deleted.Msg.GetDeleted() {
		t.Fatal("DeleteMemory reported deleted=false")
	}
	audit, err := b1.admin.ListMemories(ctx, connect.NewRequest(&adminv1.ListMemoriesRequest{
		WorkspaceId: b1ID, IncludeGlobal: protoBool(false), IncludeSuperseded: true,
	}))
	if err != nil {
		t.Fatalf("public ListMemories audit: %v", err)
	}
	sawExpired := false
	for _, m := range audit.Msg.GetMemories() {
		if m.GetId() == memoryUnverifiedID.String() && m.GetExpiresAt() != nil && m.GetContent() != "" {
			sawExpired = true
		}
	}
	if !sawExpired {
		t.Fatalf("soft-deleted memory not retained for audit: %+v", audit.Msg.GetMemories())
	}

	// A workspace member may read usage/memory but never mutate.
	memberEmail := "real-e2e-b1-member-" + strings.ReplaceAll(uuid.NewString(), "-", "") + "@example.invalid"
	memberPassword := uuid.NewString()
	f.h.secretTaint = append(f.h.secretTaint, memberPassword)
	memberHash, err := bcrypt.GenerateFromPassword([]byte(memberPassword), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("hash B1 member password: %v", err)
	}
	memberID := uuid.New()
	if _, err := f.h.adminPool.Exec(ctx, `
		INSERT INTO users (id, email, display_name, system_role, status, auth_provider, password_hash)
		VALUES ($1, $2, 'Real E2E B1 Member', 'member', 'active', 'local', $3)`,
		memberID, memberEmail, string(memberHash)); err != nil {
		t.Fatalf("seed B1 member: %v", err)
	}
	if _, err := f.h.adminPool.Exec(ctx, `
		INSERT INTO workspace_members (workspace_id, user_id, role)
		VALUES ($1, $2, 'member')`, b1ID, memberID); err != nil {
		t.Fatalf("add B1 member: %v", err)
	}
	memberToken := loginLocal(t, f, memberEmail, memberPassword)
	member := newClients(f.publicURL, memberToken, b1ID)
	if _, err := member.admin.GetUsageSummary(ctx, connect.NewRequest(&adminv1.GetUsageSummaryRequest{
		WorkspaceId: b1ID, PeriodStart: timestamppb.New(periodStart), PeriodEnd: timestamppb.New(periodEnd),
	})); err != nil {
		t.Fatalf("member usage read: %v", err)
	}
	if _, err := member.admin.ListMemories(ctx, connect.NewRequest(&adminv1.ListMemoriesRequest{WorkspaceId: b1ID})); err != nil {
		t.Fatalf("member memory read: %v", err)
	}
	if _, err := member.admin.DeleteMemory(ctx, connect.NewRequest(&adminv1.DeleteMemoryRequest{
		WorkspaceId: b1ID, MemoryId: memoryVerifiedID.String(),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("member memory delete = %v, want PermissionDenied", err)
	}
	if _, err := member.admin.VerifyMemory(ctx, connect.NewRequest(&adminv1.VerifyMemoryRequest{
		WorkspaceId: b1ID, MemoryId: memoryVerifiedID.String(),
		TrustLevel: adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_UNVERIFIED,
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("member memory verify = %v, want PermissionDenied", err)
	}

	// A foreign system member cannot read this tenant's usage or memories. The
	// workspace role check rejects the header/body scope for a non-member.
	foreignEmail := "real-e2e-b1-foreign-" + strings.ReplaceAll(uuid.NewString(), "-", "") + "@example.invalid"
	foreignPassword := uuid.NewString()
	f.h.secretTaint = append(f.h.secretTaint, foreignPassword)
	foreignHash, err := bcrypt.GenerateFromPassword([]byte(foreignPassword), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("hash B1 foreign password: %v", err)
	}
	if _, err := f.h.adminPool.Exec(ctx, `
		INSERT INTO users (email, display_name, system_role, status, auth_provider, password_hash)
		VALUES ($1, 'Real E2E B1 Foreign', 'member', 'active', 'local', $2)`,
		foreignEmail, string(foreignHash)); err != nil {
		t.Fatalf("seed B1 foreign user: %v", err)
	}
	foreignToken := loginLocal(t, f, foreignEmail, foreignPassword)
	foreign := newClients(f.publicURL, foreignToken, b1ID)
	if _, err := foreign.admin.GetUsageSummary(ctx, connect.NewRequest(&adminv1.GetUsageSummaryRequest{
		WorkspaceId: b1ID,
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("foreign usage read = %v, want PermissionDenied", err)
	}
	if _, err := foreign.admin.ListUsageRecords(ctx, connect.NewRequest(&adminv1.ListUsageRecordsRequest{
		WorkspaceId: b1ID,
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("foreign usage records = %v, want PermissionDenied", err)
	}
	if _, err := foreign.admin.ListMemories(ctx, connect.NewRequest(&adminv1.ListMemoriesRequest{
		WorkspaceId: b1ID,
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("foreign memory read = %v, want PermissionDenied", err)
	}
	if _, err := foreign.admin.SearchMemories(ctx, connect.NewRequest(&adminv1.SearchMemoriesRequest{
		WorkspaceId: b1ID, Query: "postgres",
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("foreign memory search = %v, want PermissionDenied", err)
	}
}

func loginLocal(t *testing.T, f *e2eFixture, email, password string) string {
	t.Helper()
	bare := authv1connect.NewAuthServiceClient(&http.Client{Timeout: 30 * time.Second}, f.publicURL)
	resp, err := bare.LoginLocal(context.Background(), connect.NewRequest(&authv1.LoginLocalRequest{
		Email:             email,
		Password:          password,
		DeviceFingerprint: "real-e2e-b1-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("LoginLocal %s: %v", email, err)
	}
	token := resp.Msg.GetAccessToken()
	if token == "" {
		t.Fatalf("LoginLocal %s returned an empty token", email)
	}
	f.h.secretTaint = append(f.h.secretTaint, token)
	return token
}

func protoBool(v bool) *bool { return &v }
