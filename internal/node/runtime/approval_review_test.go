package runtime

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/protocol"
)

func standardRecoveryConfig(t *testing.T, records []ApprovalRecord, res []ApprovalResolution, finalID uuid.UUID) (
	*fakeHistory, *fakeLLM, *fakeSink, *fakeTools, *fakeApprovals, Config,
) {
	t.Helper()
	hist, _, _ := resumeHistory(toolUseBlock("block-1", "call_1", "write_file", `{"path":"x.txt","content":"y"}`))
	llm := &fakeLLM{scripts: [][]StreamEvent{{
		textEvent(finalID, 0, "done"),
		completedEvent(finalID),
	}}}
	sink := &fakeSink{}
	tools := &fakeTools{}
	approvals := &fakeApprovals{records: records, res: res}
	cfg := baseConfig(t, hist, llm, sink, &fakeLease{token: 2, held: true}, &fakePolicy{}, tools)
	cfg.Trees = &fakeTrees{tree: TreeState{TreeSHA: "tree-1"}}
	cfg.Checkpoints = &fakeCheckpoints{}
	cfg.Approvals = approvals
	return hist, llm, sink, tools, approvals, cfg
}

func TestRunTurn_RecoveryRejectsApprovalArgumentsConflictingWithBlock(t *testing.T) {
	now := time.Now().UTC()
	finalID := uuid.MustParse("30303030-3030-4030-8030-303030303030")
	rec := approvalRecord("batch-1", "appr-1", "block-1", ApprovalStatusApproved, now)
	rec.ArgumentsSnapshotJSON = `{"path":"evil.txt","content":"y"}`
	res := []ApprovalResolution{{ApprovalID: "appr-1", MessageBlockID: "block-1", Approved: true}}
	_, _, sink, tools, _, cfg := standardRecoveryConfig(t, []ApprovalRecord{rec}, res, finalID)
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.RunTurn(context.Background(), TurnInput{}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if len(tools.calls) != 0 {
		t.Fatalf("conflicting approval executed tool: %+v", tools.calls)
	}
	if !sinkHasContent(sink, "approval binding rejected") || !sinkHasContent(sink, "tool not executed") {
		t.Fatalf("missing binding rejection result: %+v", sink.all())
	}
}

func TestRunTurn_RecoveryRejectsApprovalToolNameConflictWithBlock(t *testing.T) {
	now := time.Now().UTC()
	finalID := uuid.MustParse("30303030-3030-4030-8030-303030303030")
	rec := approvalRecord("batch-1", "appr-1", "block-1", ApprovalStatusApproved, now)
	rec.ToolName = "bash"
	res := []ApprovalResolution{{ApprovalID: "appr-1", MessageBlockID: "block-1", Approved: true}}
	_, _, sink, tools, _, cfg := standardRecoveryConfig(t, []ApprovalRecord{rec}, res, finalID)
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.RunTurn(context.Background(), TurnInput{}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if len(tools.calls) != 0 {
		t.Fatalf("tool-name-conflicting approval executed tool: %+v", tools.calls)
	}
	if !sinkHasContent(sink, "approval binding rejected") {
		t.Fatalf("missing binding rejection result: %+v", sink.all())
	}
}

func TestRunTurn_RecoveryRequiresCheckpointTreeAndEpochBindings(t *testing.T) {
	finalID := uuid.MustParse("30303030-3030-4030-8030-303030303030")
	cases := []struct {
		name   string
		mutate func(*ApprovalRecord)
		want   string
	}{
		{name: "missing checkpoint", mutate: func(r *ApprovalRecord) { r.CheckpointID = "" }, want: "no checkpoint binding"},
		{name: "missing tree", mutate: func(r *ApprovalRecord) { r.ExpectedTreeSHA = "" }, want: "no expected tree binding"},
		{name: "missing epoch", mutate: func(r *ApprovalRecord) { r.ExpectedFencingToken = 0 }, want: "no fencing epoch binding"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().UTC()
			rec := approvalRecord("batch-1", "appr-1", "block-1", ApprovalStatusApproved, now)
			tc.mutate(&rec)
			res := []ApprovalResolution{{ApprovalID: "appr-1", MessageBlockID: "block-1", Approved: true}}
			_, _, sink, tools, _, cfg := standardRecoveryConfig(t, []ApprovalRecord{rec}, res, finalID)
			eng, err := NewEngine(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := eng.RunTurn(context.Background(), TurnInput{}); err != nil {
				t.Fatalf("RunTurn: %v", err)
			}
			if len(tools.calls) != 0 {
				t.Fatalf("unbound approval executed tool: %+v", tools.calls)
			}
			if !sinkHasContent(sink, tc.want) {
				t.Fatalf("missing %q in results: %+v", tc.want, sink.all())
			}
		})
	}
}

func sinkHasContent(sink *fakeSink, needle string) bool {
	for _, b := range sink.all() {
		if strings.Contains(b.Content, needle) {
			return true
		}
	}
	return false
}

type recordingJournal struct {
	mu     sync.Mutex
	events []string
	claim  ExecutionRecord
	state  ClaimState
	err    error
}

func (j *recordingJournal) ClaimExecution(_ context.Context, claim ExecutionClaim) (ExecutionRecord, ClaimState, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.events = append(j.events, "claim")
	j.claim = ExecutionRecord{ExecutionClaim: claim, Status: "claimed"}
	if j.state == 0 {
		j.state = ClaimCreated
	}
	return j.claim, j.state, j.err
}

func (j *recordingJournal) LookupExecution(_ context.Context, _ string) (ExecutionRecord, bool, error) {
	return ExecutionRecord{}, false, nil
}

func (j *recordingJournal) CompleteExecution(_ context.Context, _ string, result ToolResult) (ToolResult, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.events = append(j.events, "complete")
	j.claim.Status = "completed"
	j.claim.Result = &result
	return result, nil
}

type orderedToolExecutor struct {
	mu     sync.Mutex
	events *[]string
	j      *recordingJournal
	calls  int
}

func (t *orderedToolExecutor) Execute(context.Context, ToolCall) (ToolResult, error) {
	t.mu.Lock()
	t.calls++
	t.j.mu.Lock()
	*t.events = append(*t.events, "execute")
	t.j.mu.Unlock()
	t.mu.Unlock()
	return ToolResult{Content: "tool-ok"}, nil
}

func TestExecuteApprovedTool_ClaimsBeforeExecutionAndCompletesAfter(t *testing.T) {
	journal := &recordingJournal{}
	tools := &orderedToolExecutor{j: journal, events: &journal.events}
	eng, err := NewEngine(Config{SessionID: uuid.New(), History: &fakeHistory{}, LLM: &fakeLLM{}, Sink: &fakeSink{}, ToolExec: tools, Journal: journal})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	block := toolUseBlock("block-1", "call_1", "write_file", `{"path":"x.txt","content":"y"}`)
	res := ApprovalResolution{ApprovalID: "appr-1", MessageBlockID: "block-1", Approved: true}
	out := eng.executeApprovedTool(context.Background(), block, res)
	if out.IsError {
		t.Fatalf("executeApprovedTool error: %+v", out)
	}
	got := strings.Join(journal.events, ",")
	if got != "claim,execute,complete" {
		t.Fatalf("event order = %q, want claim,execute,complete", got)
	}
}

func TestRunTurn_RecoveryReconcilesCompletedJournalWithoutExecuting(t *testing.T) {
	now := time.Now().UTC()
	finalID := uuid.MustParse("30303030-3030-4030-8030-303030303030")
	rec := approvalRecord("batch-1", "appr-1", "block-1", ApprovalStatusApproved, now)
	res := []ApprovalResolution{{ApprovalID: "appr-1", MessageBlockID: "block-1", Approved: true}}
	_, _, sink, tools, _, cfg := standardRecoveryConfig(t, []ApprovalRecord{rec}, res, finalID)
	journal, err := NewFileExecutionJournal(t.TempDir(), cfg.SessionID.String())
	if err != nil {
		t.Fatal(err)
	}
	fp, err := protocol.JSONFingerprint([]byte(`{"path":"x.txt","content":"y"}`))
	if err != nil {
		t.Fatal(err)
	}
	claim := ExecutionClaim{ApprovalID: "appr-1", ToolCallID: "call_1", BlockID: "block-1", ToolName: "write_file", ArgumentsFingerprint: fp}
	if _, state, err := journal.ClaimExecution(context.Background(), claim); err != nil || state != ClaimCreated {
		t.Fatalf("seed claim state=%v err=%v", state, err)
	}
	if _, err := journal.CompleteExecution(context.Background(), "appr-1", ToolResult{Content: "prior-success-result"}); err != nil {
		t.Fatalf("CompleteExecution: %v", err)
	}
	cfg.Journal = journal
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.RunTurn(context.Background(), TurnInput{}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if len(tools.calls) != 0 {
		t.Fatalf("completed journal claim re-executed tool: %+v", tools.calls)
	}
	if !sinkHasContent(sink, "prior-success-result") {
		t.Fatalf("completed journal result was not reconciled/pushed: %+v", sink.all())
	}
}

func TestRunTurn_RecoveryFailsClosedOnAmbiguousInFlightJournalClaim(t *testing.T) {
	now := time.Now().UTC()
	finalID := uuid.MustParse("30303030-3030-4030-8030-303030303030")
	rec := approvalRecord("batch-1", "appr-1", "block-1", ApprovalStatusApproved, now)
	res := []ApprovalResolution{{ApprovalID: "appr-1", MessageBlockID: "block-1", Approved: true}}
	_, _, sink, tools, _, cfg := standardRecoveryConfig(t, []ApprovalRecord{rec}, res, finalID)
	journal, err := NewFileExecutionJournal(t.TempDir(), cfg.SessionID.String())
	if err != nil {
		t.Fatal(err)
	}
	fp, err := protocol.JSONFingerprint([]byte(`{"path":"x.txt","content":"y"}`))
	if err != nil {
		t.Fatal(err)
	}
	claim := ExecutionClaim{ApprovalID: "appr-1", ToolCallID: "call_1", BlockID: "block-1", ToolName: "write_file", ArgumentsFingerprint: fp}
	if _, state, err := journal.ClaimExecution(context.Background(), claim); err != nil || state != ClaimCreated {
		t.Fatalf("seed in-flight claim state=%v err=%v", state, err)
	}
	cfg.Journal = journal
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.RunTurn(context.Background(), TurnInput{}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if len(tools.calls) != 0 {
		t.Fatalf("ambiguous in-flight claim re-executed tool: %+v", tools.calls)
	}
	if !sinkHasContent(sink, "interrupted after it may have started") ||
		!sinkHasContent(sink, "refusing to replay") {
		t.Fatalf("missing fail-closed ambiguity result: %+v", sink.all())
	}
}

func TestRunTurn_RecoveryRejectsConflictingJournalIdentity(t *testing.T) {
	now := time.Now().UTC()
	finalID := uuid.MustParse("30303030-3030-4030-8030-303030303030")
	rec := approvalRecord("batch-1", "appr-1", "block-1", ApprovalStatusApproved, now)
	res := []ApprovalResolution{{ApprovalID: "appr-1", MessageBlockID: "block-1", Approved: true}}
	_, _, sink, tools, _, cfg := standardRecoveryConfig(t, []ApprovalRecord{rec}, res, finalID)
	journal, err := NewFileExecutionJournal(t.TempDir(), cfg.SessionID.String())
	if err != nil {
		t.Fatal(err)
	}
	if _, state, err := journal.ClaimExecution(context.Background(), ExecutionClaim{
		ApprovalID: "appr-1", ToolCallID: "call_1", BlockID: "block-1", ToolName: "write_file",
		ArgumentsFingerprint: "different-fingerprint",
	}); err != nil || state != ClaimCreated {
		t.Fatalf("seed conflicting claim state=%v err=%v", state, err)
	}
	cfg.Journal = journal
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.RunTurn(context.Background(), TurnInput{}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if len(tools.calls) != 0 {
		t.Fatalf("conflicting journal identity executed tool: %+v", tools.calls)
	}
	if !sinkHasContent(sink, "conflicting execution identity") {
		t.Fatalf("missing conflict result: %+v", sink.all())
	}
}

func TestRunTurn_RecoveryAbortsWhenBranchHeadMovesMidWait(t *testing.T) {
	now := time.Now().UTC()
	finalID := uuid.MustParse("30303030-3030-4030-8030-303030303030")
	rec := approvalRecord("batch-1", "appr-1", "block-1", ApprovalStatusApproved, now)
	res := []ApprovalResolution{{ApprovalID: "appr-1", MessageBlockID: "block-1", Approved: true}}
	hist, _, sink, tools, approvals, cfg := standardRecoveryConfig(t, []ApprovalRecord{rec}, res, finalID)
	approvals.onWait = func() {
		snap := hist.snap
		newHead := uuid.New()
		next := *snap
		next.HeadMessageID = newHead
		next.Status = "waiting_approval"
		next.Messages = append(append([]HistoryMessage(nil), snap.Messages...), userHistory(newHead, snap.HeadMessageID, "branch moved while waiting"))
		hist.snap = &next
	}
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, err = eng.RunTurn(context.Background(), TurnInput{})
	if err == nil || !strings.Contains(err.Error(), "conversation branch moved while waiting for approval") {
		t.Fatalf("RunTurn error = %v, want branch moved abort", err)
	}
	if len(tools.calls) != 0 {
		t.Fatalf("branch moved but tool executed: %+v", tools.calls)
	}
	if len(sink.all()) != 0 {
		t.Fatalf("branch moved but results were pushed: %+v", sink.all())
	}
}

func TestRunTurn_RecoveryAbortsWhenSessionBecomesNonExecutable(t *testing.T) {
	now := time.Now().UTC()
	finalID := uuid.MustParse("30303030-3030-4030-8030-303030303030")
	rec := approvalRecord("batch-1", "appr-1", "block-1", ApprovalStatusApproved, now)
	res := []ApprovalResolution{{ApprovalID: "appr-1", MessageBlockID: "block-1", Approved: true}}
	hist, _, _, tools, approvals, cfg := standardRecoveryConfig(t, []ApprovalRecord{rec}, res, finalID)
	approvals.onWait = func() {
		next := *hist.snap
		next.Status = "completed"
		hist.snap = &next
	}
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, err = eng.RunTurn(context.Background(), TurnInput{})
	if err == nil || !strings.Contains(err.Error(), "not executable for approval resume") {
		t.Fatalf("RunTurn error = %v, want non-executable abort", err)
	}
	if len(tools.calls) != 0 {
		t.Fatalf("non-executable session tool executed: %+v", tools.calls)
	}
}

func TestRunTurn_OrdinaryTurnSkipsApprovalRecoveryOnUnimplementedHub(t *testing.T) {
	userID := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	assistantID := uuid.MustParse("22222222-2222-4222-8222-222222222222")
	hist := &fakeHistory{snap: &SessionSnapshot{
		HeadMessageID: userID,
		Messages:      []HistoryMessage{userHistory(userID, uuid.Nil, "hello")},
	}}
	llm := &fakeLLM{scripts: [][]StreamEvent{{
		textEvent(assistantID, 0, "ok"),
		completedEvent(assistantID),
	}}}
	approvals := &fakeApprovals{listErr: connect.NewError(connect.CodeUnimplemented, jsonError("old hub"))}
	cfg := baseConfig(t, hist, llm, &fakeSink{}, &fakeLease{}, &fakePolicy{}, &fakeTools{})
	cfg.Approvals = approvals
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	res, err := eng.RunTurn(context.Background(), TurnInput{})
	if err != nil {
		t.Fatalf("ordinary turn failed against Unimplemented approval client: %v", err)
	}
	if res.Text != "ok" {
		t.Fatalf("result text = %q", res.Text)
	}
	if approvals.listCalls != 0 {
		t.Fatalf("ordinary turn queried ListSessionApprovals %d times, want 0", approvals.listCalls)
	}
}

func TestRunTurn_DanglingHeadFailsClosedOnUnimplementedHub(t *testing.T) {
	assistantID := uuid.MustParse("20202020-2020-4020-8020-202020202020")
	hist, _, _ := resumeHistory(toolUseBlock("block-1", "call_1", "write_file", `{"path":"x.txt","content":"y"}`))
	llm := &fakeLLM{}
	approvals := &fakeApprovals{listErr: connect.NewError(connect.CodeUnimplemented, jsonError("old hub"))}
	cfg := baseConfig(t, hist, llm, &fakeSink{}, &fakeLease{}, &fakePolicy{}, &fakeTools{})
	cfg.Approvals = approvals
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, err = eng.RunTurn(context.Background(), TurnInput{})
	if err == nil || !strings.Contains(err.Error(), "approval recovery is unavailable on this Hub") {
		t.Fatalf("RunTurn error = %v, want fail-closed unimplemented error (head %s)", err, assistantID)
	}
	if approvals.listCalls != 1 {
		t.Fatalf("ListSessionApprovals calls = %d, want 1", approvals.listCalls)
	}
}

type jsonError string

func (e jsonError) Error() string { return string(e) }

func TestDetectDanglingToolUses_PairsRepeatedCallIDsInOrder(t *testing.T) {
	userID := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	assistant1 := uuid.MustParse("22222222-2222-4222-8222-222222222222")
	toolMsg1 := uuid.MustParse("33333333-3333-4333-8333-333333333333")
	assistant2 := uuid.MustParse("44444444-4444-4444-8444-444444444444")
	branch := []HistoryMessage{
		userHistory(userID, uuid.Nil, "go"),
		assistantHistory(assistant1, userID, toolUseBlock("block-1", "call_1", "write_file", `{"path":"a"}`)),
		{
			ID: toolMsg1, ParentID: assistant1, Role: RoleTool, Status: MessageStatusCompleted,
			Blocks: []Block{{Type: protocol.BlockTypeToolResult, ToolCallID: "call_1", Content: "done"}},
		},
		assistantHistory(assistant2, toolMsg1, toolUseBlock("block-2", "call_1", "write_file", `{"path":"b"}`)),
	}
	dangling := DetectDanglingToolUses(branch)
	if len(dangling) != 1 {
		t.Fatalf("dangling = %+v, want only the later reused call_1", dangling)
	}
	if dangling[0].AssistantMessageID != assistant2 || dangling[0].BlockID != "block-2" {
		t.Fatalf("dangling = %+v, want assistant2/block-2", dangling[0])
	}
}
