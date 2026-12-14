package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	toolv1 "github.com/devcxl/agent-mesh/gen/proto/tool/v1"
	"github.com/devcxl/agent-mesh/gen/proto/tool/v1/toolv1connect"
	"github.com/devcxl/agent-mesh/internal/node/runtime"
	"github.com/devcxl/agent-mesh/internal/node/sandbox"
	"github.com/devcxl/agent-mesh/internal/node/toolhost/local"
)

type fakeBuiltinService struct {
	toolv1connect.UnimplementedBuiltinToolServiceHandler

	mu             sync.Mutex
	listCalls      []*toolv1.ListBuiltinCatalogRequest
	listHeaders    []http.Header
	listFn         func(context.Context, *toolv1.ListBuiltinCatalogRequest) (*toolv1.ListBuiltinCatalogResponse, error)
	executeCalls   []*toolv1.ExecuteBuiltinRequest
	executeHeaders []http.Header
	executeFn      func(context.Context, *toolv1.ExecuteBuiltinRequest) (*toolv1.ExecuteBuiltinResponse, error)
}

func (f *fakeBuiltinService) ListBuiltinCatalog(ctx context.Context, req *connect.Request[toolv1.ListBuiltinCatalogRequest]) (*connect.Response[toolv1.ListBuiltinCatalogResponse], error) {
	f.mu.Lock()
	f.listCalls = append(f.listCalls, req.Msg)
	f.listHeaders = append(f.listHeaders, req.Header().Clone())
	fn := f.listFn
	f.mu.Unlock()
	if fn == nil {
		return connect.NewResponse(&toolv1.ListBuiltinCatalogResponse{}), nil
	}
	resp, err := fn(ctx, req.Msg)
	if err != nil {
		return nil, err
	}
	if resp == nil {
		resp = &toolv1.ListBuiltinCatalogResponse{}
	}
	return connect.NewResponse(resp), nil
}

func (f *fakeBuiltinService) ExecuteBuiltin(ctx context.Context, req *connect.Request[toolv1.ExecuteBuiltinRequest]) (*connect.Response[toolv1.ExecuteBuiltinResponse], error) {
	f.mu.Lock()
	f.executeCalls = append(f.executeCalls, req.Msg)
	f.executeHeaders = append(f.executeHeaders, req.Header().Clone())
	fn := f.executeFn
	f.mu.Unlock()
	if fn == nil {
		return connect.NewResponse(&toolv1.ExecuteBuiltinResponse{Success: true, ResultJson: `{}`}), nil
	}
	resp, err := fn(ctx, req.Msg)
	if err != nil {
		return nil, err
	}
	if resp == nil {
		resp = &toolv1.ExecuteBuiltinResponse{Success: true, ResultJson: `{}`}
	}
	return connect.NewResponse(resp), nil
}

func startBuiltinService(t *testing.T, handler toolv1connect.BuiltinToolServiceHandler, interceptors ...connect.Interceptor) toolv1connect.BuiltinToolServiceClient {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(toolv1connect.NewBuiltinToolServiceHandler(handler))
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return toolv1connect.NewBuiltinToolServiceClient(ts.Client(), ts.URL, connect.WithInterceptors(interceptors...))
}

func builtinSpec(key string, target toolv1.ExecutionTarget, enabled bool, policy string) *toolv1.BuiltinToolSpec {
	return &toolv1.BuiltinToolSpec{
		Id:              uuid.NewString(),
		BuiltinKey:      key,
		Name:            key,
		Description:     "description for " + key,
		ExecutionTarget: target,
		RiskLevel:       toolv1.RiskLevel_RISK_LEVEL_MODERATE,
		InputSchemaJson: `{"type":"object","properties":{},"additionalProperties":false}`,
		IsEnabled:       enabled,
		ApprovalPolicy:  policy,
	}
}

