package hubclient

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"

	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
)

// ErrWIPLimitExceeded reports that the Hub rejected a move because the target
// column is at its WIP limit. Callers may retry with wipOverride after an
// explicit human confirmation.
var ErrWIPLimitExceeded = errors.New("hubclient: target column WIP limit reached")

// IsWIPLimitExceeded reports whether err is the Hub's WIP rejection.
func IsWIPLimitExceeded(err error) bool {
	return errors.Is(err, ErrWIPLimitExceeded)
}

// MoveTaskResult is the outcome of MoveTask. The Hub may rebalance neighbour
// positions or auto-start a session when the task enters a ready column.
type MoveTaskResult struct {
	Task             BoardTask
	Rebalanced       bool
	AutoStarted      bool
	StartedSessionID string
	WorktreeID       string
	DeviceID         string
	Queued           bool
	QueueReason      string
}

// StartTaskSessionResult is the outcome of StartTaskSession. A start that the
// Hub routed to an offline device comes back Queued (with QueueReason and
// QueuedSessionID); a repeat start that matched an existing queued session
// also sets Reused/ExistingSessionID.
type StartTaskSessionResult struct {
	SessionID           string
	SessionStatus       string
	Task                BoardTask
	ExecutionDeadlineAt time.Time
	Queued              bool
	QueuedSessionID     string
	QueueReason         string
	Reused              bool
	ExistingSessionID   string
	// WorktreeID/DeviceID are the Hub-resolved session binding, used by the
	// same-machine single-session handoff. They may be empty for legacy hubs.
	WorktreeID string
	DeviceID   string
}

// TaskEvent is one row of a task's audit timeline.
type TaskEvent struct {
	ID            string
	WorkspaceID   string
	TaskID        string
	ActorType     string
	ActorAgentID  string
	ActorDeviceID string
	ActorUserID   string
	EventType     string
	FromColumnID  string
	ToColumnID    string
	PayloadJSON   string
	CreatedAt     time.Time
}

// TaskEventPage is one page of ListTaskEvents.
type TaskEventPage struct {
	Events        []TaskEvent
	NextPageToken string
}

// CreateTaskInput carries the optional fields a desktop quick-create sets.
type CreateTaskInput struct {
	WorkspaceID       string
	ColumnID          string
	Title             string
	Description       string
	Priority          string
	Position          string
	AssigneeAgentID   string
	WorktreeID        string
	PreferredDeviceID string
	ParentTaskID      string
	TagIDs            []string
	IdempotencyKey    string
}

// MoveTask moves a task into targetColumnID. An empty position asks the Hub to
// append; otherwise the caller passes a NUMERIC(20,10) position computed with
// PositionBetween/PositionAfter. A WIP rejection is returned wrapped in
// ErrWIPLimitExceeded.
func (c *Client) MoveTask(ctx context.Context, workspaceID, taskID, targetColumnID, position string, wipOverride bool, idempotencyKey string) (MoveTaskResult, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return MoveTaskResult{}, err
	}
	if strings.TrimSpace(position) == "" {
		tail, err := c.tailPosition(ctx, workspaceID, targetColumnID, taskID)
		if err != nil {
			return MoveTaskResult{}, err
		}
		position = tail
	}
	req := &taskv1.MoveTaskRequest{
		WorkspaceId:          workspaceID,
		TaskId:               taskID,
		TargetColumnId:       targetColumnID,
		Position:             position,
		WipOverrideConfirmed: wipOverride,
		IdempotencyKey:       idempotencyKey,
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[taskv1.MoveTaskResponse], error) {
		return c.task.MoveTask(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return MoveTaskResult{}, wrapBoardError(err)
	}
	return MoveTaskResult{
		Task:             BoardTaskFromProto(resp.GetTask()),
		Rebalanced:       resp.GetRebalanced(),
		AutoStarted:      resp.GetAutoStarted(),
		StartedSessionID: resp.GetStartedSessionId(),
		WorktreeID:       resp.GetWorktreeId(),
		DeviceID:         resp.GetDeviceId(),
		Queued:           resp.GetQueued(),
		QueueReason:      resp.GetQueueReason(),
	}, nil
}

