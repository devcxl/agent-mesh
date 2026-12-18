package hubclient

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
)

const (
	// MaxTaskTitleLen mirrors the Hub's task title limit.
	MaxTaskTitleLen = 255
	// MaxTaskDescriptionLen is the desktop's reasonable description bound.
	// The Hub stores TEXT, so this is a client-side guard against pasting
	// megabytes into a task card.
	MaxTaskDescriptionLen = 20000
	// MaxReviewNoteLen mirrors the desktop's review-note bound.
	MaxReviewNoteLen = 2000
)

// UpdateTaskPatch carries only the fields the user changed. Nil means "leave
// unchanged"; the Hub uses proto3 optional presence for the same semantics, so
// unchanged fields never reach the wire.
type UpdateTaskPatch struct {
	Title       *string
	Description *string
	Priority    *string
	DueAt       *time.Time
	ClearDueAt  bool
	ReviewNote  *string
}

// Empty reports that the patch would not change anything.
func (p UpdateTaskPatch) Empty() bool {
	return p.Title == nil && p.Description == nil && p.Priority == nil && p.DueAt == nil && !p.ClearDueAt && p.ReviewNote == nil
}

// Validate checks the fields the desktop sends before the RPC. It mirrors the
// Hub's title/priority rules so a bad draft fails locally with a clear error.
func (p UpdateTaskPatch) Validate() error {
	if p.Title != nil {
		title := strings.TrimSpace(*p.Title)
		if title == "" {
			return errors.New("task title is required")
		}
		if len(title) > MaxTaskTitleLen {
			return fmt.Errorf("task title exceeds %d characters", MaxTaskTitleLen)
		}
	}
	if p.Description != nil && len([]rune(*p.Description)) > MaxTaskDescriptionLen {
		return fmt.Errorf("task description exceeds %d characters", MaxTaskDescriptionLen)
	}
	if p.ReviewNote != nil {
		note := strings.TrimSpace(*p.ReviewNote)
		if len([]rune(note)) > MaxReviewNoteLen {
			return fmt.Errorf("review note exceeds %d characters", MaxReviewNoteLen)
		}
	}
	if p.DueAt != nil && p.ClearDueAt {
		return errors.New("cannot specify both due_at and clear_due_at")
	}
	if p.Priority != nil {
		if priorityFromString(*p.Priority) == taskv1.TaskPriority_TASK_PRIORITY_UNSPECIFIED {
			return fmt.Errorf("unsupported task priority %q", *p.Priority)
		}
	}
	return nil
}

// UpdateTask patches an existing task and returns the Hub's representation.
// Only fields present in the patch are sent.
func (c *Client) UpdateTask(ctx context.Context, workspaceID, taskID string, patch UpdateTaskPatch, idempotencyKey string) (BoardTask, error) {
	if strings.TrimSpace(workspaceID) == "" || strings.TrimSpace(taskID) == "" {
		return BoardTask{}, errors.New("hubclient: workspace and task ids are required")
	}
	if patch.Empty() {
		return BoardTask{}, errors.New("hubclient: empty task patch")
	}
	if err := patch.Validate(); err != nil {
		return BoardTask{}, err
	}
	if err := c.ensureFresh(ctx, false); err != nil {
		return BoardTask{}, err
	}
	req := &taskv1.UpdateTaskRequest{
		WorkspaceId:    workspaceID,
		TaskId:         taskID,
		IdempotencyKey: idempotencyKey,
	}
	if patch.Title != nil {
		title := strings.TrimSpace(*patch.Title)
		req.Title = &title
	}
	if patch.Description != nil {
		desc := *patch.Description
		req.Description = &desc
	}
	if patch.Priority != nil {
		priority := priorityFromString(*patch.Priority)
		req.Priority = &priority
	}
	if patch.DueAt != nil {
		req.DueAt = timestamppb.New(patch.DueAt.UTC())
	} else if patch.ClearDueAt {
		req.ClearDueAt = true
	}
	if patch.ReviewNote != nil {
		note := strings.TrimSpace(*patch.ReviewNote)
		req.ReviewNote = &note
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[taskv1.UpdateTaskResponse], error) {
		return c.task.UpdateTask(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return BoardTask{}, wrapAuthError(err)
	}
	return BoardTaskFromProto(resp.GetTask()), nil
}
