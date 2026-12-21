package taskboard

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/devcxl/agent-mesh/internal/protocol"
)

// Dependency graph and orchestration limits. The database trigger protects the
// graph independently; these bounds keep planner-supplied payloads small and
// deterministic before they reach PostgreSQL.
const (
	// MaxSubtaskDepth bounds parent_task_id nesting. Root tasks are depth 0.
	MaxSubtaskDepth = 8
	// MaxBulkDependencies bounds one AddDependencies call.
	MaxBulkDependencies = 200
	// MaxSubtaskBatch bounds one DecomposeTask call.
	MaxSubtaskBatch = 50
	// MaxReviewNoteLen bounds review feedback injected into a session prompt.
	MaxReviewNoteLen = 8192
	// MaxStartOverrideNoteLen bounds the audited override reason.
	MaxStartOverrideNoteLen = 2048
)

// Task-event payload discriminators for dependency/review orchestration.
//
// task_events.event_type is constrained by migration 00008. Cycles and review
// rejections have first-class event types; start overrides and queue movement
// reuse the allowed 'updated' type and are distinguished by payload.kind so the
// audit trail stays queryable without a new migration.
const (
	TaskGraphEventKindDependenciesAdded   = "dependencies_added"
	TaskGraphEventKindDependenciesRemoved = "dependencies_removed"
	TaskGraphEventKindStartOverride       = "start_dependency_override"
	TaskGraphEventKindSessionQueued       = "session_queued"
	TaskGraphEventKindReviewResubmitted   = "review_resubmitted"
	TaskGraphEventTypeReviewRejected      = "review_rejected"
	TaskGraphEventTypeUpdated             = "updated"
)

var (
	// ErrTaskGraphUnauthenticated means ctx has no authenticated principal.
	ErrTaskGraphUnauthenticated = errors.New("orchestrator: deps operation requires an authenticated principal")
	// ErrTaskGraphWorkspaceMismatch means the request workspace differs from the RLS scope.
	ErrTaskGraphWorkspaceMismatch = errors.New("orchestrator: deps request workspace does not match scope")
	// ErrTaskGraphTaskNotFound means the task is absent or outside the workspace.
	ErrTaskGraphTaskNotFound = errors.New("orchestrator: dependency task not found")
	// ErrDependencySelf rejects task -> itself edges.
	ErrDependencySelf = errors.New("orchestrator: a task cannot depend on itself")
	// ErrDependencyInvalid rejects nil/duplicate/oversized dependency batches.
	ErrDependencyInvalid = errors.New("orchestrator: invalid dependency set")
	// ErrDependencyNotFound covers missing or cross-workspace dependency targets.
	ErrDependencyNotFound = errors.New("orchestrator: dependency target not found in workspace")
	// ErrDependencyCycle is returned when the DB trigger rejects an edge that would close a cycle.
	ErrDependencyCycle = errors.New("orchestrator: dependency edge would create a cycle")
	// ErrStartBlocked means unfinished dependencies (or an unusable task) block start.
	ErrStartBlocked = errors.New("orchestrator: task start is blocked")
	// ErrStartOverrideNotRequired means all dependencies are already done.
	ErrStartOverrideNotRequired = errors.New("orchestrator: start override is not required")
	// ErrStartOverrideTokenMismatch means the confirmed token no longer matches the DAG snapshot.
	ErrStartOverrideTokenMismatch = errors.New("orchestrator: start override token does not match current dependencies")
	// ErrStartOverrideMissing means no audited override event exists for this token.
	ErrStartOverrideMissing = errors.New("orchestrator: start override was not recorded")
	// ErrTaskArchived is a start/decomposition conflict.
	ErrTaskArchived = errors.New("orchestrator: task is archived")
	// ErrTaskBusy is a start conflict when active_session_id is set.
	ErrTaskBusy = errors.New("orchestrator: task already has an active session")
	// ErrSubtaskEmpty rejects empty decomposition batches.
	ErrSubtaskEmpty = errors.New("orchestrator: subtask list must not be empty")
	// ErrSubtaskLimit rejects oversized decomposition batches.
	ErrSubtaskLimit = errors.New("orchestrator: too many subtasks in one call")
	// ErrSubtaskDepthExceeded rejects parent_task_id nesting beyond MaxSubtaskDepth.
	ErrSubtaskDepthExceeded = errors.New("orchestrator: subtask depth exceeds maximum")
	// ErrSubtaskTitle rejects empty/oversized child titles.
	ErrSubtaskTitle = errors.New("orchestrator: invalid subtask title")
	// ErrSubtaskPriority rejects unknown child priorities.
	ErrSubtaskPriority = errors.New("orchestrator: invalid subtask priority")
	// ErrSubtaskDependency rejects forward/self references inside a decomposition batch.
	ErrSubtaskDependency = errors.New("orchestrator: subtask dependency must reference an earlier subtask")
	// ErrReviewNoteRequired rejects empty review feedback.
	ErrReviewNoteRequired = errors.New("orchestrator: review note is required")
	// ErrDeviceNotEligible means the device lacks execute access to this workspace
	// or is revoked; the task must not silently start or queue on it.
	ErrDeviceNotEligible = errors.New("orchestrator: device has no execute access to workspace")
	// ErrNoEligibleDevice means no online execute-capable device exists.
	ErrNoEligibleDevice = errors.New("orchestrator: no eligible online device for task")
	// ErrQueuedSessionNotFound means the queued session is absent or cross-workspace.
	ErrQueuedSessionNotFound = errors.New("orchestrator: queued session not found")
	// ErrSessionNotQueued means the session already left the queue.
	ErrSessionNotQueued = errors.New("orchestrator: session is not queued")
	// ErrQueuedSessionDeviceOffline means dispatch was attempted while the target device is offline.
	ErrQueuedSessionDeviceOffline = errors.New("orchestrator: queued session target device is offline")
)

