package hubclient

import (
	"context"

	"connectrpc.com/connect"

	taggingv1 "github.com/devcxl/agent-mesh/gen/proto/tagging/v1"
)

// AddTaskTagResult is the outcome of AddTaskTag. Created is true when the link
// was inserted or promoted to source=user; a replay returns false.
type AddTaskTagResult struct {
	Tag     TaskTag
	Created bool
}

// RemoveTaskTagResult is the outcome of RemoveTaskTag. Removing an absent link
// is a successful no-op with Removed=false.
type RemoveTaskTagResult struct {
	TaskID  string
	TagID   string
	Removed bool
}

// AddTaskTag links an existing vocabulary tag to a task as a manual action.
func (c *Client) AddTaskTag(ctx context.Context, workspaceID, taskID, tagID, idempotencyKey string) (AddTaskTagResult, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return AddTaskTagResult{}, err
	}
	req := &taggingv1.AddTaskTagRequest{
		WorkspaceId:    workspaceID,
		TaskId:         taskID,
		TagId:          tagID,
		IdempotencyKey: idempotencyKey,
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[taggingv1.AddTaskTagResponse], error) {
		return c.tagging.AddTaskTag(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return AddTaskTagResult{}, wrapAuthError(err)
	}
	link := resp.GetLink()
	out := AddTaskTagResult{
		Created: resp.GetCreated(),
		Tag: TaskTag{
			ID:         link.GetTagId(),
			Name:       link.GetTagName(),
			Color:      link.GetTagColor(),
			Source:     link.GetSource().String(),
			Confidence: link.GetConfidence(),
		},
	}
	return out, nil
}

// RemoveTaskTag unlinks a tag from a task as a manual action.
func (c *Client) RemoveTaskTag(ctx context.Context, workspaceID, taskID, tagID, idempotencyKey string) (RemoveTaskTagResult, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return RemoveTaskTagResult{}, err
	}
	req := &taggingv1.RemoveTaskTagRequest{
		WorkspaceId:    workspaceID,
		TaskId:         taskID,
		TagId:          tagID,
		IdempotencyKey: idempotencyKey,
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[taggingv1.RemoveTaskTagResponse], error) {
		return c.tagging.RemoveTaskTag(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return RemoveTaskTagResult{}, wrapAuthError(err)
	}
	return RemoveTaskTagResult{
		TaskID:  firstNonEmptyString(resp.GetTaskId(), taskID),
		TagID:   firstNonEmptyString(resp.GetTagId(), tagID),
		Removed: resp.GetRemoved(),
	}, nil
}
