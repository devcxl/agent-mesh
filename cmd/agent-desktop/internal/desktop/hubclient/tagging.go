package hubclient

import (
	"context"
	"strings"
	"time"

	"connectrpc.com/connect"

	taggingv1 "github.com/devcxl/agent-mesh/gen/proto/tagging/v1"
	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
)

const taggingSuggestionPageSize = 200

// TagSuggestion is one pending classifier proposal (issue #20). TagID is set
// when the classifier matched an existing vocabulary tag; ProposedName is set
// only for allow-new-tag drafts. Dismissal is only supported for suggestions
// that carry a TagID.
type TagSuggestion struct {
	WorkspaceID     string
	TaskID          string
	TaskTitle       string
	ClassifierRunID string
	TagID           string
	TagName         string
	ProposedName    string
	Reason          string
	Confidence      string
	Source          string
	ClassifiedAt    time.Time
}

// DisplayName is the tag name the suggestion would apply.
func (s TagSuggestion) DisplayName() string {
	if s.TagName != "" {
		return s.TagName
	}
	return s.ProposedName
}

// CanDismiss reports whether the Hub can record a dismissal. Proposed-name
// suggestions have no tag row to dismiss (TaggingService answers
// InvalidArgument), so the UI hides the control for them.
func (s TagSuggestion) CanDismiss() bool { return s.TagID != "" }

// Tag is one vocabulary entry (task.v1.TaskTag). Archived tags are returned
// only when ListTags is called with includeArchived.
type Tag struct {
	ID           string
	WorkspaceID  string
	Name         string
	Description  string
	Color        string
	ParentTagID  string
	Archived     bool
	MetadataJSON string
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// SuggestionAcceptResult is the outcome of AcceptTagSuggestion.
type SuggestionAcceptResult struct {
	TaskID     string
	TagID      string
	TagName    string
	TagColor   string
	Source     string
	Confidence string
	Tag        Tag
	TagCreated bool
}

// SuggestionDismissResult is the outcome of DismissTagSuggestion.
type SuggestionDismissResult struct {
	Dismissed             bool
	ClassifierLinkRemoved bool
}

// UpsertTagInput carries the vocabulary form fields. An empty TagID creates (or
// updates by name); otherwise the tag is updated in place.
type UpsertTagInput struct {
	WorkspaceID    string
	TagID          string
	Name           string
	Description    string
	Color          string
	ParentTagID    string
	MetadataJSON   string
	IdempotencyKey string
}

// UpsertTagResult is the outcome of UpsertTag.
type UpsertTagResult struct {
	Tag     Tag
	Created bool
}

// ListTagSuggestions returns every pending suggestion for the workspace (or
// one task when taskID is set), newest first.
func (c *Client) ListTagSuggestions(ctx context.Context, workspaceID, taskID string) ([]TagSuggestion, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return nil, err
	}
	out := make([]TagSuggestion, 0)
	pageToken := ""
	for {
		req := &taggingv1.ListTagSuggestionsRequest{
			WorkspaceId: workspaceID,
			TaskId:      taskID,
			PageSize:    taggingSuggestionPageSize,
			PageToken:   pageToken,
		}
		resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[taggingv1.ListTagSuggestionsResponse], error) {
			return c.tagging.ListTagSuggestions(ctx, c.withAuth(connect.NewRequest(req)))
		})
		if err != nil {
			return nil, wrapAuthError(err)
		}
		for _, s := range resp.GetSuggestions() {
			out = append(out, suggestionFromProto(s))
		}
		pageToken = resp.GetNextPageToken()
		if pageToken == "" {
			return out, nil
		}
	}
}

// AcceptTagSuggestion links the tag (or creates it from proposedName) and
// returns the applied link. Exactly one of tagID/proposedName is required by
// the Hub.
func (c *Client) AcceptTagSuggestion(ctx context.Context, workspaceID, taskID, classifierRunID, tagID, proposedName, idempotencyKey string) (SuggestionAcceptResult, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return SuggestionAcceptResult{}, err
	}
	req := &taggingv1.AcceptTagSuggestionRequest{
		WorkspaceId:     workspaceID,
		TaskId:          taskID,
		ClassifierRunId: classifierRunID,
		TagId:           tagID,
		ProposedName:    strings.TrimSpace(proposedName),
		IdempotencyKey:  idempotencyKey,
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[taggingv1.AcceptTagSuggestionResponse], error) {
		return c.tagging.AcceptTagSuggestion(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return SuggestionAcceptResult{}, wrapAuthError(err)
	}
	out := SuggestionAcceptResult{
		Tag:        tagFromProto(resp.GetTag()),
		TagCreated: resp.GetTagCreated(),
	}
	if link := resp.GetLink(); link != nil {
		out.TaskID = link.GetTaskId()
		out.TagID = link.GetTagId()
		out.TagName = link.GetTagName()
		out.TagColor = link.GetTagColor()
		out.Source = link.GetSource().String()
		out.Confidence = link.GetConfidence()
	}
	if out.Tag.ID == "" {
		out.Tag = Tag{ID: out.TagID, Name: out.TagName, Color: out.TagColor}
	}
	return out, nil
}

