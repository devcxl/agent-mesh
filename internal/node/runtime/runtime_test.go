package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/protocol"
)

// ---- fakes -----------------------------------------------------------------

type fakeHistory struct {
	snap *SessionSnapshot
	err  error
}

func (f *fakeHistory) Snapshot(context.Context) (*SessionSnapshot, error) {
	return f.snap, f.err
}

type fakeStream struct {
	events []StreamEvent
	idx    int
	closed bool
}

func (f *fakeStream) Recv() (*StreamEvent, error) {
	if f.idx >= len(f.events) {
		return nil, io.EOF
	}
	ev := f.events[f.idx]
	f.idx++
	return &ev, nil
}

func (f *fakeStream) Close() error { f.closed = true; return nil }

type fakeLLM struct {
	mu      sync.Mutex
	scripts [][]StreamEvent
	calls   int
	reqs    []ChatRequest
	err     error
}

func (f *fakeLLM) Stream(_ context.Context, req ChatRequest) (Stream, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	f.reqs = append(f.reqs, req)
	idx := f.calls
	f.calls++
	if idx >= len(f.scripts) {
		return &fakeStream{}, nil
	}
	return &fakeStream{events: append([]StreamEvent(nil), f.scripts[idx]...)}, nil
}

type fakeSink struct {
	mu       sync.Mutex
	batches  [][]OutboundBlock
	history  *fakeHistory
	fail     bool
	failNext int
	// failFinalNext rejects the next N pushes that carry a final block. It lets
	// tests fail the authoritative final delivery (and its immediate ring
	// replay) while leaving incremental deltas unaffected.
	failFinalNext int
	// missingToolCall makes BlockIDForToolCall report "not persisted" for one
	// tool_call_id so approval-abort paths can be exercised.
	missingToolCall string
}

func (f *fakeSink) PushExpectedHead(ctx context.Context, blocks []OutboundBlock, _ uuid.UUID) error {
	return f.Push(ctx, blocks)
}

func (f *fakeSink) Push(_ context.Context, blocks []OutboundBlock) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	final := false
	for _, b := range blocks {
		if b.Final {
			final = true
			break
		}
	}
	if f.fail || f.failNext > 0 || (final && f.failFinalNext > 0) {
		if f.failNext > 0 {
			f.failNext--
		}
		if final && f.failFinalNext > 0 {
			f.failFinalNext--
		}
		return errors.New("sink unavailable")
	}
	f.batches = append(f.batches, append([]OutboundBlock(nil), blocks...))
	if f.history != nil {
		f.history.applyOutbound(blocks)
	}
	return nil
}

// applyOutbound mirrors the Hub's persisted message/block/head state so runtime
// tests that reload the authoritative snapshot after an approval wait observe
// the assistant tool_use block that was pushed during the turn.
func (h *fakeHistory) applyOutbound(blocks []OutboundBlock) {
	if h == nil || len(blocks) == 0 {
		return
	}
	if h.snap == nil {
		h.snap = &SessionSnapshot{}
	}
	snap := h.snap
	byMsg := make(map[uuid.UUID]int, len(snap.Messages))
	for i := range snap.Messages {
		byMsg[snap.Messages[i].ID] = i
	}
	for _, ob := range blocks {
		msgID := ob.MessageID
		if msgID == uuid.Nil {
			continue
		}
		role := ob.Role
		if role == "" {
			role = RoleAssistant
		}
		status := ob.Status
		if status == "" {
			if ob.Final {
				status = MessageStatusCompleted
			} else {
				status = MessageStatusStreaming
			}
		}
		idx, ok := byMsg[msgID]
		if !ok {
			snap.Messages = append(snap.Messages, HistoryMessage{
				ID:       msgID,
				ParentID: ob.ParentMessageID,
				Role:     role,
				Status:   status,
			})
			idx = len(snap.Messages) - 1
			byMsg[msgID] = idx
		}
		msg := &snap.Messages[idx]
		msg.ParentID = ob.ParentMessageID
		msg.Role = role
		msg.Status = status
		block := Block{
			Type:          ob.BlockType,
			Content:       ob.Content,
			Payload:       append(json.RawMessage(nil), ob.Payload...),
			Thinking:      ob.Thinking,
			ToolCallID:    ob.ToolCallID,
			ToolName:      ob.ToolName,
			ArgumentsJSON: ob.InputJSON,
		}
		if ob.BlockType == protocol.BlockTypeToolUse && ob.ToolCallID != "" {
			block.BlockID = uuid.NewSHA1(uuid.NameSpaceOID, []byte("tool-block:"+ob.ToolCallID)).String()
			if block.ToolName == "" {
				block.ToolName = "write_file"
			}
			if block.ArgumentsJSON == "" {
				block.ArgumentsJSON = "{}"
			}
		}
		// Replace by seq index (streaming partial vs final) or append.
		replaced := false
		for i := range msg.Blocks {
			if int32(i) == ob.SeqIndex {
				msg.Blocks[i] = block
				replaced = true
				break
			}
		}
		if !replaced {
			if int(ob.SeqIndex) == len(msg.Blocks) {
				msg.Blocks = append(msg.Blocks, block)
			} else if int(ob.SeqIndex) < len(msg.Blocks) {
				msg.Blocks[ob.SeqIndex] = block
			} else {
				for len(msg.Blocks) <= int(ob.SeqIndex) {
					msg.Blocks = append(msg.Blocks, Block{})
				}
				msg.Blocks[ob.SeqIndex] = block
			}
		}
		if role == RoleAssistant || role == RoleTool || role == RoleUser {
			snap.HeadMessageID = msgID
		}
	}
}

// finalBatches counts successful batches that carried a final block.
func (f *fakeSink) finalBatches() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, batch := range f.batches {
		for _, b := range batch {
			if b.Final {
				n++
				break
			}
		}
	}
	return n
}

