package tagging

import (
	"context"
	"errors"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	taggingv1 "github.com/devcxl/agent-mesh/gen/proto/tagging/v1"
	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/idempotency"
)

const (
	addTaskTagOperation    = "tagging.add_task_tag"
	removeTaskTagOperation = "tagging.remove_task_tag"
)

// requireWorkspaceWrite fails closed for read-only members and devices. It is
// evaluated inside the scoped transaction so app_can_write_workspace sees the
// same RLS GUCs as the subsequent writes.
func requireWorkspaceWrite(ctx context.Context, q *db.Queries, workspaceID uuid.UUID) error {
	allowed, err := q.TaggingCanWriteWorkspace(ctx, uuidToPG(workspaceID))
	if err != nil {
		return err
	}
	if !allowed {
		return ErrWorkspaceWriteDenied
	}
	return nil
}

// AddTaskTag links an existing vocabulary tag to a task as a manual user
// action. The link is persisted with source=user, the task's updated_at is
// bumped, and a tag_added task event records the actor. The operation is
// idempotent on (task_id, tag_id): re-adding an existing user link is a no-op
// that still returns the link, while an idempotency_key replays the exact
// first response without repeating side effects.
func (a *API) AddTaskTag(
	ctx context.Context,
	req *connect.Request[taggingv1.AddTaskTagRequest],
) (*connect.Response[taggingv1.AddTaskTagResponse], error) {
	workspaceID, scope, err := a.resolveScope(ctx, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, mapTaggingError(err)
	}
	taskID, err := parseUUIDField(req.Msg.GetTaskId(), "task_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	tagID, err := parseUUIDField(req.Msg.GetTagId(), "tag_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	var resp *taggingv1.AddTaskTagResponse
	var events []*taskv1.TaskEvent
	var idemKey string
	replayed := false
	err = db.WithScopeTx(ctx, a.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		idemKey = strings.TrimSpace(req.Msg.GetIdempotencyKey())
		if idemKey != "" {
			cached := &taggingv1.AddTaskTagResponse{}
			wasReplayed, err := idempotency.Acquire(ctx, tx, workspaceID, idemKey, addTaskTagOperation,
				req.Msg, cached, a.now(), defaultTaggingIdemTTL)
			if err != nil {
				return err
			}
			if wasReplayed {
				replayed = true
				resp = cached
				return nil
			}
		}

		q := db.New(tx)
		if err := requireWorkspaceWrite(ctx, q, workspaceID); err != nil {
			return err
		}
		// Both reads are workspace-scoped, so a task or tag owned by another
		// tenant is indistinguishable from a missing row (NotFound).
		if _, err := q.TaggingTaskRow(ctx, db.TaggingTaskRowParams{
			ID: uuidToPG(taskID), WorkspaceID: uuidToPG(workspaceID),
		}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrTaskNotFound
			}
			return err
		}
		tag, err := q.TaggingTagByID(ctx, db.TaggingTagByIDParams{
			ID: uuidToPG(tagID), WorkspaceID: uuidToPG(workspaceID),
		})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrTagNotFound
			}
			return err
		}
		if tag.IsArchived {
			return ErrTagArchived
		}

		changed, err := q.TaggingAddUserLink(ctx, db.TaggingAddUserLinkParams{
			TaskID:           uuidToPG(taskID),
			TagID:            uuidToPG(tagID),
			WorkspaceID:      uuidToPG(workspaceID),
			AssignedByUserID: uuidPtrToPG(scope.UserID),
		})
		if err != nil {
			return err
		}
		if changed > 0 {
			// Link first, then the task row: add and remove share this order,
			// so concurrent opposite operations on one link serialise instead
			// of deadlocking on the task row.
			if _, err := q.TaggingTouchTask(ctx, db.TaggingTouchTaskParams{
				ID: uuidToPG(taskID), WorkspaceID: uuidToPG(workspaceID),
			}); err != nil {
				return err
			}
			ev, err := appendTaskEvent(ctx, tx, workspaceID, taskID, scope,
				taskv1.TaskEventType_TASK_EVENT_TYPE_TAG_ADDED,
				map[string]any{
					"kind":     "tag_added",
					"task_id":  taskID.String(),
					"tag_id":   tagID.String(),
					"tag_name": tag.Name,
					"source":   "user",
				})
			if err != nil {
				return err
			}
			events = append(events, ev)
		}
		link, err := q.TaggingLinkByTaskTag(ctx, db.TaggingLinkByTaskTagParams{
			WorkspaceID: uuidToPG(workspaceID), TaskID: uuidToPG(taskID), TagID: uuidToPG(tagID),
		})
		if err != nil {
			return err
		}
		resp = &taggingv1.AddTaskTagResponse{
			Link:    linkRowToProto(link),
			Created: changed > 0,
		}
		if idemKey != "" {
			return idempotency.Complete(ctx, tx, workspaceID, idemKey, resp)
		}
		return nil
	})
	if err != nil {
		return nil, mapTaggingError(err)
	}
	if !replayed {
		for _, ev := range events {
			a.publishTaskEvent(ctx, workspaceID, ev)
		}
	}
	return connect.NewResponse(resp), nil
}

