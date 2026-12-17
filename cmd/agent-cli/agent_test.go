package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	"github.com/devcxl/agent-mesh/gen/proto/admin/v1/adminv1connect"
)

type fakeAdminAgentService struct {
	adminv1connect.UnimplementedAdminServiceHandler
	createReq *adminv1.CreateAgentRequest
	updateReq *adminv1.UpdateAgentRequest
	deleteReq *adminv1.DeleteAgentRequest
}

func (f *fakeAdminAgentService) CreateAgent(_ context.Context, req *connect.Request[adminv1.CreateAgentRequest]) (*connect.Response[adminv1.CreateAgentResponse], error) {
	f.createReq = req.Msg
	return connect.NewResponse(&adminv1.CreateAgentResponse{Agent: &adminv1.AgentDetail{
		Id:               "11111111-1111-1111-1111-111111111111",
		WorkspaceId:      req.Msg.GetWorkspaceId(),
		Name:             req.Msg.GetName(),
		RoleType:         req.Msg.GetRoleType(),
		ModelId:          req.Msg.GetModelId(),
		MaxSteps:         req.Msg.GetMaxSteps(),
		DefaultBudgetUsd: "3.000000",
		Tools:            []*adminv1.AgentToolGrant{{BuiltinKey: "read_file", ApprovalPolicy: "auto"}},
	}}), nil
}

func (f *fakeAdminAgentService) UpdateAgent(_ context.Context, req *connect.Request[adminv1.UpdateAgentRequest]) (*connect.Response[adminv1.UpdateAgentResponse], error) {
	f.updateReq = req.Msg
	return connect.NewResponse(&adminv1.UpdateAgentResponse{Agent: &adminv1.AgentDetail{
		Id:               req.Msg.GetAgentId(),
		WorkspaceId:      req.Msg.GetWorkspaceId(),
		Name:             req.Msg.GetName(),
		MaxSteps:         req.Msg.GetMaxSteps(),
		DefaultBudgetUsd: req.Msg.GetDefaultBudgetUsd(),
		IsDefault:        req.Msg.GetIsDefault(),
	}}), nil
}

func (f *fakeAdminAgentService) DeleteAgent(_ context.Context, req *connect.Request[adminv1.DeleteAgentRequest]) (*connect.Response[adminv1.DeleteAgentResponse], error) {
	f.deleteReq = req.Msg
	return connect.NewResponse(&adminv1.DeleteAgentResponse{Deleted: true}), nil
}

