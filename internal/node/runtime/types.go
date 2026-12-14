package runtime

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/protocol"
)

// State is a stable FSM state label exposed for logs, local status, and tests.
type State string

const (
	StateInit           State = "init"
	StatePrepareContext State = "prepare_context"
	StateCallLLM        State = "call_llm"
	StateParseBlocks    State = "parse_blocks"
	StateGuardPolicy    State = "guard_policy"
	StateExecuteTools   State = "execute_tools"
	StateWaitApproval   State = "wait_approval"
	StateCommitTurn     State = "commit_turn"
	StateDone           State = "done"
	StateFailed         State = "failed"
)

// StreamEventKind discriminates LLM stream events without leaking Protobuf types.
type StreamEventKind string

const (
	EventTextDelta     StreamEventKind = "text_delta"
	EventThinkingDelta StreamEventKind = "thinking_delta"
	EventToolUseDelta  StreamEventKind = "tool_use_delta"
	EventUsage         StreamEventKind = "usage"
	EventCompleted     StreamEventKind = "completed"
	EventError         StreamEventKind = "error"
)

// TokenUsage mirrors hub.v1.ChatUsage with fixed-point USD strings.
type TokenUsage struct {
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	CostUSD          string
	SessionSpentUSD  string
}

// StreamEvent is one decoded StreamChatResponse event.
type StreamEvent struct {
	Kind           StreamEventKind
	MessageID      uuid.UUID
	SeqIndex       int32
	Text           string
	Thinking       *protocol.ThinkingPayload
	ToolCallID     string
	ToolName       string
	ArgumentsDelta string
	ToolComplete   bool
	Usage          TokenUsage
	StopReason     string
	ErrorCode      string
	ErrorMessage   string
	Retryable      bool
}

// Stream is a single LLM turn stream.
type Stream interface {
	Recv() (*StreamEvent, error)
	Close() error
}

// LLMClient opens a Hub-proxied Cloud LLM stream. Cloud LLM calls never go direct.
type LLMClient interface {
	Stream(ctx context.Context, req ChatRequest) (Stream, error)
}

// ChatRequest is the runtime's provider-neutral StreamChat request.
type ChatRequest struct {
	SessionID         uuid.UUID
	MessageID         uuid.UUID
	ParentMessageID   uuid.UUID
	ModelID           string
	FencingToken      int64
	IdempotencyKey    string
	SystemPrompt      string
	Messages          []ChatMessage
	Tools             []ToolDefinition
	Temperature       float64
	MaxOutputTokens   int32
	EnablePromptCache bool
	EnableThinking    bool
	ThinkingBudget    int32
}

// BlockSink persists/replays assembled blocks through Hub PushMessageBlocks.
type BlockSink interface {
	Push(ctx context.Context, blocks []OutboundBlock) error
}

// BlockIDSource is optionally implemented by a BlockSink that can resolve the
// Hub-persisted message_blocks.id for a tool_call_id. The approval path uses it
// to reference real block rows instead of synthesising placeholder UUIDs.
type BlockIDSource interface {
	BlockIDForToolCall(toolCallID string) (string, bool)
}

// ExpectedHeadSink is optionally implemented by a BlockSink that supports a
// Hub-side compare-and-swap on the session head when publishing results. The
// approval path uses it so stale tool results can never overwrite a newer head.
type ExpectedHeadSink interface {
	PushExpectedHead(ctx context.Context, blocks []OutboundBlock, expectedHead uuid.UUID) error
}

// ToolExecutor runs one policy-approved local or MCP tool.
type ToolExecutor interface {
	Execute(ctx context.Context, call ToolCall) (ToolResult, error)
}

// ToolCall describes a single tool invocation.
type ToolCall struct {
	ToolCallID     string
	ToolName       string
	ArgumentsJSON  string
	MessageBlockID string
	Approved       bool
	ApprovalID     string
	// IdempotencyKey is stable for one approved execution claim. Tool hosts
	// that support idempotency keys should propagate it; others rely on the
	// durable execution journal to prevent automatic replay.
	IdempotencyKey string
}

// ToolResult is the bounded, redacted tool output returned to the LLM.
type ToolResult struct {
	Content    string
	FullOutput string
	Truncated  bool
	IsError    bool
	Metadata   map[string]any
}

// PolicyKind is the guard-policy verdict.
type PolicyKind string

const (
	PolicyAllow           PolicyKind = "allow"
	PolicyRequireApproval PolicyKind = "require_approval"
	PolicyDeny            PolicyKind = "deny"
)

// PolicyDecision is one policy verdict.
type PolicyDecision struct {
	Kind   PolicyKind
	Reason string
	Rule   string
}

// PolicyEvaluator evaluates a tool invocation before execution.
type PolicyEvaluator interface {
	Evaluate(toolName string, args json.RawMessage) (PolicyDecision, error)
}

// LeaseGuard is the subset of lease.Guard used by the runtime.
type LeaseGuard interface {
	Acquire(ctx context.Context) (int64, error)
	Release(ctx context.Context) error
	FencingToken() int64
	Held() bool
}

// TreeState is the frozen Git state used across an approval pause.
type TreeState struct {
	HeadSHA      string
	TreeSHA      string
	Branch       string
	HeadDetached bool
	StageTreeSHA string
}

// TreeSnapshotter captures the current worktree tree state.
type TreeSnapshotter interface {
	CurrentTree(ctx context.Context) (TreeState, error)
}

