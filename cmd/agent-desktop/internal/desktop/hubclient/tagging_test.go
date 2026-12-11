package hubclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	taggingv1 "github.com/devcxl/agent-mesh/gen/proto/tagging/v1"
	"github.com/devcxl/agent-mesh/gen/proto/tagging/v1/taggingv1connect"
	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
)

type taggingStub struct {
	taggingv1connect.UnimplementedTaggingServiceHandler

	mu      sync.Mutex
	lists   []*taggingv1.ListTagSuggestionsRequest
	accept  *taggingv1.AcceptTagSuggestionRequest
	dismiss *taggingv1.DismissTagSuggestionRequest
	tagList *taggingv1.ListTagsRequest
	upsert  *taggingv1.UpsertTagRequest
	archive *taggingv1.ArchiveTagRequest
	addReq  *taggingv1.AddTaskTagRequest
	remReq  *taggingv1.RemoveTaskTagRequest
	policy  *taggingv1.UpsertTaggingPolicyRequest
	reclass *taggingv1.ReclassifyTaskRequest
	getPol  int
	deny    bool
}

func (s *taggingStub) ListTagSuggestions(_ context.Context, req *connect.Request[taggingv1.ListTagSuggestionsRequest]) (*connect.Response[taggingv1.ListTagSuggestionsResponse], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lists = append(s.lists, req.Msg)
	if s.deny {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("denied"))
	}
	if req.Msg.GetPageToken() == "" {
		return connect.NewResponse(&taggingv1.ListTagSuggestionsResponse{
			Suggestions: []*taggingv1.TagSuggestion{{
				WorkspaceId: "ws-1", TaskId: "t1", TaskTitle: "Fix login",
				ClassifierRunId: "run-1", TagId: "tag-1", TagName: "bug",
				Reason: "stack trace", Confidence: "0.900",
				ClassifiedAt: timestamppb.New(time.Unix(1700000000, 0)),
			}},
			NextPageToken: "p2",
		}), nil
	}
	return connect.NewResponse(&taggingv1.ListTagSuggestionsResponse{
		Suggestions: []*taggingv1.TagSuggestion{{
			WorkspaceId: "ws-1", TaskId: "t2", TaskTitle: "Ship",
			ClassifierRunId: "run-2", ProposedName: "release", Reason: "notes", Confidence: "0.500",
		}},
	}), nil
}

func (s *taggingStub) AcceptTagSuggestion(_ context.Context, req *connect.Request[taggingv1.AcceptTagSuggestionRequest]) (*connect.Response[taggingv1.AcceptTagSuggestionResponse], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.accept = req.Msg
	if s.deny {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("denied"))
	}
	return connect.NewResponse(&taggingv1.AcceptTagSuggestionResponse{
		Link: &taskv1.TaskTagLink{
			TaskId: "t1", TagId: "tag-9", TagName: "bug", TagColor: "#e5484d",
			Source: taskv1.TagSource_TAG_SOURCE_CLASSIFIER, Confidence: "0.900",
		},
		Tag:        &taskv1.TaskTag{Id: "tag-9", Name: "bug", Color: "#e5484d"},
		TagCreated: true,
	}), nil
}

func (s *taggingStub) DismissTagSuggestion(_ context.Context, req *connect.Request[taggingv1.DismissTagSuggestionRequest]) (*connect.Response[taggingv1.DismissTagSuggestionResponse], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dismiss = req.Msg
	return connect.NewResponse(&taggingv1.DismissTagSuggestionResponse{Dismissed: true, ClassifierLinkRemoved: req.Msg.GetTagId() != ""}), nil
}

func (s *taggingStub) ListTags(_ context.Context, req *connect.Request[taggingv1.ListTagsRequest]) (*connect.Response[taggingv1.ListTagsResponse], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tagList = req.Msg
	return connect.NewResponse(&taggingv1.ListTagsResponse{Tags: []*taskv1.TaskTag{
		{Id: "tag-1", Name: "bug", Color: "#e5484d", Description: "defects"},
		{Id: "tag-2", Name: "old", Color: "#64748b", IsArchived: true, ParentTagId: "tag-1"},
	}}), nil
}

func (s *taggingStub) UpsertTag(_ context.Context, req *connect.Request[taggingv1.UpsertTagRequest]) (*connect.Response[taggingv1.UpsertTagResponse], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.upsert = req.Msg
	return connect.NewResponse(&taggingv1.UpsertTagResponse{
		Tag:     &taskv1.TaskTag{Id: "tag-3", Name: req.Msg.GetName(), Color: req.Msg.GetColor()},
		Created: true,
	}), nil
}

