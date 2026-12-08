package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	"github.com/devcxl/agent-mesh/gen/proto/task/v1/taskv1connect"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/idempotency"
)

var _ taskv1connect.TaskGraphServiceHandler = (*TaskGraphHandler)(nil)

const (
	defaultTaskGraphIdempotencyTTL = idempotency.DefaultTTL
	// TaskChangeTriggerCreated/Updated mirror tag_classification_policies.trigger_events
	// and are consumed by the tagging enqueue hook (issue #20).
	TaskChangeTriggerCreated = "task.created"
	TaskChangeTriggerUpdated = "task.updated"
)

// TaskGraphHandler is the ConnectRPC transport adapter over DepsService
// (issue #22). Keeping it separate from the domain service avoids overloading
// DepsService with request/response plumbing while sharing its scoped-tx
// helpers and event publisher.
type TaskGraphHandler struct {
	deps *DepsService
}

// NewTaskGraphHandler wires the TaskGraph RPC surface.
func NewTaskGraphHandler(deps *DepsService) *TaskGraphHandler {
	return &TaskGraphHandler{deps: deps}
}

// GetTaskGraph returns the dependency DAG, subtask tree and start-gate snapshot
// for one task using a single read transaction.
func (s *TaskGraphHandler) GetTaskGraph(
	ctx context.Context,
	req *connect.Request[taskv1.GetTaskGraphRequest],
) (*connect.Response[taskv1.GetTaskGraphResponse], error) {
	workspaceID, scope, taskID, err := s.resolveTarget(ctx, req.Msg.GetWorkspaceId(), req.Msg.GetTaskId())
	if err != nil {
		return nil, mapTaskGraphError(err)
	}
	var graph *taskv1.TaskGraph
	err = db.WithScopeReadOnlyTx(ctx, s.deps.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		var txErr error
		graph, txErr = buildTaskGraphTx(ctx, tx, workspaceID, taskID)
		return txErr
	})
	if err != nil {
		return nil, mapTaskGraphError(err)
	}
	return connect.NewResponse(&taskv1.GetTaskGraphResponse{Graph: graph}), nil
}

// AddTaskDependencies appends edges and returns the refreshed graph.
func (s *TaskGraphHandler) AddTaskDependencies(
	ctx context.Context,
	req *connect.Request[taskv1.AddTaskDependenciesRequest],
) (*connect.Response[taskv1.AddTaskDependenciesResponse], error) {
	workspaceID, scope, err := s.resolveWorkspace(ctx, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, mapTaskGraphError(err)
	}
	taskID, err := parseRequiredUUID(req.Msg.GetTaskId(), "task_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	dependsOn := make([]uuid.UUID, 0, len(req.Msg.GetDependsOnTaskIds()))
	for _, raw := range req.Msg.GetDependsOnTaskIds() {
		id, err := parseRequiredUUID(raw, "depends_on_task_ids")
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		dependsOn = append(dependsOn, id)
	}

	var resp *taskv1.AddTaskDependenciesResponse
	var pending []PendingBoardEvent
	var idemKey string
	var replayed bool
	err = db.WithScopeTx(ctx, s.deps.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		idemKey = strings.TrimSpace(req.Msg.GetIdempotencyKey())
		if idemKey != "" {
			cached := &taskv1.AddTaskDependenciesResponse{}
			wasReplayed, err := idempotency.Acquire(ctx, tx, workspaceID, idemKey, "task_graph.add_dependencies",
				req.Msg, cached, s.deps.now(), defaultTaskGraphIdempotencyTTL)
			if err != nil {
				return err
			}
			if wasReplayed {
				replayed = true
				resp = cached
				return nil
			}
		}
		change, events, err := s.deps.AddDependenciesTx(ctx, tx, workspaceID, taskID, dependsOn, s.deps.actorFromScope(scope))
		if err != nil {
			return err
		}
		pending = events
		graph, err := buildTaskGraphTx(ctx, tx, workspaceID, taskID)
		if err != nil {
			return err
		}
		resp = &taskv1.AddTaskDependenciesResponse{
			Graph:          graph,
			AddedTaskIds:   uuidStrings(change.Added),
			SkippedTaskIds: uuidStrings(change.Skipped),
		}
		if idemKey != "" {
			return idempotency.Complete(ctx, tx, workspaceID, idemKey, resp)
		}
		return nil
	})
	if err != nil {
		return nil, mapTaskGraphError(err)
	}
	if !replayed {
		s.deps.publishDepsEvents(ctx, workspaceID, pending)
	}
	return connect.NewResponse(resp), nil
}

