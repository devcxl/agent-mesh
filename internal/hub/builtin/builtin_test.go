package builtin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	toolv1 "github.com/devcxl/agent-mesh/gen/proto/tool/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/connectx"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

func TestDefaultCatalogCanonicalKeysAndMetadata(t *testing.T) {
	defs := DefaultCatalog()
	if len(defs) == 0 {
		t.Fatal("default catalog is empty")
	}

	seenKeys := make(map[string]struct{}, len(defs))
	seenNames := make(map[string]struct{}, len(defs))
	hub, node := 0, 0
	for _, def := range defs {
		if def.BuiltinKey == "" {
			t.Fatal("empty builtin_key in catalog")
		}
		if _, dup := seenKeys[def.BuiltinKey]; dup {
			t.Fatalf("duplicate builtin_key %q", def.BuiltinKey)
		}
		seenKeys[def.BuiltinKey] = struct{}{}
		if def.Name == "" {
			t.Fatalf("%s: empty name", def.BuiltinKey)
		}
		if _, dup := seenNames[def.Name]; dup {
			t.Fatalf("duplicate tool name %q", def.Name)
		}
		seenNames[def.Name] = struct{}{}
		if def.ExecutionTarget != "hub" && def.ExecutionTarget != "node" && def.ExecutionTarget != "endpoint" {
			t.Fatalf("%s: invalid execution_target %q", def.BuiltinKey, def.ExecutionTarget)
		}
		if def.ExecutionTarget == "hub" {
			hub++
		}
		if def.ExecutionTarget == "node" {
			node++
		}
		switch def.RiskLevel {
		case "safe", "moderate", "high":
		default:
			t.Fatalf("%s: invalid risk_level %q", def.BuiltinKey, def.RiskLevel)
		}
		if !json.Valid(def.InputSchema) {
			t.Fatalf("%s: invalid input_schema %s", def.BuiltinKey, def.InputSchema)
		}
		var schema struct {
			Type                 string                     `json:"type"`
			Properties           map[string]json.RawMessage `json:"properties"`
			Required             []string                   `json:"required"`
			AdditionalProperties bool                       `json:"additionalProperties"`
		}
		if err := json.Unmarshal(def.InputSchema, &schema); err != nil {
			t.Fatalf("%s: decode input_schema: %v", def.BuiltinKey, err)
		}
		if schema.Type != "object" {
			t.Fatalf("%s: schema type = %q", def.BuiltinKey, schema.Type)
		}
		if schema.AdditionalProperties {
			t.Fatalf("%s: additionalProperties must be false", def.BuiltinKey)
		}
		for _, prop := range schema.Required {
			if _, ok := schema.Properties[prop]; !ok {
				t.Fatalf("%s: required %q missing from properties", def.BuiltinKey, prop)
			}
		}
		if !json.Valid(def.ExecutionConfig) {
			t.Fatalf("%s: invalid execution_config", def.BuiltinKey)
		}
		if !def.IsEnabled {
			t.Fatalf("%s: canonical catalog entry must be enabled", def.BuiltinKey)
		}
	}
	if hub == 0 || node == 0 {
		t.Fatalf("expected both hub and node tools, got hub=%d node=%d", hub, node)
	}

	for _, required := range []string{
		"task_list", "task_create", "task_update", "task_move", "task_archive", "task_start_session",
		"agent_list", "agent_create", "agent_update",
		"session_list", "session_create", "session_cancel",
		"memory_search", "memory_write",
		"read_file", "edit_file", "write_file", "glob", "grep", "bash", "fetch_attachment",
	} {
		if _, ok := seenKeys[required]; !ok {
			t.Fatalf("canonical catalog missing %q", required)
		}
	}
}