func agentTestServer(t *testing.T, svc *fakeAdminAgentService) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	path, handler := adminv1connect.NewAdminServiceHandler(svc)
	mux.Handle(path, handler)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestAgentCreateFlags(t *testing.T) {
	svc := &fakeAdminAgentService{}
	srv := agentTestServer(t, svc)
	promptPath := filepath.Join(t.TempDir(), "prompt.txt")
	if err := os.WriteFile(promptPath, []byte("from file"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	err := runAgentCmd(context.Background(), []string{
		"create",
		"--hub", srv.URL,
		"--token", "test-token",
		"--workspace", "22222222-2222-2222-2222-222222222222",
		"--name", "reviewer",
		"--role", "reviewer",
		"--model-id", "33333333-3333-3333-3333-333333333333",
		"--prompt-file", promptPath,
		"--max-steps", "42",
		"--budget", "5.000000",
		"--default",
		"--tool", "read_file:auto",
		"--tool", "task_create",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("agent create: %v stderr=%s", err, stderr.String())
	}
	req := svc.createReq
	if req == nil {
		t.Fatal("CreateAgent was not called")
	}
	if req.GetName() != "reviewer" || req.GetRoleType() != "reviewer" || req.GetSystemPrompt() != "from file" {
		t.Fatalf("create request = %+v", req)
	}
	if req.GetMaxSteps() != 42 || req.GetDefaultBudgetUsd() != "5.000000" || !req.GetIsDefault() {
		t.Fatalf("create numeric fields = %+v", req)
	}
	if len(req.GetTools()) != 2 || req.GetTools()[0].GetBuiltinKey() != "read_file" || req.GetTools()[0].GetApprovalPolicy() != "auto" || req.GetTools()[1].GetApprovalPolicy() != "" {
		t.Fatalf("create tools = %+v", req.GetTools())
	}
	if !strings.Contains(stdout.String(), "Created agent") {
		t.Fatalf("stdout = %q", stdout.String())
	}
}

func TestAgentUpdatePartialFlagsAndDeleteConfirmation(t *testing.T) {
	svc := &fakeAdminAgentService{}
	srv := agentTestServer(t, svc)
	base := []string{
		"--hub", srv.URL,
		"--token", "test-token",
		"--workspace", "22222222-2222-2222-2222-222222222222",
	}
	var stdout, stderr bytes.Buffer
	err := runAgentCmd(context.Background(), append(append([]string{"update", "--agent-id", "11111111-1111-1111-1111-111111111111", "--name", "renamed", "--max-steps", "9", "--no-default"}, base...), "--clear-tools"), &stdout, &stderr)
	if err != nil {
		t.Fatalf("agent update: %v stderr=%s", err, stderr.String())
	}
	req := svc.updateReq
	if req.GetName() != "renamed" || req.GetMaxSteps() != 9 || req.GetIsDefault() {
		t.Fatalf("update request = %+v", req)
	}
	if req.ModelId != nil || req.SystemPrompt != nil || req.DefaultBudgetUsd != nil {
		t.Fatalf("unset fields should stay nil: %+v", req)
	}
	if !req.GetReplaceTools() || len(req.GetTools()) != 0 {
		t.Fatalf("clear tools = replace=%v tools=%+v", req.GetReplaceTools(), req.GetTools())
	}

	stdout.Reset()
	stderr.Reset()
	if err := runAgentCmd(context.Background(), append([]string{"delete", "--agent-id", "11111111-1111-1111-1111-111111111111"}, base...), &stdout, &stderr); err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("delete without --yes error = %v", err)
	}
	if svc.deleteReq != nil {
		t.Fatal("DeleteAgent called without --yes")
	}
	if err := runAgentCmd(context.Background(), append([]string{"delete", "--agent-id", "11111111-1111-1111-1111-111111111111", "--yes"}, base...), &stdout, &stderr); err != nil {
		t.Fatalf("delete with --yes: %v", err)
	}
	if svc.deleteReq == nil || !strings.Contains(stdout.String(), "Deleted=true") {
		t.Fatalf("delete result req=%+v stdout=%q", svc.deleteReq, stdout.String())
	}
}

func TestCLIGroupHelpAndDefaultFalseAndHubOverride(t *testing.T) {
	for _, group := range []string{"workspace", "agent", "member", "node", "worktree", "model", "config"} {
		var stdout, stderr bytes.Buffer
		if code := run(context.Background(), []string{group, "--help"}, &stdout, &stderr); code != 0 {
			t.Fatalf("%s --help exited %d: stderr=%s", group, code, stderr.String())
		}
	}

	svc := &fakeAdminAgentService{}
	srv := agentTestServer(t, svc)
	var stdout, stderr bytes.Buffer
	err := runAgentCmd(context.Background(), []string{
		"update",
		"--hub", srv.URL,
		"--token", "test-token",
		"--workspace", "22222222-2222-2222-2222-222222222222",
		"--agent-id", "11111111-1111-1111-1111-111111111111",
		"--default=false",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("agent update --default=false: %v", err)
	}
	if svc.updateReq == nil || svc.updateReq.IsDefault == nil || *svc.updateReq.IsDefault != false {
		t.Fatalf("IsDefault = %v, want false", svc.updateReq.GetIsDefault())
	}

	cfgPath := filepath.Join(t.TempDir(), "cli.json")
	if err := saveConfig(cfgPath, cliConfig{HubURL: "https://remote.example.com"}); err != nil {
		t.Fatal(err)
	}
	hubURL, _, _, _, _, err := resolveClientParams(globalOpts{
		HubURL:      "http://127.0.0.1:8443",
		HubExplicit: true,
		ConfigPath:  cfgPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	if hubURL != "http://127.0.0.1:8443" {
		t.Fatalf("explicit --hub overridden by cli.json: got %q", hubURL)
	}
}
