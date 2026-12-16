package views

import (
	"testing"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
)

func adminAgentsState() app.State {
	st := readyState()
	st.Tab = app.TabAdmin
	st.Account = app.Account{
		ID: "u-1", SystemRole: "owner",
		Memberships: []app.Membership{{WorkspaceID: "ws-1", Role: "owner"}},
	}
	st.Admin = app.NewAdminState()
	st.Admin.Enabled = true
	st.Admin.Section = app.AdminSectionAgents
	st.Admin.Agents = []hubclient.Agent{
		{
			ID: "a-1", WorkspaceID: "ws-1", Name: "Coder", RoleType: "primary",
			ModelID: "m-1", ModelDisplayName: "Model One", IsDefault: true,
			MaxSteps: 30, DefaultBudgetUSD: "3.000000", ToolKeys: []string{"fs.read"},
			SystemPrompt: "be helpful",
		},
		{
			ID: "g-1", WorkspaceID: "", Name: "Global", RoleType: "primary",
			ModelID: "m-1", ModelDisplayName: "Model One",
		},
	}
	st.Admin.Models = []hubclient.Model{
		{ID: "m-1", ModelCode: "gpt-4.1", DisplayName: "Model One"},
	}
	st.Admin.BuiltinTools = []hubclient.BuiltinTool{
		{ID: "t-1", BuiltinKey: "fs.read", Name: "Read file", Description: "reads a file", IsEnabled: true},
	}
	return st
}

func TestAdminAgentsTabShowsWriteControlsForWorkspaceAgentsOnly(t *testing.T) {
	st := adminAgentsState()
	actions := &fakeActions{}
	shell := &Shell{State: func() app.State { return st }, Actions: actions}
	tt := ui.NewTester(shell.View, 1600, 1200)
	tt.Frame()

	for _, want := range []string{"Agents", "Coder", "Global", "Model One"} {
		if !tt.HasText(want) {
			t.Errorf("agents tab missing %q; texts=%v", want, tt.Texts())
		}
	}
	for _, name := range []string{"New agent", "Edit agent Coder", "Delete agent Coder"} {
		if _, ok := tt.AccessByRole(ui.RoleButton, name); !ok {
			t.Fatalf("control %q missing: %v", name, accessibleNames(tt))
		}
	}
	for _, name := range []string{"Edit agent Global", "Delete agent Global"} {
		if _, ok := tt.AccessByRole(ui.RoleButton, name); ok {
			t.Fatalf("global agent must not expose %q", name)
		}
	}
}

func TestAdminAgentNewFormSubmits(t *testing.T) {
	st := adminAgentsState()
	actions := &fakeActions{}
	shell := &Shell{State: func() app.State { return st }, Actions: actions}
	tt := ui.NewTester(shell.View, 1600, 1600)
	tt.Frame()

	clickRole(t, tt, ui.RoleButton, "New agent")
	tt.Frame()
	for _, want := range []string{"New agent", "Role", "System prompt", "Max steps", "Tools", "Add tool"} {
		if !tt.HasText(want) {
			t.Errorf("agent form missing %q; texts=%v", want, tt.Texts())
		}
	}
	for _, name := range []string{"Save", "Cancel", "Add tool"} {
		if _, ok := tt.AccessByRole(ui.RoleButton, name); !ok {
			t.Fatalf("form control %q missing: %v", name, accessibleNames(tt))
		}
	}

	shell.adminAgentName = "Planner"
	shell.adminAgentRole = "subagent"
	shell.adminAgentModelID = "m-1"
	shell.adminAgentMaxSteps = "30"
	shell.adminAgentBudget = "3.000000"
	shell.adminAgentTools = []agentToolDraft{{BuiltinKey: "fs.read", ApprovalPolicy: "auto", PolicyRulesJSON: "{}"}}
	tt.Frame()
	clickRole(t, tt, ui.RoleButton, "Save")

	if actions.agentSavedID != "" {
		t.Fatalf("create saved with edit id %q", actions.agentSavedID)
	}
	in := actions.agentSavedInput
	if in.Name != "Planner" || in.RoleType != "subagent" || in.ModelID != "m-1" ||
		in.MaxSteps != 30 || in.DefaultBudgetUSD != "3.000000" ||
		len(in.Tools) != 1 || in.Tools[0].BuiltinKey != "fs.read" ||
		in.Tools[0].ApprovalPolicy != "auto" {
		t.Fatalf("saved input = %+v", in)
	}
	if shell.adminAgentOpen {
		t.Fatal("form must close after save")
	}
}