// DependencyRef is the read model for one edge endpoint.
type DependencyRef struct {
	TaskID         uuid.UUID `json:"task_id"`
	Title          string    `json:"title"`
	ColumnID       uuid.UUID `json:"column_id"`
	ColumnCategory string    `json:"column_category"`
	Archived       bool      `json:"archived"`
}

// DependencyChange reports the edges a mutation actually inserted or deleted.
type DependencyChange struct {
	TaskID  uuid.UUID       `json:"task_id"`
	Added   []uuid.UUID     `json:"added"`
	Removed []uuid.UUID     `json:"removed"`
	Skipped []uuid.UUID     `json:"skipped"`
	Edges   []DependencyRef `json:"edges"`
}

// SubtaskSpec is one planner-provided child of a parent task. DependsOn refers
// to indexes in the same batch and may only point backwards, which keeps the
// generated orchestration DAG acyclic by construction.
type SubtaskSpec struct {
	Title       string     `json:"title"`
	Description string     `json:"description,omitempty"`
	Priority    string     `json:"priority,omitempty"`
	ColumnID    *uuid.UUID `json:"column_id,omitempty"`
	DependsOn   []int      `json:"depends_on,omitempty"`
}

// SubtaskNode is one row of the parent/child tree.
type SubtaskNode struct {
	TaskID         uuid.UUID  `json:"task_id"`
	ParentTaskID   *uuid.UUID `json:"parent_task_id,omitempty"`
	Depth          int        `json:"depth"`
	Title          string     `json:"title"`
	ColumnID       uuid.UUID  `json:"column_id"`
	ColumnCategory string     `json:"column_category"`
	Archived       bool       `json:"archived"`
}

// Decomposition is the result of a subtask batch.
type Decomposition struct {
	ParentTaskID uuid.UUID     `json:"parent_task_id"`
	Created      []SubtaskNode `json:"created"`
}

