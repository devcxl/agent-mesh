package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	"github.com/devcxl/agent-mesh/internal/hub/orchestrator"
)

func (e *Executor) registerTaskHandlers() {
	e.RegisterHandlerFunc("task_list", handleTaskList)
	e.RegisterHandlerFunc("task_create", handleTaskCreate)
	e.RegisterHandlerFunc("task_update", handleTaskUpdate)
	e.RegisterHandlerFunc("task_move", handleTaskMove)
	e.RegisterHandlerFunc("task_archive", handleTaskArchive)
	e.RegisterHandlerFunc("task_start_session", handleTaskStartSession)
}

func requireBoardService(hctx HandlerContext) (*orchestrator.BoardService, error) {
	if hctx.Board == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("task board service not configured"))
	}
	return hctx.Board, nil
}

func agentBoardActor(hctx HandlerContext) orchestrator.BoardActor {
	agentID := hctx.AgentID
	return orchestrator.BoardActor{
		ActorType: taskv1.ActorType_ACTOR_TYPE_AGENT,
		AgentID:   &agentID,
		DeviceID:  hctx.DeviceID,
		UserID:    hctx.Scope.UserID,
	}
}

// notifyTaskChanged invokes the optional post-commit observer for an
// agent-created/updated task. It runs in the same scoped workspace as the
// builtin execution and never propagates errors into the RPC path.
func notifyTaskChanged(ctx context.Context, hctx HandlerContext, rawTaskID, trigger string) {
	if hctx.TaskChangeHook == nil {
		return
	}
	taskID, err := uuid.Parse(strings.TrimSpace(rawTaskID))
	if err != nil || taskID == uuid.Nil {
		return
	}
	hctx.TaskChangeHook.TaskChanged(ctx, hctx.WorkspaceID, taskID, trigger)
}

func marshalProtoResult(msg proto.Message) (json.RawMessage, error) {
	raw, err := protojson.Marshal(msg)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(raw), nil
}

type taskListArgs struct {
	ColumnID        *string  `json:"column_id,omitempty"`
	TagIDs          []string `json:"tag_ids,omitempty"`
	IncludeArchived bool     `json:"include_archived,omitempty"`
	PageSize        int32    `json:"page_size,omitempty"`
	PageToken       string   `json:"page_token,omitempty"`
}

func handleTaskList(ctx context.Context, hctx HandlerContext, argsJSON json.RawMessage) (HandlerResult, error) {
	board, err := requireBoardService(hctx)
	if err != nil {
		return HandlerResult{}, err
	}
	var args taskListArgs
	if err := json.Unmarshal(argsJSON, &args); err != nil {
		return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, err)
	}
	req := &taskv1.ListTasksRequest{
		WorkspaceId:     hctx.WorkspaceID.String(),
		ColumnId:        args.ColumnID,
		TagIds:          args.TagIDs,
		IncludeArchived: args.IncludeArchived,
		PageSize:        args.PageSize,
		PageToken:       args.PageToken,
	}
	resp, err := board.ListTasksTx(ctx, hctx.Tx, hctx.WorkspaceID, req)
	if err != nil {
		return HandlerResult{}, err
	}
	raw, err := marshalProtoResult(resp)
	if err != nil {
		return HandlerResult{}, err
	}
	return HandlerResult{ResultJSON: raw}, nil
}

type taskCreateArgs struct {
	ColumnID          string   `json:"column_id,omitempty"`
	Title             string   `json:"title"`
	Description       string   `json:"description,omitempty"`
	Priority          string   `json:"priority,omitempty"`
	Position          string   `json:"position,omitempty"`
	AssigneeAgentID   string   `json:"assignee_agent_id,omitempty"`
	WorktreeID        string   `json:"worktree_id,omitempty"`
	PreferredDeviceID string   `json:"preferred_device_id,omitempty"`
	ParentTaskID      string   `json:"parent_task_id,omitempty"`
	DueAt             string   `json:"due_at,omitempty"`
	MetadataJSON      string   `json:"metadata_json,omitempty"`
	TagIDs            []string `json:"tag_ids,omitempty"`
}