func (s *taggingStub) ArchiveTag(_ context.Context, req *connect.Request[taggingv1.ArchiveTagRequest]) (*connect.Response[taggingv1.ArchiveTagResponse], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.archive = req.Msg
	return connect.NewResponse(&taggingv1.ArchiveTagResponse{Tag: &taskv1.TaskTag{
		Id: req.Msg.GetTagId(), Name: "bug", IsArchived: req.Msg.GetArchive(),
	}}), nil
}

func (s *taggingStub) AddTaskTag(_ context.Context, req *connect.Request[taggingv1.AddTaskTagRequest]) (*connect.Response[taggingv1.AddTaskTagResponse], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.addReq = req.Msg
	if s.deny {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("denied"))
	}
	return connect.NewResponse(&taggingv1.AddTaskTagResponse{
		Link: &taskv1.TaskTagLink{
			TaskId: req.Msg.GetTaskId(), TagId: req.Msg.GetTagId(), TagName: "bug", TagColor: "#e5484d",
			Source: taskv1.TagSource_TAG_SOURCE_USER,
		},
		Created: true,
	}), nil
}

func (s *taggingStub) RemoveTaskTag(_ context.Context, req *connect.Request[taggingv1.RemoveTaskTagRequest]) (*connect.Response[taggingv1.RemoveTaskTagResponse], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.remReq = req.Msg
	if s.deny {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("denied"))
	}
	return connect.NewResponse(&taggingv1.RemoveTaskTagResponse{
		TaskId: req.Msg.GetTaskId(), TagId: req.Msg.GetTagId(), Removed: true,
	}), nil
}

func (s *taggingStub) GetTaggingPolicy(_ context.Context, req *connect.Request[taggingv1.GetTaggingPolicyRequest]) (*connect.Response[taggingv1.GetTaggingPolicyResponse], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.getPol++
	if s.policy == nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("no policy"))
	}
	return connect.NewResponse(&taggingv1.GetTaggingPolicyResponse{Policy: &taggingv1.TaggingPolicy{
		Id: "pol-1", WorkspaceId: req.Msg.GetWorkspaceId(), Enabled: true,
		ClassifyOnCreate: true, MinConfidence: "0.700", MaxTags: 4,
		ModelId: "model-1", ModelProviderId: "provider-1",
		ClassifierKind: "llm_structured", Strategy: "json_multi_label",
		Version: 3, RequestsPerMinute: 30,
	}}), nil
}

func (s *taggingStub) UpsertTaggingPolicy(_ context.Context, req *connect.Request[taggingv1.UpsertTaggingPolicyRequest]) (*connect.Response[taggingv1.UpsertTaggingPolicyResponse], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.policy = req.Msg
	if s.deny {
		return nil, connect.NewError(connect.CodeAborted, errors.New("policy version conflict"))
	}
	return connect.NewResponse(&taggingv1.UpsertTaggingPolicyResponse{
		Policy: &taggingv1.TaggingPolicy{
			Id: "pol-1", WorkspaceId: req.Msg.GetWorkspaceId(), Enabled: req.Msg.GetEnabled(),
			ClassifyOnCreate: req.Msg.GetClassifyOnCreate(), ClassifyOnUpdate: req.Msg.GetClassifyOnUpdate(),
			AllowNewTagSuggestions: req.Msg.GetAllowNewTagSuggestions(), AutoApply: req.Msg.GetAutoApply(),
			MinConfidence: req.Msg.GetMinConfidence(), MaxTags: req.Msg.GetMaxTags(),
			ModelId: req.Msg.GetModelId(), ModelProviderId: req.Msg.GetModelProviderId(),
			ClassifierKind: req.Msg.GetClassifierKind(), Strategy: req.Msg.GetStrategy(),
			CustomInstructions: req.Msg.GetCustomInstructions(), Version: req.Msg.GetExpectedVersion() + 1,
		},
		Created: req.Msg.GetExpectedVersion() == 0,
	}), nil
}

func (s *taggingStub) ReclassifyTask(_ context.Context, req *connect.Request[taggingv1.ReclassifyTaskRequest]) (*connect.Response[taggingv1.ReclassifyTaskResponse], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reclass = req.Msg
	if s.deny {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("policy disabled"))
	}
	return connect.NewResponse(&taggingv1.ReclassifyTaskResponse{RunId: "run-9", Queued: true, Status: "queued"}), nil
}

