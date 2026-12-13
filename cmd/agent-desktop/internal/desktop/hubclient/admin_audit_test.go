package hubclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	"github.com/devcxl/agent-mesh/gen/proto/admin/v1/adminv1connect"
)

type auditStub struct {
	adminv1connect.UnimplementedAdminServiceHandler

	events *adminv1.ListAuditEventsResponse
	err    error

	lastRequest *adminv1.ListAuditEventsRequest
	calls       int
}

func (s *auditStub) ListAuditEvents(_ context.Context, req *connect.Request[adminv1.ListAuditEventsRequest]) (*connect.Response[adminv1.ListAuditEventsResponse], error) {
	s.calls++
	s.lastRequest = req.Msg
	if s.err != nil {
		return nil, s.err
	}
	if s.events == nil {
		return connect.NewResponse(&adminv1.ListAuditEventsResponse{}), nil
	}
	return connect.NewResponse(s.events), nil
}

func newAuditClient(t *testing.T, stub *auditStub) *Client {
	t.Helper()
	mux := http.NewServeMux()
	path, handler := adminv1connect.NewAdminServiceHandler(stub)
	mux.Handle(path, handler)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	now := time.Unix(1_700_000_000, 0)
	client, err := New(Config{
		BaseURL:  server.URL,
		Store:    &MemoryTokenStore{},
		DeviceID: "desktop-audit-test",
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := client.SaveTokens(context.Background(), Tokens{
		AccessToken:  "access",
		RefreshToken: "refresh",
		ExpiresAt:    now.Add(time.Hour),
	}); err != nil {
		t.Fatalf("SaveTokens: %v", err)
	}
	return client
}

func TestListAuditEventsMapsFiltersAndRows(t *testing.T) {
	created := time.Unix(1_700_000_000, 0)
	stub := &auditStub{events: &adminv1.ListAuditEventsResponse{
		TotalCount: 3,
		Events: []*adminv1.AuditEvent{
			{
				Id: "evt-task", Source: adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_TASK,
				EventType: "moved", ActorType: "user", ActorUserId: "u-1", ActorDeviceId: "d-1",
				TaskId: "t-1", SessionId: "s-1", Summary: `moved from "Todo" to "Doing"`,
				PayloadJson: `{"truncated":true}`, CreatedAt: timestamppb.New(created),
			},
			{
				Id: "evt-approval", Source: adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_APPROVAL,
				EventType: "approval.approved", ActorType: "user", ActorUserId: "u-2",
				TaskId: "t-1", SessionId: "s-1", ApprovalId: "a-1", Summary: "bash: reads env",
				CreatedAt: timestamppb.New(created.Add(time.Minute)),
			},
			{Id: "evt-unknown", Source: adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_UNSPECIFIED},
		},
	}}
	client := newAuditClient(t, stub)
	from := time.Unix(1_699_000_000, 0)
	to := time.Unix(1_699_500_000, 0)

	page, err := client.ListAuditEvents(context.Background(), ListAuditEventsInput{
		WorkspaceID:   "ws-1",
		Sources:       []string{AuditSourceApproval, AuditSourceTask},
		EventTypes:    []string{" moved ", "moved", "", "approval.approved"},
		ActorUserID:   " u-1 ",
		ActorDeviceID: " d-1 ",
		From:          from,
		To:            to,
		Limit:         5,
		Offset:        10,
	})
	if err != nil {
		t.Fatalf("ListAuditEvents: %v", err)
	}
	if stub.calls != 1 {
		t.Fatalf("calls = %d", stub.calls)
	}
	req := stub.lastRequest
	if req.GetWorkspaceId() != "ws-1" || req.GetLimit() != 5 || req.GetOffset() != 10 {
		t.Fatalf("request page = %+v", req)
	}
	if len(req.GetSource()) != 2 ||
		req.GetSource()[0] != adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_APPROVAL ||
		req.GetSource()[1] != adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_TASK {
		t.Fatalf("sources = %v", req.GetSource())
	}
	if types := req.GetEventType(); len(types) != 2 || types[0] != "moved" || types[1] != "approval.approved" {
		t.Fatalf("event types = %v", types)
	}
	if req.GetActorUserId() != "u-1" || req.GetActorDeviceId() != "d-1" {
		t.Fatalf("actors = %q/%q", req.GetActorUserId(), req.GetActorDeviceId())
	}
	if !req.GetFrom().AsTime().Equal(from) || !req.GetTo().AsTime().Equal(to) {
		t.Fatalf("window = %v/%v", req.GetFrom().AsTime(), req.GetTo().AsTime())
	}
	if page.Total != 3 || len(page.Events) != 3 {
		t.Fatalf("page = %+v", page)
	}
	task := page.Events[0]
	if task.Source != AuditSourceTask || task.EventType != "moved" || task.ActorUserID != "u-1" ||
		task.TaskID != "t-1" || task.SessionID != "s-1" || task.PayloadJSON != `{"truncated":true}` ||
		!task.CreatedAt.Equal(created) {
		t.Fatalf("task row = %+v", task)
	}
	approval := page.Events[1]
	if approval.Source != AuditSourceApproval || approval.ApprovalID != "a-1" ||
		approval.Summary != "bash: reads env" || approval.PayloadJSON != "" {
		t.Fatalf("approval row = %+v", approval)
	}
	if page.Events[2].Source != "" {
		t.Fatalf("unknown source mapped to %q", page.Events[2].Source)
	}
}

func TestListAuditEventsAllSourcesAndValidation(t *testing.T) {
	stub := &auditStub{}
	client := newAuditClient(t, stub)

	if _, err := client.ListAuditEvents(context.Background(), ListAuditEventsInput{
		WorkspaceID: "ws-1", Sources: []string{AuditSourceAll}, Limit: 20,
	}); err != nil {
		t.Fatalf("ListAuditEvents all: %v", err)
	}
	if len(stub.lastRequest.GetSource()) != 0 {
		t.Fatalf("all sourced request = %v", stub.lastRequest.GetSource())
	}

	if _, err := client.ListAuditEvents(context.Background(), ListAuditEventsInput{
		WorkspaceID: "ws-1", Sources: []string{"not-a-source"},
	}); err == nil {
		t.Fatal("unsupported source must fail before the RPC")
	}
	if stub.calls != 1 {
		t.Fatalf("unsupported source reached the Hub: calls=%d", stub.calls)
	}
}

func TestListAuditEventsDurableSourcesAndResourceIDs(t *testing.T) {
	stub := &auditStub{events: &adminv1.ListAuditEventsResponse{
		TotalCount: 1,
		Events: []*adminv1.AuditEvent{{
			Id: "evt-memory", Source: adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_MEMORY,
			EventType: "memory.deleted", ActorType: "user", ResourceType: "memory",
			ResourceId: "m-1", Summary: "memory.deleted", CreatedAt: timestamppb.Now(),
		}},
	}}
	client := newAuditClient(t, stub)
	page, err := client.ListAuditEvents(context.Background(), ListAuditEventsInput{
		WorkspaceID: "ws-1",
		Sources: []string{
			AuditSourceNotification, AuditSourceWorkspace, AuditSourceMember,
			AuditSourceDevice, AuditSourceCatalog, AuditSourceSecret, AuditSourceMemory,
		},
	})
	if err != nil {
		t.Fatalf("ListAuditEvents: %v", err)
	}
	got := stub.lastRequest.GetSource()
	want := []adminv1.AuditEventSource{
		adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_NOTIFICATION,
		adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_WORKSPACE,
		adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_MEMBER,
		adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_DEVICE,
		adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_CATALOG,
		adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_SECRET,
		adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_MEMORY,
	}
	if len(got) != len(want) {
		t.Fatalf("sources = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("source[%d] = %v, want %v", i, got[i], want[i])
		}
	}
	if len(page.Events) != 1 || page.Events[0].Source != AuditSourceMemory ||
		page.Events[0].ResourceType != "memory" || page.Events[0].ResourceID != "m-1" {
		t.Fatalf("event = %+v", page.Events)
	}
	if len(AuditDurableEventTypes) == 0 || AuditSourceValues()[0] != AuditSourceAll {
		t.Fatal("audit source/event-type lists are empty")
	}
}

func TestListAuditEventsMapsPermissionDenied(t *testing.T) {
	stub := &auditStub{err: connect.NewError(connect.CodePermissionDenied, nil)}
	client := newAuditClient(t, stub)

	_, err := client.ListAuditEvents(context.Background(), ListAuditEventsInput{WorkspaceID: "ws-1"})
	if !IsPermissionDenied(err) {
		t.Fatalf("ListAuditEvents err = %v, want PermissionDenied", err)
	}
}