func TestAdminAgentEditLoadsDetailAndConfirmsDelete(t *testing.T) {
	st := adminAgentsState()
	actions := &fakeActions{}
	shell := &Shell{State: func() app.State { return st }, Actions: actions}
	tt := ui.NewTester(shell.View, 1600, 1600)
	tt.Frame()

	clickRole(t, tt, ui.RoleButton, "Edit agent Coder")
	if actions.agentLoadedID != "a-1" {
		t.Fatalf("loaded agent id = %q", actions.agentLoadedID)
	}
	st.Admin.AgentDetail = &hubclient.AgentDetail{
		ID: "a-1", WorkspaceID: "ws-1", Name: "Coder", RoleType: "primary",
		ModelID: "m-1", SystemPrompt: "be helpful", ModelParamsJSON: `{"temperature":0.2}`,
		MaxSteps: 30, DefaultBudgetUSD: "3.000000", IsDefault: true,
		Tools: []hubclient.AgentToolGrant{{ToolID: "t-1", BuiltinKey: "fs.read", Name: "Read file", ApprovalPolicy: "rule_based", PolicyRulesJSON: `{"allow":["*.go"]}`}},
	}
	tt.Frame()
	if !tt.HasText("Edit agent") {
		t.Fatalf("edit form title missing; texts=%v", tt.Texts())
	}
	if shell.adminAgentName != "Coder" || shell.adminAgentModelID != "m-1" ||
		shell.adminAgentSystemPrompt != "be helpful" || shell.adminAgentModelParams != `{"temperature":0.2}` ||
		!shell.adminAgentDefault || len(shell.adminAgentTools) != 1 ||
		shell.adminAgentTools[0].ApprovalPolicy != "rule_based" {
		t.Fatalf("form not populated: name=%q model=%q tools=%+v", shell.adminAgentName, shell.adminAgentModelID, shell.adminAgentTools)
	}
	clickRole(t, tt, ui.RoleButton, "Save")
	if actions.agentSavedID != "a-1" {
		t.Fatalf("update saved with id %q", actions.agentSavedID)
	}
	if actions.agentSavedInput.ModelParamsJSON != `{"temperature":0.2}` ||
		len(actions.agentSavedInput.Tools) != 1 || actions.agentSavedInput.Tools[0].ApprovalPolicy != "rule_based" {
		t.Fatalf("saved update = %+v", actions.agentSavedInput)
	}

	clickRole(t, tt, ui.RoleButton, "Delete agent Coder")
	if actions.agentDeleteReq != "a-1" {
		t.Fatalf("delete request = %q", actions.agentDeleteReq)
	}
	st.Admin.Confirm = &app.AdminConfirm{Kind: app.AdminConfirmDeleteAgent, AgentID: "a-1"}
	tt.Frame()
	if !tt.HasText(`Delete agent "Coder"?`) {
		t.Fatalf("delete confirmation missing; texts=%v", tt.Texts())
	}
	clickRole(t, tt, ui.RoleButton, "Delete")
	if actions.adminConfirmed != 1 {
		t.Fatalf("confirm calls = %d", actions.adminConfirmed)
	}
}

func TestAdminAgentsReadOnlyRoleHasNoWriteControls(t *testing.T) {
	st := adminAgentsState()
	st.Account = app.Account{
		ID: "u-2", SystemRole: "member",
		Memberships: []app.Membership{{WorkspaceID: "ws-1", Role: "member"}},
	}
	st.Admin.Enabled = false
	actions := &fakeActions{}
	shell := &Shell{State: func() app.State { return st }, Actions: actions}
	tt := ui.NewTester(shell.View, 1600, 1200)
	tt.Frame()

	for _, name := range []string{"New agent", "Edit agent Coder", "Delete agent Coder"} {
		if _, ok := tt.AccessByRole(ui.RoleButton, name); ok {
			t.Fatalf("read-only role must not expose %q", name)
		}
	}
	if tt.HasText("Coder") {
		t.Fatalf("read-only member must not see the agent inventory; texts=%v", tt.Texts())
	}
}
