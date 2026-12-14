package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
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

type turnProgress struct {
	turn      int
	usage     TokenUsage
	rounds    int
	allBlocks []OutboundBlock
}

type turnOptions struct {
	Temperature       float64
	MaxOutputTokens   int32
	EnablePromptCache bool
	EnableThinking    bool
	ThinkingBudget    int32
}

// RunTurn drives the FSM until the model produces a final answer or the tool
// iteration budget is exhausted.
func (e *Engine) RunTurn(ctx context.Context, in TurnInput) (*TurnResult, error) {
	e.mu.Lock()
	e.turn++
	turn := e.turn
	e.mu.Unlock()

	e.setState(StatePrepareContext)
	snap, branch, err := e.loadBranch(ctx)
	if err != nil {
		return nil, e.fail(fmt.Errorf("prepare context: %w", err))
	}

	// A node that restarted during waiting_approval has a durable approval
	// batch but no persisted tool_result. Reattach and resume that turn before
	// the generic crash-recovery path would synthesize an interrupted result.
	if len(in.Message.Blocks) == 0 && in.MessageID == uuid.Nil {
		if res, handled, resumeErr := e.resumeApprovalBatch(ctx, snap, branch, turn); handled {
			if resumeErr != nil {
				return nil, e.fail(resumeErr)
			}
			return res, nil
		}
	}

	synthetic := e.filterNewSynthetic(SynthesizeInterruptedResults(branch))
	if len(synthetic) > 0 {
		branch, _, err = e.persistSynthetics(ctx, branch, synthetic)
		if err != nil {
			return nil, e.fail(err)
		}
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
		e.setHead(userMsgID)
		branch = append(branch, HistoryMessage{
			ID:       userMsgID,
			ParentID: parentID,
			Role:     role,
			Status:   MessageStatusCompleted,
			Blocks:   ConvertBlocks(in.Message.Blocks),
		})
	}

	// Compact before the first LLM call as well: a long restored branch must not
	// blow past the model context window on its first round.
	if _, err := e.compactBranch(ctx, &branch); err != nil {
		return nil, e.fail(err)
	}

	prog := &turnProgress{turn: turn}
	opts := turnOptions{
		Temperature:       in.Temperature,
		MaxOutputTokens:   in.MaxOutputTokens,
		EnablePromptCache: in.EnablePromptCache,
		EnableThinking:    in.EnableThinking,
		ThinkingBudget:    in.ThinkingBudget,
	}
	return e.executeToolRounds(ctx, &branch, userMsgID, prog, opts)
}