func handleTaskCreate(ctx context.Context, hctx HandlerContext, argsJSON json.RawMessage) (HandlerResult, error) {
	board, err := requireBoardService(hctx)
	if err != nil {
		return HandlerResult{}, err
	}
	var args taskCreateArgs
	if err := json.Unmarshal(argsJSON, &args); err != nil {
		return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, err)
	}
	prio, err := parseTaskPriorityString(args.Priority)
	if err != nil {
		return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, err)
	}
	var dueTS *timestamppb.Timestamp
	if strings.TrimSpace(args.DueAt) != "" {
		t, err := time.Parse(time.RFC3339, strings.TrimSpace(args.DueAt))
		if err != nil {
			return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid due_at RFC3339 timestamp"))
		}
		dueTS = timestamppb.New(t)
	}

	req := &taskv1.CreateTaskRequest{
		WorkspaceId:       hctx.WorkspaceID.String(),
		ColumnId:          args.ColumnID,
		Title:             args.Title,
		Description:       args.Description,
		Priority:          prio,
		Position:          args.Position,
		AssigneeAgentId:   args.AssigneeAgentID,
		WorktreeId:        args.WorktreeID,
		PreferredDeviceId: args.PreferredDeviceID,
		ParentTaskId:      args.ParentTaskID,
		DueAt:             dueTS,
		MetadataJson:      args.MetadataJSON,
		TagIds:            args.TagIDs,
	}
	resp, pending, err := board.CreateTaskTx(ctx, hctx.Tx, agentBoardActor(hctx), hctx.WorkspaceID, req)
	if err != nil {
		return HandlerResult{}, err
	}
	raw, err := marshalProtoResult(resp)
	if err != nil {
		return HandlerResult{}, err
	}
	return HandlerResult{
		ResultJSON: raw,
		PostCommit: func(pubCtx context.Context) {
			board.PublishEvents(pubCtx, hctx.WorkspaceID, pending)
			notifyTaskChanged(pubCtx, hctx, resp.GetTask().GetId(), TaskChangeTriggerCreated)
		},
	}, nil
}

type taskUpdateArgs struct {
	TaskID            string  `json:"task_id"`
	Title             *string `json:"title,omitempty"`
	Description       *string `json:"description,omitempty"`
	Priority          *string `json:"priority,omitempty"`
	AssigneeAgentID   *string `json:"assignee_agent_id,omitempty"`
	WorktreeID        *string `json:"worktree_id,omitempty"`
	PreferredDeviceID *string `json:"preferred_device_id,omitempty"`
	DueAt             *string `json:"due_at,omitempty"`
	MetadataJSON      *string `json:"metadata_json,omitempty"`
	ReviewNote        *string `json:"review_note,omitempty"`
}

func handleTaskUpdate(ctx context.Context, hctx HandlerContext, argsJSON json.RawMessage) (HandlerResult, error) {
	board, err := requireBoardService(hctx)
	if err != nil {
		return HandlerResult{}, err
	}
	var args taskUpdateArgs
	if err := json.Unmarshal(argsJSON, &args); err != nil {
		return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, err)
	}

	req := &taskv1.UpdateTaskRequest{
		WorkspaceId:       hctx.WorkspaceID.String(),
		TaskId:            args.TaskID,
		Title:             args.Title,
		Description:       args.Description,
		AssigneeAgentId:   args.AssigneeAgentID,
		WorktreeId:        args.WorktreeID,
		PreferredDeviceId: args.PreferredDeviceID,
		MetadataJson:      args.MetadataJSON,
		ReviewNote:        args.ReviewNote,
	}
	if args.Priority != nil {
		prio, err := parseTaskPriorityString(*args.Priority)
		if err != nil {
			return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, err)
		}
		req.Priority = &prio
	}
	if args.DueAt != nil && strings.TrimSpace(*args.DueAt) != "" {
		t, err := time.Parse(time.RFC3339, strings.TrimSpace(*args.DueAt))
		if err != nil {
			return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid due_at RFC3339 timestamp"))
		}
		req.DueAt = timestamppb.New(t)
	}

	resp, pending, err := board.UpdateTaskTx(ctx, hctx.Tx, agentBoardActor(hctx), hctx.WorkspaceID, req)
	if err != nil {
		return HandlerResult{}, err
	}
	raw, err := marshalProtoResult(resp)
	if err != nil {
		return HandlerResult{}, err
	}
	return HandlerResult{
		ResultJSON: raw,
		PostCommit: func(pubCtx context.Context) {
			board.PublishEvents(pubCtx, hctx.WorkspaceID, pending)
			notifyTaskChanged(pubCtx, hctx, resp.GetTask().GetId(), TaskChangeTriggerUpdated)
		},
	}, nil
}

type taskMoveArgs struct {
	TaskID               string `json:"task_id"`
	TargetColumnID       string `json:"target_column_id"`
	Position             string `json:"position,omitempty"`
	WipOverrideConfirmed bool   `json:"wip_override_confirmed,omitempty"`
}

