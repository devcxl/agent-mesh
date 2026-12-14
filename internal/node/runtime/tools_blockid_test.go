package runtime

import (
	"context"
	"testing"

	"github.com/google/uuid"
)

func TestRunTurn_ToolCallCarriesPersistedMessageBlockID(t *testing.T) {
	userID := uuid.MustParse("44444444-4444-4444-8444-444444444444")
	toolMsgID := uuid.MustParse("55555555-5555-4555-8555-555555555555")
	finalID := uuid.MustParse("66666666-6666-4666-8666-666666666666")
	hist := &fakeHistory{snap: &SessionSnapshot{
		HeadMessageID: userID,
		Messages:      []HistoryMessage{userHistory(userID, uuid.Nil, "run it")},
	}}
	llm := &fakeLLM{scripts: [][]StreamEvent{
		{
			toolEvent(toolMsgID, 0, "call_1", "task_update", `{"task_id":"t1"}`),
			completedEvent(toolMsgID),
		},
		{
			textEvent(finalID, 0, "done"),
			completedEvent(finalID),
		},
	}}
	sink := &fakeSink{}
	tools := &fakeTools{}
	eng, err := NewEngine(baseConfig(t, hist, llm, sink, &fakeLease{}, &fakePolicy{}, tools))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if _, err := eng.RunTurn(context.Background(), TurnInput{Message: TextMessage(RoleUser, "go")}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	wantBlockID, ok := sink.BlockIDForToolCall("call_1")
	if !ok {
		t.Fatal("fake sink has no block id")
	}
	if len(tools.calls) != 1 {
		t.Fatalf("tool calls = %+v", tools.calls)
	}
	if tools.calls[0].MessageBlockID != wantBlockID {
		t.Fatalf("MessageBlockID = %q, want %q", tools.calls[0].MessageBlockID, wantBlockID)
	}
}

func TestRunTurn_ApprovedToolCallCarriesMessageBlockID(t *testing.T) {
	userID := uuid.MustParse("44444444-4444-4444-8444-444444444444")
	toolMsgID := uuid.MustParse("55555555-5555-4555-8555-555555555555")
	finalID := uuid.MustParse("66666666-6666-4666-8666-666666666666")
	hist := &fakeHistory{snap: &SessionSnapshot{
		HeadMessageID: userID,
		Messages:      []HistoryMessage{userHistory(userID, uuid.Nil, "run it")},
	}}
	llm := &fakeLLM{scripts: [][]StreamEvent{
		{
			toolEvent(toolMsgID, 0, "call_1", "task_update", `{"task_id":"t1"}`),
			completedEvent(toolMsgID),
		},
		{
			textEvent(finalID, 0, "done"),
			completedEvent(finalID),
		},
	}}
	sink := &fakeSink{}
	lease := &fakeLease{token: 1, held: true}
	policy := &fakePolicy{decisions: map[string]PolicyDecision{
		"task_update": {Kind: PolicyRequireApproval, Reason: "requires approval", Rule: "agent_tools"},
	}}
	tools := &fakeTools{}
	approvals := &fakeApprovals{
		batch: ApprovalBatchResult{BatchID: "batch-1", ApprovalIDs: map[string]string{"call_1": "appr-1"}},
		res: []ApprovalResolution{{
			ApprovalID: "appr-1",
			ToolCallID: "call_1",
			Approved:   true,
		}},
	}
	cfg := baseConfig(t, hist, llm, sink, lease, policy, tools)
	cfg.Approvals = approvals
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if _, err := eng.RunTurn(context.Background(), TurnInput{Message: TextMessage(RoleUser, "go")}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	wantBlockID, ok := sink.BlockIDForToolCall("call_1")
	if !ok {
		t.Fatal("fake sink has no block id")
	}
	if len(tools.calls) != 1 {
		t.Fatalf("tool calls = %+v", tools.calls)
	}
	call := tools.calls[0]
	if !call.Approved || call.ApprovalID != "appr-1" || call.MessageBlockID != wantBlockID {
		t.Fatalf("approved call = %+v, want approved appr-1 with block %s", call, wantBlockID)
	}
	// The approval batch must reference the same persisted tool_use block id.
	if len(approvals.batches) != 1 || len(approvals.batches[0].Items) != 1 ||
		approvals.batches[0].Items[0].MessageBlockID != wantBlockID {
		t.Fatalf("approval batches = %+v, want block %s", approvals.batches, wantBlockID)
	}
}
