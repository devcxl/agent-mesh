package app

import (
	"errors"
	"testing"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
)

func TestAdminSaveAgentCreateAndUpdate(t *testing.T) {
	admin := &fakeAdmin{
		builtinTools: []hubclient.BuiltinTool{{BuiltinKey: "fs.read", Name: "Read file"}},
		agentDetail:  hubclient.AgentDetail{ID: "a-1", WorkspaceID: "ws-1", Name: "Coder", Tools: []hubclient.AgentToolGrant{{BuiltinKey: "fs.read"}}},
	}
	a := newAdminApp(t, admin, ownerProfile())

	a.RefreshAdmin()
	waitFor(t, "admin loaded", func() bool {
		st := a.State()
		return !st.Admin.AgentsLoading && !st.Admin.BuiltinToolsLoading
	})
	if len(a.State().Admin.BuiltinTools) != 1 {
		t.Fatalf("builtin tools = %+v", a.State().Admin.BuiltinTools)
	}

	a.SaveAgent("", hubclient.CreateAgentInput{
		Name: "  Planner  ", ModelID: "m-1", MaxSteps: 0,
		DefaultBudgetUSD: "3.000000",
		Tools:            []hubclient.AgentToolGrantInput{{BuiltinKey: "fs.read"}},
	})
	waitFor(t, "create agent", func() bool { return admin.inspect().createAgentCalls == 1 })
	view := admin.inspect()
	if view.lastAgentCreate.Name != "Planner" || view.lastAgentCreate.RoleType != "primary" ||
		view.lastAgentCreate.MaxSteps != 30 || len(view.lastAgentCreate.Tools) != 1 ||
		view.lastAgentCreate.Tools[0].ApprovalPolicy != "require_approval" {
		t.Fatalf("create input = %+v", view.lastAgentCreate)
	}

	a.SaveAgent("a-1", hubclient.CreateAgentInput{
		Name: "Coder2", RoleType: "reviewer", ModelID: "m-1", MaxSteps: 40,
		ModelParamsJSON: `{"temperature":0.2}`, MemoryPolicyJSON: `{}`,
		DefaultBudgetUSD: "2.000000", IsDefault: true,
		Tools: []hubclient.AgentToolGrantInput{{BuiltinKey: "fs.read", ApprovalPolicy: "auto", PolicyRulesJSON: `{"allow":["*.go"]}`}},
	})
	waitFor(t, "update agent", func() bool { return admin.inspect().updateAgentCalls == 1 })
	view = admin.inspect()
	if view.lastAgentID != "a-1" || view.lastAgentUpdate.Name != "Coder2" ||
		view.lastAgentUpdate.RoleType != "reviewer" || view.lastAgentUpdate.MaxSteps != 40 ||
		!view.lastAgentUpdate.IsDefault || len(view.lastAgentUpdate.Tools) != 1 ||
		view.lastAgentUpdate.Tools[0].ApprovalPolicy != "auto" {
		t.Fatalf("update input = %+v (id %s)", view.lastAgentUpdate, view.lastAgentID)
	}
}

func TestAdminSaveAgentValidation(t *testing.T) {
	admin := &fakeAdmin{}
	a := newAdminApp(t, admin, ownerProfile())

	a.SaveAgent("", hubclient.CreateAgentInput{Name: "", ModelID: "m-1", MaxSteps: 30})
	if got := a.State().Admin.Err; got == "" {
		t.Fatal("missing name must surface an error")
	}
	a.SaveAgent("", hubclient.CreateAgentInput{Name: "A", RoleType: "boss", ModelID: "m-1", MaxSteps: 30})
	a.SaveAgent("", hubclient.CreateAgentInput{Name: "A", ModelID: "m-1", MaxSteps: 201})
	a.SaveAgent("", hubclient.CreateAgentInput{Name: "A", ModelID: "m-1", MaxSteps: 30, ModelParamsJSON: "[1]"})
	a.SaveAgent("", hubclient.CreateAgentInput{Name: "A", ModelID: "m-1", MaxSteps: 30, DefaultBudgetUSD: "-1"})
	a.SaveAgent("", hubclient.CreateAgentInput{Name: "A", ModelID: "m-1", MaxSteps: 30,
		Tools: []hubclient.AgentToolGrantInput{{ApprovalPolicy: "maybe"}}})
	if view := admin.inspect(); view.createAgentCalls != 0 {
		t.Fatalf("invalid agent reached Hub %d times", view.createAgentCalls)
	}
	if a.State().Admin.Err == "" {
		t.Fatal("last validation error was cleared unexpectedly")
	}
}

func TestAdminLoadAndDeleteAgent(t *testing.T) {
	admin := &fakeAdmin{
		agentDetail: hubclient.AgentDetail{ID: "a-1", WorkspaceID: "ws-1", Name: "Coder"},
	}
	a := newAdminApp(t, admin, ownerProfile())

	a.LoadAgent("a-1")
	waitFor(t, "agent detail", func() bool { return a.State().Admin.AgentDetail != nil })
	if detail := a.State().Admin.AgentDetail; detail.ID != "a-1" || detail.Name != "Coder" {
		t.Fatalf("detail = %+v", detail)
	}

	a.RequestDeleteAgent("a-1")
	if confirm := a.State().Admin.Confirm; confirm == nil || confirm.Kind != AdminConfirmDeleteAgent || confirm.AgentID != "a-1" {
		t.Fatalf("confirm = %+v", confirm)
	}
	a.ConfirmAdmin()
	waitFor(t, "delete agent", func() bool { return admin.inspect().deleteAgentCalls == 1 })
	if admin.inspect().lastAgentID != "a-1" {
		t.Fatalf("deleted id = %q", admin.inspect().lastAgentID)
	}
}

func TestAdminAgentActionsRequirePermission(t *testing.T) {
	admin := &fakeAdmin{}
	a := newAdminApp(t, admin, memberProfile())

	a.LoadAgent("a-1")
	a.SaveAgent("", hubclient.CreateAgentInput{Name: "Nope", ModelID: "m-1", MaxSteps: 30})
	a.DeleteAgent("a-1")
	view := admin.inspect()
	if view.getAgentCalls+view.createAgentCalls+view.deleteAgentCalls != 0 {
		t.Fatal("agent mutation reached Hub for a member")
	}
	if a.State().Admin.Err == "" {
		t.Fatal("member agent action must surface a permission error")
	}
}

func TestAdminSaveAgentErrorMapping(t *testing.T) {
	admin := &fakeAdmin{agentErr: errors.New("boom")}
	a := newAdminApp(t, admin, ownerProfile())
	a.SaveAgent("", hubclient.CreateAgentInput{Name: "A", ModelID: "m-1", MaxSteps: 30})
	waitFor(t, "save failed", func() bool { return admin.inspect().createAgentCalls == 1 && a.State().Admin.Err != "" })
}