// StartEligibility is the authoritative pre-start gate for dependencies.
type StartEligibility struct {
	TaskID                 uuid.UUID       `json:"task_id"`
	Allowed                bool            `json:"allowed"`
	Reason                 string          `json:"reason"`
	Archived               bool            `json:"archived"`
	ActiveSessionID        *uuid.UUID      `json:"active_session_id,omitempty"`
	ColumnCategory         string          `json:"column_category"`
	Dependencies           []DependencyRef `json:"dependencies"`
	UnfinishedDependencies []DependencyRef `json:"unfinished_dependencies"`
	OverrideRequired       bool            `json:"override_required"`
	OverrideToken          string          `json:"override_token,omitempty"`
}

// StartOverride is the audit receipt for an explicit dependency override.
type StartOverride struct {
	TaskID                 uuid.UUID       `json:"task_id"`
	Token                  string          `json:"token"`
	EventID                uuid.UUID       `json:"event_id"`
	UnfinishedDependencies []DependencyRef `json:"unfinished_dependencies"`
	Note                   string          `json:"note,omitempty"`
}

// DeviceSource describes which routing input selected the device.
type DeviceSource string

const (
	DeviceSourceWorktree  DeviceSource = "worktree"
	DeviceSourcePreferred DeviceSource = "preferred"
	DeviceSourceAuto      DeviceSource = "auto"
)

// DeviceRoute is the routing decision for a task without an online reservation.
type DeviceRoute struct {
	TaskID    uuid.UUID    `json:"task_id"`
	DeviceID  *uuid.UUID   `json:"device_id,omitempty"`
	Source    DeviceSource `json:"source"`
	Online    bool         `json:"online"`
	Reason    string       `json:"reason,omitempty"`
	Workspace uuid.UUID    `json:"workspace_id"`
}

// StartRequest configures PrepareTaskStart. Override must come from
// RecordStartOverride when dependencies are unfinished.
type StartRequest struct {
	TaskID            uuid.UUID  `json:"task_id"`
	AgentID           *uuid.UUID `json:"agent_id,omitempty"`
	WorktreeID        *uuid.UUID `json:"worktree_id,omitempty"`
	PreferredDeviceID *uuid.UUID `json:"preferred_device_id,omitempty"`
	MaxBudgetUSD      *string    `json:"max_budget_usd,omitempty"`
	Override          *StartOverride
}

// StartRoute is either an online dispatch target or a queued session.
type StartRoute struct {
	TaskID     uuid.UUID    `json:"task_id"`
	DeviceID   *uuid.UUID   `json:"device_id,omitempty"`
	WorktreeID *uuid.UUID   `json:"worktree_id,omitempty"`
	Source     DeviceSource `json:"source"`
	Queued     bool         `json:"queued"`
	SessionID  *uuid.UUID   `json:"session_id,omitempty"`
	Reason     string       `json:"reason,omitempty"`
	// Reused reports that SessionID was an existing open row rather than a new
	// session created by this start.
	Reused bool `json:"reused,omitempty"`
}

// DispatchResult is one successfully claimed queued task session.
type DispatchResult struct {
	SessionID  uuid.UUID  `json:"session_id"`
	TaskID     uuid.UUID  `json:"task_id"`
	DeviceID   *uuid.UUID `json:"device_id,omitempty"`
	Status     string     `json:"status"`
	DeadlineAt *string    `json:"execution_deadline_at,omitempty"`
}

// DispatchFailure records a queued session that could not be claimed.
type DispatchFailure struct {
	SessionID uuid.UUID `json:"session_id"`
	TaskID    uuid.UUID `json:"task_id"`
	Reason    string    `json:"reason"`
}

// DispatchReport is returned by DispatchQueued.
type DispatchReport struct {
	Claimed  []DispatchResult  `json:"claimed"`
	Failures []DispatchFailure `json:"failures"`
	// Backlog is the number of dispatchable queued sessions observed before
	// claiming in this pass. It is telemetry-only and not part of the wire shape.
	Backlog int `json:"-"`
}