// DismissTagSuggestion records a dismissal and removes the classifier link when
// one exists. tagID must be non-empty; proposed-name suggestions cannot be
// dismissed (the Hub rejects them and the UI hides the control).
func (c *Client) DismissTagSuggestion(ctx context.Context, workspaceID, taskID, tagID, classifierRunID, reason, idempotencyKey string) (SuggestionDismissResult, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return SuggestionDismissResult{}, err
	}
	req := &taggingv1.DismissTagSuggestionRequest{
		WorkspaceId:     workspaceID,
		TaskId:          taskID,
		TagId:           tagID,
		ClassifierRunId: classifierRunID,
		Reason:          strings.TrimSpace(reason),
		IdempotencyKey:  idempotencyKey,
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[taggingv1.DismissTagSuggestionResponse], error) {
		return c.tagging.DismissTagSuggestion(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return SuggestionDismissResult{}, wrapAuthError(err)
	}
	return SuggestionDismissResult{
		Dismissed:             resp.GetDismissed(),
		ClassifierLinkRemoved: resp.GetClassifierLinkRemoved(),
	}, nil
}

// ListTags returns the workspace vocabulary.
func (c *Client) ListTags(ctx context.Context, workspaceID string, includeArchived bool) ([]Tag, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return nil, err
	}
	req := &taggingv1.ListTagsRequest{WorkspaceId: workspaceID, IncludeArchived: includeArchived}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[taggingv1.ListTagsResponse], error) {
		return c.tagging.ListTags(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return nil, wrapAuthError(err)
	}
	out := make([]Tag, 0, len(resp.GetTags()))
	for _, t := range resp.GetTags() {
		out = append(out, tagFromProto(t))
	}
	return out, nil
}

// UpsertTag creates, restores or updates one vocabulary tag.
func (c *Client) UpsertTag(ctx context.Context, in UpsertTagInput) (UpsertTagResult, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return UpsertTagResult{}, err
	}
	req := &taggingv1.UpsertTagRequest{
		WorkspaceId:    in.WorkspaceID,
		TagId:          in.TagID,
		Name:           strings.TrimSpace(in.Name),
		Description:    strings.TrimSpace(in.Description),
		Color:          strings.TrimSpace(in.Color),
		ParentTagId:    in.ParentTagID,
		MetadataJson:   in.MetadataJSON,
		IdempotencyKey: in.IdempotencyKey,
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[taggingv1.UpsertTagResponse], error) {
		return c.tagging.UpsertTag(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return UpsertTagResult{}, wrapAuthError(err)
	}
	return UpsertTagResult{Tag: tagFromProto(resp.GetTag()), Created: resp.GetCreated()}, nil
}

// ArchiveTag archives or restores one vocabulary tag.
func (c *Client) ArchiveTag(ctx context.Context, workspaceID, tagID string, archive bool, idempotencyKey string) (Tag, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return Tag{}, err
	}
	req := &taggingv1.ArchiveTagRequest{
		WorkspaceId:    workspaceID,
		TagId:          tagID,
		Archive:        archive,
		IdempotencyKey: idempotencyKey,
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[taggingv1.ArchiveTagResponse], error) {
		return c.tagging.ArchiveTag(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return Tag{}, wrapAuthError(err)
	}
	return tagFromProto(resp.GetTag()), nil
}

func suggestionFromProto(s *taggingv1.TagSuggestion) TagSuggestion {
	if s == nil {
		return TagSuggestion{}
	}
	out := TagSuggestion{
		WorkspaceID:     s.GetWorkspaceId(),
		TaskID:          s.GetTaskId(),
		TaskTitle:       s.GetTaskTitle(),
		ClassifierRunID: s.GetClassifierRunId(),
		TagID:           s.GetTagId(),
		TagName:         s.GetTagName(),
		ProposedName:    s.GetProposedName(),
		Reason:          s.GetReason(),
		Confidence:      s.GetConfidence(),
		Source:          s.GetSource().String(),
	}
	if ts := s.GetClassifiedAt(); ts != nil {
		out.ClassifiedAt = ts.AsTime()
	}
	return out
}

func tagFromProto(t *taskv1.TaskTag) Tag {
	if t == nil {
		return Tag{}
	}
	out := Tag{
		ID:           t.GetId(),
		WorkspaceID:  t.GetWorkspaceId(),
		Name:         t.GetName(),
		Description:  t.GetDescription(),
		Color:        t.GetColor(),
		ParentTagID:  t.GetParentTagId(),
		Archived:     t.GetIsArchived(),
		MetadataJSON: t.GetMetadataJson(),
	}
	if ts := t.GetCreatedAt(); ts != nil {
		out.CreatedAt = ts.AsTime()
	}
	if ts := t.GetUpdatedAt(); ts != nil {
		out.UpdatedAt = ts.AsTime()
	}
	return out
}