func TestDiscoverBuiltinToolsScopingCollisionsAndAuthHeaders(t *testing.T) {
	wsID, sessionID := uuid.New(), uuid.New()
	handler := &fakeBuiltinService{
		listFn: func(_ context.Context, req *toolv1.ListBuiltinCatalogRequest) (*toolv1.ListBuiltinCatalogResponse, error) {
			if req.GetWorkspaceId() != wsID.String() || req.GetSessionId() != sessionID.String() {
				return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("wrong scope"))
			}
			if req.GetExecutionTarget() != toolv1.ExecutionTarget_EXECUTION_TARGET_HUB {
				return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("wrong target"))
			}
			return &toolv1.ListBuiltinCatalogResponse{Tools: []*toolv1.BuiltinToolSpec{
				builtinSpec("task_update", toolv1.ExecutionTarget_EXECUTION_TARGET_HUB, true, "auto"),
				builtinSpec("read_file", toolv1.ExecutionTarget_EXECUTION_TARGET_HUB, true, "auto"),      // collides with local
				builtinSpec("mcp__srv__tool", toolv1.ExecutionTarget_EXECUTION_TARGET_HUB, true, "auto"), // collides with MCP
				builtinSpec("agent_list", toolv1.ExecutionTarget_EXECUTION_TARGET_HUB, true, "require_approval"),
				builtinSpec("task_list", toolv1.ExecutionTarget_EXECUTION_TARGET_HUB, true, "deny"),               // denied
				builtinSpec("task_create", toolv1.ExecutionTarget_EXECUTION_TARGET_HUB, true, ""),                 // fail closed policy
				builtinSpec("session_list", toolv1.ExecutionTarget_EXECUTION_TARGET_HUB, false, "auto"),           // disabled
				builtinSpec("node_tool", toolv1.ExecutionTarget_EXECUTION_TARGET_NODE, true, "auto"),              // wrong target
				builtinSpec("task_update", toolv1.ExecutionTarget_EXECUTION_TARGET_HUB, true, "require_approval"), // duplicate name
			}}, nil
		},
	}
	client := startBuiltinService(t, handler, &authInterceptor{token: "device-token", workspaceID: wsID.String()})
	base := []runtime.ToolDefinition{
		{Name: "read_file", Description: "local", InputSchemaJSON: `{}`},
		{Name: "mcp__srv__tool", Description: "mcp", InputSchemaJSON: `{}`},
	}
	catalog, err := discoverBuiltinTools(context.Background(), client, wsID, sessionID, base)
	if err != nil {
		t.Fatalf("discoverBuiltinTools: %v", err)
	}
	if len(handler.listCalls) != 1 {
		t.Fatalf("ListBuiltinCatalog calls = %d, want 1", len(handler.listCalls))
	}
	headers := handler.listHeaders[0]
	if got := headers.Get("Authorization"); got != "Bearer device-token" {
		t.Fatalf("Authorization = %q, want Bearer device-token", got)
	}
	if got := headers.Get("X-Workspace-Id"); got != wsID.String() {
		t.Fatalf("X-Workspace-Id = %q, want %s", got, wsID)
	}

	merged := mergeToolDefs(base, catalog.defs)
	names := make([]string, 0, len(merged))
	for _, def := range merged {
		names = append(names, def.Name)
	}
	want := []string{"read_file", "mcp__srv__tool", "task_update", "agent_list", "task_create"}
	if len(names) != len(want) {
		t.Fatalf("merged tool names = %v, want %v", names, want)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("merged tool names = %v, want %v (order preserved, collisions skipped)", names, want)
		}
	}
	if catalog.policies["task_update"] != "auto" ||
		catalog.policies["agent_list"] != "require_approval" ||
		catalog.policies["task_create"] != "require_approval" {
		t.Fatalf("policies = %+v", catalog.policies)
	}
	if _, ok := catalog.refs["read_file"]; ok {
		t.Fatal("colliding hub read_file must not override local tool")
	}
	if base[0].Name != "read_file" || base[1].Name != "mcp__srv__tool" {
		t.Fatalf("base defs mutated: %+v", base)
	}
}

