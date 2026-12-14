package runtime

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/protocol"
)

func resumeHistory(blocks ...Block) (*fakeHistory, uuid.UUID, uuid.UUID) {
	userID := uuid.MustParse("10101010-1010-4010-8010-101010101010")
	assistantID := uuid.MustParse("20202020-2020-4020-8020-202020202020")
	hist := &fakeHistory{snap: &SessionSnapshot{
		HeadMessageID: assistantID,
		Messages: []HistoryMessage{
			userHistory(userID, uuid.Nil, "run the tool"),
			assistantHistory(assistantID, userID, blocks...),
		},
	}}
	return hist, userID, assistantID
}

func toolUseBlock(blockID, callID, name, args string) Block {
	return Block{
		Type:          protocol.BlockTypeToolUse,
		BlockID:       blockID,
		ToolCallID:    callID,
		ToolName:      name,
		ArgumentsJSON: args,
	}
}

func approvalRecord(batchID, approvalID, blockID, status string, created time.Time) ApprovalRecord {
	return ApprovalRecord{
		ApprovalID:            approvalID,
		BatchID:               batchID,
		MessageBlockID:        blockID,
		ToolName:              "write_file",
		ArgumentsSnapshotJSON: `{"path":"x.txt","content":"y"}`,
		Status:                status,
		CheckpointID:          "cp-1",
		ExpectedTreeSHA:       "tree-1",
		ExpectedFencingToken:  1,
		CreatedAt:             created,
	}
}

func TestRunTurn_ResumesPendingApprovalAfterRestart(t *testing.T) {
	now := time.Now().UTC()
	assistantID := uuid.MustParse("20202020-2020-4020-8020-202020202020")
	finalID := uuid.MustParse("30303030-3030-4030-8030-303030303030")
	hist, _, _ := resumeHistory(toolUseBlock("block-1", "call_1", "write_file", `{"path":"x.txt","content":"y"}`))
	llm := &fakeLLM{scripts: [][]StreamEvent{{
		textEvent(finalID, 0, "resumed"),
		completedEvent(finalID),
	}}}
	sink := &fakeSink{}
	lease := &fakeLease{token: 2, held: true} // restarted process acquired epoch 2 (> approval epoch 1)
	policy := &fakePolicy{}
	tools := &fakeTools{}
	trees := &fakeTrees{tree: TreeState{TreeSHA: "tree-1"}}
	checkpoints := &fakeCheckpoints{}
	approvals := &fakeApprovals{
		records: []ApprovalRecord{approvalRecord("batch-1", "appr-1", "block-1", ApprovalStatusPending, now)},
		res: []ApprovalResolution{{
			ApprovalID:     "appr-1",
			MessageBlockID: "block-1",
			Approved:       true,
		}},
	}
	cfg := baseConfig(t, hist, llm, sink, lease, policy, tools)
	cfg.Trees = trees
	cfg.Checkpoints = checkpoints
	cfg.Approvals = approvals
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	res, err := eng.RunTurn(context.Background(), TurnInput{})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res == nil || res.Text != "resumed" || res.State != StateDone {
		t.Fatalf("result = %+v", res)
	}
	if res.Rounds != 2 {
		t.Fatalf("rounds = %d, want 2 (approval round + final)", res.Rounds)
	}
	if approvals.waitBatch != "batch-1" {
		t.Fatalf("waited batch = %q, want batch-1", approvals.waitBatch)
	}
	if lease.releaseCalls != 1 || lease.acquireCalls != 1 || lease.FencingToken() != 3 {
		t.Fatalf("lease release/acquire/token = %d/%d/%d, want 1/1/3",
			lease.releaseCalls, lease.acquireCalls, lease.FencingToken())
	}
	if len(tools.calls) != 1 || !tools.calls[0].Approved || tools.calls[0].ApprovalID != "appr-1" {
		t.Fatalf("tool calls = %+v, want exactly one approved appr-1 call", tools.calls)
	}
	if len(checkpoints.verifyReq) != 1 || checkpoints.verifyReq[0].id != "cp-1" || checkpoints.verifyReq[0].tree != "tree-1" {
		t.Fatalf("checkpoint verification = %+v", checkpoints.verifyReq)
	}

	var sawResult, sawFinal bool
	for _, b := range sink.all() {
		if b.BlockType == protocol.BlockTypeToolResult && b.ToolCallID == "call_1" && b.ParentMessageID == assistantID {
			if !strings.Contains(b.Content, "tool-ok:write_file") {
				t.Fatalf("tool result content = %q", b.Content)
			}
			sawResult = true
		}
		if b.BlockType == protocol.BlockTypeText && b.MessageID == finalID && b.Final && b.Content == "resumed" {
			sawFinal = true
		}
	}
	if !sawResult || !sawFinal {
		t.Fatalf("sink missing tool_result=%v final=%v: %+v", sawResult, sawFinal, sink.all())
	}
}