// ReviewContext is injected into the next session started for a rejected task.
type ReviewContext struct {
	TaskID          uuid.UUID `json:"task_id"`
	TaskTitle       string    `json:"task_title"`
	ReviewNote      string    `json:"review_note"`
	ParentTaskID    string    `json:"parent_task_id,omitempty"`
	RejectedAt      string    `json:"rejected_at"`
	Instruction     string    `json:"instruction"`
	PreviousSession string    `json:"previous_session_id,omitempty"`
}

// ReviewRejection is the result of RejectReview.
type ReviewRejection struct {
	TaskID      uuid.UUID `json:"task_id"`
	ReviewNote  string    `json:"review_note"`
	EventID     uuid.UUID `json:"event_id"`
	Prompt      string    `json:"next_session_prompt"`
	ContextJSON []byte    `json:"context_json"`
}

// NormalizeDependencyIDs validates and deterministically orders an edge batch.
func NormalizeDependencyIDs(taskID uuid.UUID, ids []uuid.UUID) ([]uuid.UUID, error) {
	if taskID == uuid.Nil {
		return nil, fmt.Errorf("%w: nil task id", ErrDependencyInvalid)
	}
	if len(ids) > MaxBulkDependencies {
		return nil, fmt.Errorf("%w: %d dependencies exceeds %d", ErrDependencyInvalid, len(ids), MaxBulkDependencies)
	}
	seen := make(map[uuid.UUID]struct{}, len(ids))
	out := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		if id == uuid.Nil {
			return nil, fmt.Errorf("%w: nil dependency id", ErrDependencyInvalid)
		}
		if id == taskID {
			return nil, ErrDependencySelf
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool {
		for k := 0; k < len(out[i]); k++ {
			if out[i][k] != out[j][k] {
				return out[i][k] < out[j][k]
			}
		}
		return false
	})
	return out, nil
}

// ValidateSubtaskSpecs validates titles, priorities, dependencies and the batch
// size. Returned specs keep the caller's deterministic order.
func ValidateSubtaskSpecs(specs []SubtaskSpec) ([]SubtaskSpec, error) {
	if len(specs) == 0 {
		return nil, ErrSubtaskEmpty
	}
	if len(specs) > MaxSubtaskBatch {
		return nil, fmt.Errorf("%w: %d exceeds %d", ErrSubtaskLimit, len(specs), MaxSubtaskBatch)
	}
	out := make([]SubtaskSpec, len(specs))
	for i, spec := range specs {
		title := strings.TrimSpace(spec.Title)
		if title == "" || len(title) > defaultMaxTitleLen {
			return nil, fmt.Errorf("%w: index %d must be 1..%d characters", ErrSubtaskTitle, i, defaultMaxTitleLen)
		}
		title, _ = protocol.DefaultRedactor.RedactText(title)
		desc := strings.TrimSpace(spec.Description)
		if desc != "" {
			desc, _ = protocol.DefaultRedactor.RedactText(desc)
		}
		priority := strings.ToUpper(strings.TrimSpace(spec.Priority))
		if priority == "" {
			priority = "P2"
		}
		switch priority {
		case "P0", "P1", "P2", "P3":
		default:
			return nil, fmt.Errorf("%w: index %d priority %q", ErrSubtaskPriority, i, spec.Priority)
		}
		deps := make([]int, 0, len(spec.DependsOn))
		seen := make(map[int]struct{}, len(spec.DependsOn))
		for _, idx := range spec.DependsOn {
			if idx < 0 || idx >= i {
				return nil, fmt.Errorf("%w: index %d references %d", ErrSubtaskDependency, i, idx)
			}
			if _, dup := seen[idx]; dup {
				continue
			}
			seen[idx] = struct{}{}
			deps = append(deps, idx)
		}
		sort.Ints(deps)
		out[i] = SubtaskSpec{
			Title:       title,
			Description: desc,
			Priority:    priority,
			ColumnID:    spec.ColumnID,
			DependsOn:   deps,
		}
	}
	return out, nil
}