func TestFilterCatalogForDevice(t *testing.T) {
	tools := []*toolv1.BuiltinToolSpec{
		newSpec("hub-tool", "hub"),
		newSpec("node-allowed", "node"),
		newSpec("node-other", "node"),
		newSpec("endpoint-tool", "endpoint"),
	}
	got := FilterCatalogForDevice(tools, []string{"node-allowed", "  ", "unknown"})
	if len(got) != 3 {
		t.Fatalf("filtered length = %d, want 3", len(got))
	}
	keys := map[string]bool{}
	for _, spec := range got {
		keys[spec.GetBuiltinKey()] = true
	}
	if !keys["hub-tool"] || !keys["endpoint-tool"] || !keys["node-allowed"] || keys["node-other"] {
		t.Fatalf("unexpected filtered catalog: %+v", keys)
	}

	if got := FilterCatalogForDevice(tools, nil); len(got) != 2 {
		t.Fatalf("nil supported keys length = %d, want 2", len(got))
	}
}

func newSpec(key, target string) *toolv1.BuiltinToolSpec {
	return &toolv1.BuiltinToolSpec{
		BuiltinKey:      key,
		ExecutionTarget: executionTargetToProto(target),
	}
}

func TestExecutorRegisterHandlerConcurrencyAndLookup(t *testing.T) {
	e, err := NewExecutor(&pgxpool.Pool{}, nil, WithSkipDefaultHandlers())
	if err != nil {
		t.Fatalf("new executor: %v", err)
	}

	const workers = 32
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			key := fmt.Sprintf("test-tool-%02d", i)
			handler := HandlerFunc(func(context.Context, HandlerContext, json.RawMessage) (HandlerResult, error) {
				return HandlerResult{ResultJSON: json.RawMessage(`{"ok":true}`)}, nil
			})
			e.RegisterHandler(key, handler)
			e.RegisterHandlerFunc(key+"-func", func(context.Context, HandlerContext, json.RawMessage) (HandlerResult, error) {
				return HandlerResult{}, nil
			})
			// Concurrent readers must never observe torn state.
			_, _ = e.GetHandler(key)
		}(i)
	}
	wg.Wait()

	for i := 0; i < workers; i++ {
		key := fmt.Sprintf("test-tool-%02d", i)
		if _, ok := e.GetHandler(key); !ok {
			t.Fatalf("handler %q missing", key)
		}
		if _, ok := e.GetHandler(key + "-func"); !ok {
			t.Fatalf("handler %q missing", key+"-func")
		}
	}

	// Whitespace is trimmed on both registration and lookup; nil/blank registrations are ignored.
	e.RegisterHandlerFunc("  spaced  ", func(context.Context, HandlerContext, json.RawMessage) (HandlerResult, error) {
		return HandlerResult{}, nil
	})
	if _, ok := e.GetHandler("spaced"); !ok {
		t.Fatal("trimmed handler lookup failed")
	}
	e.RegisterHandlerFunc("", func(context.Context, HandlerContext, json.RawMessage) (HandlerResult, error) {
		return HandlerResult{}, nil
	})
	e.RegisterHandler("nil-handler", nil)
	e.RegisterHandlerFunc("nil-func", nil)
	if _, ok := e.GetHandler("nil-handler"); ok {
		t.Fatal("nil handler should not be registered")
	}
	if _, ok := e.GetHandler("nil-func"); ok {
		t.Fatal("nil func should not be registered")
	}
}