// RemoveTaskDependency deletes one edge and returns the refreshed graph.
func (s *TaskGraphHandler) RemoveTaskDependency(
	ctx context.Context,
	req *connect.Request[taskv1.RemoveTaskDependencyRequest],
) (*connect.Response[taskv1.RemoveTaskDependencyResponse], error) {
	workspaceID, scope, err := s.resolveWorkspace(ctx, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, mapTaskGraphError(err)
	}
	taskID, err := parseRequiredUUID(req.Msg.GetTaskId(), "task_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	dependsOn, err := parseRequiredUUID(req.Msg.GetDependsOnTaskId(), "depends_on_task_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	var resp *taskv1.RemoveTaskDependencyResponse
	var pending []PendingBoardEvent
	var idemKey string
	var replayed bool
	err = db.WithScopeTx(ctx, s.deps.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		idemKey = strings.TrimSpace(req.Msg.GetIdempotencyKey())
		if idemKey != "" {
			cached := &taskv1.RemoveTaskDependencyResponse{}
			wasReplayed, err := idempotency.Acquire(ctx, tx, workspaceID, idemKey, "task_graph.remove_dependency",
				req.Msg, cached, s.deps.now(), defaultTaskGraphIdempotencyTTL)
			if err != nil {
				return err
			}
			if wasReplayed {
				replayed = true
				resp = cached
				return nil
			}
		}
		_, events, err := s.deps.RemoveDependencyTx(ctx, tx, workspaceID, taskID, dependsOn, s.deps.actorFromScope(scope))
		if err != nil {
			return err
		}
		pending = events
		graph, err := buildTaskGraphTx(ctx, tx, workspaceID, taskID)
		if err != nil {
			return err
		}
		resp = &taskv1.RemoveTaskDependencyResponse{Graph: graph}
		if idemKey != "" {
			return idempotency.Complete(ctx, tx, workspaceID, idemKey, resp)
		}
		return nil
	})
	if err != nil {
		return nil, mapTaskGraphError(err)
	}
	if !replayed {
		s.deps.publishDepsEvents(ctx, workspaceID, pending)
	}
	return connect.NewResponse(resp), nil
}