// ComputeStartOverrideToken binds an override confirmation to the exact current
// dependency snapshot. Any DAG or busy/archive change invalidates the token.
func ComputeStartOverrideToken(taskID uuid.UUID, unfinished []uuid.UUID, archived bool, activeSession *uuid.UUID) string {
	ids := make([]uuid.UUID, len(unfinished))
	copy(ids, unfinished)
	sort.Slice(ids, func(i, j int) bool {
		for k := 0; k < len(ids[i]); k++ {
			if ids[i][k] != ids[j][k] {
				return ids[i][k] < ids[j][k]
			}
		}
		return false
	})
	h := sha256.New()
	h.Write([]byte("start_override:v1:"))
	h.Write([]byte(taskID.String()))
	h.Write([]byte(":"))
	h.Write([]byte(fmt.Sprintf("archived=%t", archived)))
	h.Write([]byte(":"))
	if activeSession != nil {
		h.Write([]byte("active=" + activeSession.String()))
	} else {
		h.Write([]byte("active=none"))
	}
	for _, id := range ids {
		h.Write([]byte("|" + id.String()))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// NormalizeReviewNote trims, bounds and redacts human review feedback.
func NormalizeReviewNote(note string) (string, error) {
	trimmed := strings.TrimSpace(note)
	if trimmed == "" {
		return "", ErrReviewNoteRequired
	}
	if len(trimmed) > MaxReviewNoteLen {
		trimmed = trimmed[:MaxReviewNoteLen]
	}
	redacted, _ := protocol.DefaultRedactor.RedactText(trimmed)
	return redacted, nil
}

// NormalizeStartOverrideNote bounds the audited reason.
func NormalizeStartOverrideNote(note string) string {
	trimmed := strings.TrimSpace(note)
	if len(trimmed) > MaxStartOverrideNoteLen {
		trimmed = trimmed[:MaxStartOverrideNoteLen]
	}
	redacted, _ := protocol.DefaultRedactor.RedactText(trimmed)
	return redacted
}

// BuildReviewRejectionPrompt renders deterministic text that consolidation can
// inject as the first user message of the next session.
func BuildReviewRejectionPrompt(ctx ReviewContext) string {
	var b strings.Builder
	b.WriteString("Review feedback for task \"")
	b.WriteString(ctx.TaskTitle)
	b.WriteString("\":\n")
	b.WriteString(ctx.ReviewNote)
	b.WriteString("\n\n")
	b.WriteString(ctx.Instruction)
	if ctx.ParentTaskID != "" {
		b.WriteString("\nParent task: ")
		b.WriteString(ctx.ParentTaskID)
	}
	return b.String()
}

// NewReviewContext JSON-encodes the injectable session context.
func NewReviewContext(c ReviewContext) ([]byte, error) {
	return json.Marshal(c)
}

// IsDeviceOnline reports whether a device status can host execution.
func IsDeviceOnline(status string) bool {
	return status == "online" || status == "busy"
}

// ClassifyDepsDBError maps PostgreSQL constraint failures from task_dependencies
// into typed conflicts. SQLSTATE 23514 with a cycle message is the DB trigger.
func ClassifyDepsDBError(err error) error {
	if err == nil {
		return nil
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return err
	}
	switch pgErr.Code {
	case "23514":
		if strings.Contains(strings.ToLower(pgErr.Message), "cycle") {
			return fmt.Errorf("%w: %s", ErrDependencyCycle, pgErr.Message)
		}
	case "23503":
		return fmt.Errorf("%w: %s", ErrDependencyNotFound, pgErr.Message)
	case "23505":
		return fmt.Errorf("%w: %s", ErrDependencyInvalid, pgErr.Message)
	}
	return err
}

func uuidStrings(ids []uuid.UUID) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, id.String())
	}
	return out
}
