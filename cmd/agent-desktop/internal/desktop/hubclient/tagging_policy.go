package hubclient

import (
	"context"
	"strings"
	"time"

	"connectrpc.com/connect"

	taggingv1 "github.com/devcxl/agent-mesh/gen/proto/tagging/v1"
)

// TaggingPolicy is the workspace classifier configuration. ModelID and
// ModelProviderID are read-only derived values.
type TaggingPolicy struct {
	ID                     string
	WorkspaceID            string
	Enabled                bool
	ClassifyOnCreate       bool
	ClassifyOnUpdate       bool
	AllowNewTagSuggestions bool
	AutoApply              bool
	MinConfidence          string
	MaxTags                int32
	ModelID                string
	ModelProviderID        string
	ClassifierKind         string
	Strategy               string
	CustomInstructions     string
	MetadataJSON           string
	Version                int32
	RequestsPerMinute      int32
	CreatedAt              time.Time
	UpdatedAt              time.Time
}

// TaggingPolicyInput carries the editable policy fields. ExpectedVersion
// enables optimistic concurrency; zero means "no expectation".
type TaggingPolicyInput struct {
	WorkspaceID            string
	Enabled                bool
	ClassifyOnCreate       bool
	ClassifyOnUpdate       bool
	AllowNewTagSuggestions bool
	AutoApply              bool
	MinConfidence          string
	MaxTags                int32
	ModelID                string
	ModelProviderID        string
	ClassifierKind         string
	Strategy               string
	CustomInstructions     string
	MetadataJSON           string
	ExpectedVersion        int32
	IdempotencyKey         string
}

// TaggingPolicyResult is the outcome of UpsertTaggingPolicy.
type TaggingPolicyResult struct {
	Policy  TaggingPolicy
	Created bool
}

// ReclassifyResult is the outcome of ReclassifyTask.
type ReclassifyResult struct {
	RunID  string
	Queued bool
	Status string
}

// GetTaggingPolicy reads the single workspace policy. A workspace without a
// policy returns an error for which IsNotFound is true.
func (c *Client) GetTaggingPolicy(ctx context.Context, workspaceID string) (TaggingPolicy, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return TaggingPolicy{}, err
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[taggingv1.GetTaggingPolicyResponse], error) {
		return c.tagging.GetTaggingPolicy(ctx, c.withAuth(connect.NewRequest(&taggingv1.GetTaggingPolicyRequest{WorkspaceId: workspaceID})))
	})
	if err != nil {
		return TaggingPolicy{}, wrapAuthError(err)
	}
	return taggingPolicyFromProto(resp.GetPolicy()), nil
}

// UpsertTaggingPolicy creates or replaces the workspace policy.
func (c *Client) UpsertTaggingPolicy(ctx context.Context, in TaggingPolicyInput) (TaggingPolicyResult, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return TaggingPolicyResult{}, err
	}
	req := &taggingv1.UpsertTaggingPolicyRequest{
		WorkspaceId:            in.WorkspaceID,
		Enabled:                in.Enabled,
		ClassifyOnCreate:       in.ClassifyOnCreate,
		ClassifyOnUpdate:       in.ClassifyOnUpdate,
		AllowNewTagSuggestions: in.AllowNewTagSuggestions,
		AutoApply:              in.AutoApply,
		MinConfidence:          strings.TrimSpace(in.MinConfidence),
		MaxTags:                in.MaxTags,
		ModelId:                strings.TrimSpace(in.ModelID),
		ModelProviderId:        strings.TrimSpace(in.ModelProviderID),
		ClassifierKind:         strings.TrimSpace(in.ClassifierKind),
		Strategy:               strings.TrimSpace(in.Strategy),
		CustomInstructions:     strings.TrimSpace(in.CustomInstructions),
		MetadataJson:           in.MetadataJSON,
		IdempotencyKey:         in.IdempotencyKey,
		ExpectedVersion:        in.ExpectedVersion,
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[taggingv1.UpsertTaggingPolicyResponse], error) {
		return c.tagging.UpsertTaggingPolicy(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return TaggingPolicyResult{}, wrapAuthError(err)
	}
	return TaggingPolicyResult{
		Policy:  taggingPolicyFromProto(resp.GetPolicy()),
		Created: resp.GetCreated(),
	}, nil
}

// ReclassifyTask enqueues one classification run for an existing task. With
// force=true the create/update event gate is bypassed.
func (c *Client) ReclassifyTask(ctx context.Context, workspaceID, taskID string, force bool, idempotencyKey string) (ReclassifyResult, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return ReclassifyResult{}, err
	}
	req := &taggingv1.ReclassifyTaskRequest{
		WorkspaceId:    workspaceID,
		TaskId:         taskID,
		Force:          force,
		IdempotencyKey: idempotencyKey,
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[taggingv1.ReclassifyTaskResponse], error) {
		return c.tagging.ReclassifyTask(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return ReclassifyResult{}, wrapAuthError(err)
	}
	return ReclassifyResult{RunID: resp.GetRunId(), Queued: resp.GetQueued(), Status: resp.GetStatus()}, nil
}

// IsNotFound reports a Connect NotFound response (e.g. no tagging policy).
func IsNotFound(err error) bool { return connect.CodeOf(err) == connect.CodeNotFound }

// IsPolicyConflict reports the Hub's optimistic-concurrency rejection.
func IsPolicyConflict(err error) bool { return connect.CodeOf(err) == connect.CodeAborted }

// IsTagArchived reports the Hub's archived-tag rejection for AddTaskTag.
func IsTagArchived(err error) bool {
	return err != nil && connect.CodeOf(err) == connect.CodeFailedPrecondition &&
		strings.Contains(strings.ToLower(err.Error()), "archiv")
}

func taggingPolicyFromProto(p *taggingv1.TaggingPolicy) TaggingPolicy {
	if p == nil {
		return TaggingPolicy{}
	}
	out := TaggingPolicy{
		ID:                     p.GetId(),
		WorkspaceID:            p.GetWorkspaceId(),
		Enabled:                p.GetEnabled(),
		ClassifyOnCreate:       p.GetClassifyOnCreate(),
		ClassifyOnUpdate:       p.GetClassifyOnUpdate(),
		AllowNewTagSuggestions: p.GetAllowNewTagSuggestions(),
		AutoApply:              p.GetAutoApply(),
		MinConfidence:          p.GetMinConfidence(),
		MaxTags:                p.GetMaxTags(),
		ModelID:                p.GetModelId(),
		ModelProviderID:        p.GetModelProviderId(),
		ClassifierKind:         p.GetClassifierKind(),
		Strategy:               p.GetStrategy(),
		CustomInstructions:     p.GetCustomInstructions(),
		MetadataJSON:           p.GetMetadataJson(),
		Version:                p.GetVersion(),
		RequestsPerMinute:      p.GetRequestsPerMinute(),
	}
	if ts := p.GetCreatedAt(); ts != nil {
		out.CreatedAt = ts.AsTime()
	}
	if ts := p.GetUpdatedAt(); ts != nil {
		out.UpdatedAt = ts.AsTime()
	}
	return out
}

func firstNonEmptyString(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
