package hubclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	"github.com/devcxl/agent-mesh/gen/proto/admin/v1/adminv1connect"
	toolv1 "github.com/devcxl/agent-mesh/gen/proto/tool/v1"
	"github.com/devcxl/agent-mesh/gen/proto/tool/v1/toolv1connect"
)

type agentAdminStub struct {
	adminv1connect.UnimplementedAdminServiceHandler

	detail *adminv1.AgentDetail
	err    error

	lastGet    *adminv1.GetAgentRequest
	lastCreate *adminv1.CreateAgentRequest
	lastUpdate *adminv1.UpdateAgentRequest
	lastDelete *adminv1.DeleteAgentRequest
}

func (s *agentAdminStub) GetAgent(_ context.Context, req *connect.Request[adminv1.GetAgentRequest]) (*connect.Response[adminv1.GetAgentResponse], error) {
	s.lastGet = req.Msg
	if s.err != nil {
		return nil, s.err
	}
	return connect.NewResponse(&adminv1.GetAgentResponse{Agent: s.detail}), nil
}

func (s *agentAdminStub) CreateAgent(_ context.Context, req *connect.Request[adminv1.CreateAgentRequest]) (*connect.Response[adminv1.CreateAgentResponse], error) {
	s.lastCreate = req.Msg
	if s.err != nil {
		return nil, s.err
	}
	return connect.NewResponse(&adminv1.CreateAgentResponse{Agent: s.detail}), nil
}

func (s *agentAdminStub) UpdateAgent(_ context.Context, req *connect.Request[adminv1.UpdateAgentRequest]) (*connect.Response[adminv1.UpdateAgentResponse], error) {
	s.lastUpdate = req.Msg
	if s.err != nil {
		return nil, s.err
	}
	return connect.NewResponse(&adminv1.UpdateAgentResponse{Agent: s.detail}), nil
}

func (s *agentAdminStub) DeleteAgent(_ context.Context, req *connect.Request[adminv1.DeleteAgentRequest]) (*connect.Response[adminv1.DeleteAgentResponse], error) {
	s.lastDelete = req.Msg
	if s.err != nil {
		return nil, s.err
	}
	return connect.NewResponse(&adminv1.DeleteAgentResponse{Deleted: true}), nil
}

type builtinToolStub struct {
	toolv1connect.UnimplementedBuiltinToolServiceHandler

	tools *toolv1.ListBuiltinCatalogResponse
	err   error
	last  *toolv1.ListBuiltinCatalogRequest
}

func (s *builtinToolStub) ListBuiltinCatalog(_ context.Context, req *connect.Request[toolv1.ListBuiltinCatalogRequest]) (*connect.Response[toolv1.ListBuiltinCatalogResponse], error) {
	s.last = req.Msg
	if s.err != nil {
		return nil, s.err
	}
	return connect.NewResponse(s.tools), nil
}