// tailPosition computes the append position for a column from its current
// tasks, so a drop on empty column space orders after the last card even when
// the caller does not know the neighbour.
func (c *Client) tailPosition(ctx context.Context, workspaceID, columnID, excludeTaskID string) (string, error) {
	maxPos := ""
	pageToken := ""
	for {
		col := columnID
		resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[taskv1.ListTasksResponse], error) {
			return c.task.ListTasks(ctx, c.withAuth(connect.NewRequest(&taskv1.ListTasksRequest{
				WorkspaceId: workspaceID,
				ColumnId:    &col,
				PageSize:    200,
				PageToken:   pageToken,
			})))
		})
		if err != nil {
			return "", err
		}
		for _, t := range resp.GetTasks() {
			if t.GetId() == excludeTaskID || t.GetArchivedAt() != nil {
				continue
			}
			if pos := t.GetPosition(); pos != "" && ComparePositions(pos, maxPos) > 0 {
				maxPos = pos
			}
		}
		pageToken = resp.GetNextPageToken()
		if pageToken == "" {
			break
		}
	}
	return PositionAfter(maxPos)
}

// StartTaskSession launches an agent session for the task and returns its id.
// overrideToken/overrideNote are only sent when the caller repeats a start
// after the dependency gate wrote a token into the task graph.
func (c *Client) StartTaskSession(ctx context.Context, workspaceID, taskID, agentID, worktreeID, preferredDeviceID, maxBudgetUSD, idempotencyKey, overrideToken, overrideNote string) (StartTaskSessionResult, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return StartTaskSessionResult{}, err
	}
	req := &taskv1.StartTaskSessionRequest{
		WorkspaceId:       workspaceID,
		TaskId:            taskID,
		AgentId:           agentID,
		WorktreeId:        worktreeID,
		PreferredDeviceId: preferredDeviceID,
		MaxBudgetUsd:      maxBudgetUSD,
		IdempotencyKey:    idempotencyKey,
	}
	if strings.TrimSpace(overrideToken) != "" {
		req.DependencyOverrideConfirmed = true
		req.DependencyOverrideToken = strings.TrimSpace(overrideToken)
		req.DependencyOverrideNote = strings.TrimSpace(overrideNote)
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[taskv1.StartTaskSessionResponse], error) {
		return c.task.StartTaskSession(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return StartTaskSessionResult{}, wrapStartError(err)
	}
	out := StartTaskSessionResult{
		SessionID:         resp.GetSessionId(),
		SessionStatus:     resp.GetSessionStatus(),
		Task:              BoardTaskFromProto(resp.GetTask()),
		Queued:            resp.GetQueued(),
		QueuedSessionID:   resp.GetQueuedSessionId(),
		QueueReason:       resp.GetQueueReason(),
		Reused:            resp.GetReused(),
		ExistingSessionID: resp.GetExistingSessionId(),
		WorktreeID:        resp.GetWorktreeId(),
		DeviceID:          resp.GetDeviceId(),
	}
	if ts := resp.GetExecutionDeadlineAt(); ts != nil {
		out.ExecutionDeadlineAt = ts.AsTime()
	}
	return out, nil
}

// ArchiveTask archives (or unarchives) a task.
func (c *Client) ArchiveTask(ctx context.Context, workspaceID, taskID string, unarchive bool, idempotencyKey string) (BoardTask, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return BoardTask{}, err
	}
	req := &taskv1.ArchiveTaskRequest{
		WorkspaceId:    workspaceID,
		TaskId:         taskID,
		Unarchive:      unarchive,
		IdempotencyKey: idempotencyKey,
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[taskv1.ArchiveTaskResponse], error) {
		return c.task.ArchiveTask(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return BoardTask{}, err
	}
	return BoardTaskFromProto(resp.GetTask()), nil
}

// ListTaskEvents reads one page of a task's event timeline, newest first.
func (c *Client) ListTaskEvents(ctx context.Context, workspaceID, taskID, pageToken string) (TaskEventPage, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return TaskEventPage{}, err
	}
	req := &taskv1.ListTaskEventsRequest{
		WorkspaceId: workspaceID,
		TaskId:      taskID,
		PageSize:    50,
		PageToken:   pageToken,
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[taskv1.ListTaskEventsResponse], error) {
		return c.task.ListTaskEvents(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return TaskEventPage{}, err
	}
	out := TaskEventPage{NextPageToken: resp.GetNextPageToken()}
	for _, ev := range resp.GetEvents() {
		out.Events = append(out.Events, taskEventFromProto(ev))
	}
	return out, nil
}

