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
	fail     bool
	failNext int
}

func (f *fakeSink) Push(_ context.Context, blocks []OutboundBlock) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail || f.failNext > 0 {
		if f.failNext > 0 {
			f.failNext--
		}
		return errors.New("sink unavailable")
	}
	f.batches = append(f.batches, append([]OutboundBlock(nil), blocks...))
	return nil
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
	if toolCallID == "" {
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
	defer f.mu.Unlock()
	f.releaseCalls++
	f.held = false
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
	mu       sync.Mutex
	requests []CheckpointRequest
	result   CheckpointResult
	err      error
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

type fakeApprovals struct {
	mu        sync.Mutex
	batches   []ApprovalBatchRequest
	batch     ApprovalBatchResult
	res       []ApprovalResolution
	createErr error
	waitErr   error
}

func (f *fakeApprovals) CreateBatch(_ context.Context, req ApprovalBatchRequest) (ApprovalBatchResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.batches = append(f.batches, req)
	if f.createErr != nil {
		return ApprovalBatchResult{}, f.createErr
	}
	if f.batch.BatchID == "" {
		return ApprovalBatchResult{BatchID: "batch-1"}, nil
	}
	return f.batch, nil
}

func (f *fakeApprovals) Wait(context.Context, string) ([]ApprovalResolution, error) {
	return f.res, f.waitErr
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
