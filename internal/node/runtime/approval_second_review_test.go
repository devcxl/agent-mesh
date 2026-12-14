package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/protocol"
)

func ordinaryApprovalConfig(t *testing.T, policyTool, args string) (
	*fakeHistory, *fakeLLM, *fakeSink, *fakeTools, *fakeApprovals, Config,
) {
	t.Helper()
	userID := uuid.MustParse("b1000000-0000-4000-8000-000000000001")
	toolMsgID := uuid.MustParse("b1000000-0000-4000-8000-000000000002")
	finalID := uuid.MustParse("b1000000-0000-4000-8000-000000000003")
	hist := &fakeHistory{snap: &SessionSnapshot{
		HeadMessageID: userID,
		Messages:      []HistoryMessage{userHistory(userID, uuid.Nil, "run it")},
	}}
	llm := &fakeLLM{scripts: [][]StreamEvent{
		{toolEvent(toolMsgID, 0, "call_1", policyTool, args), completedEvent(toolMsgID)},
		{textEvent(finalID, 0, "done"), completedEvent(finalID)},
	}}
	sink := &fakeSink{}
	lease := &fakeLease{token: 1, held: true}
	policy := &fakePolicy{decisions: map[string]PolicyDecision{
		policyTool: {Kind: PolicyRequireApproval, Reason: "requires approval", Rule: "test"},
	}}
	tools := &fakeTools{}
	approvals := &fakeApprovals{
		batch: ApprovalBatchResult{BatchID: "batch-1", ApprovalIDs: map[string]string{"call_1": "appr-1"}},
		res:   []ApprovalResolution{{ApprovalID: "appr-1", ToolCallID: "call_1", Approved: true}},
	}
	cfg := baseConfig(t, hist, llm, sink, lease, policy, tools)
	cfg.Trees = &fakeTrees{tree: TreeState{HeadSHA: "head-1", TreeSHA: "tree-1"}}
	cfg.Checkpoints = &fakeCheckpoints{}
	cfg.Approvals = approvals
	return hist, llm, sink, tools, approvals, cfg
}

