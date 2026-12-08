package hubclient

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect"

	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
)

// ErrStartBlocked marks a StartTaskSession rejection caused by unfinished
// dependency edges. The UI turns it into the blocked panel that offers an
// explicit override.
var ErrStartBlocked = errors.New("hubclient: task start blocked by unfinished dependencies")

// IsStartBlocked reports whether err is the Hub's dependency start gate.
func IsStartBlocked(err error) bool {
	return errors.Is(err, ErrStartBlocked)
}

// TaskRef is one endpoint in the task graph: a dependency, dependent, subtask
// or parent.
type TaskRef struct {
	TaskID         string
	Title          string
	ColumnID       string
	ColumnCategory string
	Archived       bool
}

// TaskGraph is the relationship snapshot plus the start-gate decision returned
// by TaskGraphService.GetTaskGraph.
type TaskGraph struct {
	TaskID         string
	Parent         TaskRef
	Dependencies   []TaskRef
	Dependents     []TaskRef
	Subtasks       []TaskRef
	StartAllowed   bool
	StartReason    string
	Unfinished     []TaskRef
	OverrideNeeded bool
	OverrideToken  string
}

// Blocked reports that the start gate refuses without an explicit override.
func (g TaskGraph) Blocked() bool {
	return !g.StartAllowed || g.OverrideNeeded || len(g.Unfinished) > 0
}

// SubtaskInput is one planner-provided child. DependsOnIndexes may only point
// at earlier entries in the same request.
type SubtaskInput struct {
	Title            string
	Description      string
	Priority         string
	ColumnID         string
	DependsOnIndexes []int32
}

// DecomposeInput carries the subtask batch for DecomposeTask.
type DecomposeInput struct {
	WorkspaceID    string
	TaskID         string
	Subtasks       []SubtaskInput
	IdempotencyKey string
}

// RejectReviewResult is the outcome of RejectReview.
type RejectReviewResult struct {
	Task              BoardTask
	NextSessionPrompt string
	EventID           string
}

// GetTaskGraph loads the dependency DAG, subtask tree and start gate for one
// task.
func (c *Client) GetTaskGraph(ctx context.Context, workspaceID, taskID string) (TaskGraph, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return TaskGraph{}, err
	}
	req := &taskv1.GetTaskGraphRequest{WorkspaceId: workspaceID, TaskId: taskID}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[taskv1.GetTaskGraphResponse], error) {
		return c.graph.GetTaskGraph(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return TaskGraph{}, wrapAuthError(err)
	}
	return graphFromProto(resp.GetGraph()), nil
}

// AddTaskDependencies adds edges and returns the refreshed graph plus the ids
// the Hub added and skipped.
func (c *Client) AddTaskDependencies(ctx context.Context, workspaceID, taskID string, dependsOn []string, idempotencyKey string) (TaskGraph, []string, []string, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return TaskGraph{}, nil, nil, err
	}
	req := &taskv1.AddTaskDependenciesRequest{
		WorkspaceId:      workspaceID,
		TaskId:           taskID,
		DependsOnTaskIds: dependsOn,
		IdempotencyKey:   idempotencyKey,
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[taskv1.AddTaskDependenciesResponse], error) {
		return c.graph.AddTaskDependencies(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return TaskGraph{}, nil, nil, wrapAuthError(err)
	}
	return graphFromProto(resp.GetGraph()), resp.GetAddedTaskIds(), resp.GetSkippedTaskIds(), nil
}

// RemoveTaskDependency deletes one edge and returns the refreshed graph.
func (c *Client) RemoveTaskDependency(ctx context.Context, workspaceID, taskID, dependsOnTaskID, idempotencyKey string) (TaskGraph, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return TaskGraph{}, err
	}
	req := &taskv1.RemoveTaskDependencyRequest{
		WorkspaceId:     workspaceID,
		TaskId:          taskID,
		DependsOnTaskId: dependsOnTaskID,
		IdempotencyKey:  idempotencyKey,
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[taskv1.RemoveTaskDependencyResponse], error) {
		return c.graph.RemoveTaskDependency(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return TaskGraph{}, wrapAuthError(err)
	}
	return graphFromProto(resp.GetGraph()), nil
}

