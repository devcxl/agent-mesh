package runtime

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/protocol"
)

// Engine executes the PrepareContext → CallLLM → ParseBlocks → GuardPolicy →
// ExecuteTools/WaitApproval → CommitTurn FSM for one session at a time.
type Engine struct {
	cfg  Config
	ring *RingBuffer

	mu            sync.Mutex
	state         State
	summary       string
	compactedUpTo uuid.UUID
	head          uuid.UUID
	turn          int
	lastErr       error
	injected      map[string]struct{}
}

// NewEngine validates cfg and constructs an Engine.
func NewEngine(cfg Config) (*Engine, error) {
	switch {
	case cfg.SessionID == uuid.Nil:
		return nil, errors.New("runtime: session_id is required")
	case cfg.History == nil:
		return nil, errors.New("runtime: history source is required")
	case cfg.LLM == nil:
		return nil, errors.New("runtime: llm client is required")
	case cfg.Sink == nil:
		return nil, errors.New("runtime: block sink is required")
	case len(cfg.ToolDefs) > 0 && cfg.ToolExec == nil:
		return nil, errors.New("runtime: tool executor is required when tools are advertised")
	}
	if cfg.MaxToolIterations <= 0 {
		cfg.MaxToolIterations = 16
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.RingCapacity <= 0 {
		cfg.RingCapacity = DefaultRingBufferCapacity
	}
	return &Engine{
		cfg:      cfg,
		ring:     NewRingBuffer(cfg.RingCapacity),
		state:    StatePrepareContext,
		injected: make(map[string]struct{}),
	}, nil
}

// State returns the current FSM state.
func (e *Engine) State() State {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.state
}

// Ring exposes the unacked block ring buffer for replay/inspection.
func (e *Engine) Ring() *RingBuffer { return e.ring }

// Summary returns the current compaction summary snapshot.
func (e *Engine) Summary() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.summary
}

// CompactedUpTo returns the current compaction boundary.
func (e *Engine) CompactedUpTo() uuid.UUID {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.compactedUpTo
}

func (e *Engine) setState(s State) {
	e.mu.Lock()
	e.state = s
	e.mu.Unlock()
}

func (e *Engine) fail(err error) error {
	e.mu.Lock()
	e.state = StateFailed
	e.lastErr = err
	e.mu.Unlock()
	return err
}

// ReplayUnacked re-pushes all blocks not yet acknowledged by the Hub. Call after
// a Hub rolling restart or reconnect.
func (e *Engine) ReplayUnacked(ctx context.Context) error {
	blocks := e.ring.Unacked()
	if len(blocks) == 0 {
		return nil
	}
	if err := e.cfg.Sink.Push(ctx, blocks); err != nil {
		return fmt.Errorf("runtime: replay unacked blocks: %w", err)
	}
	e.ring.Ack(blockKeys(blocks))
	return nil
}