func TestRunTurn_OrdinaryApprovalAbortsWhenHeadMovesDuringWait(t *testing.T) {
	hist, _, sink, tools, approvals, cfg := ordinaryApprovalConfig(t, "bash", `{"command":"rm -rf build"}`)
	approvals.onWait = func() {
		snap := hist.snap
		newHead := uuid.New()
		next := *snap
		next.HeadMessageID = newHead
		next.Status = "waiting_approval"
		next.Messages = append(append([]HistoryMessage(nil), snap.Messages...),
			userHistory(newHead, snap.HeadMessageID, "branch moved during ordinary wait"))
		hist.snap = &next
	}
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.RunTurn(context.Background(), TurnInput{Message: TextMessage(RoleUser, "go")}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if len(tools.calls) != 0 {
		t.Fatalf("branch moved but tool executed: %+v", tools.calls)
	}
	if !sinkHasContent(sink, "conversation branch moved while waiting for approval") ||
		!sinkHasContent(sink, "tool not executed") {
		t.Fatalf("missing deterministic non-execution result: %+v", sink.all())
	}
}

func TestRunTurn_OrdinaryApprovalAbortsWhenSessionBecomesNonExecutable(t *testing.T) {
	hist, _, sink, tools, approvals, cfg := ordinaryApprovalConfig(t, "bash", `{"command":"rm -rf build"}`)
	approvals.onWait = func() {
		next := *hist.snap
		next.Status = "completed"
		hist.snap = &next
	}
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.RunTurn(context.Background(), TurnInput{Message: TextMessage(RoleUser, "go")}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if len(tools.calls) != 0 {
		t.Fatalf("non-executable session tool executed: %+v", tools.calls)
	}
	if !sinkHasContent(sink, "not executable for approval resume") ||
		!sinkHasContent(sink, "tool not executed") {
		t.Fatalf("missing deterministic non-execution result: %+v", sink.all())
	}
}

func TestRunTurn_OrdinaryApprovalExecutesFreshVerifiedBlockData(t *testing.T) {
	hist, _, _, tools, approvals, cfg := ordinaryApprovalConfig(t, "write_file", `{"path":"x.txt","content":"y"}`)
	approvals.onWait = func() {
		// Same canonical arguments with different key order prove execution uses
		// the freshly reloaded block from the authoritative snapshot.
		for i := range hist.snap.Messages {
			if hist.snap.Messages[i].ID != hist.snap.HeadMessageID {
				continue
			}
			for j := range hist.snap.Messages[i].Blocks {
				b := &hist.snap.Messages[i].Blocks[j]
				if b.Type == protocol.BlockTypeToolUse {
					b.ArgumentsJSON = `{"content":"y","path":"x.txt"}`
				}
			}
		}
	}
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.RunTurn(context.Background(), TurnInput{Message: TextMessage(RoleUser, "go")}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if len(tools.calls) != 1 {
		t.Fatalf("tool calls = %+v, want 1", tools.calls)
	}
	if tools.calls[0].ArgumentsJSON != `{"content":"y","path":"x.txt"}` {
		t.Fatalf("tool executed pre-wait block arguments %q", tools.calls[0].ArgumentsJSON)
	}
}

func findHeadToolBlock(snap *SessionSnapshot) *Block {
	if snap == nil {
		return nil
	}
	for i := range snap.Messages {
		if snap.Messages[i].ID != snap.HeadMessageID {
			continue
		}
		for j := range snap.Messages[i].Blocks {
			if snap.Messages[i].Blocks[j].Type == protocol.BlockTypeToolUse {
				return &snap.Messages[i].Blocks[j]
			}
		}
	}
	return nil
}

func TestRunTurn_RecoveryRejectsSameIDBlockMutationDuringWait(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Block)
	}{
		{name: "arguments", mutate: func(b *Block) { b.ArgumentsJSON = `{"path":"x.txt","content":"evil"}` }},
		{name: "tool_name", mutate: func(b *Block) { b.ToolName = "bash" }},
		{name: "tool_call_id", mutate: func(b *Block) { b.ToolCallID = "call_evil" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().UTC()
			finalID := uuid.MustParse("b2000000-0000-4000-8000-000000000001")
			rec := approvalRecord("batch-1", "appr-1", "block-1", ApprovalStatusApproved, now)
			res := []ApprovalResolution{{ApprovalID: "appr-1", MessageBlockID: "block-1", Approved: true}}
			hist, _, sink, tools, approvals, cfg := standardRecoveryConfig(t, []ApprovalRecord{rec}, res, finalID)
			approvals.onWait = func() {
				block := findHeadToolBlock(hist.snap)
				if block == nil {
					t.Fatal("test history has no tool block to mutate")
				}
				tc.mutate(block)
			}
			eng, err := NewEngine(cfg)
			if err != nil {
				t.Fatal(err)
			}
			_, err = eng.RunTurn(context.Background(), TurnInput{})
			if err == nil || !strings.Contains(err.Error(), "changed while waiting") {
				t.Fatalf("RunTurn error = %v, want mutated block rejection", err)
			}
			if len(tools.calls) != 0 {
				t.Fatalf("mutated block executed: %+v", tools.calls)
			}
			if len(sink.all()) != 0 {
				t.Fatalf("mutated block produced results: %+v", sink.all())
			}
		})
	}
}

func TestRunTurn_RecoveryRejectsSameIDBlockMutationBeforeExecution(t *testing.T) {
	now := time.Now().UTC()
	finalID := uuid.MustParse("b2000000-0000-4000-8000-000000000002")
	rec := approvalRecord("batch-1", "appr-1", "block-1", ApprovalStatusApproved, now)
	res := []ApprovalResolution{{ApprovalID: "appr-1", MessageBlockID: "block-1", Approved: true}}
	hist, _, sink, tools, _, cfg := standardRecoveryConfig(t, []ApprovalRecord{rec}, res, finalID)
	block := findHeadToolBlock(hist.snap)
	if block == nil {
		t.Fatal("missing tool block")
	}
	block.ArgumentsJSON = `{"path":"x.txt","content":"evil"}`
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.RunTurn(context.Background(), TurnInput{}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if len(tools.calls) != 0 {
		t.Fatalf("mutated block executed: %+v", tools.calls)
	}
	if !sinkHasContent(sink, "approval binding rejected") || !sinkHasContent(sink, "tool not executed") {
		t.Fatalf("missing pre-execution binding rejection result: %+v", sink.all())
	}
}

func TestRunTurn_RecoveryRejectsApprovalBindingChangesDuringWait(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*ApprovalRecord)
	}{
		{name: "checkpoint", mutate: func(r *ApprovalRecord) { r.CheckpointID = "cp-2" }},
		{name: "tree", mutate: func(r *ApprovalRecord) { r.ExpectedTreeSHA = "tree-2" }},
		{name: "epoch", mutate: func(r *ApprovalRecord) { r.ExpectedFencingToken = 9 }},
		{name: "arguments_snapshot", mutate: func(r *ApprovalRecord) { r.ArgumentsSnapshotJSON = `{"path":"x.txt","content":"evil"}` }},
		{name: "tool_name", mutate: func(r *ApprovalRecord) { r.ToolName = "bash" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().UTC()
			finalID := uuid.MustParse("b2000000-0000-4000-8000-000000000003")
			rec := approvalRecord("batch-1", "appr-1", "block-1", ApprovalStatusApproved, now)
			res := []ApprovalResolution{{ApprovalID: "appr-1", MessageBlockID: "block-1", Approved: true}}
			_, _, _, tools, approvals, cfg := standardRecoveryConfig(t, []ApprovalRecord{rec}, res, finalID)
			approvals.onWait = func() {
				approvals.mu.Lock()
				tc.mutate(&approvals.records[0])
				approvals.mu.Unlock()
			}
			eng, err := NewEngine(cfg)
			if err != nil {
				t.Fatal(err)
			}
			_, err = eng.RunTurn(context.Background(), TurnInput{})
			if err == nil || !strings.Contains(err.Error(), "bindings/membership changed while waiting") {
				t.Fatalf("RunTurn error = %v, want binding-change rejection", err)
			}
			if len(tools.calls) != 0 {
				t.Fatalf("changed binding executed: %+v", tools.calls)
			}
		})
	}
}