func TestValidateChildSessionLineage(t *testing.T) {
	parent := uuid.New()
	root := uuid.New()
	other := uuid.New()

	depth, chain, err := ValidateChildSessionLineage(parent, 0, nil)
	if err != nil {
		t.Fatalf("fresh lineage: %v", err)
	}
	if depth != 1 || len(chain) != 1 || chain[0] != parent {
		t.Fatalf("unexpected fresh lineage: depth=%d chain=%v", depth, chain)
	}

	depth, chain, err = ValidateChildSessionLineage(parent, 2, []uuid.UUID{root, other})
	if err != nil {
		t.Fatalf("nested lineage: %v", err)
	}
	if depth != 3 || len(chain) != 3 || chain[2] != parent {
		t.Fatalf("unexpected nested lineage: depth=%d chain=%v", depth, chain)
	}

	if _, _, err := ValidateChildSessionLineage(uuid.Nil, 0, nil); err == nil {
		t.Fatal("nil parent should fail")
	}
	if _, _, err := ValidateChildSessionLineage(parent, MaxSessionDepth, nil); !errors.Is(err, ErrSessionDepthExceeded) {
		t.Fatalf("depth limit error = %v", err)
	}
	if _, _, err := ValidateChildSessionLineage(parent, -1, nil); !errors.Is(err, ErrSessionDepthExceeded) {
		t.Fatalf("negative depth error = %v", err)
	}
	if _, _, err := ValidateChildSessionLineage(parent, 0, []uuid.UUID{parent}); !errors.Is(err, ErrCyclicCallChain) {
		t.Fatalf("parent-in-chain error = %v", err)
	}
	if _, _, err := ValidateChildSessionLineage(parent, 0, []uuid.UUID{root, root}); !errors.Is(err, ErrCyclicCallChain) {
		t.Fatalf("duplicate-in-chain error = %v", err)
	}
	if _, _, err := ValidateChildSessionLineage(parent, 0, []uuid.UUID{uuid.Nil}); !errors.Is(err, ErrCyclicCallChain) {
		t.Fatalf("nil-in-chain error = %v", err)
	}
}

