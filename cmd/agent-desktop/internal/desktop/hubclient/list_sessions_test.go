package hubclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
)

type sessionListStub struct {
	hubv1connect.UnimplementedHubControlServiceHandler

	mu  sync.Mutex
	req *hubv1.ListSessionsRequest
}

func (s *sessionListStub) ListSessions(_ context.Context, req *connect.Request[hubv1.ListSessionsRequest]) (*connect.Response[hubv1.ListSessionsResponse], error) {
	s.mu.Lock()
	s.req = req.Msg
	s.mu.Unlock()
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	return connect.NewResponse(&hubv1.ListSessionsResponse{
		Sessions: []*hubv1.SessionSummary{{
			Id:                "s1",
			WorkspaceId:       "ws-1",
			TaskId:            "t1",
			DeviceId:          "dev-1",
			Title:             "Launch checklist",
			Status:            hubv1.SessionStatus_SESSION_STATUS_WAITING_APPROVAL,
			CreatedAt:         timestamppb.New(created),
			UpdatedAt:         timestamppb.New(created.Add(time.Minute)),
			SpentUsd:          "1.250000",
			MaxBudgetUsd:      "5.000000",
			ReservedBudgetUsd: "0.500000",
			MessageCount:      4,
			CallChain:         []string{"root", "child"},
		}},
		TotalCount: 7,
	}), nil
}

func newSessionListClient(t *testing.T, stub *sessionListStub) *Client {
	t.Helper()
	mux := http.NewServeMux()
	path, handler := hubv1connect.NewHubControlServiceHandler(stub)
	mux.Handle(path, handler)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	c, err := New(Config{BaseURL: srv.URL, Store: &MemoryTokenStore{}, DeviceID: "dev"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.SaveTokens(ctx, Tokens{AccessToken: "access-1"}); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestListSessionsSendsFilterAndMapsPage(t *testing.T) {
	stub := &sessionListStub{}
	c := newSessionListClient(t, stub)

	page, err := c.ListSessions(context.Background(), "ws-1", SessionFilter{
		Status: SessionFilterWaiting,
		TaskID: "t1",
		Limit:  25,
		Offset: 50,
	})
	if err != nil {
		t.Fatal(err)
	}
	req := stub.req
	if req.GetWorkspaceId() != "ws-1" || req.GetTaskId() != "t1" {
		t.Fatalf("request workspace/task = %q/%q", req.GetWorkspaceId(), req.GetTaskId())
	}
	if req.GetStatus() != hubv1.SessionStatus_SESSION_STATUS_WAITING_APPROVAL {
		t.Fatalf("request status = %v", req.GetStatus())
	}
	if req.GetLimit() != 25 || req.GetOffset() != 50 {
		t.Fatalf("request limit/offset = %d/%d", req.GetLimit(), req.GetOffset())
	}
	if page.Total != 7 || len(page.Sessions) != 1 {
		t.Fatalf("page total/len = %d/%d", page.Total, len(page.Sessions))
	}
	summary := page.Sessions[0]
	if summary.ID != "s1" || summary.Title != "Launch checklist" || summary.Status != "WAITING_APPROVAL" {
		t.Fatalf("summary = %+v", summary)
	}
	if summary.CreatedAt.IsZero() || summary.UpdatedAt.IsZero() {
		t.Fatalf("timestamps not mapped: %+v", summary)
	}
	if summary.SpentUSD != "1.250000" || summary.MaxBudgetUSD != "5.000000" || summary.ReservedBudgetUSD != "0.500000" {
		t.Fatalf("budget = %+v", summary)
	}
	if summary.MessageCount != 4 || len(summary.CallChain) != 2 {
		t.Fatalf("count/chain = %d/%v", summary.MessageCount, summary.CallChain)
	}
}

func TestListSessionsAllLeavesStatusUnspecified(t *testing.T) {
	stub := &sessionListStub{}
	c := newSessionListClient(t, stub)
	if _, err := c.ListSessions(context.Background(), "ws-1", SessionFilter{Status: SessionFilterAll}); err != nil {
		t.Fatal(err)
	}
	if got := stub.req.GetStatus(); got != hubv1.SessionStatus_SESSION_STATUS_UNSPECIFIED {
		t.Fatalf("status = %v, want unspecified", got)
	}
}

func TestListSessionsRejectsBadInput(t *testing.T) {
	c := newSessionListClient(t, &sessionListStub{})
	if _, err := c.ListSessions(context.Background(), "", SessionFilter{}); err == nil {
		t.Fatal("empty workspace must be rejected")
	}
	if _, err := c.ListSessions(context.Background(), "ws-1", SessionFilter{Status: "bogus"}); err == nil {
		t.Fatal("unknown status must be rejected")
	}
	if _, err := c.ListSessions(context.Background(), "ws-1", SessionFilter{Limit: -1}); err == nil {
		t.Fatal("negative limit must be rejected")
	}
}

func TestSessionStatusValue(t *testing.T) {
	cases := map[string]hubv1.SessionStatus{
		"":          hubv1.SessionStatus_SESSION_STATUS_UNSPECIFIED,
		"all":       hubv1.SessionStatus_SESSION_STATUS_UNSPECIFIED,
		"active":    hubv1.SessionStatus_SESSION_STATUS_ACTIVE,
		"waiting":   hubv1.SessionStatus_SESSION_STATUS_WAITING_APPROVAL,
		"queued":    hubv1.SessionStatus_SESSION_STATUS_QUEUED,
		"completed": hubv1.SessionStatus_SESSION_STATUS_COMPLETED,
		"failed":    hubv1.SessionStatus_SESSION_STATUS_FAILED,
	}
	for filter, want := range cases {
		got, ok := SessionStatusValue(filter)
		if !ok || got != want {
			t.Errorf("SessionStatusValue(%q) = %v/%v, want %v", filter, got, ok, want)
		}
	}
	if _, ok := SessionStatusValue("bogus"); ok {
		t.Fatal("bogus filter must be rejected")
	}
}