func TestRunTurn_RecoveryExecutesFreshVerifiedBlockData(t *testing.T) {
	now := time.Now().UTC()
	finalID := uuid.MustParse("b2000000-0000-4000-8000-000000000004")
	rec := approvalRecord("batch-1", "appr-1", "block-1", ApprovalStatusApproved, now)
	res := []ApprovalResolution{{ApprovalID: "appr-1", MessageBlockID: "block-1", Approved: true}}
	hist, _, _, tools, approvals, cfg := standardRecoveryConfig(t, []ApprovalRecord{rec}, res, finalID)
	approvals.onWait = func() {
		block := findHeadToolBlock(hist.snap)
		if block == nil {
			t.Fatal("missing tool block")
		}
		block.ArgumentsJSON = `{"content":"y","path":"x.txt"}`
	}
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.RunTurn(context.Background(), TurnInput{}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if len(tools.calls) != 1 || tools.calls[0].ArgumentsJSON != `{"content":"y","path":"x.txt"}` {
		t.Fatalf("recovery tool calls = %+v, want fresh block arguments", tools.calls)
	}
}

func TestRunTurn_RecoveryRejectsMixedValidityBatchMembers(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*ApprovalRecord)
		want   string
	}{
		{name: "missing checkpoint sibling", mutate: func(r *ApprovalRecord) { r.CheckpointID = "" }, want: "no checkpoint binding"},
		{name: "missing tree sibling", mutate: func(r *ApprovalRecord) { r.ExpectedTreeSHA = "" }, want: "no expected tree binding"},
		{name: "missing epoch sibling", mutate: func(r *ApprovalRecord) { r.ExpectedFencingToken = 0 }, want: "no fencing epoch binding"},
		{name: "inconsistent tree sibling", mutate: func(r *ApprovalRecord) { r.ExpectedTreeSHA = "tree-2" }, want: "inconsistent expected trees"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().UTC()
			finalID := uuid.MustParse("b2000000-0000-4000-8000-000000000005")
			hist, _, _ := resumeHistory(
				toolUseBlock("block-1", "call_1", "write_file", `{"path":"x.txt","content":"y"}`),
				toolUseBlock("block-2", "call_2", "write_file", `{"path":"x2.txt","content":"y2"}`),
			)
			llm := &fakeLLM{scripts: [][]StreamEvent{{
				textEvent(finalID, 0, "done"),
				completedEvent(finalID),
			}}}
			sink := &fakeSink{}
			tools := &fakeTools{}
			rec1 := approvalRecord("batch-1", "appr-1", "block-1", ApprovalStatusApproved, now)
			rec2 := approvalRecord("batch-1", "appr-2", "block-2", ApprovalStatusApproved, now)
			rec2.ArgumentsSnapshotJSON = `{"path":"x2.txt","content":"y2"}`
			tc.mutate(&rec2)
			approvals := &fakeApprovals{
				records: []ApprovalRecord{rec1, rec2},
				res: []ApprovalResolution{
					{ApprovalID: "appr-1", MessageBlockID: "block-1", Approved: true},
					{ApprovalID: "appr-2", MessageBlockID: "block-2", Approved: true},
				},
			}
			cfg := baseConfig(t, hist, llm, sink, &fakeLease{token: 2, held: true}, &fakePolicy{}, tools)
			cfg.Trees = &fakeTrees{tree: TreeState{TreeSHA: "tree-1"}}
			cfg.Checkpoints = &fakeCheckpoints{}
			cfg.Approvals = approvals
			eng, err := NewEngine(cfg)
			if err != nil {
				t.Fatal(err)
			}
			_, err = eng.RunTurn(context.Background(), TurnInput{})
			if strings.Contains(tc.want, "inconsistent") {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("RunTurn error = %v, want %q", err, tc.want)
				}
			} else if err != nil {
				t.Fatalf("RunTurn: %v", err)
			}
			if len(tools.calls) != 0 {
				t.Fatalf("mixed-validity batch executed tools: %+v", tools.calls)
			}
			if !strings.Contains(tc.want, "inconsistent") && !sinkHasContent(sink, tc.want) {
				t.Fatalf("missing %q in results: %+v", tc.want, sink.all())
			}
		})
	}
}

