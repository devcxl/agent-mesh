package taskboard

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"time"

	"github.com/google/uuid"

	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

// Typed board delta kinds emitted for dependency, review, decomposition and
// start-override mutations. They travel over the existing
// workspace board SSE topic, so no new channel or proto oneof member is needed.
//
// Payload shape:
//
//	{"type":"<kind>","data":{...TaskGraphBoardEventPayload...}}
//
// which is the same {type,data} envelope the gateway already uses for
// `session_started` / `session_*` board deltas. Keeping the proto oneof
// untouched avoids regenerating clients for a purely additive event family.
const (
	TaskGraphBoardKindDependenciesChanged = "task_dependencies_changed"
	TaskGraphBoardKindReviewRejected      = "task_review_rejected"
	TaskGraphBoardKindReviewResubmitted   = "task_review_resubmitted"
	TaskGraphBoardKindDecomposed          = "task_decomposed"
	TaskGraphBoardKindStartOverride       = "task_start_override"
)

// Dependency change discriminators carried in TaskGraphBoardEventPayload.Change.
const (
	TaskGraphBoardChangeAdded   = "added"
	TaskGraphBoardChangeRemoved = "removed"
)

// TaskGraphBoardActor is the actor summary on a dependency board delta. It is
// intentionally redacted: no email, token or note content beyond the review /
// override note the mutation itself stores.
type TaskGraphBoardActor struct {
	ActorType string `json:"actor_type,omitempty"`
	UserID    string `json:"user_id,omitempty"`
	DeviceID  string `json:"device_id,omitempty"`
	AgentID   string `json:"agent_id,omitempty"`
}

// TaskGraphBoardRef is one dependency or subtask endpoint. Title/column are included
// so clients can render the affected nodes without an extra RPC.
type TaskGraphBoardRef struct {
	TaskID         string `json:"task_id"`
	Title          string `json:"title,omitempty"`
	ColumnID       string `json:"column_id,omitempty"`
	ColumnCategory string `json:"column_category,omitempty"`
	Archived       bool   `json:"archived,omitempty"`
}

// TaskGraphBoardEventPayload is the data object for every typed dependency event.
// Fields are additive: clients ignore what a given kind does not populate.
type TaskGraphBoardEventPayload struct {
	WorkspaceID  string `json:"workspace_id"`
	TaskID       string `json:"task_id,omitempty"`
	ParentTaskID string `json:"parent_task_id,omitempty"`
	// Change is "added" or "removed" for task_dependencies_changed.
	Change string              `json:"change,omitempty"`
	Added  []TaskGraphBoardRef `json:"added_dependencies,omitempty"`
	// RemovedDependencyIDs lists the edges removed by a task_dependencies_changed
	// delta; Removed carries the pre-delete titles/columns for rendering.
	RemovedDependencyIDs []string            `json:"removed_dependency_ids,omitempty"`
	Removed              []TaskGraphBoardRef `json:"removed_dependencies,omitempty"`
	Dependencies         []TaskGraphBoardRef `json:"dependencies,omitempty"`
	Subtasks             []TaskGraphBoardRef `json:"subtasks,omitempty"`
	SubtaskCount         int                 `json:"subtask_count,omitempty"`
	// UnfinishedDependencyIDs mirrors the start-gate snapshot for overrides.
	UnfinishedDependencyIDs []string            `json:"unfinished_dependency_ids,omitempty"`
	Unfinished              []TaskGraphBoardRef `json:"unfinished_dependencies,omitempty"`
	ReviewNote              string              `json:"review_note,omitempty"`
	Note                    string              `json:"note,omitempty"`
	EdgeCount               int                 `json:"edge_count"`
	// GraphVersion is a stable fingerprint of the edge set, so clients can
	// detect an out-of-order/stale patch without refetching.
	GraphVersion string              `json:"graph_version,omitempty"`
	EventID      string              `json:"event_id,omitempty"`
	Actor        TaskGraphBoardActor `json:"actor"`
	CreatedAt    string              `json:"created_at,omitempty"`
}

type taskGraphBoardEnvelope struct {
	Type string                     `json:"type"`
	Data TaskGraphBoardEventPayload `json:"data"`
}