// CheckpointRequest creates a safety checkpoint around an approval pause.
type CheckpointRequest struct {
	Label                  string
	IsSafetySnapshot       bool
	Tree                   TreeState
	SessionSummary         string
	CompactedUpToMessageID uuid.UUID
	HeadMessageID          uuid.UUID
}

// CheckpointResult identifies the created checkpoint.
type CheckpointResult struct {
	ID      string
	TreeSHA string
}

// CheckpointStore creates safety checkpoints in the Hub.
type CheckpointStore interface {
	CreateCheckpoint(ctx context.Context, req CheckpointRequest) (CheckpointResult, error)
}

// CheckpointVerifier is optionally implemented by CheckpointStore so a
// restarted node can verify the safety checkpoint pinned by an approval batch
// still exists and matches the expected tree before executing a tool.
type CheckpointVerifier interface {
	VerifyCheckpoint(ctx context.Context, checkpointID, treeSHA string) error
}

// ApprovalItem is one tool approval request.
type ApprovalItem struct {
	MessageBlockID        string
	ToolCallID            string
	ToolName              string
	ArgumentsSnapshotJSON string
	RiskReason            string
}

// ApprovalBatchRequest creates one approval batch pinned to a checkpoint/tree/epoch.
type ApprovalBatchRequest struct {
	CheckpointID         string
	ExpectedTreeSHA      string
	ExpectedFencingToken int64
	Items                []ApprovalItem
	TTLSeconds           int32
	IdempotencyKey       string
}

// ApprovalBatchResult identifies the created batch and maps tool_call_id to
// Hub approval_id so wake-up can match resolutions deterministically.
type ApprovalBatchResult struct {
	BatchID     string
	ApprovalIDs map[string]string
}

// ApprovalResolution is a human decision returned when the batch is resolved.
type ApprovalResolution struct {
	ApprovalID            string
	MessageBlockID        string
	ToolCallID            string
	Approved              bool
	Modified              bool
	ModifiedArgumentsJSON string
	Rejected              bool
	Note                  string
}

// ApprovalRecord is one durable approval row read back from the Hub. It lets a
// restarted node reconstruct a batch and the turn state that created it.
type ApprovalRecord struct {
	ApprovalID            string
	BatchID               string
	MessageBlockID        string
	ToolName              string
	ArgumentsSnapshotJSON string
	Status                string // pending, approved, modified_approved, rejected, expired, cancelled
	ModifiedArgumentsJSON string
	DecisionNote          string
	CheckpointID          string
	ExpectedTreeSHA       string
	ExpectedFencingToken  int64
	CreatedAt             time.Time
}

const (
	ApprovalStatusPending          = "pending"
	ApprovalStatusApproved         = "approved"
	ApprovalStatusModifiedApproved = "modified_approved"
	ApprovalStatusRejected         = "rejected"
	ApprovalStatusExpired          = "expired"
	ApprovalStatusCancelled        = "cancelled"
)

// ApprovalRecovery is optionally implemented by ApprovalService so the runtime
// can reattach to durable batches after a process restart.
type ApprovalRecovery interface {
	ListSessionApprovals(ctx context.Context) ([]ApprovalRecord, error)
}

// ApprovalService creates batches and waits for their resolution.
type ApprovalService interface {
	CreateBatch(ctx context.Context, req ApprovalBatchRequest) (ApprovalBatchResult, error)
	Wait(ctx context.Context, batchID string) ([]ApprovalResolution, error)
}

// FinishRequest mirrors the SessionFinish fields the node must supply.
type FinishRequest struct {
	SessionID            uuid.UUID
	TerminalStatus       string
	TerminalReason       string
	ExpectedFencingToken *int64
	IdempotencyKey       string
}

// FinishResult is the relevant subset of SessionFinishResponse.
type FinishResult struct {
	Transitioned    bool
	Status          string
	AlreadyTerminal bool
	LeaseReleased   bool
	Reason          string
}

// ControlClient is the narrow Hub control-plane surface used by the runtime.
type ControlClient interface {
	FinishSession(ctx context.Context, req FinishRequest) (FinishResult, error)
}

// Summarizer optionally compresses dropped history into a new summary.
type Summarizer interface {
	Summarize(ctx context.Context, dropped []HistoryMessage) (string, error)
}

// Config configures the execution engine.
type Config struct {
	SessionID   uuid.UUID
	WorkspaceID uuid.UUID
	WorktreeID  uuid.UUID
	ModelID     string

	SystemPrompt string
	ToolDefs     []ToolDefinition

	History     SessionHistorySource
	LLM         LLMClient
	Sink        BlockSink
	Lease       LeaseGuard
	Policy      PolicyEvaluator
	ToolExec    ToolExecutor
	Trees       TreeSnapshotter
	Checkpoints CheckpointStore
	Approvals   ApprovalService
	Journal     ExecutionJournal
	Control     ControlClient
	Summarizer  Summarizer

	RingCapacity      int
	MaxToolIterations int
	Compaction        CompactionOptions
	Now               func() time.Time
	IdempotencyPrefix string
}

// TurnInput is one agent turn request.
type TurnInput struct {
	Message           ChatMessage
	MessageID         uuid.UUID
	ParentMessageID   uuid.UUID
	Temperature       float64
	MaxOutputTokens   int32
	EnablePromptCache bool
	EnableThinking    bool
	ThinkingBudget    int32
}

// TurnResult is the terminal outcome of RunTurn.
type TurnResult struct {
	MessageID  uuid.UUID
	Text       string
	Thinking   string
	Blocks     []OutboundBlock
	Usage      TokenUsage
	Rounds     int
	State      State
	Compaction CompactionPlan
	Summary    string
}