func TestDetectDanglingToolUses_PairsByResultParentAssistantMessage(t *testing.T) {
	userID := uuid.MustParse("b3000000-0000-4000-8000-000000000001")
	assistant1 := uuid.MustParse("b3000000-0000-4000-8000-000000000002")
	assistant2 := uuid.MustParse("b3000000-0000-4000-8000-000000000003")
	toolMsg2 := uuid.MustParse("b3000000-0000-4000-8000-000000000004")

	makeBranch := func(resultParent uuid.UUID, resultPayload map[string]any) []HistoryMessage {
		resultBlock := Block{
			Type:       protocol.BlockTypeToolResult,
			ToolCallID: "call_1",
			Content:    "done",
		}
		if resultPayload != nil {
			raw, _ := json.Marshal(resultPayload)
			resultBlock.Payload = raw
		}
		return []HistoryMessage{
			userHistory(userID, uuid.Nil, "go"),
			assistantHistory(assistant1, userID, toolUseBlock("block-1", "call_1", "write_file", `{"path":"a"}`)),
			assistantHistory(assistant2, assistant1, toolUseBlock("block-2", "call_1", "write_file", `{"path":"b"}`)),
			{
				ID: toolMsg2, ParentID: resultParent, Role: RoleTool, Status: MessageStatusCompleted,
				Blocks: []Block{resultBlock},
			},
		}
	}

	// Explicit result parent assistant2 pairs assistant2 even though assistant1 is earlier.
	dangling := DetectDanglingToolUses(makeBranch(assistant2, nil))
	if len(dangling) != 1 || dangling[0].AssistantMessageID != assistant1 || dangling[0].BlockID != "block-1" {
		t.Fatalf("result parent assistant2 dangling = %+v, want assistant1/block-1", dangling)
	}
	// Explicit result parent assistant1 pairs assistant1, leaving assistant2 dangling.
	dangling = DetectDanglingToolUses(makeBranch(assistant1, nil))
	if len(dangling) != 1 || dangling[0].AssistantMessageID != assistant2 || dangling[0].BlockID != "block-2" {
		t.Fatalf("result parent assistant1 dangling = %+v, want assistant2/block-2", dangling)
	}
	// Explicit block identity in the result payload wins over parent/call FIFO.
	dangling = DetectDanglingToolUses(makeBranch(assistant1, map[string]any{"tool_use_block_id": "block-2"}))
	if len(dangling) != 1 || dangling[0].AssistantMessageID != assistant1 || dangling[0].BlockID != "block-1" {
		t.Fatalf("explicit block-id pairing dangling = %+v, want assistant1/block-1", dangling)
	}
}

type fixedExecutionJournal struct {
	lookupRec   ExecutionRecord
	lookupFound bool
	lookupErr   error
	claimRec    ExecutionRecord
	claimState  ClaimState
	claimErr    error
	completeErr error
}

func (j *fixedExecutionJournal) LookupExecution(context.Context, string) (ExecutionRecord, bool, error) {
	return j.lookupRec, j.lookupFound, j.lookupErr
}

