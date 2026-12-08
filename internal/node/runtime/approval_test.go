package runtime

import (
	"context"
	"testing"

	"github.com/google/uuid"
)

func TestRunTurn_ApprovalPauseResume(t *testing.T) {
	userID := uuid.MustParse("44444444-4444-4444-8444-444444444444")
	toolMsgID := uuid.MustParse("55555555-5555-4555-8555-555555555555")
	finalID := uuid.MustParse("66666666-6666-4666-8666-666666666666")
	hist := &fakeHistory{snap: &SessionSnapshot{
		HeadMessageID: userID,
		Messages:      []HistoryMessage{userHistory(userID, uuid.Nil, "run it")},
	}}
	llm := &fakeLLM{scripts: [][]StreamEvent{
		{
			toolEvent(toolMsgID, 0, "call_1", "bash", `{"cmd":"rm -rf build"}`),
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
		"bash": {Kind: PolicyRequireApproval, Reason: "destructive command", Rule: "bash.require"},
	}}
	tools := &fakeTools{}
	trees := &fakeTrees{tree: TreeState{HeadSHA: "head-1", TreeSHA: "tree-1", Branch: "main"}}
	checkpoints := &fakeCheckpoints{}
	approvals := &fakeApprovals{
		batch: ApprovalBatchResult{BatchID: "batch-1", ApprovalIDs: map[string]string{"call_1": "appr-1"}},
		res: []ApprovalResolution{{
			ApprovalID: "appr-1",
			ToolCallID: "call_1",
			Approved:   true,
		}},
	}
	cfg := baseConfig(t, hist, llm, sink, lease, policy, tools)
	cfg.Trees = trees
	cfg.Checkpoints = checkpoints
	cfg.Approvals = approvals
	control := &fakeControl{}
	cfg.Control = control
	cfg.Compaction = CompactionOptions{MaxMessages: 100, KeepMessages: 50}
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	res, err := eng.RunTurn(context.Background(), TurnInput{Message: TextMessage(RoleUser, "go")})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Text != "done" || res.Rounds != 2 {
		t.Fatalf("result = %+v", res)
	}
	if len(checkpoints.requests) != 1 {
		t.Fatalf("checkpoints = %d, want 1", len(checkpoints.requests))
	}
	if cp := checkpoints.requests[0]; !cp.IsSafetySnapshot || cp.Tree.TreeSHA != "tree-1" {
		t.Fatalf("unexpected checkpoint request: %+v", cp)
	}
	if len(approvals.batches) != 1 {
		t.Fatalf("approval batches = %d, want 1", len(approvals.batches))
	}
	batch := approvals.batches[0]
	if batch.CheckpointID != "cp-1" || batch.ExpectedTreeSHA != "tree-1" || batch.ExpectedFencingToken != 1 {
		t.Fatalf("unexpected approval batch: %+v", batch)
	}
	if len(batch.Items) != 1 || batch.Items[0].ToolCallID != "call_1" {
		t.Fatalf("unexpected approval items: %+v", batch.Items)
	}
	if lease.releaseCalls != 1 || lease.acquireCalls != 1 {
		t.Fatalf("lease release/acquire = %d/%d, want 1/1", lease.releaseCalls, lease.acquireCalls)
	}
	if lease.FencingToken() != 2 {
		t.Fatalf("fencing token = %d, want 2", lease.FencingToken())
	}
	if len(tools.calls) != 1 || !tools.calls[0].Approved {
		t.Fatalf("approved tool calls = %+v", tools.calls)
	}

	finish, err := eng.Finish(context.Background(), "completed", "ok")
	if err != nil {
		t.Fatalf("Finish: %v", err)
	}
	if !finish.Transitioned {
		t.Fatal("finish did not transition")
	}
	if len(eng.cfg.Control.(*fakeControl).reqs) != 1 {
		t.Fatal("finish request missing")
	}
	fr := eng.cfg.Control.(*fakeControl).reqs[0]
	if fr.ExpectedFencingToken == nil || *fr.ExpectedFencingToken != 2 {
		t.Fatalf("finish expected token = %v, want 2", fr.ExpectedFencingToken)
	}
}