func (f *fakeSink) all() []OutboundBlock {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []OutboundBlock
	for _, b := range f.batches {
		out = append(out, b...)
	}
	return out
}

// BlockIDForToolCall mirrors the production Hub block sink: PushMessageBlocks
// echoes persisted ids mapped by tool_call_id.
func (f *fakeSink) BlockIDForToolCall(toolCallID string) (string, bool) {
	if toolCallID == "" || toolCallID == f.missingToolCall {
		return "", false
	}
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("tool-block:"+toolCallID)).String(), true
}

type fakeLease struct {
	mu           sync.Mutex
	token        int64
	held         bool
	acquireCalls int
	releaseCalls int
	onRelease    func()
}

func (f *fakeLease) Acquire(context.Context) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.held {
		return f.token, errors.New("already held")
	}
	f.acquireCalls++
	f.token++
	f.held = true
	return f.token, nil
}

func (f *fakeLease) Release(context.Context) error {
	f.mu.Lock()
	f.releaseCalls++
	f.held = false
	hook := f.onRelease
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	return nil
}

func (f *fakeLease) FencingToken() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.token
}

func (f *fakeLease) Held() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.held
}

type fakePolicy struct {
	decisions map[string]PolicyDecision
}

func (f *fakePolicy) Evaluate(tool string, _ json.RawMessage) (PolicyDecision, error) {
	if d, ok := f.decisions[tool]; ok {
		return d, nil
	}
	return PolicyDecision{Kind: PolicyAllow}, nil
}

type fakeTools struct {
	mu    sync.Mutex
	calls []ToolCall
	err   error
}

func (f *fakeTools) Execute(_ context.Context, call ToolCall) (ToolResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
	if f.err != nil {
		return ToolResult{}, f.err
	}
	return ToolResult{Content: "tool-ok:" + call.ToolName}, nil
}

type fakeTrees struct {
	tree TreeState
	err  error
}

func (f *fakeTrees) CurrentTree(context.Context) (TreeState, error) {
	return f.tree, f.err
}

type fakeCheckpoints struct {
	mu        sync.Mutex
	requests  []CheckpointRequest
	verifyReq []struct{ id, tree string }
	verifyErr error
	result    CheckpointResult
	err       error
}

func (f *fakeCheckpoints) CreateCheckpoint(_ context.Context, req CheckpointRequest) (CheckpointResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, req)
	if f.err != nil {
		return CheckpointResult{}, f.err
	}
	if f.result.ID == "" {
		return CheckpointResult{ID: "cp-1", TreeSHA: req.Tree.TreeSHA}, nil
	}
	return f.result, nil
}

func (f *fakeCheckpoints) VerifyCheckpoint(_ context.Context, checkpointID, treeSHA string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.verifyReq = append(f.verifyReq, struct{ id, tree string }{id: checkpointID, tree: treeSHA})
	return f.verifyErr
}

type fakeApprovals struct {
	mu        sync.Mutex
	batches   []ApprovalBatchRequest
	batch     ApprovalBatchResult
	res       []ApprovalResolution
	records   []ApprovalRecord
	createErr error
	waitErr   error
	waitBatch string
	listErr   error
	listCalls int
	onCreate  func()
	onWait    func()
}

func (f *fakeApprovals) ListSessionApprovals(context.Context) ([]ApprovalRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls++
	if f.listErr != nil {
		return nil, f.listErr
	}
	return append([]ApprovalRecord(nil), f.records...), nil
}

func (f *fakeApprovals) CreateBatch(_ context.Context, req ApprovalBatchRequest) (ApprovalBatchResult, error) {
	f.mu.Lock()
	f.batches = append(f.batches, req)
	if f.createErr != nil {
		f.mu.Unlock()
		return ApprovalBatchResult{}, f.createErr
	}
	hook := f.onCreate
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	result := f.batch
	if result.BatchID == "" {
		result = ApprovalBatchResult{BatchID: "batch-1", ApprovalIDs: f.batch.ApprovalIDs}
	}
	if fi := f; len(f.records) == 0 && len(req.Items) > 0 {
		if result.ApprovalIDs == nil {
			result.ApprovalIDs = make(map[string]string)
		}
		for i, item := range req.Items {
			apprID := result.ApprovalIDs[item.ToolCallID]
			if apprID == "" {
				apprID = "appr-" + string(rune('1'+i))
				result.ApprovalIDs[item.ToolCallID] = apprID
			}
			fi.records = append(fi.records, ApprovalRecord{
				ApprovalID:            apprID,
				BatchID:               result.BatchID,
				MessageBlockID:        item.MessageBlockID,
				ToolName:              item.ToolName,
				ArgumentsSnapshotJSON: item.ArgumentsSnapshotJSON,
				Status:                ApprovalStatusPending,
				CheckpointID:          req.CheckpointID,
				ExpectedTreeSHA:       req.ExpectedTreeSHA,
				ExpectedFencingToken:  req.ExpectedFencingToken,
				CreatedAt:             time.Now().UTC(),
			})
		}
	}
	return result, nil
}