func TestBuildSessionToolSurfaceIsolatesDaemonWorkers(t *testing.T) {
	wsID := uuid.New()
	sessionA, sessionB := uuid.New(), uuid.New()
	handler := &fakeBuiltinService{
		listFn: func(_ context.Context, req *toolv1.ListBuiltinCatalogRequest) (*toolv1.ListBuiltinCatalogResponse, error) {
			switch req.GetSessionId() {
			case sessionA.String():
				return &toolv1.ListBuiltinCatalogResponse{Tools: []*toolv1.BuiltinToolSpec{
					builtinSpec("task_update", toolv1.ExecutionTarget_EXECUTION_TARGET_HUB, true, "auto"),
				}}, nil
			case sessionB.String():
				return &toolv1.ListBuiltinCatalogResponse{Tools: []*toolv1.BuiltinToolSpec{
					builtinSpec("session_list", toolv1.ExecutionTarget_EXECUTION_TARGET_HUB, true, "require_approval"),
				}}, nil
			default:
				return nil, connect.NewError(connect.CodePermissionDenied, errors.New("unknown session"))
			}
		},
	}
	client := startBuiltinService(t, handler)
	base := []runtime.ToolDefinition{{Name: "read_file", Description: "local", InputSchemaJSON: `{}`}}

	surfaceA, err := buildSessionToolSurface(context.Background(), base, client, wsID, sessionA)
	if err != nil {
		t.Fatalf("surface A: %v", err)
	}
	surfaceB, err := buildSessionToolSurface(context.Background(), base, client, wsID, sessionB)
	if err != nil {
		t.Fatalf("surface B: %v", err)
	}
	hasTool := func(defs []runtime.ToolDefinition, name string) bool {
		for _, def := range defs {
			if def.Name == name {
				return true
			}
		}
		return false
	}
	if !hasTool(surfaceA.defs, "task_update") || hasTool(surfaceA.defs, "session_list") {
		t.Fatalf("surface A defs = %+v, want only task_update control-plane tool", surfaceA.defs)
	}
	if !hasTool(surfaceB.defs, "session_list") || hasTool(surfaceB.defs, "task_update") {
		t.Fatalf("surface B defs = %+v, want only session_list control-plane tool", surfaceB.defs)
	}
	if _, ok := surfaceA.builtinPolicies["session_list"]; ok {
		t.Fatal("session B policy leaked into worker A")
	}
	if _, ok := surfaceB.builtinPolicies["task_update"]; ok {
		t.Fatal("session A policy leaked into worker B")
	}
	if surfaceA.builtinRefs["task_update"].key != "task_update" ||
		surfaceB.builtinRefs["session_list"].key != "session_list" {
		t.Fatalf("surface refs A=%+v B=%+v", surfaceA.builtinRefs, surfaceB.builtinRefs)
	}
	if _, ok := surfaceA.toolScope["session_list"]; ok {
		t.Fatal("session B tool leaked into worker A scope")
	}
	if _, ok := surfaceB.toolScope["task_update"]; ok {
		t.Fatal("session A tool leaked into worker B scope")
	}
}