// RunTurn drives the FSM until the model produces a final answer or the tool
// iteration budget is exhausted.
func (e *Engine) RunTurn(ctx context.Context, in TurnInput) (*TurnResult, error) {
	e.mu.Lock()
	e.turn++
	turn := e.turn
	e.mu.Unlock()

	e.setState(StatePrepareContext)
	branch, err := e.prepare(ctx)
	if err != nil {
		return nil, e.fail(fmt.Errorf("prepare context: %w", err))
	}

	parentID := in.ParentMessageID
	if parentID == uuid.Nil {
		parentID = e.currentHead()
	}
	userMsgID := in.MessageID
	if len(in.Message.Blocks) == 0 && userMsgID == uuid.Nil {
		// Continue the existing branch without creating a new user message.
		userMsgID = parentID
	} else if userMsgID == uuid.Nil {
		userMsgID = uuid.New()
	}
	role := in.Message.Role
	if role == "" {
		role = RoleUser
	}
	if len(in.Message.Blocks) > 0 {
		userBlocks := BlocksToOutbound(userMsgID, role, parentID, in.Message.Blocks)
		if err := e.push(ctx, userBlocks); err != nil {
			return nil, e.fail(fmt.Errorf("push user message: %w", err))
		}
		branch = append(branch, HistoryMessage{
			ID:       userMsgID,
			ParentID: parentID,
			Role:     role,
			Status:   MessageStatusCompleted,
			Blocks:   ConvertBlocks(in.Message.Blocks),
		})
	}

	messages := BuildChatMessages(branch, e.summary)
	var (
		usage      TokenUsage
		rounds     int
		allBlocks  []OutboundBlock
		turnParent = userMsgID
	)

	for round := 0; round < e.cfg.MaxToolIterations; round++ {
		rounds++
		e.setState(StateCallLLM)
		req := ChatRequest{
			SessionID:         e.cfg.SessionID,
			MessageID:         uuid.New(),
			ParentMessageID:   turnParent,
			ModelID:           e.cfg.ModelID,
			IdempotencyKey:    e.idempotencyKey(turn, round),
			SystemPrompt:      e.cfg.SystemPrompt,
			Messages:          messages,
			Tools:             e.cfg.ToolDefs,
			Temperature:       in.Temperature,
			MaxOutputTokens:   in.MaxOutputTokens,
			EnablePromptCache: in.EnablePromptCache,
			EnableThinking:    in.EnableThinking,
			ThinkingBudget:    in.ThinkingBudget,
		}
		if e.cfg.Lease != nil {
			req.FencingToken = e.cfg.Lease.FencingToken()
		}

		e.setState(StateParseBlocks)
		t, err := e.consume(ctx, req)
		if err != nil {
			return nil, e.fail(fmt.Errorf("llm turn: %w", err))
		}
		usage = t.Usage
		allBlocks = append(allBlocks, t.Assembled...)

		if len(t.ToolUses) == 0 {
			plan, commitErr := e.commit(ctx, branch, turnParent, t)
			if commitErr != nil {
				return nil, e.fail(commitErr)
			}
			e.setState(StateDone)
			return &TurnResult{
				MessageID:  t.MessageID,
				Text:       t.Text,
				Thinking:   t.Thinking,
				Blocks:     allBlocks,
				Usage:      usage,
				Rounds:     rounds,
				State:      StateDone,
				Compaction: plan,
				Summary:    e.Summary(),
			}, nil
		}

		e.setState(StateGuardPolicy)
		decisions, err := e.guardPolicy(t.ToolUses)
		if err != nil {
			return nil, e.fail(err)
		}

		messages = append(messages, t.AsChatMessage())

		e.setState(StateExecuteTools)
		results, pending, err := e.executeAllowed(ctx, t.ToolUses, decisions)
		if err != nil {
			return nil, e.fail(err)
		}
		if len(pending) > 0 {
			if err := e.ReplayUnacked(ctx); err != nil {
				return nil, e.fail(err)
			}
			e.setState(StateWaitApproval)
			approvalResults, approvalErr := e.handleApprovals(ctx, pending)
			if approvalErr != nil {
				return nil, e.fail(approvalErr)
			}
			results = append(results, approvalResults...)
		}
		messages = append(messages, ToolResultsMessage(results))
		toolMsgID := uuid.New()
		if len(results) > 0 {
			if err := e.push(ctx, BlocksToOutbound(toolMsgID, RoleTool, t.MessageID, results)); err != nil {
				return nil, e.fail(fmt.Errorf("push tool results: %w", err))
			}
		}
		branch = append(branch, t.AsHistoryMessage(), HistoryMessage{
			ID:       toolMsgID,
			ParentID: t.MessageID,
			Role:     RoleTool,
			Status:   MessageStatusCompleted,
			Blocks:   ConvertBlocks(results),
		})
		turnParent = toolMsgID
	}
	return nil, e.fail(fmt.Errorf("runtime: exceeded %d tool iterations", e.cfg.MaxToolIterations))
}

// Recover performs crash recovery only: it injects synthetic interrupted
// tool_results for dangling tool_use blocks and pushes them to the Hub.
func (e *Engine) Recover(ctx context.Context) ([]HistoryMessage, error) {
	snap, err := e.cfg.History.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	e.installSnapshot(snap)
	branch, err := ActiveBranch(snap)
	if err != nil {
		return nil, err
	}
	synthetic := e.filterNewSynthetic(SynthesizeInterruptedResults(branch))
	for _, msg := range synthetic {
		blocks := BlocksToOutbound(msg.ID, msg.Role, msg.ParentID, msg.Blocks)
		if err := e.push(ctx, blocks); err != nil {
			return nil, fmt.Errorf("runtime: persist interrupted tool results: %w", err)
		}
		e.markInjected(msg)
	}
	return synthetic, nil
}

// Finish always supplies expected_fencing_token when an epoch is held.
func (e *Engine) Finish(ctx context.Context, status, reason string) (FinishResult, error) {
	if e.cfg.Control == nil {
		return FinishResult{}, errors.New("runtime: control client is not configured")
	}
	if err := e.ReplayUnacked(ctx); err != nil {
		return FinishResult{}, err
	}
	req := FinishRequest{
		SessionID:      e.cfg.SessionID,
		TerminalStatus: status,
		TerminalReason: reason,
		IdempotencyKey: fmt.Sprintf("%sfinish-%s", e.idempotencyPrefix(), uuid.New().String()),
	}
	if e.cfg.Lease != nil && e.cfg.Lease.Held() {
		tok := e.cfg.Lease.FencingToken()
		req.ExpectedFencingToken = &tok
	}
	return e.cfg.Control.FinishSession(ctx, req)
}