func (f *fakeApprovals) Wait(_ context.Context, batchID string) ([]ApprovalResolution, error) {
	f.mu.Lock()
	f.waitBatch = batchID
	res := append([]ApprovalResolution(nil), f.res...)
	err := f.waitErr
	if err == nil {
		for i := range f.records {
			for _, r := range res {
				matchBlock := r.MessageBlockID != "" && r.MessageBlockID == f.records[i].MessageBlockID
				matchID := r.ApprovalID != "" && r.ApprovalID == f.records[i].ApprovalID
				if !matchBlock && !matchID {
					continue
				}
				if f.records[i].Status == ApprovalStatusPending {
					switch {
					case r.Rejected:
						f.records[i].Status = ApprovalStatusRejected
						if !strings.HasPrefix(r.Note, "approval expired") && !strings.HasPrefix(r.Note, "approval cancelled") {
							f.records[i].DecisionNote = r.Note
						}
					case r.Approved && r.Modified:
						f.records[i].Status = ApprovalStatusModifiedApproved
						f.records[i].ModifiedArgumentsJSON = r.ModifiedArgumentsJSON
						f.records[i].DecisionNote = r.Note
					case r.Approved:
						f.records[i].Status = ApprovalStatusApproved
					default:
						// malformed/unresolved resolution: keep pending so fail-closed paths exercise
					}
				} else if r.Approved && r.Modified {
					if f.records[i].ModifiedArgumentsJSON == "" {
						f.records[i].ModifiedArgumentsJSON = r.ModifiedArgumentsJSON
					}
					if f.records[i].DecisionNote == "" {
						f.records[i].DecisionNote = r.Note
					}
				}
			}
		}
	}
	hook := f.onWait
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	return res, err
}

type fakeControl struct {
	mu   sync.Mutex
	reqs []FinishRequest
	err  error
}

func (f *fakeControl) FinishSession(_ context.Context, req FinishRequest) (FinishResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, req)
	if f.err != nil {
		return FinishResult{}, f.err
	}
	return FinishResult{Transitioned: true, Status: "completed", LeaseReleased: true}, nil
}

// ---- helpers ---------------------------------------------------------------

func textEvent(messageID uuid.UUID, seq int32, text string) StreamEvent {
	return StreamEvent{Kind: EventTextDelta, MessageID: messageID, SeqIndex: seq, Text: text}
}

func toolEvent(messageID uuid.UUID, seq int32, callID, name, args string) StreamEvent {
	return StreamEvent{
		Kind:           EventToolUseDelta,
		MessageID:      messageID,
		SeqIndex:       seq,
		ToolCallID:     callID,
		ToolName:       name,
		ArgumentsDelta: args,
		ToolComplete:   true,
	}
}

func completedEvent(messageID uuid.UUID) StreamEvent {
	return StreamEvent{Kind: EventCompleted, MessageID: messageID, StopReason: "end_turn"}
}

func userHistory(id, parent uuid.UUID, text string) HistoryMessage {
	return HistoryMessage{
		ID:       id,
		ParentID: parent,
		Role:     RoleUser,
		Status:   MessageStatusCompleted,
		Blocks:   []Block{{Type: protocol.BlockTypeText, Content: text}},
	}
}

func assistantHistory(id, parent uuid.UUID, blocks ...Block) HistoryMessage {
	return HistoryMessage{
		ID:       id,
		ParentID: parent,
		Role:     RoleAssistant,
		Status:   MessageStatusCompleted,
		Blocks:   blocks,
	}
}

func baseConfig(t *testing.T, hist SessionHistorySource, llm LLMClient, sink BlockSink, lease LeaseGuard, policy PolicyEvaluator, tools ToolExecutor) Config {
	t.Helper()
	if h, ok := hist.(*fakeHistory); ok {
		if s, ok := sink.(*fakeSink); ok {
			s.history = h
		}
	}
	return Config{
		SessionID:         uuid.MustParse("aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"),
		WorkspaceID:       uuid.MustParse("bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"),
		WorktreeID:        uuid.MustParse("cccccccc-cccc-4ccc-8ccc-cccccccccccc"),
		ModelID:           "model-1",
		SystemPrompt:      "you are a node",
		History:           hist,
		LLM:               llm,
		Sink:              sink,
		Lease:             lease,
		Policy:            policy,
		ToolExec:          tools,
		MaxToolIterations: 4,
		RingCapacity:      32,
	}
}

// ---- tests -----------------------------------------------------------------

func TestRunTurn_CommitTurn(t *testing.T) {
	msgID := uuid.MustParse("dddddddd-dddd-4ddd-8ddd-dddddddddddd")
	assistantID := uuid.MustParse("eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee")
	hist := &fakeHistory{snap: &SessionSnapshot{
		SessionID:     uuid.MustParse("aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"),
		HeadMessageID: msgID,
		Messages:      []HistoryMessage{userHistory(msgID, uuid.Nil, "hello")},
	}}
	llm := &fakeLLM{scripts: [][]StreamEvent{{
		textEvent(assistantID, 0, "hi "),
		textEvent(assistantID, 0, "there"),
		completedEvent(assistantID),
	}}}
	sink := &fakeSink{}
	eng, err := NewEngine(baseConfig(t, hist, llm, sink, &fakeLease{}, &fakePolicy{}, &fakeTools{}))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	res, err := eng.RunTurn(context.Background(), TurnInput{Message: TextMessage(RoleUser, "next")})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Text != "hi there" {
		t.Fatalf("text = %q, want %q", res.Text, "hi there")
	}
	if res.State != StateDone || eng.State() != StateDone {
		t.Fatalf("state = %s / %s, want done", res.State, eng.State())
	}
	pushed := sink.all()
	if len(pushed) == 0 {
		t.Fatal("no blocks pushed")
	}
	textBlocks := 0
	for _, b := range pushed {
		if b.MessageID == assistantID && b.BlockType == protocol.BlockTypeText {
			if !b.Final {
				continue
			}
			textBlocks++
			if b.Content != "hi there" {
				t.Fatalf("assembled text = %q", b.Content)
			}
			if !b.Completed {
				t.Fatalf("final block must be marked completed: %+v", b)
			}
		}
	}
	if textBlocks != 1 {
		t.Fatalf("final assembled text blocks = %d, want 1 (deltas must merge): %+v", textBlocks, pushed)
	}
	if llm.calls != 1 {
		t.Fatalf("llm calls = %d, want 1", llm.calls)
	}
}