func (e *Engine) executeToolRounds(
	ctx context.Context,
	branch *[]HistoryMessage,
	turnParent uuid.UUID,
	prog *turnProgress,
	opts turnOptions,
) (*TurnResult, error) {
	for prog.rounds < e.cfg.MaxToolIterations {
		round := prog.rounds
		prog.rounds++
		e.setState(StateCallLLM)
		messages := BuildChatMessages(*branch, e.Summary())
		req := ChatRequest{
			SessionID:         e.cfg.SessionID,
			MessageID:         uuid.New(),
			ParentMessageID:   turnParent,
			ModelID:           e.cfg.ModelID,
			IdempotencyKey:    e.idempotencyKey(prog.turn, round),
			SystemPrompt:      e.cfg.SystemPrompt,
			Messages:          messages,
			Tools:             e.cfg.ToolDefs,
			Temperature:       opts.Temperature,
			MaxOutputTokens:   opts.MaxOutputTokens,
			EnablePromptCache: opts.EnablePromptCache,
			EnableThinking:    opts.EnableThinking,
			ThinkingBudget:    opts.ThinkingBudget,
		}
		if e.cfg.Lease != nil {
			req.FencingToken = e.cfg.Lease.FencingToken()
		}

		e.setState(StateParseBlocks)
		t, err := e.consume(ctx, req)
		if err != nil {
			return nil, e.fail(fmt.Errorf("llm turn: %w", err))
		}
		prog.usage = t.Usage
		prog.allBlocks = append(prog.allBlocks, t.Assembled...)
		// The assistant message is now durable; advance the head before any
		// approval checkpoint or follow-up message is parented on it.
		e.setHead(t.MessageID)

		if len(t.ToolUses) == 0 {
			plan, commitErr := e.commit(ctx, *branch, turnParent, t)
			if commitErr != nil {
				return nil, e.fail(commitErr)
			}
			e.setState(StateDone)
			return &TurnResult{
				MessageID:  t.MessageID,
				Text:       t.Text,
				Thinking:   t.Thinking,
				Blocks:     prog.allBlocks,
				Usage:      prog.usage,
				Rounds:     prog.rounds,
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

		e.setState(StateExecuteTools)
		results, pending, err := e.executeAllowed(ctx, t.ToolUses, decisions)
		if err != nil {
			return nil, e.fail(err)
		}
		approvalHandled := false
		if len(pending) > 0 {
			if err := e.ReplayUnacked(ctx); err != nil {
				return nil, e.fail(err)
			}
			e.setState(StateWaitApproval)
			approvalResults, approvalErr := e.handleApprovals(ctx, pending)
			if approvalErr != nil {
				return nil, e.fail(approvalErr)
			}
			approvalHandled = true
			results = append(results, approvalResults...)
		}
		toolMsgID := uuid.New()
		if len(results) > 0 {
			var pushErr error
			if approvalHandled {
				// CAS against the assistant parent: if the branch head moved
				// while approval was pending/executing, do not publish stale
				// tool results onto the newer head.
				pushErr = e.pushWithExpectedHead(ctx, BlocksToOutbound(toolMsgID, RoleTool, t.MessageID, results), t.MessageID)
			} else {
				pushErr = e.push(ctx, BlocksToOutbound(toolMsgID, RoleTool, t.MessageID, results))
			}
			if pushErr != nil {
				return nil, e.fail(fmt.Errorf("push tool results: %w", pushErr))
			}
			e.setHead(toolMsgID)
		}
		assistantMsg := t.AsHistoryMessage()
		assistantMsg.ParentID = turnParent
		*branch = append(*branch, assistantMsg, HistoryMessage{
			ID:       toolMsgID,
			ParentID: t.MessageID,
			Role:     RoleTool,
			Status:   MessageStatusCompleted,
			Blocks:   ConvertBlocks(results),
		})
		turnParent = toolMsgID

		// Evaluate compaction before the next tool loop turn so a 16-round tool
		// cascade is compacted while it is still in flight, not only at commit.
		if _, err := e.compactBranch(ctx, branch); err != nil {
			return nil, e.fail(err)
		}
	}
	return nil, e.fail(fmt.Errorf("runtime: exceeded %d tool iterations", e.cfg.MaxToolIterations))
}

func (e *Engine) loadBranch(ctx context.Context) (*SessionSnapshot, []HistoryMessage, error) {
	snap, err := e.cfg.History.Snapshot(ctx)
	if err != nil {
		return nil, nil, err
	}
	e.installSnapshot(snap)
	branch, err := ActiveBranch(snap)
	if err != nil {
		return nil, nil, err
	}
	return snap, branch, nil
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
	if len(synthetic) == 0 {
		return nil, nil
	}
	_, chained, err := e.persistSynthetics(ctx, branch, synthetic)
	if err != nil {
		return nil, err
	}
	return chained, nil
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
	if len(synthetic) == 0 {
		return branch, nil
	}
	branch, _, err = e.persistSynthetics(ctx, branch, synthetic)
	if err != nil {
		return nil, err
	}
	return branch, nil
}

// persistSynthetics chains synthetic crash-recovery messages onto the current
// head, pushes them, and advances the in-memory head to the last synthetic.
// SynthesizeInterruptedResults parents each message to its assistant tool_use
// message, which is wrong once newer messages exist: those synthetics must hang
// off the real head or the next turn's user message branches away from them.
func (e *Engine) persistSynthetics(ctx context.Context, branch, synthetic []HistoryMessage) ([]HistoryMessage, []HistoryMessage, error) {
	parent := e.currentHead()
	if parent == uuid.Nil && len(branch) > 0 {
		parent = branch[len(branch)-1].ID
	}
	chained := make([]HistoryMessage, 0, len(synthetic))
	for _, msg := range synthetic {
		key := syntheticKey(msg)
		msg.ParentID = parent
		blocks := BlocksToOutbound(msg.ID, msg.Role, msg.ParentID, msg.Blocks)
		if err := e.push(ctx, blocks); err != nil {
			return branch, chained, fmt.Errorf("runtime: persist interrupted tool results: %w", err)
		}
		e.markInjectedKey(key)
		branch = append(branch, msg)
		chained = append(chained, msg)
		parent = msg.ID
	}
	e.setHead(parent)
	return branch, chained, nil
}

func syntheticKey(msg HistoryMessage) string {
	key := msg.ParentID.String() + ":"
	for _, b := range msg.Blocks {
		key += b.ToolCallID + ","
	}
	return key
}

func (e *Engine) filterNewSynthetic(messages []HistoryMessage) []HistoryMessage {
	if len(messages) == 0 {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]HistoryMessage, 0, len(messages))
	for _, msg := range messages {
		if _, seen := e.injected[syntheticKey(msg)]; seen {
			continue
		}
		out = append(out, msg)
	}
	return out
}

func (e *Engine) markInjectedKey(key string) {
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

// setHead advances the in-memory branch head so subsequent messages (and the
// approval safety checkpoint) chain onto the message that was actually pushed
// last. Without this, crash-recovery synthetics and new turns branch off a
// stale head and orphan the messages in between.
func (e *Engine) setHead(id uuid.UUID) {
	if id == uuid.Nil {
		return
	}
	e.mu.Lock()
	e.head = id
	e.mu.Unlock()
}

func (e *Engine) commit(ctx context.Context, branch []HistoryMessage, parentID uuid.UUID, t *assistantTurn) (CompactionPlan, error) {
	if err := e.ReplayUnacked(ctx); err != nil {
		return CompactionPlan{}, err
	}
	assistant := t.AsHistoryMessage()
	assistant.ParentID = parentID
	e.setHead(t.MessageID)

	full := append([]HistoryMessage(nil), branch...)
	full = append(full, assistant)
	plan, err := e.compactBranch(ctx, &full)
	if err != nil {
		return CompactionPlan{}, err
	}
	e.setState(StateCommitTurn)
	return plan, nil
}

// compactBranch plans, validates and applies a turn-boundary compaction to
// branch. When the plan changes the boundary it replaces branch with the kept
// suffix, updates the in-memory summary, and persists (summary,
// compacted_up_to_message_id) through a checkpoint so it survives process exit.
func (e *Engine) compactBranch(ctx context.Context, branch *[]HistoryMessage) (CompactionPlan, error) {
	plan, err := PlanCompaction(*branch, e.cfg.Compaction)
	if err != nil {
		return CompactionPlan{}, fmt.Errorf("runtime: plan compaction: %w", err)
	}
	if err := ValidateCompactionPlan(plan); err != nil {
		return CompactionPlan{}, err
	}
	if !plan.Changed() {
		return plan, nil
	}
	summary := e.summarize(ctx, plan.Drop)
	e.mu.Lock()
	e.summary = summary
	e.compactedUpTo = plan.CompactedUpTo
	e.mu.Unlock()
	*branch = plan.Keep
	if err := e.persistCompaction(ctx, plan, summary); err != nil {
		return plan, err
	}
	return plan, nil
}

// summarize prefers the configured summarizer and falls back to the
// deterministic summarizer. A summarizer failure must not fail the turn:
// compaction is an optimisation, and losing the turns would be worse.
func (e *Engine) summarize(ctx context.Context, dropped []HistoryMessage) string {
	if e.cfg.Summarizer != nil {
		if s, err := e.cfg.Summarizer.Summarize(ctx, dropped); err == nil && strings.TrimSpace(s) != "" {
			return s
		}
	}
	if s, err := SummarizeDeterministic(ctx, dropped); err == nil {
		return s
	}
	return ""
}

// persistCompaction stores the compaction watermark and summary in the Hub via
// CreateCheckpoint snapshot fields (no new RPC). Without this, a node restart
// loses the summary and the next turn replays the whole branch.
func (e *Engine) persistCompaction(ctx context.Context, plan CompactionPlan, summary string) error {
	if e.cfg.Checkpoints == nil {
		return nil
	}
	tree := TreeState{}
	if e.cfg.Trees != nil {
		current, err := e.cfg.Trees.CurrentTree(ctx)
		if err != nil {
			return fmt.Errorf("runtime: snapshot tree for compaction checkpoint: %w", err)
		}
		tree = current
	}
	if _, err := e.cfg.Checkpoints.CreateCheckpoint(ctx, CheckpointRequest{
		Label:                  "compaction",
		Tree:                   tree,
		SessionSummary:         summary,
		CompactedUpToMessageID: plan.CompactedUpTo,
		HeadMessageID:          e.currentHead(),
	}); err != nil {
		return fmt.Errorf("runtime: persist compaction checkpoint: %w", err)
	}
	return nil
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

// pushWithExpectedHead publishes blocks with a Hub-side compare-and-swap on
// the current session head. Unlike the generic push path it never replays
// unacked blocks without the CAS guard: a head conflict or exhausted retry
// drops the stale blocks from the ring and surfaces the error so the turn
// aborts instead of overwriting a newer branch head.
func (e *Engine) pushWithExpectedHead(ctx context.Context, blocks []OutboundBlock, expectedHead uuid.UUID) error {
	if len(blocks) == 0 {
		return nil
	}
	for _, b := range blocks {
		e.ring.Record(b)
	}
	pushFn := func() error {
		if expectedHead != uuid.Nil {
			sink, ok := e.cfg.Sink.(ExpectedHeadSink)
			if !ok {
				// Never silently degrade a stale-head-guarded publish into an
				// unguarded Push that could overwrite a newer branch head.
				return connect.NewError(connect.CodeFailedPrecondition,
					errors.New("block sink does not support expected-head CAS"))
			}
			return sink.PushExpectedHead(ctx, blocks, expectedHead)
		}
		return e.cfg.Sink.Push(ctx, blocks)
	}
	err := pushFn()
	if err == nil {
		e.ring.Ack(blockKeys(blocks))
		return nil
	}
	if !isRetryablePushError(err) {
		e.ring.Ack(blockKeys(blocks))
		return err
	}
	if retryErr := pushFn(); retryErr != nil {
		e.ring.Ack(blockKeys(blocks))
		return fmt.Errorf("push message blocks with expected head: %w (retry: %v)", err, retryErr)
	}
	e.ring.Ack(blockKeys(blocks))
	return nil
}

func isRetryablePushError(err error) bool {
	if err == nil {
		return false
	}
	code := connect.CodeOf(err)
	if code == connect.CodeUnknown && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		// Non-connect errors (local fake/transport) are retried once; connect
		// errors with an explicit non-retryable code fail closed immediately.
		return true
	}
	switch code {
	case connect.CodeUnavailable, connect.CodeDeadlineExceeded, connect.CodeResourceExhausted, connect.CodeAborted:
		return true
	default:
		return false
	}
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