func newAgentTestClient(t *testing.T, admin *agentAdminStub, tools *builtinToolStub) *Client {
	t.Helper()
	mux := http.NewServeMux()
	adminPath, adminHandler := adminv1connect.NewAdminServiceHandler(admin)
	mux.Handle(adminPath, adminHandler)
	toolPath, toolHandler := toolv1connect.NewBuiltinToolServiceHandler(tools)
	mux.Handle(toolPath, toolHandler)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	now := time.Unix(1_700_000_000, 0)
	client, err := New(Config{
		BaseURL:  server.URL,
		Store:    &MemoryTokenStore{},
		DeviceID: "desktop-test",
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := client.SaveTokens(context.Background(), Tokens{
		AccessToken:  "access",
		RefreshToken: "refresh",
		ExpiresAt:    now.Add(time.Hour),
	}); err != nil {
		t.Fatalf("SaveTokens: %v", err)
	}
	return client
}

func TestAgentRPCsMapRequestsAndDetail(t *testing.T) {
	created := time.Unix(1_700_000_000, 0)
	stub := &agentAdminStub{detail: &adminv1.AgentDetail{
		Id: "a-1", WorkspaceId: "ws-1", Name: "coder", RoleType: "primary",
		ModelId: "m-1", ModelDisplayName: "Model One", SystemPrompt: "be helpful",
		ModelParamsJson: `{"temperature":0.2}`, MemoryPolicyJson: `{"mode":"recent"}`,
		MaxSteps: 30, DefaultBudgetUsd: "3.000000", IsDefault: true,
		Tools: []*adminv1.AgentToolGrant{{
			ToolId: "t-1", BuiltinKey: "fs.read", Name: "Read file",
			ApprovalPolicy: "rule_based", PolicyRulesJson: `{"allow":["*.go"]}`,
		}},
		CreatedAt: timestamppb.New(created), UpdatedAt: timestamppb.New(created),
	}}
	tools := &builtinToolStub{tools: &toolv1.ListBuiltinCatalogResponse{Tools: []*toolv1.BuiltinToolSpec{{
		Id: "t-1", BuiltinKey: "fs.read", Name: "Read file", Description: "reads", IsEnabled: true,
	}}}}
	client := newAgentTestClient(t, stub, tools)
	ctx := context.Background()

	detail, err := client.GetAgent(ctx, "ws-1", "a-1")
	if err != nil {
		t.Fatalf("GetAgent: %v", err)
	}
	if stub.lastGet.GetWorkspaceId() != "ws-1" || stub.lastGet.GetAgentId() != "a-1" {
		t.Fatalf("get request = %+v", stub.lastGet)
	}
	if detail.Name != "coder" || detail.ModelParamsJSON != `{"temperature":0.2}` ||
		detail.MemoryPolicyJSON != `{"mode":"recent"}` || detail.MaxSteps != 30 ||
		detail.DefaultBudgetUSD != "3.000000" || !detail.IsDefault ||
		len(detail.Tools) != 1 || detail.Tools[0].BuiltinKey != "fs.read" ||
		detail.Tools[0].ApprovalPolicy != "rule_based" || !detail.CreatedAt.Equal(created) {
		t.Fatalf("detail = %+v", detail)
	}

	_, err = client.CreateAgent(ctx, "ws-1", CreateAgentInput{
		Name: "new", RoleType: "reviewer", ModelID: "m-1", SystemPrompt: "p",
		ModelParamsJSON: "{}", MemoryPolicyJSON: "{}", MaxSteps: 20,
		DefaultBudgetUSD: "1.5", IsDefault: true,
		Tools: []AgentToolGrantInput{{BuiltinKey: "fs.read", ApprovalPolicy: "auto", PolicyRulesJSON: "{}"}},
	})
	if err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}
	if stub.lastCreate.GetWorkspaceId() != "ws-1" || stub.lastCreate.GetName() != "new" ||
		stub.lastCreate.GetRoleType() != "reviewer" || stub.lastCreate.GetModelId() != "m-1" ||
		stub.lastCreate.GetMaxSteps() != 20 || stub.lastCreate.GetDefaultBudgetUsd() != "1.5" ||
		!stub.lastCreate.GetIsDefault() || len(stub.lastCreate.GetTools()) != 1 ||
		stub.lastCreate.GetTools()[0].GetBuiltinKey() != "fs.read" {
		t.Fatalf("create request = %+v", stub.lastCreate)
	}

	_, err = client.UpdateAgent(ctx, "ws-1", "a-1", UpdateAgentInput{
		Name: "renamed", RoleType: "subagent", ModelID: "m-1", SystemPrompt: "p2",
		ModelParamsJSON: `{"x":1}`, MemoryPolicyJSON: "", MaxSteps: 40,
		DefaultBudgetUSD: "2.0", IsDefault: false,
		Tools: []AgentToolGrantInput{{ToolID: "t-1", ApprovalPolicy: "deny", PolicyRulesJSON: ""}},
	})
	if err != nil {
		t.Fatalf("UpdateAgent: %v", err)
	}
	req := stub.lastUpdate
	if req.GetWorkspaceId() != "ws-1" || req.GetAgentId() != "a-1" || !req.GetReplaceTools() ||
		req.GetName() != "renamed" || req.GetRoleType() != "subagent" ||
		req.GetModelId() != "m-1" || req.GetSystemPrompt() != "p2" ||
		req.GetModelParamsJson() != `{"x":1}` || req.GetMemoryPolicyJson() != "" ||
		req.GetMaxSteps() != 40 || req.GetDefaultBudgetUsd() != "2.0" ||
		req.IsDefault == nil || req.GetIsDefault() || len(req.GetTools()) != 1 ||
		req.GetTools()[0].GetToolId() != "t-1" || req.GetTools()[0].GetApprovalPolicy() != "deny" {
		t.Fatalf("update request = %+v", req)
	}

	deleted, err := client.DeleteAgent(ctx, "ws-1", "a-1")
	if err != nil || !deleted {
		t.Fatalf("DeleteAgent = %v, %v", deleted, err)
	}
	if stub.lastDelete.GetWorkspaceId() != "ws-1" || stub.lastDelete.GetAgentId() != "a-1" {
		t.Fatalf("delete request = %+v", stub.lastDelete)
	}

	catalog, err := client.ListBuiltinCatalog(ctx, "ws-1")
	if err != nil {
		t.Fatalf("ListBuiltinCatalog: %v", err)
	}
	if tools.last.GetWorkspaceId() != "ws-1" || len(catalog) != 1 ||
		catalog[0].BuiltinKey != "fs.read" || catalog[0].Name != "Read file" {
		t.Fatalf("catalog = %+v / req %+v", catalog, tools.last)
	}
}

func TestAgentErrorsMapToTypedSentinels(t *testing.T) {
	stub := &agentAdminStub{err: connect.NewError(connect.CodeAlreadyExists, errors.New("name already exists"))}
	client := newAgentTestClient(t, stub, &builtinToolStub{})

	if _, err := client.CreateAgent(context.Background(), "ws-1", CreateAgentInput{Name: "dup"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate create error = %v, want ErrConflict", err)
	}

	stub.err = connect.NewError(connect.CodeFailedPrecondition, errors.New("agent is referenced by sessions"))
	if _, err := client.DeleteAgent(context.Background(), "ws-1", "a-1"); !errors.Is(err, ErrDependentInUse) {
		t.Fatalf("referenced delete error = %v, want ErrDependentInUse", err)
	}
}