func TestRunTurn_ContinuesFromExistingHead(t *testing.T) {
	headID := uuid.MustParse("77777777-7777-4777-8777-777777777777")
	assistantID := uuid.MustParse("88888888-8888-4888-8888-888888888888")
	hist := &fakeHistory{snap: &SessionSnapshot{
		HeadMessageID: headID,
		Messages:      []HistoryMessage{userHistory(headID, uuid.Nil, "existing prompt")},
	}}
	llm := &fakeLLM{scripts: [][]StreamEvent{{
		textEvent(assistantID, 0, "continued"),
		completedEvent(assistantID),
	}}}
	sink := &fakeSink{}
	eng, err := NewEngine(baseConfig(t, hist, llm, sink, &fakeLease{}, &fakePolicy{}, &fakeTools{}))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if _, err := eng.RunTurn(context.Background(), TurnInput{}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if len(llm.reqs) != 1 {
		t.Fatalf("llm reqs = %d", len(llm.reqs))
	}
	if llm.reqs[0].ParentMessageID != headID {
		t.Fatalf("assistant parent = %s, want existing head %s", llm.reqs[0].ParentMessageID, headID)
	}
}

func TestRunTurn_RecoversInterruptedToolUse(t *testing.T) {
	userID := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	assistantID := uuid.MustParse("22222222-2222-4222-8222-222222222222")
	finalID := uuid.MustParse("33333333-3333-4333-8333-333333333333")
	hist := &fakeHistory{snap: &SessionSnapshot{
		HeadMessageID: assistantID,
		Messages: []HistoryMessage{
			userHistory(userID, uuid.Nil, "do it"),
			assistantHistory(assistantID, userID, Block{
				Type:          protocol.BlockTypeToolUse,
				ToolCallID:    "call_dangling",
				ToolName:      "bash",
				ArgumentsJSON: `{"cmd":"sleep 100"}`,
			}),
		},
	}}
	llm := &fakeLLM{scripts: [][]StreamEvent{{
		textEvent(finalID, 0, "recovered"),
		completedEvent(finalID),
	}}}
	sink := &fakeSink{}
	eng, err := NewEngine(baseConfig(t, hist, llm, sink, &fakeLease{}, &fakePolicy{}, &fakeTools{}))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	if _, err := eng.RunTurn(context.Background(), TurnInput{Message: TextMessage(RoleUser, "continue")}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	var found bool
	for _, b := range sink.all() {
		if b.BlockType != protocol.BlockTypeToolResult || b.ToolCallID != "call_dangling" {
			continue
		}
		if !strings.Contains(b.Content, "interrupted") {
			t.Fatalf("synthetic result content = %q", b.Content)
		}
		found = true
	}
	if !found {
		t.Fatal("synthetic interrupted tool_result was not pushed")
	}
}

// stepClock advances deterministically on every read so throttled flushes are
// observable without sleeping.
type stepClock struct {
	mu   sync.Mutex
	now  time.Time
	step time.Duration
}

func (c *stepClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(c.step)
	return c.now
}

func TestRunTurn_StreamsIncrementalDeltas(t *testing.T) {
	msgID := uuid.MustParse("dddddddd-dddd-4ddd-8ddd-dddddddddddd")
	assistantID := uuid.MustParse("eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee")
	hist := &fakeHistory{snap: &SessionSnapshot{
		HeadMessageID: msgID,
		Messages:      []HistoryMessage{userHistory(msgID, uuid.Nil, "hello")},
	}}
	llm := &fakeLLM{scripts: [][]StreamEvent{{
		textEvent(assistantID, 0, "hi "),
		textEvent(assistantID, 0, "there"),
		completedEvent(assistantID),
	}}}
	sink := &fakeSink{}
	cfg := baseConfig(t, hist, llm, sink, &fakeLease{}, &fakePolicy{}, &fakeTools{})
	cfg.Now = (&stepClock{now: time.Unix(100, 0), step: time.Second}).Now
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if _, err := eng.RunTurn(context.Background(), TurnInput{Message: TextMessage(RoleUser, "next")}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	var sawPartial bool
	var finalContent string
	for _, b := range sink.all() {
		if b.MessageID != assistantID || b.BlockType != protocol.BlockTypeText {
			continue
		}
		if !b.Final {
			sawPartial = true
			continue
		}
		finalContent = b.Content
	}
	if !sawPartial {
		t.Fatal("expected at least one non-final incremental delta push")
	}
	if finalContent != "hi there" {
		t.Fatalf("final content = %q", finalContent)
	}
}

func TestRunTurn_PushFailureFailsTurn(t *testing.T) {
	msgID := uuid.MustParse("dddddddd-dddd-4ddd-8ddd-dddddddddddd")
	assistantID := uuid.MustParse("eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee")
	hist := &fakeHistory{snap: &SessionSnapshot{
		HeadMessageID: msgID,
		Messages:      []HistoryMessage{userHistory(msgID, uuid.Nil, "hello")},
	}}
	llm := &fakeLLM{scripts: [][]StreamEvent{{
		textEvent(assistantID, 0, "hi"),
		completedEvent(assistantID),
	}}}
	sink := &fakeSink{fail: true}
	eng, err := NewEngine(baseConfig(t, hist, llm, sink, &fakeLease{}, &fakePolicy{}, &fakeTools{}))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if _, err := eng.RunTurn(context.Background(), TurnInput{Message: TextMessage(RoleUser, "next")}); err == nil {
		t.Fatal("expected RunTurn to fail when the Hub sink is unavailable")
	}
	if eng.State() != StateFailed {
		t.Fatalf("state = %s, want failed", eng.State())
	}
}

// TestRunTurn_FinalPushFailureBlocksCompletionAndReplaysOnce is the regression
// for P1 reply-delivery: a persistent failure on the authoritative final block
// (initial push + the immediate ring replay) must leave the turn in StateFailed
// so cmd/agent-node reports failed instead of silently finishing the session as
// completed. Once the Hub recovers, ReplayUnacked must persist the final block
// exactly once.
func TestRunTurn_FinalPushFailureBlocksCompletionAndReplaysOnce(t *testing.T) {
	msgID := uuid.MustParse("12121212-1212-4212-8212-121212121212")
	assistantID := uuid.MustParse("13131313-1313-4313-8313-131313131313")
	hist := &fakeHistory{snap: &SessionSnapshot{
		HeadMessageID: msgID,
		Messages:      []HistoryMessage{userHistory(msgID, uuid.Nil, "hello")},
	}}
	llm := &fakeLLM{scripts: [][]StreamEvent{{
		textEvent(assistantID, 0, "final answer"),
		completedEvent(assistantID),
	}}}
	// Fail the final batch and its immediate replay; incremental deltas succeed.
	sink := &fakeSink{failFinalNext: 2}
	eng, err := NewEngine(baseConfig(t, hist, llm, sink, &fakeLease{}, &fakePolicy{}, &fakeTools{}))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if _, err := eng.RunTurn(context.Background(), TurnInput{Message: TextMessage(RoleUser, "next")}); err == nil {
		t.Fatal("RunTurn reported success although the final block was never persisted")
	}
	if eng.State() != StateFailed {
		t.Fatalf("state = %s, want failed (a completed state would let Main finish as completed)", eng.State())
	}
	if got := sink.finalBatches(); got != 0 {
		t.Fatalf("durable final batches = %d before recovery, want 0", got)
	}
	if len(eng.Ring().Unacked()) == 0 {
		t.Fatal("final block was dropped instead of retained for replay")
	}

	// Hub recovers: the ring replay must deliver the final block once and ack it.
	if err := eng.ReplayUnacked(context.Background()); err != nil {
		t.Fatalf("ReplayUnacked: %v", err)
	}
	if got := sink.finalBatches(); got != 1 {
		t.Fatalf("durable final batches = %d after recovery, want exactly 1", got)
	}
	if got := eng.Ring().Len(); got != 0 {
		t.Fatalf("ring still holds %d unacked blocks after successful replay", got)
	}
	if err := eng.ReplayUnacked(context.Background()); err != nil {
		t.Fatalf("second ReplayUnacked: %v", err)
	}
	if got := sink.finalBatches(); got != 1 {
		t.Fatalf("second replay duplicated the final block: batches = %d, want 1", got)
	}
}

func TestPushRetriesThroughReplayUnacked(t *testing.T) {
	hist := &fakeHistory{}
	llm := &fakeLLM{}
	sink := &fakeSink{failNext: 1}
	eng, err := NewEngine(baseConfig(t, hist, llm, sink, &fakeLease{}, &fakePolicy{}, &fakeTools{}))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	block := BlocksToOutbound(uuid.New(), RoleAssistant, uuid.Nil, []Block{{Type: protocol.BlockTypeText, Content: "partial"}})
	if err := eng.push(context.Background(), block); err != nil {
		t.Fatalf("push should retry through the ring: %v", err)
	}
	if eng.Ring().Len() != 0 {
		t.Fatalf("ring still holds %d unacked blocks", eng.Ring().Len())
	}
	if got := len(sink.all()); got != 1 {
		t.Fatalf("successful replay pushed %d blocks, want 1", got)
	}
}

// TestRunTurn_RecoveryChainsSyntheticToHead covers P1-20: the synthetic
// interrupted tool_result must hang off the current head (not the older
// assistant tool_use message) and advance e.head so the follow-up turn does not
// branch around it.
func TestRunTurn_RecoveryChainsSyntheticToHead(t *testing.T) {
	userID := uuid.MustParse("1a1a1a1a-1a1a-4a1a-8a1a-1a1a1a1a1a1a")
	assistantID := uuid.MustParse("2b2b2b2b-2b2b-4b2b-8b2b-2b2b2b2b2b2b")
	newerHead := uuid.MustParse("3c3c3c3c-3c3c-4c3c-8c3c-3c3c3c3c3c3c")
	finalID := uuid.MustParse("4d4d4d4d-4d4d-4d4d-8d4d-4d4d4d4d4d4d")
	hist := &fakeHistory{snap: &SessionSnapshot{
		HeadMessageID: newerHead,
		Messages: []HistoryMessage{
			userHistory(userID, uuid.Nil, "do it"),
			assistantHistory(assistantID, userID, Block{
				Type:          protocol.BlockTypeToolUse,
				ToolCallID:    "call_dangling",
				ToolName:      "bash",
				ArgumentsJSON: `{"cmd":"sleep 100"}`,
			}),
			userHistory(newerHead, assistantID, "never mind, continue"),
		},
	}}
	llm := &fakeLLM{scripts: [][]StreamEvent{{
		textEvent(finalID, 0, "ok"),
		completedEvent(finalID),
	}}}
	sink := &fakeSink{}
	eng, err := NewEngine(baseConfig(t, hist, llm, sink, &fakeLease{}, &fakePolicy{}, &fakeTools{}))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if _, err := eng.RunTurn(context.Background(), TurnInput{}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	var syntheticID uuid.UUID
	for _, b := range sink.all() {
		if b.BlockType != protocol.BlockTypeToolResult || b.ToolCallID != "call_dangling" {
			continue
		}
		if b.ParentMessageID != newerHead {
			t.Fatalf("synthetic parent = %s, want current head %s", b.ParentMessageID, newerHead)
		}
		syntheticID = b.MessageID
	}
	if syntheticID == uuid.Nil {
		t.Fatal("synthetic interrupted tool_result was not pushed")
	}
	if len(llm.reqs) != 1 {
		t.Fatalf("llm reqs = %d", len(llm.reqs))
	}
	if llm.reqs[0].ParentMessageID != syntheticID {
		t.Fatalf("assistant parent = %s, want synthetic head %s", llm.reqs[0].ParentMessageID, syntheticID)
	}
	if eng.currentHead() != finalID {
		t.Fatalf("head = %s, want final assistant %s", eng.currentHead(), finalID)
	}
}

// TestRunTurn_ApprovalCreatesBatchBeforeReleasingLease covers the ordering half
// of P1-19: the batch must be pinned before the lease drops, or another node can
// acquire the worktree while the approval is still being created.
func TestRunTurn_ApprovalCreatesBatchBeforeReleasingLease(t *testing.T) {
	userID := uuid.MustParse("51515151-5151-4151-8151-515151515151")
	toolMsgID := uuid.MustParse("62626262-6262-4262-8262-626262626262")
	finalID := uuid.MustParse("73737373-7373-4373-8373-737373737373")
	hist := &fakeHistory{snap: &SessionSnapshot{
		HeadMessageID: userID,
		Messages:      []HistoryMessage{userHistory(userID, uuid.Nil, "run it")},
	}}
	llm := &fakeLLM{scripts: [][]StreamEvent{
		{toolEvent(toolMsgID, 0, "call_1", "bash", `{"cmd":"rm -rf build"}`), completedEvent(toolMsgID)},
		{textEvent(finalID, 0, "done"), completedEvent(finalID)},
	}}
	sink := &fakeSink{}
	lease := &fakeLease{token: 1, held: true}
	policy := &fakePolicy{decisions: map[string]PolicyDecision{
		"bash": {Kind: PolicyRequireApproval, Reason: "destructive", Rule: "bash.require"},
	}}
	tools := &fakeTools{}
	var events []string
	lease.onRelease = func() { events = append(events, "release") }
	approvals := &fakeApprovals{
		batch:    ApprovalBatchResult{BatchID: "batch-1", ApprovalIDs: map[string]string{"call_1": "appr-1"}},
		res:      []ApprovalResolution{{ApprovalID: "appr-1", ToolCallID: "call_1", Approved: true}},
		onCreate: func() { events = append(events, "create") },
	}
	cfg := baseConfig(t, hist, llm, sink, lease, policy, tools)
	cfg.Trees = &fakeTrees{tree: TreeState{HeadSHA: "head-1", TreeSHA: "tree-1"}}
	cfg.Checkpoints = &fakeCheckpoints{}
	cfg.Approvals = approvals
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if _, err := eng.RunTurn(context.Background(), TurnInput{Message: TextMessage(RoleUser, "go")}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if len(events) != 2 || events[0] != "create" || events[1] != "release" {
		t.Fatalf("approval ordering = %v, want [create release]", events)
	}
	if lease.acquireCalls != 1 {
		t.Fatalf("lease acquire calls = %d, want 1 reacquire", lease.acquireCalls)
	}
	if len(tools.calls) != 1 || !tools.calls[0].Approved {
		t.Fatalf("approved tool calls = %+v", tools.calls)
	}
}

// TestRunTurn_ApprovalAbortFillsAllPendingResults covers the pairing half of
// P1-19: when one pending tool has no persisted block id the whole batch aborts,
// and every pending tool still receives an error tool_result.
func TestRunTurn_ApprovalAbortFillsAllPendingResults(t *testing.T) {
	userID := uuid.MustParse("81818181-8181-4181-8181-818181818181")
	toolMsgID := uuid.MustParse("92929292-9292-4292-8292-929292929292")
	finalID := uuid.MustParse("a3a3a3a3-a3a3-43a3-83a3-a3a3a3a3a3a3")
	hist := &fakeHistory{snap: &SessionSnapshot{
		HeadMessageID: userID,
		Messages:      []HistoryMessage{userHistory(userID, uuid.Nil, "run it")},
	}}
	llm := &fakeLLM{scripts: [][]StreamEvent{
		{
			toolEvent(toolMsgID, 0, "call_ok", "bash", `{"cmd":"ls"}`),
			toolEvent(toolMsgID, 1, "call_missing", "rm", `{"path":"build"}`),
			completedEvent(toolMsgID),
		},
		{textEvent(finalID, 0, "done"), completedEvent(finalID)},
	}}
	sink := &fakeSink{missingToolCall: "call_missing"}
	lease := &fakeLease{token: 1, held: true}
	policy := &fakePolicy{decisions: map[string]PolicyDecision{
		"bash": {Kind: PolicyRequireApproval, Rule: "bash.require"},
		"rm":   {Kind: PolicyRequireApproval, Rule: "rm.require"},
	}}
	approvals := &fakeApprovals{}
	cfg := baseConfig(t, hist, llm, sink, lease, policy, &fakeTools{})
	cfg.Trees = &fakeTrees{tree: TreeState{TreeSHA: "tree-1"}}
	cfg.Checkpoints = &fakeCheckpoints{}
	cfg.Approvals = approvals
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if _, err := eng.RunTurn(context.Background(), TurnInput{Message: TextMessage(RoleUser, "go")}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if len(approvals.batches) != 0 {
		t.Fatalf("approval batches = %d, want 0 on abort", len(approvals.batches))
	}
	if lease.releaseCalls != 0 {
		t.Fatalf("lease releases = %d, want 0 before batch creation", lease.releaseCalls)
	}
	results := map[string]bool{}
	for _, b := range sink.all() {
		if b.BlockType == protocol.BlockTypeToolResult && b.Final {
			results[b.ToolCallID] = true
		}
	}
	for _, id := range []string{"call_ok", "call_missing"} {
		if !results[id] {
			t.Fatalf("missing tool_result for %s (got %v)", id, results)
		}
	}
}

// TestRunTurn_ApprovalRequiresApprovedFlag ensures a resolution that is neither
// approved nor rejected never executes the tool.
func TestRunTurn_ApprovalRequiresApprovedFlag(t *testing.T) {
	userID := uuid.MustParse("b4b4b4b4-b4b4-44b4-84b4-b4b4b4b4b4b4")
	toolMsgID := uuid.MustParse("c5c5c5c5-c5c5-45c5-85c5-c5c5c5c5c5c5")
	finalID := uuid.MustParse("d6d6d6d6-d6d6-46d6-86d6-d6d6d6d6d6d6")
	hist := &fakeHistory{snap: &SessionSnapshot{
		HeadMessageID: userID,
		Messages:      []HistoryMessage{userHistory(userID, uuid.Nil, "run it")},
	}}
	llm := &fakeLLM{scripts: [][]StreamEvent{
		{toolEvent(toolMsgID, 0, "call_1", "bash", `{}`), completedEvent(toolMsgID)},
		{textEvent(finalID, 0, "done"), completedEvent(finalID)},
	}}
	sink := &fakeSink{}
	tools := &fakeTools{}
	policy := &fakePolicy{decisions: map[string]PolicyDecision{
		"bash": {Kind: PolicyRequireApproval, Rule: "bash.require"},
	}}
	approvals := &fakeApprovals{
		batch: ApprovalBatchResult{BatchID: "batch-1", ApprovalIDs: map[string]string{"call_1": "appr-1"}},
		res:   []ApprovalResolution{{ApprovalID: "appr-1", ToolCallID: "call_1"}}, // neither approved nor rejected
	}
	cfg := baseConfig(t, hist, llm, sink, &fakeLease{token: 1, held: true}, policy, tools)
	cfg.Trees = &fakeTrees{tree: TreeState{TreeSHA: "tree-1"}}
	cfg.Checkpoints = &fakeCheckpoints{}
	cfg.Approvals = approvals
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if _, err := eng.RunTurn(context.Background(), TurnInput{Message: TextMessage(RoleUser, "go")}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if len(tools.calls) != 0 {
		t.Fatalf("tool executed without an approved resolution: %+v", tools.calls)
	}
	var found bool
	for _, b := range sink.all() {
		if b.BlockType == protocol.BlockTypeToolResult && b.ToolCallID == "call_1" {
			found = true
			if !strings.Contains(b.Content, "not granted") {
				t.Fatalf("tool_result = %q", b.Content)
			}
		}
	}
	if !found {
		t.Fatal("missing error tool_result for unapproved tool")
	}
}

// TestRunTurn_InterleavedBlocksGetDistinctSeqIndexes covers P1-22: a
// thinking→text→tool_use→text stream must not fold the second text segment into
// the first.
func TestRunTurn_InterleavedBlocksGetDistinctSeqIndexes(t *testing.T) {
	userID := uuid.MustParse("e7e7e7e7-e7e7-47e7-87e7-e7e7e7e7e7e7")
	assistantID := uuid.MustParse("f8f8f8f8-f8f8-48f8-88f8-f8f8f8f8f8f8")
	finalID := uuid.MustParse("a9a9a9a9-a9a9-49a9-89a9-a9a9a9a9a9a9")
	hist := &fakeHistory{snap: &SessionSnapshot{
		HeadMessageID: userID,
		Messages:      []HistoryMessage{userHistory(userID, uuid.Nil, "hi")},
	}}
	llm := &fakeLLM{scripts: [][]StreamEvent{
		{
			{Kind: EventThinkingDelta, MessageID: assistantID, SeqIndex: 0, Thinking: &protocol.ThinkingPayload{Thinking: "plan"}},
			textEvent(assistantID, 1, "first"),
			toolEvent(assistantID, 2, "call_x", "bash", `{"cmd":"ls"}`),
			textEvent(assistantID, 3, "second"),
			completedEvent(assistantID),
		},
		{textEvent(finalID, 0, "done"), completedEvent(finalID)},
	}}
	sink := &fakeSink{}
	eng, err := NewEngine(baseConfig(t, hist, llm, sink, &fakeLease{}, &fakePolicy{}, &fakeTools{}))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if _, err := eng.RunTurn(context.Background(), TurnInput{Message: TextMessage(RoleUser, "go")}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	texts := map[int32]string{}
	toolSeen := false
	for _, b := range sink.all() {
		if b.MessageID != assistantID || !b.Final {
			continue
		}
		switch b.BlockType {
		case protocol.BlockTypeText:
			texts[b.SeqIndex] = b.Content
		case protocol.BlockTypeToolUse:
			if b.ToolCallID == "call_x" {
				toolSeen = true
			}
		}
	}
	if !toolSeen {
		t.Fatal("tool_use block was not persisted")
	}
	if len(texts) != 2 {
		t.Fatalf("text blocks = %v, want two distinct segments", texts)
	}
	values := map[string]bool{}
	for _, v := range texts {
		values[v] = true
	}
	if !values["first"] || !values["second"] {
		t.Fatalf("text segments = %v", texts)
	}
}

// TestRunTurn_CompactionPersistsCheckpoint covers P1-21: the compaction summary
// and watermark are written back through a checkpoint so they survive process
// exit, and the summary is a real deterministic summary (not a placeholder).
func TestRunTurn_CompactionPersistsCheckpoint(t *testing.T) {
	u1 := uuid.MustParse("11110000-0000-4000-8000-000000000001")
	a1 := uuid.MustParse("11110000-0000-4000-8000-000000000002")
	u2 := uuid.MustParse("11110000-0000-4000-8000-000000000003")
	a2 := uuid.MustParse("11110000-0000-4000-8000-000000000004")
	a3 := uuid.MustParse("11110000-0000-4000-8000-000000000005")
	hist := &fakeHistory{snap: &SessionSnapshot{
		HeadMessageID: a2,
		Messages: []HistoryMessage{
			userHistory(u1, uuid.Nil, "first request"),
			assistantHistory(a1, u1, Block{Type: protocol.BlockTypeText, Content: "first answer"}),
			userHistory(u2, a1, "second request"),
			assistantHistory(a2, u2, Block{Type: protocol.BlockTypeText, Content: "second answer"}),
		},
	}}
	llm := &fakeLLM{scripts: [][]StreamEvent{{
		textEvent(a3, 0, "third answer"),
		completedEvent(a3),
	}}}
	sink := &fakeSink{}
	checkpoints := &fakeCheckpoints{}
	cfg := baseConfig(t, hist, llm, sink, &fakeLease{}, &fakePolicy{}, &fakeTools{})
	cfg.Trees = &fakeTrees{tree: TreeState{HeadSHA: "head", TreeSHA: "tree"}}
	cfg.Checkpoints = checkpoints
	cfg.Compaction = CompactionOptions{MaxMessages: 5, KeepMessages: 2}
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	res, err := eng.RunTurn(context.Background(), TurnInput{Message: TextMessage(RoleUser, "third request")})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if !res.Compaction.Changed() {
		t.Fatalf("compaction plan did not change: %+v", res.Compaction)
	}
	if res.Compaction.CompactedUpTo != a2 {
		t.Fatalf("compacted_up_to = %s, want %s", res.Compaction.CompactedUpTo, a2)
	}
	if len(checkpoints.requests) != 1 {
		t.Fatalf("checkpoints = %d, want 1", len(checkpoints.requests))
	}
	cp := checkpoints.requests[0]
	if cp.Label != "compaction" || cp.IsSafetySnapshot {
		t.Fatalf("unexpected checkpoint metadata: %+v", cp)
	}
	if cp.CompactedUpToMessageID != a2 {
		t.Fatalf("checkpoint compacted_up_to = %s", cp.CompactedUpToMessageID)
	}
	if cp.HeadMessageID != a3 {
		t.Fatalf("checkpoint head = %s, want %s", cp.HeadMessageID, a3)
	}
	if !strings.Contains(cp.SessionSummary, "deterministic compaction") {
		t.Fatalf("checkpoint summary is not the deterministic summary: %q", cp.SessionSummary)
	}
	if !strings.Contains(res.Summary, "deterministic compaction") {
		t.Fatalf("turn summary = %q", res.Summary)
	}
	if eng.CompactedUpTo() != a2 {
		t.Fatalf("engine compacted_up_to = %s", eng.CompactedUpTo())
	}
}

// TestRunTurn_CompactsDuringToolLoop ensures compaction is evaluated between
// tool loop rounds, not only at commit. The second LLM request must carry the
// summary (and drop the compacted prefix) while the loop is still running.
func TestRunTurn_CompactsDuringToolLoop(t *testing.T) {
	u1 := uuid.MustParse("22220000-0000-4000-8000-000000000001")
	a1 := uuid.MustParse("22220000-0000-4000-8000-000000000002")
	u2 := uuid.MustParse("22220000-0000-4000-8000-000000000003")
	a2 := uuid.MustParse("22220000-0000-4000-8000-000000000004")
	a3 := uuid.MustParse("22220000-0000-4000-8000-000000000005")
	a4 := uuid.MustParse("22220000-0000-4000-8000-000000000006")
	hist := &fakeHistory{snap: &SessionSnapshot{
		HeadMessageID: a2,
		Messages: []HistoryMessage{
			userHistory(u1, uuid.Nil, "old request"),
			assistantHistory(a1, u1, Block{Type: protocol.BlockTypeText, Content: "old answer"}),
			userHistory(u2, a1, "second request"),
			assistantHistory(a2, u2, Block{Type: protocol.BlockTypeText, Content: "second answer"}),
		},
	}}
	llm := &fakeLLM{scripts: [][]StreamEvent{
		{toolEvent(a3, 0, "call_1", "bash", `{"cmd":"ls"}`), completedEvent(a3)},
		{textEvent(a4, 0, "finish"), completedEvent(a4)},
	}}
	checkpoints := &fakeCheckpoints{}
	cfg := baseConfig(t, hist, llm, &fakeSink{}, &fakeLease{}, &fakePolicy{}, &fakeTools{})
	cfg.Trees = &fakeTrees{tree: TreeState{TreeSHA: "tree"}}
	cfg.Checkpoints = checkpoints
	cfg.Compaction = CompactionOptions{MaxMessages: 5, KeepMessages: 2}
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if _, err := eng.RunTurn(context.Background(), TurnInput{Message: TextMessage(RoleUser, "third request")}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if len(llm.reqs) != 2 {
		t.Fatalf("llm reqs = %d, want 2", len(llm.reqs))
	}
	second := llm.reqs[1].Messages
	if len(second) == 0 || second[0].Role != RoleSystem {
		t.Fatalf("second round missing compaction summary: %+v", second)
	}
	for _, m := range second {
		for _, b := range m.Blocks {
			if b.Content == "old answer" {
				t.Fatal("second round still carries compacted-away history")
			}
		}
	}
	if len(checkpoints.requests) != 1 {
		t.Fatalf("checkpoints = %d, want 1 mid-loop compaction checkpoint", len(checkpoints.requests))
	}
	cp := checkpoints.requests[0]
	if cp.CompactedUpToMessageID != a2 {
		t.Fatalf("checkpoint compacted_up_to = %s, want %s", cp.CompactedUpToMessageID, a2)
	}
	if cp.HeadMessageID == uuid.Nil || cp.HeadMessageID == a2 {
		t.Fatalf("checkpoint head = %s, want the in-flight tool message", cp.HeadMessageID)
	}
}