// DecomposeTask creates subtasks under taskID and returns the refreshed graph.
func (c *Client) DecomposeTask(ctx context.Context, in DecomposeInput) (TaskGraph, []TaskRef, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return TaskGraph{}, nil, err
	}
	specs := make([]*taskv1.SubtaskSpec, 0, len(in.Subtasks))
	for _, sub := range in.Subtasks {
		specs = append(specs, &taskv1.SubtaskSpec{
			Title:            strings.TrimSpace(sub.Title),
			Description:      strings.TrimSpace(sub.Description),
			Priority:         priorityFromString(sub.Priority),
			ColumnId:         sub.ColumnID,
			DependsOnIndexes: sub.DependsOnIndexes,
		})
	}
	req := &taskv1.DecomposeTaskRequest{
		WorkspaceId:    in.WorkspaceID,
		TaskId:         in.TaskID,
		Subtasks:       specs,
		IdempotencyKey: in.IdempotencyKey,
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[taskv1.DecomposeTaskResponse], error) {
		return c.graph.DecomposeTask(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return TaskGraph{}, nil, wrapAuthError(err)
	}
	created := make([]TaskRef, 0, len(resp.GetCreated()))
	for _, ref := range resp.GetCreated() {
		created = append(created, refFromProto(ref))
	}
	return graphFromProto(resp.GetGraph()), created, nil
}

// RejectReview records review feedback; the Hub returns the prompt it will
// inject when the task is restarted.
func (c *Client) RejectReview(ctx context.Context, workspaceID, taskID, note, idempotencyKey string) (RejectReviewResult, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return RejectReviewResult{}, err
	}
	req := &taskv1.RejectReviewRequest{
		WorkspaceId:    workspaceID,
		TaskId:         taskID,
		ReviewNote:     strings.TrimSpace(note),
		IdempotencyKey: idempotencyKey,
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[taskv1.RejectReviewResponse], error) {
		return c.graph.RejectReview(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return RejectReviewResult{}, wrapAuthError(err)
	}
	return RejectReviewResult{
		Task:              BoardTaskFromProto(resp.GetTask()),
		NextSessionPrompt: resp.GetNextSessionPrompt(),
		EventID:           resp.GetEventId(),
	}, nil
}

// ResubmitReview clears the rejection and returns the task in review again.
func (c *Client) ResubmitReview(ctx context.Context, workspaceID, taskID, idempotencyKey string) (BoardTask, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return BoardTask{}, err
	}
	req := &taskv1.ResubmitReviewRequest{
		WorkspaceId:    workspaceID,
		TaskId:         taskID,
		IdempotencyKey: idempotencyKey,
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[taskv1.ResubmitReviewResponse], error) {
		return c.graph.ResubmitReview(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return BoardTask{}, wrapAuthError(err)
	}
	return BoardTaskFromProto(resp.GetTask()), nil
}

// wrapStartError maps the dependency gate and policy rejections to sentinels
// the app layer can branch on.
func wrapStartError(err error) error {
	if err == nil {
		return nil
	}
	if connect.CodeOf(err) == connect.CodeFailedPrecondition {
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "unfinished dependencies") || strings.Contains(msg, "start blocked") ||
			strings.Contains(msg, "override token") {
			return fmt.Errorf("%w: %v", ErrStartBlocked, err)
		}
	}
	return wrapAuthError(err)
}

func graphFromProto(g *taskv1.TaskGraph) TaskGraph {
	if g == nil {
		return TaskGraph{}
	}
	out := TaskGraph{
		TaskID:         g.GetTaskId(),
		Parent:         refFromProto(g.GetParent()),
		Dependencies:   refsFromProto(g.GetDependencies()),
		Dependents:     refsFromProto(g.GetDependents()),
		Subtasks:       refsFromProto(g.GetSubtasks()),
		StartAllowed:   g.GetStartAllowed(),
		StartReason:    g.GetStartReason(),
		Unfinished:     refsFromProto(g.GetUnfinishedDependencies()),
		OverrideNeeded: g.GetOverrideRequired(),
		OverrideToken:  g.GetOverrideToken(),
	}
	return out
}

func refsFromProto(refs []*taskv1.TaskDependencyRef) []TaskRef {
	out := make([]TaskRef, 0, len(refs))
	for _, ref := range refs {
		if ref == nil {
			continue
		}
		out = append(out, refFromProto(ref))
	}
	return out
}

func refFromProto(ref *taskv1.TaskDependencyRef) TaskRef {
	if ref == nil {
		return TaskRef{}
	}
	return TaskRef{
		TaskID:         ref.GetTaskId(),
		Title:          ref.GetTitle(),
		ColumnID:       ref.GetColumnId(),
		ColumnCategory: ref.GetColumnCategory().String(),
		Archived:       ref.GetArchived(),
	}
}
