// Package hubclient talks to the Hub control plane over ConnectRPC and SSE.
//
// It owns three concerns: the authenticated Connect clients (auth, task board,
// approvals, checkpoints), the token store with transparent refresh, and the
// SSE subscriptions for session streams and workspace boards. Views never
// import this package directly; the application layer maps wire types to view
// state.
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

// BoardEvent is a typed wrapper over task.v1.SubscribeBoardEventsResponse, the
// payload of every non-snapshot board delta (orchestrator/board_events.go).
// Task is set for upserts (so callers need not reach into Proto), Move for
// task.moved deltas.
type BoardEvent struct {
	EventID string
	Kind    string
	Task    *taskv1.Task
	Move    *BoardTaskMoved
	Proto   *taskv1.SubscribeBoardEventsResponse
}

// Approval is the approval-inbox row the shell renders.
type Approval struct {
	ID          string    `json:"id"`
	WorkspaceID string    `json:"workspace_id"`
	SessionID   string    `json:"session_id"`
	ToolName    string    `json:"tool_name"`
	RiskReason  string    `json:"risk_reason"`
	Status      string    `json:"status"`
	CreatedAt   time.Time `json:"created_at"`
	ExpiresAt   time.Time `json:"expires_at"`
}

// SessionSnapshot is the application view of hub.v1.SessionSnapshot. It keeps
// the fields phase 1 displays without leaking protobuf types into views.
type SessionSnapshot struct {
	SessionID   string
	WorkspaceID string
	Status      string
	HeadMessage string
	Summary     string
	Messages    []SessionMessage
}

// SessionMessage is one message with its ordered blocks.
type SessionMessage struct {
	ID     string
	Role   string
	Status string
	Blocks []SessionBlock
}

// SessionBlock is one message block (text, thinking, tool call, …).
type SessionBlock struct {
	ID        string
	SeqIndex  int32
	BlockType string
	Content   string
	ToolName  string
	ToolID    string
}

// SessionBlockDelta is one streamed block delta.
type SessionBlockDelta struct {
	Type       string `json:"type"`
	MessageID  string `json:"message_id"`
	SeqIndex   int32  `json:"seq_index"`
	BlockType  string `json:"block_type"`
	Delta      string `json:"content_delta"`
	Payload    string `json:"payload_json"`
	ToolCallID string `json:"tool_call_id"`
	IsFinal    bool   `json:"is_final"`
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