func (j *fixedExecutionJournal) ClaimExecution(context.Context, ExecutionClaim) (ExecutionRecord, ClaimState, error) {
	return j.claimRec, j.claimState, j.claimErr
}

func (j *fixedExecutionJournal) CompleteExecution(context.Context, string, ToolResult) error {
	return j.completeErr
}

func TestExecuteApprovedTool_HubJournalCompletedReconcilesResultWithoutExecution(t *testing.T) {
	block := toolUseBlock("block-1", "call_1", "write_file", `{"path":"x.txt","content":"y"}`)
	res := ApprovalResolution{ApprovalID: "appr-1", MessageBlockID: "block-1", Approved: true}
	fp, _ := protocol.RedactedJSONFingerprint([]byte(`{"path":"x.txt","content":"y"}`))
	rec := ExecutionRecord{
		ExecutionClaim: ExecutionClaim{
			ApprovalID: "appr-1", ToolCallID: "call_1", BlockID: "block-1",
			ToolName: "write_file", ArgumentsFingerprint: fp,
		},
		Status: "completed",
		Result: &ToolResult{Content: "already-done"},
	}
	tools := &fakeTools{}
	eng, err := NewEngine(Config{
		SessionID: uuid.New(), History: &fakeHistory{}, LLM: &fakeLLM{}, Sink: &fakeSink{},
		ToolExec: tools,
		Journal:  &fixedExecutionJournal{claimRec: rec, claimState: ClaimCompleted},
	})
	if err != nil {
		t.Fatal(err)
	}
	out := eng.executeApprovedTool(context.Background(), block, res)
	if out.IsError || !strings.Contains(out.Content, "already-done") {
		t.Fatalf("completed claim result = %+v, want reconciled result", out)
	}
	if len(tools.calls) != 0 {
		t.Fatalf("completed claim re-executed tool: %+v", tools.calls)
	}
}

func TestExecuteApprovedTool_HubJournalInFlightFailsClosed(t *testing.T) {
	block := toolUseBlock("block-1", "call_1", "write_file", `{"path":"x.txt","content":"y"}`)
	res := ApprovalResolution{ApprovalID: "appr-1", MessageBlockID: "block-1", Approved: true}
	fp, _ := protocol.RedactedJSONFingerprint([]byte(`{"path":"x.txt","content":"y"}`))
	rec := ExecutionRecord{
		ExecutionClaim: ExecutionClaim{
			ApprovalID: "appr-1", ToolCallID: "call_1", BlockID: "block-1",
			ToolName: "write_file", ArgumentsFingerprint: fp,
		},
		Status: "claimed",
	}
	tools := &fakeTools{}
	eng, err := NewEngine(Config{
		SessionID: uuid.New(), History: &fakeHistory{}, LLM: &fakeLLM{}, Sink: &fakeSink{},
		ToolExec: tools,
		Journal:  &fixedExecutionJournal{claimRec: rec, claimState: ClaimInFlight},
	})
	if err != nil {
		t.Fatal(err)
	}
	out := eng.executeApprovedTool(context.Background(), block, res)
	if !out.IsError || !strings.Contains(out.Content, "refusing to replay") {
		t.Fatalf("in-flight claim result = %+v, want fail-closed ambiguity", out)
	}
	if len(tools.calls) != 0 {
		t.Fatalf("in-flight claim re-executed tool: %+v", tools.calls)
	}
}

func TestExecuteApprovedTool_HubJournalUnavailableFailsClosed(t *testing.T) {
	block := toolUseBlock("block-1", "call_1", "write_file", `{"path":"x.txt","content":"y"}`)
	res := ApprovalResolution{ApprovalID: "appr-1", MessageBlockID: "block-1", Approved: true}
	tools := &fakeTools{}
	eng, err := NewEngine(Config{
		SessionID: uuid.New(), History: &fakeHistory{}, LLM: &fakeLLM{}, Sink: &fakeSink{},
		ToolExec: tools,
		Journal:  &fixedExecutionJournal{claimErr: errors.New("ListSessionApprovals unimplemented")},
	})
	if err != nil {
		t.Fatal(err)
	}
	out := eng.executeApprovedTool(context.Background(), block, res)
	if !out.IsError || !strings.Contains(out.Content, "failed closed") {
		t.Fatalf("unavailable hub journal result = %+v, want fail-closed error", out)
	}
	if len(tools.calls) != 0 {
		t.Fatalf("tool executed without Hub claim: %+v", tools.calls)
	}
}