// DecomposeTask creates subtasks (plus intra-batch edges) under one parent.
func (s *TaskGraphHandler) DecomposeTask(
	ctx context.Context,
	req *connect.Request[taskv1.DecomposeTaskRequest],
) (*connect.Response[taskv1.DecomposeTaskResponse], error) {
	workspaceID, scope, err := s.resolveWorkspace(ctx, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, mapTaskGraphError(err)
	}
	parentID, err := parseRequiredUUID(req.Msg.GetTaskId(), "task_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	specs := make([]SubtaskSpec, 0, len(req.Msg.GetSubtasks()))
	for i, in := range req.Msg.GetSubtasks() {
		priority, err := taskPriorityFromProto(in.GetPriority())
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		spec := SubtaskSpec{
			Title:       in.GetTitle(),
			Description: in.GetDescription(),
			Priority:    priority,
			DependsOn:   make([]int, 0, len(in.GetDependsOnIndexes())),
		}
		if raw := strings.TrimSpace(in.GetColumnId()); raw != "" {
			col, err := uuid.Parse(raw)
			if err != nil || col == uuid.Nil {
				return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid column_id"))
			}
			spec.ColumnID = &col
		}
		for _, idx := range in.GetDependsOnIndexes() {
			if idx < 0 || int(idx) >= i {
				return nil, connect.NewError(connect.CodeInvalidArgument,
					fmt.Errorf("%w: index %d references %d", ErrSubtaskDependency, i, idx))
			}
			spec.DependsOn = append(spec.DependsOn, int(idx))
		}
		specs = append(specs, spec)
	}

	var resp *taskv1.DecomposeTaskResponse
	var pending []PendingBoardEvent
	var idemKey string
	var replayed bool
	err = db.WithScopeTx(ctx, s.deps.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		idemKey = strings.TrimSpace(req.Msg.GetIdempotencyKey())
		if idemKey != "" {
			cached := &taskv1.DecomposeTaskResponse{}
			wasReplayed, err := idempotency.Acquire(ctx, tx, workspaceID, idemKey, "task_graph.decompose_task",
				req.Msg, cached, s.deps.now(), defaultTaskGraphIdempotencyTTL)
			if err != nil {
				return err
			}
			if wasReplayed {
				replayed = true
				resp = cached
				return nil
			}
		}
		out, events, err := s.deps.DecomposeTaskTx(ctx, tx, workspaceID, parentID, specs, s.deps.actorFromScope(scope))
		if err != nil {
			return err
		}
		pending = events
		graph, err := buildTaskGraphTx(ctx, tx, workspaceID, parentID)
		if err != nil {
			return err
		}
		resp = &taskv1.DecomposeTaskResponse{Graph: graph, Created: make([]*taskv1.TaskDependencyRef, 0, len(out.Created))}
		for _, node := range out.Created {
			resp.Created = append(resp.Created, subtaskToRef(node))
		}
		if idemKey != "" {
			return idempotency.Complete(ctx, tx, workspaceID, idemKey, resp)
		}
		return nil
	})
	if err != nil {
		return nil, mapTaskGraphError(err)
	}
	if !replayed {
		s.deps.publishDepsEvents(ctx, workspaceID, pending)
	}
	return connect.NewResponse(resp), nil
}

// RejectReview records review feedback and returns the prompt to inject on restart.
func (s *TaskGraphHandler) RejectReview(
	ctx context.Context,
	req *connect.Request[taskv1.RejectReviewRequest],
) (*connect.Response[taskv1.RejectReviewResponse], error) {
	workspaceID, scope, taskID, err := s.resolveTarget(ctx, req.Msg.GetWorkspaceId(), req.Msg.GetTaskId())
	if err != nil {
		return nil, mapTaskGraphError(err)
	}
	var resp *taskv1.RejectReviewResponse
	var pending []PendingBoardEvent
	var idemKey string
	var replayed bool
	err = db.WithScopeTx(ctx, s.deps.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		idemKey = strings.TrimSpace(req.Msg.GetIdempotencyKey())
		if idemKey != "" {
			cached := &taskv1.RejectReviewResponse{}
			wasReplayed, err := idempotency.Acquire(ctx, tx, workspaceID, idemKey, "task_graph.reject_review",
				req.Msg, cached, s.deps.now(), defaultTaskGraphIdempotencyTTL)
			if err != nil {
				return err
			}
			if wasReplayed {
				replayed = true
				resp = cached
				return nil
			}
		}
		out, events, err := s.deps.RejectReviewTx(ctx, tx, workspaceID, taskID, req.Msg.GetReviewNote(), s.deps.actorFromScope(scope))
		if err != nil {
			return err
		}
		pending = events
		row, err := getTaskForUpdateTx(ctx, tx, workspaceID, taskID)
		if err != nil {
			return err
		}
		task, err := taskRowToProto(ctx, tx, workspaceID, row)
		if err != nil {
			return err
		}
		resp = &taskv1.RejectReviewResponse{
			Task:              task,
			NextSessionPrompt: out.Prompt,
			EventId:           out.EventID.String(),
		}
		if idemKey != "" {
			return idempotency.Complete(ctx, tx, workspaceID, idemKey, resp)
		}
		return nil
	})
	if err != nil {
		return nil, mapTaskGraphError(err)
	}
	if !replayed {
		s.deps.publishDepsEvents(ctx, workspaceID, pending)
	}
	return connect.NewResponse(resp), nil
}

