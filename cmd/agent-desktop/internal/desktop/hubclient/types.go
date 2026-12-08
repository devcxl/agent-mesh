// Package hubclient talks to the Hub control plane over ConnectRPC and SSE.
//
// It owns four concerns: the authenticated Connect clients (auth, task board,
// task graph, tagging, approvals, checkpoints), the token store with
// transparent refresh, the SSE subscriptions for session streams and workspace
// boards, and the error classification (permission/offline) the app renders.
// Views read the mapped types through app.State; they never perform RPCs.
package hubclient

import (
	"time"

	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
)

// Workspace is the subset of auth.v1.Workspace the shell needs.
type Workspace struct {
	ID          string
	Name        string
	Description string
	Role        string
}

// BoardSnapshot mirrors the JSON snapshot the gateway emits on
// GET /v1/streams/workspaces/{id}/board (gateway/sse.go), plus the tag
// vocabulary from GetBoard. Snapshot JSON omits the richer task fields; the
// ConnectRPC fallback (FetchBoard) fills them in.
type BoardSnapshot struct {
	WorkspaceID string        `json:"workspace_id"`
	BoardID     string        `json:"board_id"`
	BoardName   string        `json:"board_name"`
	Columns     []BoardColumn `json:"columns"`
	Tasks       []BoardTask   `json:"tasks"`
	Tags        []TaskTag     `json:"tags,omitempty"`
}

// BoardColumn is one kanban column in the snapshot. WIPLimit of 0 means the
// column is unlimited; the Hub models an unset optional limit that way.
// WIPCount is the number of non-archived cards the client knows about.
type BoardColumn struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Category  string `json:"category"`
	IsDefault bool   `json:"is_default"`
	WIPLimit  int    `json:"wip_limit,omitempty"`
	WIPCount  int    `json:"wip_count,omitempty"`
}

// TaskTag is one tag link on a card.
type TaskTag struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Color      string `json:"color,omitempty"`
	Source     string `json:"source,omitempty"`
	Confidence string `json:"confidence,omitempty"`
}

// BoardTask is one card in the snapshot.
type BoardTask struct {
	ID                string    `json:"id"`
	ColumnID          string    `json:"column_id"`
	Title             string    `json:"title"`
	Priority          string    `json:"priority"`
	ActiveSessionID   string    `json:"active_session_id,omitempty"`
	Position          string    `json:"position,omitempty"`
	Description       string    `json:"description,omitempty"`
	AssigneeAgentID   string    `json:"assignee_agent_id,omitempty"`
	WorktreeID        string    `json:"worktree_id,omitempty"`
	ParentTaskID      string    `json:"parent_task_id,omitempty"`
	PreferredDeviceID string    `json:"preferred_device_id,omitempty"`
	ReviewNote        string    `json:"review_note,omitempty"`
	Tags              []TaskTag `json:"tags,omitempty"`
	UpdatedAt         time.Time `json:"updated_at,omitempty"`
}

// BoardTaskMoved is the plain form of a task.moved delta.
type BoardTaskMoved struct {
	TaskID       string
	FromColumnID string
	ToColumnID   string
	Position     string
}

// Typed dependency/review board delta kinds (issue #44). The Hub sends them in
// the shared {type,data} envelope with underscore-separated type names, which
// decodeBoardDelta normalises to the dotted form below.
const (
	BoardKindDependenciesChanged = "task.dependencies.changed"
	BoardKindReviewRejected      = "task.review.rejected"
	BoardKindReviewResubmitted   = "task.review.resubmitted"
	BoardKindDecomposed          = "task.decomposed"
	BoardKindStartOverride       = "task.start.override"
)

// BoardTaskRef is one dependency or subtask endpoint in a dependency delta.
type BoardTaskRef struct {
	TaskID         string
	Title          string
	ColumnID       string
	ColumnCategory string
	Archived       bool
}

// BoardEventActor identifies who triggered a dependency/review delta.
type BoardEventActor struct {
	ActorType string
	UserID    string
	DeviceID  string
	AgentID   string
}

// BoardDepsEvent is the decoded data object of a dependency/review board delta.
// Only the fields relevant to Kind are populated.
type BoardDepsEvent struct {
	Kind                    string
	WorkspaceID             string
	TaskID                  string
	ParentTaskID            string
	Change                  string
	Added                   []BoardTaskRef
	Removed                 []BoardTaskRef
	RemovedDependencyIDs    []string
	Dependencies            []BoardTaskRef
	Subtasks                []BoardTaskRef
	SubtaskCount            int
	Unfinished              []BoardTaskRef
	UnfinishedDependencyIDs []string
	ReviewNote              string
	Note                    string
	EdgeCount               int
	GraphVersion            string
	Actor                   BoardEventActor
	CreatedAt               time.Time
}