func handleTaskMove(ctx context.Context, hctx HandlerContext, argsJSON json.RawMessage) (HandlerResult, error) {
	board, err := requireBoardService(hctx)
	if err != nil {
		return HandlerResult{}, err
	}
	var args taskMoveArgs
	if err := json.Unmarshal(argsJSON, &args); err != nil {
		return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, err)
	}
	req := &taskv1.MoveTaskRequest{
		WorkspaceId:          hctx.WorkspaceID.String(),
		TaskId:               args.TaskID,
		TargetColumnId:       args.TargetColumnID,
		Position:             args.Position,
		WipOverrideConfirmed: args.WipOverrideConfirmed,
	}
	resp, pending, err := board.MoveTaskTx(ctx, hctx.Tx, agentBoardActor(hctx), hctx.WorkspaceID, req)
	if err != nil {
		return HandlerResult{}, err
	}
	raw, err := marshalProtoResult(resp)
	if err != nil {
		return HandlerResult{}, err
	}
	return HandlerResult{
		ResultJSON: raw,
		PostCommit: func(pubCtx context.Context) {
			board.PublishEvents(pubCtx, hctx.WorkspaceID, pending)
		},
	}, nil
}

type taskArchiveArgs struct {
	TaskID    string `json:"task_id"`
	Unarchive bool   `json:"unarchive,omitempty"`
}

func handleTaskArchive(ctx context.Context, hctx HandlerContext, argsJSON json.RawMessage) (HandlerResult, error) {
	board, err := requireBoardService(hctx)
	if err != nil {
		return HandlerResult{}, err
	}
	var args taskArchiveArgs
	if err := json.Unmarshal(argsJSON, &args); err != nil {
		return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, err)
	}
	req := &taskv1.ArchiveTaskRequest{
		WorkspaceId: hctx.WorkspaceID.String(),
		TaskId:      args.TaskID,
		Unarchive:   args.Unarchive,
	}
	resp, pending, err := board.ArchiveTaskTx(ctx, hctx.Tx, agentBoardActor(hctx), hctx.WorkspaceID, req)
	if err != nil {
		return HandlerResult{}, err
	}
	raw, err := marshalProtoResult(resp)
	if err != nil {
		return HandlerResult{}, err
	}
	return HandlerResult{
		ResultJSON: raw,
		PostCommit: func(pubCtx context.Context) {
			board.PublishEvents(pubCtx, hctx.WorkspaceID, pending)
		},
	}, nil
}

type taskStartSessionArgs struct {
	TaskID            string `json:"task_id"`
	AgentID           string `json:"agent_id,omitempty"`
	WorktreeID        string `json:"worktree_id,omitempty"`
	PreferredDeviceID string `json:"preferred_device_id,omitempty"`
	MaxBudgetUSD      string `json:"max_budget_usd,omitempty"`
}

func handleTaskStartSession(ctx context.Context, hctx HandlerContext, argsJSON json.RawMessage) (HandlerResult, error) {
	board, err := requireBoardService(hctx)
	if err != nil {
		return HandlerResult{}, err
	}
	var args taskStartSessionArgs
	if err := json.Unmarshal(argsJSON, &args); err != nil {
		return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, err)
	}
	req := &taskv1.StartTaskSessionRequest{
		WorkspaceId:       hctx.WorkspaceID.String(),
		TaskId:            args.TaskID,
		AgentId:           args.AgentID,
		WorktreeId:        args.WorktreeID,
		PreferredDeviceId: args.PreferredDeviceID,
		MaxBudgetUsd:      args.MaxBudgetUSD,
	}
	resp, pending, err := board.StartTaskSessionTx(ctx, hctx.Tx, agentBoardActor(hctx), hctx.WorkspaceID, req)
	if err != nil {
		return HandlerResult{}, err
	}
	raw, err := marshalProtoResult(resp)
	if err != nil {
		return HandlerResult{}, err
	}
	return HandlerResult{
		ResultJSON: raw,
		PostCommit: func(pubCtx context.Context) {
			board.PublishEvents(pubCtx, hctx.WorkspaceID, pending)
		},
	}, nil
}

func parseTaskPriorityString(s string) (taskv1.TaskPriority, error) {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "", "P2", "TASK_PRIORITY_P2":
		return taskv1.TaskPriority_TASK_PRIORITY_P2, nil
	case "P0", "TASK_PRIORITY_P0":
		return taskv1.TaskPriority_TASK_PRIORITY_P0, nil
	case "P1", "TASK_PRIORITY_P1":
		return taskv1.TaskPriority_TASK_PRIORITY_P1, nil
	case "P3", "TASK_PRIORITY_P3":
		return taskv1.TaskPriority_TASK_PRIORITY_P3, nil
	default:
		return taskv1.TaskPriority_TASK_PRIORITY_UNSPECIFIED, errors.New("invalid priority")
	}
}