func (e *Engine) prepare(ctx context.Context) ([]HistoryMessage, error) {
	snap, err := e.cfg.History.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	e.installSnapshot(snap)
	branch, err := ActiveBranch(snap)
	if err != nil {
		return nil, err
	}
	synthetic := e.filterNewSynthetic(SynthesizeInterruptedResults(branch))
	for _, msg := range synthetic {
		blocks := BlocksToOutbound(msg.ID, msg.Role, msg.ParentID, msg.Blocks)
		if err := e.push(ctx, blocks); err != nil {
			return nil, fmt.Errorf("persist interrupted tool results: %w", err)
		}
		e.markInjected(msg)
		branch = append(branch, msg)
	}
	return branch, nil
}

func (e *Engine) filterNewSynthetic(messages []HistoryMessage) []HistoryMessage {
	if len(messages) == 0 {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]HistoryMessage, 0, len(messages))
	for _, msg := range messages {
		key := msg.ParentID.String() + ":"
		for _, b := range msg.Blocks {
			key += b.ToolCallID + ","
		}
		if _, seen := e.injected[key]; seen {
			continue
		}
		out = append(out, msg)
	}
	return out
}

func (e *Engine) markInjected(msg HistoryMessage) {
	key := msg.ParentID.String() + ":"
	for _, b := range msg.Blocks {
		key += b.ToolCallID + ","
	}
	e.mu.Lock()
	e.injected[key] = struct{}{}
	e.mu.Unlock()
}

func (e *Engine) installSnapshot(snap *SessionSnapshot) {
	if snap == nil {
		return
	}
	e.mu.Lock()
	e.head = snap.HeadMessageID
	e.compactedUpTo = snap.CompactedUpToMessageID
	if snap.Summary != "" {
		e.summary = snap.Summary
	}
	e.mu.Unlock()
}

func (e *Engine) currentHead() uuid.UUID {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.head
}

func (e *Engine) commit(ctx context.Context, branch []HistoryMessage, parentID uuid.UUID, t *assistantTurn) (CompactionPlan, error) {
	if err := e.ReplayUnacked(ctx); err != nil {
		return CompactionPlan{}, err
	}
	assistant := t.AsHistoryMessage()
	assistant.ParentID = parentID
	e.mu.Lock()
	e.head = t.MessageID
	e.mu.Unlock()

	full := append([]HistoryMessage(nil), branch...)
	full = append(full, assistant)
	plan, err := PlanCompaction(full, e.cfg.Compaction)
	if err != nil {
		return CompactionPlan{}, fmt.Errorf("runtime: plan compaction: %w", err)
	}
	if err := ValidateCompactionPlan(plan); err != nil {
		return CompactionPlan{}, err
	}
	if plan.Changed() {
		summary := ""
		if e.cfg.Summarizer != nil {
			summary, err = e.cfg.Summarizer.Summarize(ctx, plan.Drop)
			if err != nil {
				return CompactionPlan{}, fmt.Errorf("runtime: summarize compacted history: %w", err)
			}
		}
		if summary == "" {
			summary = fmt.Sprintf("[compacted %d earlier messages]", len(plan.Drop))
		}
		e.mu.Lock()
		e.summary = summary
		e.compactedUpTo = plan.CompactedUpTo
		e.mu.Unlock()
	}
	e.setState(StateCommitTurn)
	return plan, nil
}

func (e *Engine) push(ctx context.Context, blocks []OutboundBlock) error {
	if len(blocks) == 0 {
		return nil
	}
	for _, b := range blocks {
		e.ring.Record(b)
	}
	if err := e.cfg.Sink.Push(ctx, blocks); err != nil {
		// Retry once from the unacked ring (covers transient Hub restarts or
		// network blips). If the retry also fails, surface the error so the
		// caller fails the turn instead of silently losing the message.
		if replayErr := e.ReplayUnacked(ctx); replayErr != nil {
			return fmt.Errorf("push message blocks: %w (replay: %v)", err, replayErr)
		}
		return nil
	}
	e.ring.Ack(blockKeys(blocks))
	return nil
}

func (e *Engine) idempotencyPrefix() string {
	if e.cfg.IdempotencyPrefix != "" {
		return e.cfg.IdempotencyPrefix
	}
	return e.cfg.SessionID.String() + "-"
}

func (e *Engine) idempotencyKey(turn, round int) string {
	return fmt.Sprintf("%sturn-%d-%d-%s", e.idempotencyPrefix(), turn, round, uuid.New().String())
}

func blockKeys(blocks []OutboundBlock) []protocol.BlockKey {
	keys := make([]protocol.BlockKey, 0, len(blocks))
	for _, b := range blocks {
		keys = append(keys, protocol.BlockKey{MessageID: b.MessageID, SeqIndex: b.SeqIndex})
	}
	return keys
}