func TestToolExecutorBuiltinRoutingMappingAndFailure(t *testing.T) {
	sessionID := uuid.NewString()
	handler := &fakeBuiltinService{
		executeFn: func(_ context.Context, req *toolv1.ExecuteBuiltinRequest) (*toolv1.ExecuteBuiltinResponse, error) {
			switch req.GetBuiltinKey() {
			case "task_update":
				if req.GetArgumentsJson() == `{"task_id":"denied"}` {
					return nil, connect.NewError(connect.CodePermissionDenied, errors.New("builtin tool task_update is not granted to agent"))
				}
				if req.GetArgumentsJson() == `{"task_id":"accepted"}` {
					return &toolv1.ExecuteBuiltinResponse{Success: false, ErrorCode: "failed_precondition", ErrorMessage: "session is terminal"}, nil
				}
				if req.GetArgumentsJson() == `{"task_id":"big"}` {
					return &toolv1.ExecuteBuiltinResponse{Success: true, ResultJson: strings.Repeat("a", local.DefaultMaxOutputBytes+1024)}, nil
				}
				if req.GetArgumentsJson() == `{"task_id":"secret"}` {
					return &toolv1.ExecuteBuiltinResponse{Success: true, ResultJson: `{"token":"sk-ant-api03-abcdefghijklmnop123456"}`}, nil
				}
				return &toolv1.ExecuteBuiltinResponse{
					Success:    true,
					ResultJson: `{"task":{"id":"t1","title":"updated"}}`,
				}, nil
			default:
				return nil, connect.NewError(connect.CodeUnimplemented, errors.New("unknown builtin"))
			}
		},
	}
	client := startBuiltinService(t, handler)
	adapter := &toolExecutorAdapter{
		builtins: map[string]builtinToolRef{
			"task_update": {key: "task_update", approvalPolicy: "auto"},
		},
		builtinClient: client,
		sessionID:     sessionID,
		fencingFn:     func() int64 { return 11 },
	}
	call := runtime.ToolCall{
		ToolCallID:     "call_1",
		ToolName:       "task_update",
		ArgumentsJSON:  `{"task_id":"t1","title":"updated"}`,
		MessageBlockID: "block-1",
	}
	res, err := adapter.Execute(context.Background(), call)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.IsError || !strings.Contains(res.Content, `"title":"updated"`) {
		t.Fatalf("result = %+v", res)
	}
	if res.Metadata["builtin_key"] != "task_update" {
		t.Fatalf("metadata = %+v", res.Metadata)
	}
	if len(handler.executeCalls) != 1 {
		t.Fatalf("ExecuteBuiltin calls = %d, want 1", len(handler.executeCalls))
	}
	got := handler.executeCalls[0]
	if got.GetSessionId() != sessionID ||
		got.GetMessageBlockId() != "block-1" ||
		got.GetBuiltinKey() != "task_update" ||
		got.GetArgumentsJson() != call.ArgumentsJSON ||
		got.GetIdempotencyKey() != "builtin:"+sessionID+":block-1" ||
		got.GetFencingToken() != 11 {
		t.Fatalf("ExecuteBuiltin request = %+v", got)
	}

	// Retrying the same tool_use block reuses the same idempotency key.
	if _, err := adapter.Execute(context.Background(), call); err != nil {
		t.Fatalf("retry Execute: %v", err)
	}
	if len(handler.executeCalls) != 2 || handler.executeCalls[1].GetIdempotencyKey() != handler.executeCalls[0].GetIdempotencyKey() {
		t.Fatalf("retry idempotency keys = %+v", handler.executeCalls)
	}

	// Permission/authorization failures surface as deterministic IsError results.
	denied := call
	denied.ArgumentsJSON = `{"task_id":"denied"}`
	res, err = adapter.Execute(context.Background(), denied)
	if err != nil {
		t.Fatalf("denied Execute returned fatal error: %v", err)
	}
	if !res.IsError || !strings.Contains(res.Content, "permission_denied") || !strings.Contains(res.Content, "not granted") {
		t.Fatalf("denied result = %+v", res)
	}

	// Success=false responses also become deterministic tool errors.
	accepted := call
	accepted.ArgumentsJSON = `{"task_id":"accepted"}`
	res, err = adapter.Execute(context.Background(), accepted)
	if err != nil {
		t.Fatalf("success=false Execute returned fatal error: %v", err)
	}
	if !res.IsError || !strings.Contains(res.Content, "failed_precondition") {
		t.Fatalf("success=false result = %+v", res)
	}

	// Large output is truncated consistently with local tools.
	big := call
	big.ArgumentsJSON = `{"task_id":"big"}`
	res, err = adapter.Execute(context.Background(), big)
	if err != nil {
		t.Fatalf("big Execute: %v", err)
	}
	if !res.Truncated || len(res.Content) > local.DefaultMaxOutputBytes {
		t.Fatalf("big result truncated=%v len=%d", res.Truncated, len(res.Content))
	}

	// Secrets in results are redacted before becoming tool_result content.
	secret := call
	secret.ArgumentsJSON = `{"task_id":"secret"}`
	res, err = adapter.Execute(context.Background(), secret)
	if err != nil {
		t.Fatalf("secret Execute: %v", err)
	}
	if strings.Contains(res.Content, "sk-ant-api03-abcdefghijklmnop123456") || !strings.Contains(res.Content, "[REDACTED]") {
		t.Fatalf("secret result not redacted: %q", res.Content)
	}
}