// Affects reports whether a change to the delta's task should refresh the graph
// of taskID. An edge mutation on another task still affects taskID when taskID
// is one of that task's endpoints (it gains/loses a dependent).
func (d BoardDepsEvent) Affects(taskID string) bool {
	if taskID == "" {
		return false
	}
	if d.TaskID == taskID || d.ParentTaskID == taskID {
		return true
	}
	for _, ref := range d.Added {
		if ref.TaskID == taskID {
			return true
		}
	}
	for _, ref := range d.Dependencies {
		if ref.TaskID == taskID {
			return true
		}
	}
	for _, ref := range d.Removed {
		if ref.TaskID == taskID {
			return true
		}
	}
	for _, id := range d.RemovedDependencyIDs {
		if id == taskID {
			return true
		}
	}
	return false
}

// BoardEvent is a typed wrapper over task.v1.SubscribeBoardEventsResponse, the
// payload of every non-snapshot board delta (orchestrator/board_events.go).
// Task is set for upserts (so callers need not reach into Proto), Move for
// task.moved deltas, and Deps for typed dependency/review deltas (#44).
type BoardEvent struct {
	EventID string
	Kind    string
	Task    *taskv1.Task
	Move    *BoardTaskMoved
	Deps    *BoardDepsEvent
	Proto   *taskv1.SubscribeBoardEventsResponse
}

// Approval is the approval-inbox row the shell renders.
type Approval struct {
	ID                    string    `json:"id"`
	WorkspaceID           string    `json:"workspace_id"`
	SessionID             string    `json:"session_id"`
	ToolID                string    `json:"tool_id,omitempty"`
	MessageBlockID        string    `json:"message_block_id,omitempty"`
	ToolName              string    `json:"tool_name"`
	ArgumentsSnapshotJSON string    `json:"arguments_snapshot_json,omitempty"`
	ModifiedArgumentsJSON string    `json:"modified_arguments_json,omitempty"`
	RiskReason            string    `json:"risk_reason"`
	Status                string    `json:"status"`
	DecisionNote          string    `json:"decision_note,omitempty"`
	CheckpointID          string    `json:"checkpoint_id,omitempty"`
	ApprovalBatchID       string    `json:"approval_batch_id,omitempty"`
	ExpectedFencingToken  int64     `json:"expected_fencing_token,omitempty"`
	CreatedAt             time.Time `json:"created_at"`
	ExpiresAt             time.Time `json:"expires_at"`
	DecidedAt             time.Time `json:"decided_at,omitempty"`
}

// SessionSnapshot is the application view of hub.v1.SessionSnapshot. It keeps
// the fields the session panel displays without leaking protobuf types into
// views.
type SessionSnapshot struct {
	SessionID         string
	WorkspaceID       string
	Status            string
	HeadMessage       string
	Summary           string
	CompactedUpToID   string
	MaxBudgetUSD      string
	SpentUSD          string
	ReservedBudgetUSD string
	Messages          []SessionMessage
}

// SessionMessage is one message with its ordered blocks.
type SessionMessage struct {
	ID       string
	ParentID string
	DeviceID string
	ModelID  string
	Role     string
	Status   string
	CostUSD  string
	Blocks   []SessionBlock
}

// SessionBlock is one message block (text, thinking, tool call, …).
type SessionBlock struct {
	ID           string
	SeqIndex     int32
	BlockType    string
	Content      string
	PayloadJSON  string
	ToolName     string
	ToolID       string
	ToolCallID   string
	AttachmentID string
}

// SessionBlockDelta is one streamed block delta. The legacy gateway JSON uses
// snake_case keys; the proto JSON form nests the same fields under "blockDelta"
// and is normalized here.
type SessionBlockDelta struct {
	Type         string `json:"type"`
	MessageID    string `json:"message_id"`
	SeqIndex     int32  `json:"seq_index"`
	BlockType    string `json:"block_type"`
	Delta        string `json:"content_delta"`
	Payload      string `json:"payload_json"`
	ToolCallID   string `json:"tool_call_id"`
	ToolID       string `json:"tool_id"`
	AttachmentID string `json:"attachment_id"`
	IsFinal      bool   `json:"is_final"`
	Status       string `json:"status,omitempty"`
}

// SessionStatusEvent reports a session status transition.
type SessionStatusEvent struct {
	Type           string `json:"type"`
	PreviousStatus string `json:"previous_status"`
	NewStatus      string `json:"new_status"`
	Reason         string `json:"reason"`
	HeadMessageID  string `json:"head_message_id"`
}

// ApprovalSignal announces that a session needs approvals.
type ApprovalSignal struct {
	Type            string `json:"type"`
	ApprovalBatchID string `json:"approval_batch_id"`
	Count           int    `json:"count"`
}

// ReconnectHint asks the client to reconnect after RetryAfterMS.
type ReconnectHint struct {
	Type         string `json:"type"`
	Reason       string `json:"reason"`
	RetryAfterMS int    `json:"retry_after_ms"`
}
