package runtime

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/protocol"
)

func newPolicyEngine(t *testing.T, policy PolicyEvaluator, tools ToolExecutor) *Engine {
	t.Helper()
	cfg := baseConfig(t, &fakeHistory{}, &fakeLLM{}, &fakeSink{}, &fakeLease{}, policy, tools)
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	return eng
}

func policyToolBlock(id, name string) Block {
	return Block{
		Type:          protocol.BlockTypeToolUse,
		ToolCallID:    id,
		ToolName:      name,
		ArgumentsJSON: `{}`,
	}
}

func TestGuardPolicy_PositionalAllowRequireApprovalDeny(t *testing.T) {
	policy := &fakePolicy{decisions: map[string]PolicyDecision{
		"allow_tool":   {Kind: PolicyAllow},
		"approve_tool": {Kind: PolicyRequireApproval, Rule: "r", Reason: "needs human"},
		"deny_tool":    {Kind: PolicyDeny, Rule: "d", Reason: "blocked"},
	}}
	eng := newPolicyEngine(t, policy, &fakeTools{})
	tools := []Block{
		policyToolBlock("call_a", "allow_tool"),
		policyToolBlock("call_b", "approve_tool"),
		policyToolBlock("call_c", "deny_tool"),
	}
	decisions, err := eng.guardPolicy(tools)
	if err != nil {
		t.Fatalf("guardPolicy: %v", err)
	}
	if len(decisions) != 3 {
		t.Fatalf("decisions len = %d, want 3", len(decisions))
	}
	if decisions[0].Kind != PolicyAllow || decisions[1].Kind != PolicyRequireApproval || decisions[2].Kind != PolicyDeny {
		t.Fatalf("decisions = %+v", decisions)
	}
}

func TestGuardPolicy_RejectsDuplicateAndEmptyToolCallID(t *testing.T) {
	eng := newPolicyEngine(t, &fakePolicy{}, &fakeTools{})
	cases := []struct {
		name  string
		tools []Block
	}{
		{
			name: "duplicate",
			tools: []Block{
				policyToolBlock("call_dup", "allow_tool"),
				policyToolBlock("call_dup", "deny_tool"),
			},
		},
		{
			name:  "empty",
			tools: []Block{policyToolBlock("", "allow_tool")},
		},
		{
			name:  "whitespace",
			tools: []Block{policyToolBlock("   ", "allow_tool")},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := eng.guardPolicy(tc.tools); err == nil {
				t.Fatalf("guardPolicy accepted invalid tool call ids")
			}
		})
	}
}

func TestExecuteAllowed_PositionalDecisionsAndApproval(t *testing.T) {
	tools := &fakeTools{}
	eng := newPolicyEngine(t, &fakePolicy{}, tools)
	calls := []Block{
		policyToolBlock("call_allow", "allow_tool"),
		policyToolBlock("call_approve", "approve_tool"),
		policyToolBlock("call_deny", "deny_tool"),
	}
	decisions := []PolicyDecision{
		{Kind: PolicyAllow},
		{Kind: PolicyRequireApproval, Rule: "r", Reason: "needs human"},
		{Kind: PolicyDeny, Rule: "d", Reason: "blocked"},
	}
	results, pending, err := eng.executeAllowed(context.Background(), calls, decisions)
	if err != nil {
		t.Fatalf("executeAllowed: %v", err)
	}
	if len(tools.calls) != 1 || tools.calls[0].ToolCallID != "call_allow" {
		t.Fatalf("executed calls = %+v, want only call_allow", tools.calls)
	}
	if len(pending) != 1 || pending[0].tool.ToolCallID != "call_approve" {
		t.Fatalf("pending = %+v, want call_approve", pending)
	}
	if len(results) != 2 {
		t.Fatalf("results = %d, want 2 (allow + deny)", len(results))
	}
	if results[0].ToolCallID != "call_allow" || !strings.HasPrefix(results[1].Content, "denied by policy") {
		t.Fatalf("results = %+v", results)
	}
}

func TestExecuteAllowed_MissingOrUnknownDecisionFailsClosed(t *testing.T) {
	cases := []struct {
		name      string
		decisions []PolicyDecision
	}{
		{name: "missing", decisions: nil},
		{name: "short slice", decisions: []PolicyDecision{}},
		{name: "empty kind", decisions: []PolicyDecision{{}}},
		{name: "unknown kind", decisions: []PolicyDecision{{Kind: "bogus"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tools := &fakeTools{}
			eng := newPolicyEngine(t, &fakePolicy{}, tools)
			results, pending, err := eng.executeAllowed(context.Background(),
				[]Block{policyToolBlock("call_1", "allow_tool")}, tc.decisions)
			if err != nil {
				t.Fatalf("executeAllowed: %v", err)
			}
			if len(tools.calls) != 0 {
				t.Fatalf("tool executed despite missing/unknown decision: %+v", tools.calls)
			}
			if len(pending) != 0 {
				t.Fatalf("unexpected pending approval: %+v", pending)
			}
			if len(results) != 1 || !strings.HasPrefix(results[0].Content, "denied by policy") {
				t.Fatalf("results = %+v, want denied result", results)
			}
		})
	}
}

func TestExecuteAllowed_RejectsDuplicateAndEmptyToolCallID(t *testing.T) {
	tools := &fakeTools{}
	eng := newPolicyEngine(t, &fakePolicy{}, tools)
	calls := []Block{
		policyToolBlock("call_dup", "allow_tool"),
		policyToolBlock("call_dup", "allow_tool"),
		policyToolBlock("", "allow_tool"),
	}
	decisions := []PolicyDecision{
		{Kind: PolicyAllow},
		{Kind: PolicyAllow},
		{Kind: PolicyAllow},
	}
	results, pending, err := eng.executeAllowed(context.Background(), calls, decisions)
	if err != nil {
		t.Fatalf("executeAllowed: %v", err)
	}
	if len(tools.calls) != 1 || tools.calls[0].ToolCallID != "call_dup" {
		t.Fatalf("executed calls = %+v, want only first call_dup", tools.calls)
	}
	if len(pending) != 0 {
		t.Fatalf("pending = %+v", pending)
	}
	if len(results) != 3 {
		t.Fatalf("results = %d, want 3", len(results))
	}
	for i := 1; i < len(results); i++ {
		if !strings.HasPrefix(results[i].Content, "rejected:") {
			t.Fatalf("result[%d] = %+v, want rejection", i, results[i])
		}
	}
}

func TestRunTurn_EmptyToolCallIDFailsTurn(t *testing.T) {
	userID := uuid.MustParse("44444444-4444-4444-8444-444444444444")
	toolMsgID := uuid.MustParse("55555555-5555-4555-8555-555555555555")
	hist := &fakeHistory{snap: &SessionSnapshot{
		HeadMessageID: userID,
		Messages:      []HistoryMessage{userHistory(userID, uuid.Nil, "run it")},
	}}
	llm := &fakeLLM{scripts: [][]StreamEvent{{
		toolEvent(toolMsgID, 0, "", "allow_tool", `{}`),
		completedEvent(toolMsgID),
	}}}
	tools := &fakeTools{}
	eng, err := NewEngine(baseConfig(t, hist, llm, &fakeSink{}, &fakeLease{}, &fakePolicy{}, tools))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if _, err := eng.RunTurn(context.Background(), TurnInput{Message: TextMessage(RoleUser, "go")}); err == nil {
		t.Fatal("RunTurn succeeded with empty tool_call_id")
	}
	if len(tools.calls) != 0 {
		t.Fatalf("tool executed with empty tool_call_id: %+v", tools.calls)
	}
}