// CreateTask creates a card in columnID and returns the Hub's representation.
func (c *Client) CreateTask(ctx context.Context, in CreateTaskInput) (BoardTask, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return BoardTask{}, err
	}
	req := &taskv1.CreateTaskRequest{
		WorkspaceId:       in.WorkspaceID,
		ColumnId:          in.ColumnID,
		Title:             in.Title,
		Description:       in.Description,
		Priority:          priorityFromString(in.Priority),
		Position:          in.Position,
		AssigneeAgentId:   in.AssigneeAgentID,
		WorktreeId:        in.WorktreeID,
		PreferredDeviceId: in.PreferredDeviceID,
		ParentTaskId:      in.ParentTaskID,
		TagIds:            in.TagIDs,
		IdempotencyKey:    in.IdempotencyKey,
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[taskv1.CreateTaskResponse], error) {
		return c.task.CreateTask(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return BoardTask{}, err
	}
	return BoardTaskFromProto(resp.GetTask()), nil
}

func wrapBoardError(err error) error {
	if err == nil {
		return nil
	}
	if connect.CodeOf(err) == connect.CodeFailedPrecondition &&
		strings.Contains(strings.ToLower(err.Error()), "wip limit") {
		return fmt.Errorf("%w: %v", ErrWIPLimitExceeded, err)
	}
	return err
}

func BoardTaskFromProto(t *taskv1.Task) BoardTask {
	if t == nil {
		return BoardTask{}
	}
	out := BoardTask{
		ID:                t.GetId(),
		ColumnID:          t.GetColumnId(),
		Title:             t.GetTitle(),
		Priority:          t.GetPriority().String(),
		ActiveSessionID:   t.GetActiveSessionId(),
		Position:          t.GetPosition(),
		Description:       t.GetDescription(),
		AssigneeAgentID:   t.GetAssigneeAgentId(),
		WorktreeID:        t.GetWorktreeId(),
		ParentTaskID:      t.GetParentTaskId(),
		PreferredDeviceID: t.GetPreferredDeviceId(),
		ReviewNote:        t.GetReviewNote(),
	}
	if ts := t.GetDueAt(); ts != nil {
		out.DueAt = ts.AsTime()
	}
	for _, link := range t.GetTags() {
		out.Tags = append(out.Tags, TaskTag{
			ID:         link.GetTagId(),
			Name:       link.GetTagName(),
			Color:      link.GetTagColor(),
			Source:     link.GetSource().String(),
			Confidence: link.GetConfidence(),
		})
	}
	if ts := t.GetUpdatedAt(); ts != nil {
		out.UpdatedAt = ts.AsTime()
	}
	return out
}

func boardColumnFromProto(col *taskv1.TaskColumn) BoardColumn {
	return BoardColumn{
		ID:        col.GetId(),
		Name:      col.GetName(),
		Category:  col.GetCategory().String(),
		IsDefault: col.GetIsDefault(),
		WIPLimit:  int(col.GetWipLimit()),
	}
}

func taskEventFromProto(ev *taskv1.TaskEvent) TaskEvent {
	if ev == nil {
		return TaskEvent{}
	}
	out := TaskEvent{
		ID:            ev.GetId(),
		WorkspaceID:   ev.GetWorkspaceId(),
		TaskID:        ev.GetTaskId(),
		ActorType:     ev.GetActorType().String(),
		ActorAgentID:  ev.GetActorAgentId(),
		ActorDeviceID: ev.GetActorDeviceId(),
		ActorUserID:   ev.GetActorUserId(),
		EventType:     ev.GetEventType().String(),
		FromColumnID:  ev.GetFromColumnId(),
		ToColumnID:    ev.GetToColumnId(),
		PayloadJSON:   ev.GetPayloadJson(),
	}
	if ts := ev.GetCreatedAt(); ts != nil {
		out.CreatedAt = ts.AsTime()
	}
	return out
}

func priorityFromString(p string) taskv1.TaskPriority {
	switch strings.ToUpper(strings.TrimSpace(strings.TrimPrefix(p, "TASK_PRIORITY_"))) {
	case "P0":
		return taskv1.TaskPriority_TASK_PRIORITY_P0
	case "P1":
		return taskv1.TaskPriority_TASK_PRIORITY_P1
	case "P2":
		return taskv1.TaskPriority_TASK_PRIORITY_P2
	case "P3":
		return taskv1.TaskPriority_TASK_PRIORITY_P3
	default:
		return taskv1.TaskPriority_TASK_PRIORITY_UNSPECIFIED
	}
}