func TestValidateSessionBudgetBounds(t *testing.T) {
	mustUSD := func(s string) protocol.USDAmount {
		t.Helper()
		v, err := protocol.ParseUSD(s)
		if err != nil {
			t.Fatalf("parse usd %q: %v", s, err)
		}
		return v
	}

	parentMax := mustUSD("10.00")
	wsMax := mustUSD("100.00")
	tests := []struct {
		name      string
		spent     string
		reserved  string
		requested string
		wsSpent   string
		wsMax     *protocol.USDAmount
		wantErr   bool
	}{
		{name: "fits", spent: "1.00", reserved: "2.00", requested: "3.00", wsSpent: "10.00", wsMax: &wsMax},
		{name: "zero requested", spent: "1.00", reserved: "0", requested: "0", wsSpent: "0", wsMax: &wsMax, wantErr: true},
		{name: "negative requested", spent: "1.00", reserved: "0", requested: "-1", wsSpent: "0", wsMax: &wsMax, wantErr: true},
		{name: "parent exceeded", spent: "5.00", reserved: "4.00", requested: "2.00", wsSpent: "0", wsMax: &wsMax, wantErr: true},
		{name: "workspace exceeded", spent: "0", reserved: "0", requested: "2.00", wsSpent: "99.00", wsMax: &wsMax, wantErr: true},
		{name: "no workspace cap", spent: "0", reserved: "0", requested: "2.00", wsSpent: "999.00"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateSessionBudgetBounds(
				mustUSD(tc.spent), mustUSD(tc.reserved), parentMax, mustUSD(tc.requested),
				mustUSD(tc.wsSpent), tc.wsMax,
			)
			if tc.wantErr {
				if !errors.Is(err, ErrBudgetExceeded) {
					t.Fatalf("error = %v, want ErrBudgetExceeded", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestCanCancelDescendantSession(t *testing.T) {
	caller, target, parent, sibling := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	if !CanCancelDescendantSession(caller, target, []uuid.UUID{parent, caller}) {
		t.Fatal("expected descendant to be cancellable")
	}
	if CanCancelDescendantSession(caller, target, []uuid.UUID{parent}) {
		t.Fatal("unrelated session must not be cancellable")
	}
	if CanCancelDescendantSession(caller, caller, []uuid.UUID{caller}) {
		t.Fatal("self cancellation must be rejected")
	}
	if CanCancelDescendantSession(uuid.Nil, target, []uuid.UUID{uuid.Nil}) {
		t.Fatal("nil caller must be rejected")
	}
	if CanCancelDescendantSession(caller, target, []uuid.UUID{sibling}) {
		t.Fatal("sibling must not be cancellable")
	}
}

func TestFencingTokenValidation(t *testing.T) {
	seven := int64(7)
	tests := []struct {
		name     string
		expected *int64
		provided int64
		wantErr  bool
	}{
		{name: "no expected and no provided", expected: nil, provided: 0},
		{name: "matching token", expected: &seven, provided: 7},
		{name: "stale token", expected: &seven, provided: 6, wantErr: true},
		{name: "missing provided token", expected: &seven, provided: 0, wantErr: true},
		{name: "unexpected provided token", expected: nil, provided: 3, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateSessionFencingToken(tc.expected, tc.provided)
			if tc.wantErr {
				if !errors.Is(err, ErrStaleFencingToken) {
					t.Fatalf("error = %v, want ErrStaleFencingToken", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestComputeBuiltinRequestHashCanonicalization(t *testing.T) {
	sessionID := uuid.New()
	first, err := ComputeBuiltinRequestHash(sessionID, "task_update", []byte(`{"b":2, "a": 1}`))
	if err != nil {
		t.Fatalf("hash first: %v", err)
	}
	second, err := ComputeBuiltinRequestHash(sessionID, "task_update", []byte(`{ "a":1, "b":2 }`))
	if err != nil {
		t.Fatalf("hash second: %v", err)
	}
	if first != second {
		t.Fatalf("canonical hashes differ: %s vs %s", first, second)
	}

	otherKey, _ := ComputeBuiltinRequestHash(sessionID, "task_create", []byte(`{"a":1,"b":2}`))
	otherSession, _ := ComputeBuiltinRequestHash(uuid.New(), "task_update", []byte(`{"a":1,"b":2}`))
	if otherKey == first || otherSession == first {
		t.Fatal("hash must bind session_id and builtin_key")
	}

	if _, err := ComputeBuiltinRequestHash(sessionID, "task_update", []byte(`not json`)); err == nil {
		t.Fatal("invalid JSON should fail hashing")
	}
	empty, err := ComputeBuiltinRequestHash(sessionID, "k", nil)
	if err != nil || empty == "" {
		t.Fatalf("empty args hash: %q, %v", empty, err)
	}
}

func TestMapBuiltinError(t *testing.T) {
	original := connect.NewError(connect.CodeAborted, errors.New("aborted"))
	if got := mapBuiltinError(original); got != original {
		t.Fatalf("connect error not preserved: %v", got)
	}

	dbMissing := mapBuiltinError(db.ErrMissingWorkspaceID)
	if connect.CodeOf(dbMissing) != connect.CodeUnauthenticated {
		t.Fatalf("missing workspace code = %v", connect.CodeOf(dbMissing))
	}

	cases := []struct {
		code string
		want connect.Code
	}{
		{"42501", connect.CodePermissionDenied},
		{"23505", connect.CodeAlreadyExists},
		{"23503", connect.CodeInvalidArgument},
		{"23514", connect.CodeInvalidArgument},
		{"99999", connect.CodeInternal},
	}
	for _, tc := range cases {
		err := mapBuiltinError(&pgconn.PgError{Code: tc.code, Message: "pg"})
		if got := connect.CodeOf(err); got != tc.want {
			t.Fatalf("pg code %s mapped to %v, want %v", tc.code, got, tc.want)
		}
	}
}

func TestBuiltinArgumentParsingHelpers(t *testing.T) {
	if got, err := connectx.ParseOptionalUUID("", "x"); err != nil || got != nil {
		t.Fatalf("empty optional uuid = %v, %v", got, err)
	}
	if got, err := connectx.ParseOptionalUUID(uuid.NewString(), "x"); err != nil || got == nil {
		t.Fatalf("valid optional uuid = %v, %v", got, err)
	}
	if _, err := connectx.ParseOptionalUUID("not-uuid", "x"); err == nil {
		t.Fatal("invalid optional uuid should fail")
	}
	if _, err := connectx.ParseOptionalUUID(uuid.Nil.String(), "x"); err == nil {
		t.Fatal("nil optional uuid should fail")
	}

	if n, err := decodeSessionOffset(""); err != nil || n != 0 {
		t.Fatalf("empty offset = %d, %v", n, err)
	}
	encoded := base64.RawURLEncoding.EncodeToString([]byte("25"))
	if n, err := decodeSessionOffset(encoded); err != nil || n != 25 {
		t.Fatalf("decoded offset = %d, %v", n, err)
	}
	for _, bad := range []string{"%%%", base64.RawURLEncoding.EncodeToString([]byte("-1"))} {
		if _, err := decodeSessionOffset(bad); err == nil {
			t.Fatalf("offset %q should fail", bad)
		}
	}

	if got, err := normalizeRedactedJSONBytes(nil, "metadata"); err != nil || string(got) != "{}" {
		t.Fatalf("empty json = %s, %v", got, err)
	}
	secret := "sk-abcdefghijklmnopqrstuvwxyz123456"
	if got, err := normalizeRedactedJSONBytes(json.RawMessage(`{"api_key":"`+secret+`","ok":1}`), "metadata"); err != nil {
		t.Fatalf("redacted json: %v", err)
	} else if strings.Contains(string(got), secret) {
		t.Fatalf("secret not redacted: %s", got)
	}
	if _, err := normalizeRedactedJSONBytes(json.RawMessage(`{`), "metadata"); err == nil {
		t.Fatal("invalid json should fail")
	}

	for in, want := range map[string]taskv1.TaskPriority{
		"":                 taskv1.TaskPriority_TASK_PRIORITY_P2,
		"P2":               taskv1.TaskPriority_TASK_PRIORITY_P2,
		"p0":               taskv1.TaskPriority_TASK_PRIORITY_P0,
		"TASK_PRIORITY_P1": taskv1.TaskPriority_TASK_PRIORITY_P1,
		" P3 ":             taskv1.TaskPriority_TASK_PRIORITY_P3,
	} {
		got, err := parseTaskPriorityString(in)
		if err != nil {
			t.Fatalf("priority %q: %v", in, err)
		}
		if got != want {
			t.Fatalf("priority %q = %v, want %v", in, got, want)
		}
	}
	if _, err := parseTaskPriorityString("P9"); err == nil {
		t.Fatal("invalid priority should fail")
	}
}

func TestValidateAgentToolSubset(t *testing.T) {
	toolA, toolB, toolC := uuid.New(), uuid.New(), uuid.New()
	caller := map[uuid.UUID]AgentToolGrant{
		toolA: {ToolID: toolA, ApprovalPolicy: "auto"},
		toolB: {ToolID: toolB, ApprovalPolicy: "require_approval"},
		toolC: {ToolID: toolC, ApprovalPolicy: "deny"},
	}

	if err := ValidateAgentToolSubset(caller, []ResolvedAgentToolSpec{
		{ToolID: toolA, ApprovalPolicy: "auto"},
		{ToolID: toolB, ApprovalPolicy: "require_approval"},
		{ToolID: toolC, ApprovalPolicy: "deny"},
	}); err != nil {
		t.Fatalf("valid subset: %v", err)
	}

	if err := ValidateAgentToolSubset(caller, []ResolvedAgentToolSpec{
		{ToolID: toolB, ApprovalPolicy: "auto"},
	}); !errors.Is(err, ErrPrivilegeEscalation) {
		t.Fatalf("escalation error = %v", err)
	}
	if err := ValidateAgentToolSubset(caller, []ResolvedAgentToolSpec{
		{ToolID: uuid.New(), ApprovalPolicy: "auto"},
	}); !errors.Is(err, ErrPrivilegeEscalation) {
		t.Fatalf("unknown tool error = %v", err)
	}
	if err := ValidateAgentToolSubset(caller, []ResolvedAgentToolSpec{
		{ToolID: toolC, ApprovalPolicy: "require_approval"},
	}); !errors.Is(err, ErrPrivilegeEscalation) {
		t.Fatalf("denied caller grant error = %v", err)
	}
	if err := ValidateAgentToolSubset(caller, []ResolvedAgentToolSpec{
		{ToolID: toolA, ApprovalPolicy: "bogus"},
	}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("invalid policy code = %v", connect.CodeOf(err))
	}

	if _, ok := approvalPolicyRank("unknown"); ok {
		t.Fatal("unknown policy should not rank")
	}
}