func newTaggingClient(t *testing.T, stub *taggingStub) *Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(taggingv1connect.NewTaggingServiceHandler(stub))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	c, err := New(Config{BaseURL: srv.URL, Store: &MemoryTokenStore{}, DeviceID: "dev"})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.SaveTokens(context.Background(), Tokens{AccessToken: "access-1"}); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestListTagSuggestionsPaginates(t *testing.T) {
	stub := &taggingStub{}
	c := newTaggingClient(t, stub)
	got, err := c.ListTagSuggestions(context.Background(), "ws-1", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("suggestions = %d, want 2", len(got))
	}
	if got[0].DisplayName() != "bug" || !got[0].CanDismiss() || got[0].Confidence != "0.900" {
		t.Fatalf("first = %+v", got[0])
	}
	if got[1].DisplayName() != "release" || !got[1].CanDismiss() {
		t.Fatalf("proposed suggestion = %+v", got[1])
	}
	if len(stub.lists) != 2 || stub.lists[1].GetPageToken() != "p2" {
		t.Fatalf("pagination requests = %+v", stub.lists)
	}
}

func TestAcceptTagSuggestionSendsFields(t *testing.T) {
	stub := &taggingStub{}
	c := newTaggingClient(t, stub)
	res, err := c.AcceptTagSuggestion(context.Background(), "ws-1", "t1", "run-1", "tag-1", "", "idem-1")
	if err != nil {
		t.Fatal(err)
	}
	if stub.accept.GetClassifierRunId() != "run-1" || stub.accept.GetTagId() != "tag-1" || stub.accept.GetIdempotencyKey() != "idem-1" {
		t.Fatalf("request = %+v", stub.accept)
	}
	if res.TagID != "tag-9" || !res.TagCreated || res.Tag.ID != "tag-9" || res.Source != "TAG_SOURCE_CLASSIFIER" {
		t.Fatalf("result = %+v", res)
	}
}

func TestDismissTagSuggestionMapsResult(t *testing.T) {
	stub := &taggingStub{}
	c := newTaggingClient(t, stub)
	res, err := c.DismissTagSuggestion(context.Background(), "ws-1", "t1", "tag-1", "", "run-1", "not relevant", "idem-2")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Dismissed || !res.ClassifierLinkRemoved {
		t.Fatalf("result = %+v", res)
	}
	if stub.dismiss.GetReason() != "not relevant" || stub.dismiss.GetTagId() != "tag-1" || stub.dismiss.GetProposedName() != "" {
		t.Fatalf("request = %+v", stub.dismiss)
	}
}

func TestDismissProposedSuggestionSendsName(t *testing.T) {
	stub := &taggingStub{}
	c := newTaggingClient(t, stub)
	if _, err := c.DismissTagSuggestion(context.Background(), "ws-1", "t1", "", "  Release ", "run-1", "", "idem-3"); err != nil {
		t.Fatal(err)
	}
	if stub.dismiss.GetTagId() != "" || stub.dismiss.GetProposedName() != "Release" {
		t.Fatalf("request = %+v", stub.dismiss)
	}
}

func TestListTagsIncludesArchived(t *testing.T) {
	stub := &taggingStub{}
	c := newTaggingClient(t, stub)
	tags, err := c.ListTags(context.Background(), "ws-1", true)
	if err != nil {
		t.Fatal(err)
	}
	if !stub.tagList.GetIncludeArchived() {
		t.Fatal("include_archived not forwarded")
	}
	if len(tags) != 2 || !tags[1].Archived || tags[1].ParentTagID != "tag-1" {
		t.Fatalf("tags = %+v", tags)
	}
}