// taskGraphBoardEvent builds a post-commit typed board delta for kind.
func (s *TaskGraphService) taskGraphBoardEvent(workspaceID uuid.UUID, kind string, payload TaskGraphBoardEventPayload) PendingBoardEvent {
	payload.WorkspaceID = workspaceID.String()
	ts := s.now().UTC()
	if payload.CreatedAt == "" {
		payload.CreatedAt = ts.Format(time.RFC3339Nano)
	}
	raw, err := json.Marshal(taskGraphBoardEnvelope{Type: kind, Data: payload})
	if err != nil {
		// Marshalling only fails on unsupported values; keep the stream alive
		// with an empty data object rather than dropping the mutation event.
		raw = []byte(`{"type":"` + kind + `","data":{}}`)
	}
	cursor := protocol.Cursor{Seq: ts.UnixMicro(), ID: uuid.NewString()}
	return PendingBoardEvent{
		Kind:    protocol.SSEKindDelta,
		Cursor:  cursor,
		Payload: raw,
	}
}

func taskGraphBoardActorFromBoard(actor BoardActor) TaskGraphBoardActor {
	out := TaskGraphBoardActor{ActorType: actor.ActorType.String()}
	if actor.UserID != nil {
		out.UserID = actor.UserID.String()
	}
	if actor.DeviceID != nil {
		out.DeviceID = actor.DeviceID.String()
	}
	if actor.AgentID != nil {
		out.AgentID = actor.AgentID.String()
	}
	return out
}

func taskGraphBoardRefsFromRefs(refs []DependencyRef) []TaskGraphBoardRef {
	out := make([]TaskGraphBoardRef, 0, len(refs))
	for _, ref := range refs {
		out = append(out, TaskGraphBoardRef{
			TaskID:         ref.TaskID.String(),
			Title:          ref.Title,
			ColumnID:       ref.ColumnID.String(),
			ColumnCategory: ref.ColumnCategory,
			Archived:       ref.Archived,
		})
	}
	return out
}

func taskGraphBoardRefsAdded(edges []DependencyRef, added []uuid.UUID) []TaskGraphBoardRef {
	if len(added) == 0 {
		return nil
	}
	byID := make(map[uuid.UUID]DependencyRef, len(edges))
	for _, ref := range edges {
		byID[ref.TaskID] = ref
	}
	out := make([]TaskGraphBoardRef, 0, len(added))
	for _, id := range added {
		if ref, ok := byID[id]; ok {
			out = append(out, taskGraphBoardRefsFromRefs([]DependencyRef{ref})...)
			continue
		}
		out = append(out, TaskGraphBoardRef{TaskID: id.String()})
	}
	return out
}

func taskGraphBoardRefsFromSubtasks(nodes []SubtaskNode) []TaskGraphBoardRef {
	out := make([]TaskGraphBoardRef, 0, len(nodes))
	for _, node := range nodes {
		out = append(out, TaskGraphBoardRef{
			TaskID:         node.TaskID.String(),
			Title:          node.Title,
			ColumnID:       node.ColumnID.String(),
			ColumnCategory: node.ColumnCategory,
			Archived:       node.Archived,
		})
	}
	return out
}

// taskGraphVersion fingerprints the sorted edge endpoints of taskID. It is
// stable across orderings so replayed deltas can be compared cheaply.
func taskGraphVersion(taskID uuid.UUID, refs []DependencyRef) string {
	ids := make([]string, 0, len(refs))
	for _, ref := range refs {
		ids = append(ids, ref.TaskID.String())
	}
	sort.Strings(ids)
	h := sha256.New()
	_, _ = h.Write([]byte(taskID.String()))
	for _, id := range ids {
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(id))
	}
	sum := h.Sum(nil)
	return hex.EncodeToString(sum[:8])
}

// taskGraphEventTimestamp formats a task_events.created_at for the typed payload.
func taskGraphEventTimestamp(ev *taskv1.TaskEvent) string {
	if ev == nil || ev.GetCreatedAt() == nil {
		return ""
	}
	return ev.GetCreatedAt().AsTime().UTC().Format(time.RFC3339Nano)
}