func TestBuiltinIdempotencyKeyDeterminism(t *testing.T) {
	sessionID := uuid.NewString()
	base := runtime.ToolCall{ToolCallID: "call_1", ToolName: "task_update", ArgumentsJSON: `{"task_id":"t1"}`}
	key := builtinRequestIdempotencyKey(sessionID, base, "task_update")
	if key != "builtin:"+sessionID+":call_1" {
		t.Fatalf("fallback key = %q", key)
	}
	if again := builtinRequestIdempotencyKey(sessionID, base, "task_update"); again != key {
		t.Fatalf("fallback key not deterministic: %q != %q", again, key)
	}
	withBlock := base
	withBlock.MessageBlockID = "block-9"
	if got := builtinRequestIdempotencyKey(sessionID, withBlock, "task_update"); got != "builtin:"+sessionID+":block-9" {
		t.Fatalf("block key = %q", got)
	}
	tooLong := base
	tooLong.ToolCallID = strings.Repeat("x", 200)
	longKey := builtinRequestIdempotencyKey(sessionID, tooLong, "task_update")
	if len(longKey) > maxBuiltinIdempotencyKeyLen || len(longKey) == 0 {
		t.Fatalf("long key len = %d (%q)", len(longKey), longKey)
	}
}

func TestPolicyAdapterBuiltinApprovalAndUnavailableTools(t *testing.T) {
	adapter := newBashPolicyAdapter(t, sandbox.HostSecurity{})
	adapter.toolScope = map[string]struct{}{
		"task_update":    {},
		"agent_create":   {},
		"agent_update":   {},
		"glob":           {},
		"mcp__srv__tool": {},
	}
	adapter.builtinPolicies = map[string]string{
		"task_update":  "require_approval",
		"agent_create": "auto",
		"agent_update": "deny",
		"weird_policy": "something_else",
	}
	cases := []struct {
		name     string
		tool     string
		wantKind runtime.PolicyKind
		wantRule string
	}{
		{"require approval", "task_update", runtime.PolicyRequireApproval, "hub_builtin_approval_policy"},
		{"auto allow", "agent_create", runtime.PolicyAllow, "hub_builtin_approval_policy"},
		{"explicit deny", "agent_update", runtime.PolicyDeny, "hub_builtin_approval_policy"},
		{"unknown policy fails closed to approval", "weird_policy", runtime.PolicyRequireApproval, "hub_builtin_approval_policy"},
		{"unauthorized or unknown tool denied", "task_create", runtime.PolicyDeny, "unavailable_tool"},
		{"local tool keeps engine decision", "glob", runtime.PolicyAllow, ""},
		{"mcp tool keeps require approval", "mcp__srv__tool", runtime.PolicyRequireApproval, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dec, err := adapter.Evaluate(tc.tool, []byte(`{}`))
			if err != nil {
				t.Fatalf("Evaluate: %v", err)
			}
			if dec.Kind != tc.wantKind {
				t.Fatalf("decision = %+v, want kind %s", dec, tc.wantKind)
			}
			if tc.wantRule != "" && dec.Rule != tc.wantRule {
				t.Fatalf("decision rule = %q, want %q", dec.Rule, tc.wantRule)
			}
		})
	}
}