// RemoveTaskTag unlinks a tag from a task as a manual user action. Removing an
// absent link succeeds with removed=false. A real removal bumps the task's
// updated_at and appends a tag_removed task event.
func (a *API) RemoveTaskTag(
	ctx context.Context,
	req *connect.Request[taggingv1.RemoveTaskTagRequest],
) (*connect.Response[taggingv1.RemoveTaskTagResponse], error) {
	workspaceID, scope, err := a.resolveScope(ctx, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, mapTaggingError(err)
	}
	taskID, err := parseUUIDField(req.Msg.GetTaskId(), "task_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	tagID, err := parseUUIDField(req.Msg.GetTagId(), "tag_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	var resp *taggingv1.RemoveTaskTagResponse
	var events []*taskv1.TaskEvent
	var idemKey string
	replayed := false
	err = db.WithScopeTx(ctx, a.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		idemKey = strings.TrimSpace(req.Msg.GetIdempotencyKey())
		if idemKey != "" {
			cached := &taggingv1.RemoveTaskTagResponse{}
			wasReplayed, err := idempotency.Acquire(ctx, tx, workspaceID, idemKey, removeTaskTagOperation,
				req.Msg, cached, a.now(), defaultTaggingIdemTTL)
			if err != nil {
				return err
			}
			if wasReplayed {
				replayed = true
				resp = cached
				return nil
			}
		}

		q := db.New(tx)
		if err := requireWorkspaceWrite(ctx, q, workspaceID); err != nil {
			return err
		}
		if _, err := q.TaggingTaskRow(ctx, db.TaggingTaskRowParams{
			ID: uuidToPG(taskID), WorkspaceID: uuidToPG(workspaceID),
		}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrTaskNotFound
			}
			return err
		}
		// Archived tags are still removable so operators can clean up links
		// left behind by archiving; only AddTaskTag rejects them.
		tag, err := q.TaggingTagByID(ctx, db.TaggingTagByIDParams{
			ID: uuidToPG(tagID), WorkspaceID: uuidToPG(workspaceID),
		})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrTagNotFound
			}
			return err
		}

		removed, err := q.TaggingDeleteLink(ctx, db.TaggingDeleteLinkParams{
			WorkspaceID: uuidToPG(workspaceID), TaskID: uuidToPG(taskID), TagID: uuidToPG(tagID),
		})
		if err != nil {
			return err
		}
		if removed > 0 {
			if _, err := q.TaggingTouchTask(ctx, db.TaggingTouchTaskParams{
				ID: uuidToPG(taskID), WorkspaceID: uuidToPG(workspaceID),
			}); err != nil {
				return err
			}
			ev, err := appendTaskEvent(ctx, tx, workspaceID, taskID, scope,
				taskv1.TaskEventType_TASK_EVENT_TYPE_TAG_REMOVED,
				map[string]any{
					"kind":     "tag_removed",
					"task_id":  taskID.String(),
					"tag_id":   tagID.String(),
					"tag_name": tag.Name,
					"source":   "user",
				})
			if err != nil {
				return err
			}
			events = append(events, ev)
		}
		resp = &taggingv1.RemoveTaskTagResponse{
			TaskId:  taskID.String(),
			TagId:   tagID.String(),
			Removed: removed > 0,
		}
		if idemKey != "" {
			return idempotency.Complete(ctx, tx, workspaceID, idemKey, resp)
		}
		return nil
	})
	if err != nil {
		return nil, mapTaggingError(err)
	}
	if !replayed {
		for _, ev := range events {
			a.publishTaskEvent(ctx, workspaceID, ev)
		}
	}
	return connect.NewResponse(resp), nil
}