// ResubmitReview clears review feedback after it has been addressed.
func (s *TaskGraphHandler) ResubmitReview(
	ctx context.Context,
	req *connect.Request[taskv1.ResubmitReviewRequest],
) (*connect.Response[taskv1.ResubmitReviewResponse], error) {
	workspaceID, scope, taskID, err := s.resolveTarget(ctx, req.Msg.GetWorkspaceId(), req.Msg.GetTaskId())
	if err != nil {
		return nil, mapTaskGraphError(err)
	}
	var resp *taskv1.ResubmitReviewResponse
	var pending []PendingBoardEvent
	var idemKey string
	var replayed bool
	err = db.WithScopeTx(ctx, s.deps.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		idemKey = strings.TrimSpace(req.Msg.GetIdempotencyKey())
		if idemKey != "" {
			cached := &taskv1.ResubmitReviewResponse{}
			wasReplayed, err := idempotency.Acquire(ctx, tx, workspaceID, idemKey, "task_graph.resubmit_review",
				req.Msg, cached, s.deps.now(), defaultTaskGraphIdempotencyTTL)
			if err != nil {
				return err
			}
			if wasReplayed {
				replayed = true
				resp = cached
				return nil
			}
		}
		events, err := s.deps.ResubmitForReviewTx(ctx, tx, workspaceID, taskID, s.deps.actorFromScope(scope))
		if err != nil {
			return err
		}
		pending = events
		row, err := getTaskForUpdateTx(ctx, tx, workspaceID, taskID)
		if err != nil {
			return err
		}
		task, err := taskRowToProto(ctx, tx, workspaceID, row)
		if err != nil {
			return err
		}
		resp = &taskv1.ResubmitReviewResponse{Task: task}
		if idemKey != "" {
			return idempotency.Complete(ctx, tx, workspaceID, idemKey, resp)
		}
		return nil
	})
	if err != nil {
		return nil, mapTaskGraphError(err)
	}
	if !replayed {
		s.deps.publishDepsEvents(ctx, workspaceID, pending)
	}
	return connect.NewResponse(resp), nil
}

func (s *TaskGraphHandler) resolveWorkspace(ctx context.Context, rawWorkspaceID string) (uuid.UUID, db.Scope, error) {
	trimmed := strings.TrimSpace(rawWorkspaceID)
	if trimmed != "" {
		requested, err := uuid.Parse(trimmed)
		if err != nil || requested == uuid.Nil {
			return uuid.Nil, db.Scope{}, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid workspace_id"))
		}
		scope, err := s.deps.scopedWorkspace(ctx, requested)
		if err != nil {
			return uuid.Nil, db.Scope{}, err
		}
		return requested, scope, nil
	}
	scope, err := s.deps.scopedWorkspace(ctx, uuid.Nil)
	if err != nil {
		return uuid.Nil, db.Scope{}, err
	}
	if scope.WorkspaceID == nil || *scope.WorkspaceID == uuid.Nil {
		return uuid.Nil, db.Scope{}, db.ErrMissingWorkspaceID
	}
	return *scope.WorkspaceID, scope, nil
}

func (s *TaskGraphHandler) resolveTarget(ctx context.Context, rawWorkspaceID, rawTaskID string) (uuid.UUID, db.Scope, uuid.UUID, error) {
	taskID, err := parseRequiredUUID(rawTaskID, "task_id")
	if err != nil {
		return uuid.Nil, db.Scope{}, uuid.Nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	workspaceID, scope, err := s.resolveWorkspace(ctx, rawWorkspaceID)
	return workspaceID, scope, taskID, err
}

func parseRequiredUUID(raw, field string) (uuid.UUID, error) {
	id, err := uuid.Parse(strings.TrimSpace(raw))
	if err != nil || id == uuid.Nil {
		return uuid.Nil, errors.New("invalid " + field)
	}
	return id, nil
}
