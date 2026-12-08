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

	mu       sync.Mutex
	lists    []*taggingv1.ListTagSuggestionsRequest
	accept   *taggingv1.AcceptTagSuggestionRequest
	dismiss  *taggingv1.DismissTagSuggestionRequest
	tagList  *taggingv1.ListTagsRequest
	upsert   *taggingv1.UpsertTagRequest
	archive  *taggingv1.ArchiveTagRequest
	deny     bool
	proposal int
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
	if s.proposal > 0 && req.Msg.GetTagId() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("dismissing a proposed-name suggestion is not supported"))
	}
	return connect.NewResponse(&taggingv1.DismissTagSuggestionResponse{Dismissed: true, ClassifierLinkRemoved: true}), nil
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
	if got[1].DisplayName() != "release" || got[1].CanDismiss() {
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

func TestDismissProposedSuggestionIsInvalidArgument(t *testing.T) {
	c := newTaggingClient(t, &taggingStub{proposal: 1})
	_, err := c.DismissTagSuggestion(context.Background(), "ws-1", "t1", "", "run-1", "", "")
	if !isInvalidArgument(err) {
		t.Fatalf("expected invalid argument, got %v", err)
	}
}

func isInvalidArgument(err error) bool {
	return connect.CodeOf(err) == connect.CodeInvalidArgument
}

func TestDismissTagSuggestionMapsResult(t *testing.T) {
	stub := &taggingStub{}
	c := newTaggingClient(t, stub)
	res, err := c.DismissTagSuggestion(context.Background(), "ws-1", "t1", "tag-1", "run-1", "not relevant", "idem-2")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Dismissed || !res.ClassifierLinkRemoved {
		t.Fatalf("result = %+v", res)
	}
	if stub.dismiss.GetReason() != "not relevant" || stub.dismiss.GetTagId() != "tag-1" {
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