func TestUpsertAndArchiveTag(t *testing.T) {
	stub := &taggingStub{}
	c := newTaggingClient(t, stub)
	up, err := c.UpsertTag(context.Background(), UpsertTagInput{
		WorkspaceID: "ws-1", Name: " bug ", Description: "defects", Color: "#e5484d", ParentTagID: "tag-1", IdempotencyKey: "idem-3",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !up.Created || up.Tag.Name != "bug" {
		t.Fatalf("upsert = %+v", up)
	}
	if stub.upsert.GetName() != "bug" || stub.upsert.GetParentTagId() != "tag-1" {
		t.Fatalf("upsert request = %+v", stub.upsert)
	}
	arch, err := c.ArchiveTag(context.Background(), "ws-1", "tag-1", true, "idem-4")
	if err != nil {
		t.Fatal(err)
	}
	if !arch.Archived || stub.archive.GetTagId() != "tag-1" || !stub.archive.GetArchive() {
		t.Fatalf("archive = %+v", arch)
	}
}

func TestTaggingPermissionDeniedIsTyped(t *testing.T) {
	c := newTaggingClient(t, &taggingStub{deny: true})
	_, err := c.ListTagSuggestions(context.Background(), "ws-1", "")
	if !IsPermissionDenied(err) {
		t.Fatalf("expected permission error, got %v", err)
	}
}

func TestAddRemoveTaskTag(t *testing.T) {
	stub := &taggingStub{}
	c := newTaggingClient(t, stub)
	ctx := context.Background()

	add, err := c.AddTaskTag(ctx, "ws-1", "t1", "tag-1", "idem-add")
	if err != nil {
		t.Fatal(err)
	}
	if stub.addReq.GetTaskId() != "t1" || stub.addReq.GetTagId() != "tag-1" || stub.addReq.GetIdempotencyKey() != "idem-add" {
		t.Fatalf("add request = %+v", stub.addReq)
	}
	if !add.Created || add.Tag.ID != "tag-1" || add.Tag.Source != "TAG_SOURCE_USER" || add.Tag.Name != "bug" {
		t.Fatalf("add result = %+v", add)
	}

	rem, err := c.RemoveTaskTag(ctx, "ws-1", "t1", "tag-1", "idem-remove")
	if err != nil {
		t.Fatal(err)
	}
	if stub.remReq.GetTaskId() != "t1" || stub.remReq.GetTagId() != "tag-1" || stub.remReq.GetIdempotencyKey() != "idem-remove" {
		t.Fatalf("remove request = %+v", stub.remReq)
	}
	if !rem.Removed || rem.TaskID != "t1" || rem.TagID != "tag-1" {
		t.Fatalf("remove result = %+v", rem)
	}
}

func TestTaggingPolicyReadWriteAndReclassify(t *testing.T) {
	stub := &taggingStub{}
	c := newTaggingClient(t, stub)
	ctx := context.Background()

	if _, err := c.GetTaggingPolicy(ctx, "ws-1"); !IsNotFound(err) {
		t.Fatalf("missing policy err = %v", err)
	}

	saved, err := c.UpsertTaggingPolicy(ctx, TaggingPolicyInput{
		WorkspaceID: "ws-1", Enabled: true, ClassifyOnCreate: true, ClassifyOnUpdate: false,
		AllowNewTagSuggestions: true, AutoApply: true, MinConfidence: "0.650", MaxTags: 3,
		ModelID: "model-1", ModelProviderID: "provider-1", ClassifierKind: "llm_structured",
		Strategy: "json_multi_label", CustomInstructions: "prefer bug", ExpectedVersion: 3,
		IdempotencyKey: "idem-policy",
	})
	if err != nil {
		t.Fatal(err)
	}
	req := stub.policy
	if req.GetExpectedVersion() != 3 || req.GetMinConfidence() != "0.650" || req.GetMaxTags() != 3 ||
		req.GetModelId() != "model-1" || req.GetModelProviderId() != "provider-1" ||
		req.GetClassifierKind() != "llm_structured" || req.GetStrategy() != "json_multi_label" ||
		req.GetCustomInstructions() != "prefer bug" || req.GetIdempotencyKey() != "idem-policy" {
		t.Fatalf("policy request = %+v", req)
	}
	if saved.Policy.Version != 4 || !saved.Policy.AutoApply || saved.Created {
		t.Fatalf("saved policy = %+v", saved)
	}

	policy, err := c.GetTaggingPolicy(ctx, "ws-1")
	if err != nil {
		t.Fatal(err)
	}
	if policy.ID != "pol-1" || !policy.Enabled || policy.Version != 3 || policy.MinConfidence != "0.700" ||
		policy.ModelID != "model-1" || policy.RequestsPerMinute != 30 {
		t.Fatalf("policy = %+v", policy)
	}

	rec, err := c.ReclassifyTask(ctx, "ws-1", "t1", true, "idem-reclass")
	if err != nil {
		t.Fatal(err)
	}
	if stub.reclass.GetTaskId() != "t1" || !stub.reclass.GetForce() || stub.reclass.GetIdempotencyKey() != "idem-reclass" {
		t.Fatalf("reclassify request = %+v", stub.reclass)
	}
	if !rec.Queued || rec.RunID != "run-9" || rec.Status != "queued" {
		t.Fatalf("reclassify result = %+v", rec)
	}

	stub.deny = true
	if _, err := c.UpsertTaggingPolicy(ctx, TaggingPolicyInput{WorkspaceID: "ws-1"}); !IsPolicyConflict(err) {
		t.Fatalf("conflict err = %v", err)
	}
}
