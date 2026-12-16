package admin_test

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	"github.com/devcxl/agent-mesh/internal/db"
)

func agentStrPtr(v string) *string { return &v }
func agentI32Ptr(v int32) *int32   { return &v }

func (f *fixture) seedTool(t *testing.T, ws uuid.UUID, name, builtinBase string) (uuid.UUID, string) {
	t.Helper()
	id := uuid.New()
	key := builtinBase + "-" + id.String()[:8]
	if err := db.WithSystemTx(context.Background(), f.sys, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO tools (id, workspace_id, name, description, tool_type, builtin_key)
			VALUES ($1, $2, $3, 'test tool', 'builtin', $4)`,
			id, ws, name, key)
		return err
	}); err != nil {
		t.Fatalf("seed tool %s: %v", name, err)
	}
	return id, key
}

func TestGetAgentDetailAndScope(t *testing.T) {
	f := newFixture(t)
	toolID, toolKey := f.seedTool(t, f.ws, "read_file", "read_file")
	if err := db.WithSystemTx(context.Background(), f.sys, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO agent_tools (agent_id, tool_id, approval_policy, policy_rules)
			VALUES ($1, $2, 'auto', '{"allowed_paths":["."]}')`, f.agentID, toolID)
		return err
	}); err != nil {
		t.Fatalf("seed agent tool: %v", err)
	}

	resp, err := f.adminSvc.GetAgent(f.ctxFor(f.viewer, &f.ws), connect.NewRequest(&adminv1.GetAgentRequest{
		WorkspaceId: f.ws.String(),
		AgentId:     f.agentID.String(),
	}))
	if err != nil {
		t.Fatalf("GetAgent as viewer: %v", err)
	}
	agent := resp.Msg.GetAgent()
	if agent.GetName() != "phase-a-agent" || agent.GetModelDisplayName() != "Phase A Model" {
		t.Fatalf("agent detail = %+v", agent)
	}
	if agent.GetSystemPrompt() != "workspace prompt" || agent.GetMaxSteps() != 30 || !agent.GetIsDefault() {
		t.Fatalf("agent detail fields = %+v", agent)
	}
	if len(agent.GetTools()) != 1 || agent.GetTools()[0].GetBuiltinKey() != toolKey || agent.GetTools()[0].GetApprovalPolicy() != "auto" {
		t.Fatalf("agent tools = %+v", agent.GetTools())
	}
	if agent.GetTools()[0].GetPolicyRulesJson() == "" {
		t.Fatal("agent tool policy_rules_json is empty")
	}

	// Global agents are read-only and not returned by the workspace-scoped RPC.
	if _, err := f.adminSvc.GetAgent(f.ctxFor(f.owner, &f.ws), connect.NewRequest(&adminv1.GetAgentRequest{
		WorkspaceId: f.ws.String(),
		AgentId:     f.globalAgentID.String(),
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("GetAgent global = %v, want NotFound", err)
	}
	// Cross-workspace access is rejected.
	if _, err := f.adminSvc.GetAgent(f.ctxFor(f.outsider, &f.otherWS), connect.NewRequest(&adminv1.GetAgentRequest{
		WorkspaceId: f.ws.String(),
		AgentId:     f.agentID.String(),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("GetAgent cross-workspace = %v, want PermissionDenied", err)
	}
	if _, err := f.adminSvc.GetAgent(f.ctxFor(f.member, &f.ws), connect.NewRequest(&adminv1.GetAgentRequest{
		WorkspaceId: f.ws.String(),
		AgentId:     "not-a-uuid",
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("GetAgent bad id = %v, want InvalidArgument", err)
	}
}

func TestCreateAgentDefaultsToolsAndPermissions(t *testing.T) {
	f := newFixture(t)
	keyTool, keyKey := f.seedTool(t, f.ws, "search_memory", "memory_search")
	idTool, _ := f.seedTool(t, f.ws, "task_create", "task_create")
	foreignTool, _ := f.seedTool(t, f.otherWS, "foreign_tool", "foreign_tool")

	resp, err := f.adminSvc.CreateAgent(f.ctxFor(f.wsAdmin, &f.ws), connect.NewRequest(&adminv1.CreateAgentRequest{
		WorkspaceId: f.ws.String(),
		Name:        "  reviewer  ",
		RoleType:    "reviewer",
		ModelId:     f.modelID.String(),
		Tools: []*adminv1.AgentToolGrantInput{
			{BuiltinKey: keyKey, ApprovalPolicy: "rule_based", PolicyRulesJson: `{"allow_cmd_prefixes":["git status"]}`},
			{ToolId: idTool.String()},
		},
	}))
	if err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}
	agent := resp.Msg.GetAgent()
	if agent.GetId() == "" || agent.GetName() != "reviewer" || agent.GetRoleType() != "reviewer" {
		t.Fatalf("created agent = %+v", agent)
	}
	if agent.GetMaxSteps() != 30 || agent.GetDefaultBudgetUsd() != "3.000000" || agent.GetIsDefault() {
		t.Fatalf("created defaults = %+v", agent)
	}
	if len(agent.GetTools()) != 2 {
		t.Fatalf("created tools = %+v", agent.GetTools())
	}
	policies := map[string]string{}
	for _, tool := range agent.GetTools() {
		policies[tool.GetBuiltinKey()] = tool.GetApprovalPolicy()
		if tool.GetToolId() == "" || tool.GetName() == "" {
			t.Fatalf("tool projection incomplete: %+v", tool)
		}
	}
	if policies[keyKey] != "rule_based" || len(policies) != 2 {
		t.Fatalf("tool policies = %+v", policies)
	}
	if keyTool == uuid.Nil || foreignTool == uuid.Nil {
		t.Fatal("seeded tool ids missing")
	}

	// Setting is_default clears the existing workspace default atomically.
	def, err := f.adminSvc.CreateAgent(f.ctxFor(f.owner, &f.ws), connect.NewRequest(&adminv1.CreateAgentRequest{
		WorkspaceId:      f.ws.String(),
		Name:             "default-agent",
		ModelId:          f.modelID.String(),
		IsDefault:        true,
		MaxSteps:         12,
		DefaultBudgetUsd: "7.500000",
		SystemPrompt:     "prompt",
	}))
	if err != nil {
		t.Fatalf("CreateAgent default: %v", err)
	}
	if !def.Msg.GetAgent().GetIsDefault() || def.Msg.GetAgent().GetDefaultBudgetUsd() != "7.500000" {
		t.Fatalf("default agent = %+v", def.Msg.GetAgent())
	}
	old, err := f.adminSvc.GetAgent(f.ctxFor(f.owner, &f.ws), connect.NewRequest(&adminv1.GetAgentRequest{
		WorkspaceId: f.ws.String(), AgentId: f.agentID.String(),
	}))
	if err != nil {
		t.Fatalf("GetAgent old default: %v", err)
	}
	if old.Msg.GetAgent().GetIsDefault() {
		t.Fatal("previous default agent was not cleared")
	}

	// Duplicate name is AlreadyExists.
	if _, err := f.adminSvc.CreateAgent(f.ctxFor(f.owner, &f.ws), connect.NewRequest(&adminv1.CreateAgentRequest{
		WorkspaceId: f.ws.String(), Name: "reviewer", ModelId: f.modelID.String(),
	})); connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Fatalf("duplicate CreateAgent = %v, want AlreadyExists", err)
	}
	// Invalid model, steps, and tools are rejected.
	if _, err := f.adminSvc.CreateAgent(f.ctxFor(f.owner, &f.ws), connect.NewRequest(&adminv1.CreateAgentRequest{
		WorkspaceId: f.ws.String(), Name: "bad-model", ModelId: uuid.NewString(),
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("bad model CreateAgent = %v, want InvalidArgument", err)
	}
	if _, err := f.adminSvc.CreateAgent(f.ctxFor(f.owner, &f.ws), connect.NewRequest(&adminv1.CreateAgentRequest{
		WorkspaceId: f.ws.String(), Name: "bad-steps", ModelId: f.modelID.String(), MaxSteps: 201,
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("bad steps CreateAgent = %v, want InvalidArgument", err)
	}
	if _, err := f.adminSvc.CreateAgent(f.ctxFor(f.owner, &f.ws), connect.NewRequest(&adminv1.CreateAgentRequest{
		WorkspaceId: f.ws.String(), Name: "bad-tool", ModelId: f.modelID.String(),
		Tools: []*adminv1.AgentToolGrantInput{{ToolId: foreignTool.String()}},
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("foreign tool CreateAgent = %v, want PermissionDenied", err)
	}
	if _, err := f.adminSvc.CreateAgent(f.ctxFor(f.owner, &f.ws), connect.NewRequest(&adminv1.CreateAgentRequest{
		WorkspaceId: f.ws.String(), Name: "bad-policy", ModelId: f.modelID.String(),
		Tools: []*adminv1.AgentToolGrantInput{{ToolId: keyTool.String(), ApprovalPolicy: "sometimes"}},
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("bad policy CreateAgent = %v, want InvalidArgument", err)
	}

	// Members and viewers cannot create agents.
	for _, user := range []uuid.UUID{f.member, f.viewer} {
		if _, err := f.adminSvc.CreateAgent(f.ctxFor(user, &f.ws), connect.NewRequest(&adminv1.CreateAgentRequest{
			WorkspaceId: f.ws.String(), Name: "denied-" + user.String(), ModelId: f.modelID.String(),
		})); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("CreateAgent as non-admin = %v, want PermissionDenied", err)
		}
	}
}

func TestUpdateAgentPartialAndDefault(t *testing.T) {
	f := newFixture(t)
	toolID, toolKey := f.seedTool(t, f.ws, "read_file", "read_file")

	upd, err := f.adminSvc.UpdateAgent(f.ctxFor(f.wsAdmin, &f.ws), connect.NewRequest(&adminv1.UpdateAgentRequest{
		WorkspaceId:      f.ws.String(),
		AgentId:          f.agentID.String(),
		Name:             agentStrPtr("renamed-agent"),
		MaxSteps:         agentI32Ptr(55),
		DefaultBudgetUsd: agentStrPtr("9.250000"),
		SystemPrompt:     agentStrPtr("new prompt"),
		Tools: []*adminv1.AgentToolGrantInput{
			{BuiltinKey: toolKey, ApprovalPolicy: "auto"},
		},
		ReplaceTools: true,
	}))
	if err != nil {
		t.Fatalf("UpdateAgent: %v", err)
	}
	agent := upd.Msg.GetAgent()
	if agent.GetName() != "renamed-agent" || agent.GetMaxSteps() != 55 || agent.GetDefaultBudgetUsd() != "9.250000" || agent.GetSystemPrompt() != "new prompt" {
		t.Fatalf("updated agent = %+v", agent)
	}
	if len(agent.GetTools()) != 1 || agent.GetTools()[0].GetToolId() != toolID.String() || agent.GetTools()[0].GetApprovalPolicy() != "auto" {
		t.Fatalf("updated tools = %+v", agent.GetTools())
	}

	// replace_tools=false ignores a tools list and keeps existing grants.
	keep, err := f.adminSvc.UpdateAgent(f.ctxFor(f.owner, &f.ws), connect.NewRequest(&adminv1.UpdateAgentRequest{
		WorkspaceId: f.ws.String(),
		AgentId:     f.agentID.String(),
		Tools:       []*adminv1.AgentToolGrantInput{{ToolId: uuid.NewString()}},
	}))
	if err != nil {
		t.Fatalf("UpdateAgent keep tools: %v", err)
	}
	if len(keep.Msg.GetAgent().GetTools()) != 1 || keep.Msg.GetAgent().GetTools()[0].GetToolId() != toolID.String() {
		t.Fatalf("tools changed without replace_tools: %+v", keep.Msg.GetAgent().GetTools())
	}

	// replace_tools=true with an empty list clears grants.
	clear, err := f.adminSvc.UpdateAgent(f.ctxFor(f.owner, &f.ws), connect.NewRequest(&adminv1.UpdateAgentRequest{
		WorkspaceId: f.ws.String(), AgentId: f.agentID.String(), ReplaceTools: true,
	}))
	if err != nil {
		t.Fatalf("UpdateAgent clear tools: %v", err)
	}
	if len(clear.Msg.GetAgent().GetTools()) != 0 {
		t.Fatalf("tools not cleared: %+v", clear.Msg.GetAgent().GetTools())
	}

	// Updating global or foreign agents is NotFound; non-admin is denied.
	if _, err := f.adminSvc.UpdateAgent(f.ctxFor(f.owner, &f.ws), connect.NewRequest(&adminv1.UpdateAgentRequest{
		WorkspaceId: f.ws.String(), AgentId: f.globalAgentID.String(), Name: agentStrPtr("nope"),
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("UpdateAgent global = %v, want NotFound", err)
	}
	if _, err := f.adminSvc.UpdateAgent(f.ctxFor(f.member, &f.ws), connect.NewRequest(&adminv1.UpdateAgentRequest{
		WorkspaceId: f.ws.String(), AgentId: f.agentID.String(), Name: agentStrPtr("nope"),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("UpdateAgent member = %v, want PermissionDenied", err)
	}

	// Duplicate rename returns AlreadyExists.
	other, err := f.adminSvc.CreateAgent(f.ctxFor(f.owner, &f.ws), connect.NewRequest(&adminv1.CreateAgentRequest{
		WorkspaceId: f.ws.String(), Name: "other-agent", ModelId: f.modelID.String(),
	}))
	if err != nil {
		t.Fatalf("CreateAgent other: %v", err)
	}
	if _, err := f.adminSvc.UpdateAgent(f.ctxFor(f.owner, &f.ws), connect.NewRequest(&adminv1.UpdateAgentRequest{
		WorkspaceId: f.ws.String(), AgentId: other.Msg.GetAgent().GetId(), Name: agentStrPtr("renamed-agent"),
	})); connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Fatalf("duplicate rename = %v, want AlreadyExists", err)
	}
}

func TestDeleteAgentReferencesAndPermissions(t *testing.T) {
	f := newFixture(t)
	created, err := f.adminSvc.CreateAgent(f.ctxFor(f.owner, &f.ws), connect.NewRequest(&adminv1.CreateAgentRequest{
		WorkspaceId: f.ws.String(), Name: "temp-agent", ModelId: f.modelID.String(),
	}))
	if err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}
	id := created.Msg.GetAgent().GetId()

	if _, err := f.adminSvc.DeleteAgent(f.ctxFor(f.viewer, &f.ws), connect.NewRequest(&adminv1.DeleteAgentRequest{
		WorkspaceId: f.ws.String(), AgentId: id,
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("DeleteAgent viewer = %v, want PermissionDenied", err)
	}

	del, err := f.adminSvc.DeleteAgent(f.ctxFor(f.wsAdmin, &f.ws), connect.NewRequest(&adminv1.DeleteAgentRequest{
		WorkspaceId: f.ws.String(), AgentId: id,
	}))
	if err != nil || !del.Msg.GetDeleted() {
		t.Fatalf("DeleteAgent = %v deleted=%v", err, del.Msg.GetDeleted())
	}
	if _, err := f.adminSvc.GetAgent(f.ctxFor(f.owner, &f.ws), connect.NewRequest(&adminv1.GetAgentRequest{
		WorkspaceId: f.ws.String(), AgentId: id,
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("GetAgent after delete = %v, want NotFound", err)
	}

	// The fixture workspace agent is referenced by seeded sessions.
	if _, err := f.adminSvc.DeleteAgent(f.ctxFor(f.owner, &f.ws), connect.NewRequest(&adminv1.DeleteAgentRequest{
		WorkspaceId: f.ws.String(), AgentId: f.agentID.String(),
	})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("DeleteAgent referenced = %v, want FailedPrecondition", err)
	}
	if _, err := f.adminSvc.DeleteAgent(f.ctxFor(f.owner, &f.ws), connect.NewRequest(&adminv1.DeleteAgentRequest{
		WorkspaceId: f.ws.String(), AgentId: f.globalAgentID.String(),
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("DeleteAgent global = %v, want NotFound", err)
	}
}