func TestRunTurn_ResumesAlreadyApprovedWithoutHoldingWaitLease(t *testing.T) {
	now := time.Now().UTC()
	finalID := uuid.MustParse("30303030-3030-4030-8030-303030303030")
	hist, _, _ := resumeHistory(toolUseBlock("block-1", "call_1", "write_file", `{"path":"x.txt","content":"y"}`))
	llm := &fakeLLM{scripts: [][]StreamEvent{{
		textEvent(finalID, 0, "done"),
		completedEvent(finalID),
	}}}
	lease := &fakeLease{token: 2, held: true}
	tools := &fakeTools{}
	modifiedRec := approvalRecord("batch-1", "appr-1", "block-1", ApprovalStatusModifiedApproved, now)
	modifiedRec.ModifiedArgumentsJSON = `{"path":"x.txt","content":"modified"}`
	approvals := &fakeApprovals{
		records: []ApprovalRecord{modifiedRec},
		res: []ApprovalResolution{{
			ApprovalID:            "appr-1",
			MessageBlockID:        "block-1",
			Approved:              true,
			Modified:              true,
			ModifiedArgumentsJSON: `{"path":"x.txt","content":"modified"}`,
		}},
	}
	cfg := baseConfig(t, hist, llm, &fakeSink{}, lease, &fakePolicy{}, tools)
	cfg.Trees = &fakeTrees{tree: TreeState{TreeSHA: "tree-1"}}
	cfg.Checkpoints = &fakeCheckpoints{}
	cfg.Approvals = approvals
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if _, err := eng.RunTurn(context.Background(), TurnInput{}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if lease.releaseCalls != 0 || lease.acquireCalls != 0 || lease.FencingToken() != 2 {
		t.Fatalf("already-resolved resume released/reacquired: %d/%d token=%d",
			lease.releaseCalls, lease.acquireCalls, lease.FencingToken())
	}
	if len(tools.calls) != 1 || tools.calls[0].ArgumentsJSON != `{"path":"x.txt","content":"modified"}` {
		t.Fatalf("modified tool call = %+v", tools.calls)
	}
}

func TestRunTurn_RejectedApprovalAfterRestartDoesNotExecute(t *testing.T) {
	now := time.Now().UTC()
	finalID := uuid.MustParse("30303030-3030-4030-8030-303030303030")
	hist, _, _ := resumeHistory(toolUseBlock("block-1", "call_1", "write_file", `{"path":"x.txt","content":"y"}`))
	llm := &fakeLLM{scripts: [][]StreamEvent{{
		textEvent(finalID, 0, "declined"),
		completedEvent(finalID),
	}}}
	sink := &fakeSink{}
	tools := &fakeTools{}
	rejectedRec := approvalRecord("batch-1", "appr-1", "block-1", ApprovalStatusRejected, now)
	rejectedRec.DecisionNote = "too risky"
	approvals := &fakeApprovals{
		records: []ApprovalRecord{rejectedRec},
		res: []ApprovalResolution{{
			ApprovalID:     "appr-1",
			MessageBlockID: "block-1",
			Rejected:       true,
			Note:           "too risky",
		}},
	}
	cfg := baseConfig(t, hist, llm, sink, &fakeLease{token: 2, held: true}, &fakePolicy{}, tools)
	cfg.Trees = &fakeTrees{tree: TreeState{TreeSHA: "tree-1"}}
	cfg.Checkpoints = &fakeCheckpoints{}
	cfg.Approvals = approvals
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	res, err := eng.RunTurn(context.Background(), TurnInput{})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Text != "declined" {
		t.Fatalf("final text = %q", res.Text)
	}
	if len(tools.calls) != 0 {
		t.Fatalf("rejected tool executed: %+v", tools.calls)
	}
	var sawRejected bool
	for _, b := range sink.all() {
		if b.BlockType == protocol.BlockTypeToolResult && b.ToolCallID == "call_1" &&
			strings.Contains(b.Content, "rejected by user: too risky") {
			sawRejected = true
		}
	}
	if !sawRejected {
		t.Fatalf("missing rejected tool_result: %+v", sink.all())
	}
}

func TestRunTurn_ExpiredApprovalAfterRestartDoesNotExecute(t *testing.T) {
	now := time.Now().UTC()
	finalID := uuid.MustParse("30303030-3030-4030-8030-303030303030")
	hist, _, _ := resumeHistory(toolUseBlock("block-1", "call_1", "write_file", `{"path":"x.txt","content":"y"}`))
	llm := &fakeLLM{scripts: [][]StreamEvent{{
		textEvent(finalID, 0, "expired"),
		completedEvent(finalID),
	}}}
	sink := &fakeSink{}
	tools := &fakeTools{}
	approvals := &fakeApprovals{
		records: []ApprovalRecord{approvalRecord("batch-1", "appr-1", "block-1", ApprovalStatusExpired, now)},
		res: []ApprovalResolution{{
			ApprovalID:     "appr-1",
			MessageBlockID: "block-1",
			Rejected:       true,
			Note:           "approval expired before a decision was made",
		}},
	}
	cfg := baseConfig(t, hist, llm, sink, &fakeLease{token: 2, held: true}, &fakePolicy{}, tools)
	cfg.Trees = &fakeTrees{tree: TreeState{TreeSHA: "tree-1"}}
	cfg.Checkpoints = &fakeCheckpoints{}
	cfg.Approvals = approvals
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if _, err := eng.RunTurn(context.Background(), TurnInput{}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if len(tools.calls) != 0 {
		t.Fatalf("expired approval executed: %+v", tools.calls)
	}
	var sawExpired bool
	for _, b := range sink.all() {
		if b.BlockType == protocol.BlockTypeToolResult && strings.Contains(b.Content, "approval expired") {
			sawExpired = true
		}
	}
	if !sawExpired {
		t.Fatalf("missing expired tool_result: %+v", sink.all())
	}
}

func TestRunTurn_ResumeRefusesChangedTreeAndFailedCheckpoint(t *testing.T) {
	for _, tc := range []struct {
		name       string
		tree       string
		verifyErr  error
		wantResult string
	}{
		{name: "tree changed", tree: "tree-2", wantResult: "worktree changed while waiting for approval"},
		{name: "checkpoint missing", tree: "tree-1", verifyErr: errString("checkpoint cp-1 not found"), wantResult: "approval checkpoint verification failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().UTC()
			finalID := uuid.MustParse("30303030-3030-4030-8030-303030303030")
			hist, _, _ := resumeHistory(toolUseBlock("block-1", "call_1", "write_file", `{"path":"x.txt","content":"y"}`))
			llm := &fakeLLM{scripts: [][]StreamEvent{{
				textEvent(finalID, 0, "not executed"),
				completedEvent(finalID),
			}}}
			sink := &fakeSink{}
			tools := &fakeTools{}
			checkpoints := &fakeCheckpoints{verifyErr: tc.verifyErr}
			approvals := &fakeApprovals{
				records: []ApprovalRecord{approvalRecord("batch-1", "appr-1", "block-1", ApprovalStatusApproved, now)},
				res: []ApprovalResolution{{
					ApprovalID:     "appr-1",
					MessageBlockID: "block-1",
					Approved:       true,
				}},
			}
			cfg := baseConfig(t, hist, llm, sink, &fakeLease{token: 2, held: true}, &fakePolicy{}, tools)
			cfg.Trees = &fakeTrees{tree: TreeState{TreeSHA: tc.tree}}
			cfg.Checkpoints = checkpoints
			cfg.Approvals = approvals
			eng, err := NewEngine(cfg)
			if err != nil {
				t.Fatalf("NewEngine: %v", err)
			}
			if _, err := eng.RunTurn(context.Background(), TurnInput{}); err != nil {
				t.Fatalf("RunTurn: %v", err)
			}
			if len(tools.calls) != 0 {
				t.Fatalf("unsafe tool executed after verification failure: %+v", tools.calls)
			}
			var sawReason bool
			for _, b := range sink.all() {
				if b.BlockType == protocol.BlockTypeToolResult && strings.Contains(b.Content, tc.wantResult) {
					sawReason = true
				}
			}
			if !sawReason {
				t.Fatalf("missing failure reason %q in sink: %+v", tc.wantResult, sink.all())
			}
		})
	}
}

func TestRunTurn_ResumeDoesNotExecuteSiblingDanglingTools(t *testing.T) {
	now := time.Now().UTC()
	finalID := uuid.MustParse("30303030-3030-4030-8030-303030303030")
	hist, _, _ := resumeHistory(
		toolUseBlock("block-1", "call_1", "write_file", `{"path":"x.txt","content":"y"}`),
		toolUseBlock("block-2", "call_2", "bash", `{"command":"echo sibling"}`),
	)
	llm := &fakeLLM{scripts: [][]StreamEvent{{
		textEvent(finalID, 0, "done"),
		completedEvent(finalID),
	}}}
	sink := &fakeSink{}
	tools := &fakeTools{}
	approvals := &fakeApprovals{
		records: []ApprovalRecord{approvalRecord("batch-1", "appr-1", "block-1", ApprovalStatusApproved, now)},
		res: []ApprovalResolution{{
			ApprovalID:     "appr-1",
			MessageBlockID: "block-1",
			Approved:       true,
		}},
	}
	cfg := baseConfig(t, hist, llm, sink, &fakeLease{token: 2, held: true}, &fakePolicy{}, tools)
	cfg.Trees = &fakeTrees{tree: TreeState{TreeSHA: "tree-1"}}
	cfg.Checkpoints = &fakeCheckpoints{}
	cfg.Approvals = approvals
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if _, err := eng.RunTurn(context.Background(), TurnInput{}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if len(tools.calls) != 1 || tools.calls[0].ToolCallID != "call_1" {
		t.Fatalf("tool calls = %+v, want only approved call_1", tools.calls)
	}
	var sawSibling bool
	for _, b := range sink.all() {
		if b.BlockType == protocol.BlockTypeToolResult && b.ToolCallID == "call_2" &&
			strings.Contains(b.Content, "not re-executed") {
			sawSibling = true
		}
	}
	if !sawSibling {
		t.Fatalf("missing sibling non-execution result: %+v", sink.all())
	}
}

type errString string

func (e errString) Error() string { return string(e) }
