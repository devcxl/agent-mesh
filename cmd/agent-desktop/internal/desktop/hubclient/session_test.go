package hubclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

func TestDecodeSessionDeltaLegacyBlockDelta(t *testing.T) {
	payload := []byte(`{"type":"block_delta","message_id":"m1","seq_index":2,"block_type":"BLOCK_TYPE_TOOL_USE","content_delta":"{\"path\":","payload_json":"{\"x\":1}","tool_call_id":"call-1","is_final":true}`)
	ev, err := DecodeSessionDelta(payload)
	if err != nil {
		t.Fatal(err)
	}
	if ev.Kind != SessionEventBlockDelta || ev.Delta == nil {
		t.Fatalf("event = %+v", ev)
	}
	d := *ev.Delta
	if d.MessageID != "m1" || d.SeqIndex != 2 || d.BlockType != "tool_use" {
		t.Fatalf("delta = %+v", d)
	}
	if d.Delta != `{"path":` || d.Payload != `{"x":1}` || d.ToolCallID != "call-1" || !d.IsFinal {
		t.Fatalf("delta fields = %+v", d)
	}
}

func TestDecodeSessionDeltaProtoJSON(t *testing.T) {
	raw, err := protojson.Marshal(&hubv1.SubscribeSessionStreamResponse{
		EventId: "7:x",
		Payload: &hubv1.SubscribeSessionStreamResponse_BlockDelta{
			BlockDelta: &hubv1.BlockDeltaEvent{
				MessageId: "m2", SeqIndex: 1, BlockType: hubv1.BlockType_BLOCK_TYPE_THINKING,
				ContentDelta: "think", PayloadJson: `{"signature":"s"}`,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ev, err := DecodeSessionDelta(raw)
	if err != nil {
		t.Fatal(err)
	}
	if ev.Kind != SessionEventBlockDelta || ev.EventID != "7:x" {
		t.Fatalf("event = %+v", ev)
	}
	if ev.Delta.BlockType != "thinking" || ev.Delta.Delta != "think" {
		t.Fatalf("delta = %+v", ev.Delta)
	}

	statusRaw, _ := protojson.Marshal(&hubv1.SubscribeSessionStreamResponse{
		Payload: &hubv1.SubscribeSessionStreamResponse_StatusChanged{
			StatusChanged: &hubv1.SessionStatusEvent{
				PreviousStatus: hubv1.SessionStatus_SESSION_STATUS_ACTIVE,
				NewStatus:      hubv1.SessionStatus_SESSION_STATUS_COMPLETED,
				HeadMessageId:  "m9",
			},
		},
	})
	ev, err = DecodeSessionDelta(statusRaw)
	if err != nil {
		t.Fatal(err)
	}
	if ev.Kind != SessionEventStatus || ev.Status.NewStatus != "SESSION_STATUS_COMPLETED" || ev.Status.HeadMessageID != "m9" {
		t.Fatalf("status event = %+v", ev)
	}

	approvalRaw := []byte(`{"approvalRequired":{"approvalBatchId":"batch-1","approvals":[{"id":"a1"},{"id":"a2"}]}}`)
	ev, err = DecodeSessionDelta(approvalRaw)
	if err != nil {
		t.Fatal(err)
	}
	if ev.Kind != SessionEventApproval || ev.Approval.ApprovalBatchID != "batch-1" || ev.Approval.Count != 2 {
		t.Fatalf("approval event = %+v", ev)
	}

	unknown, err := DecodeSessionDelta([]byte(`{"type":"future_event","payload":{}}`))
	if err != nil || unknown.Kind != "" {
		t.Fatalf("unknown = %+v err %v", unknown, err)
	}
}

func TestStreamSessionEventsResumesCursor(t *testing.T) {
	var requests atomic.Int32
	var secondLastID atomic.Value
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/streams/sessions/s1", func(w http.ResponseWriter, r *http.Request) {
		switch requests.Add(1) {
		case 1:
			writeSSE(w, protocol.SSEEvent{
				ID: protocol.Cursor{Seq: 1, ID: "snap"}, Topic: "session/s1", Kind: protocol.SSEKindSnapshot,
				Payload: []byte(`{"session_id":"s1","workspace_id":"ws-1","status":"SESSION_STATUS_ACTIVE"}`),
			})
			writeSSE(w, protocol.SSEEvent{
				ID: protocol.Cursor{Seq: 2, ID: "d1"}, Topic: "session/s1", Kind: protocol.SSEKindDelta,
				Payload: []byte(`{"type":"block_delta","message_id":"m1","seq_index":0,"block_type":"BLOCK_TYPE_TEXT","content_delta":"hello"}`),
			})
		case 2:
			secondLastID.Store(r.Header.Get("Last-Event-ID"))
			writeSSE(w, protocol.SSEEvent{
				ID: protocol.Cursor{Seq: 3, ID: "s1"}, Topic: "session/s1", Kind: protocol.SSEKindDelta,
				Payload: []byte(`{"type":"status_changed","new_status":"SESSION_STATUS_COMPLETED"}`),
			})
			<-r.Context().Done()
		default:
			t.Error("unexpected extra connection")
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c, err := New(Config{BaseURL: srv.URL, Store: &MemoryTokenStore{}, DeviceID: "dev"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.SaveTokens(ctx, Tokens{AccessToken: "access-1"}); err != nil {
		t.Fatal(err)
	}

	var kinds []string
	var text string
	err = c.StreamSessionEvents(ctx, "s1", "", StreamConfig{ReconnectInitial: 10 * time.Millisecond}, SessionEventHandlers{
		OnEvent: func(ev SessionEvent) {
			kinds = append(kinds, ev.Kind)
			if ev.Delta != nil {
				text += ev.Delta.Delta
			}
			if ev.Kind == SessionEventStatus {
				cancel()
			}
		},
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("stream error: %v", err)
	}
	if text != "hello" {
		t.Fatalf("text = %q", text)
	}
	if len(kinds) != 3 || kinds[0] != SessionEventSnapshot || kinds[1] != SessionEventBlockDelta || kinds[2] != SessionEventStatus {
		t.Fatalf("kinds = %v", kinds)
	}
	if got, _ := secondLastID.Load().(string); got != "2:d1" {
		t.Fatalf("Last-Event-ID = %q", got)
	}
}

type fakeApprovalService struct {
	hubv1connect.UnimplementedApprovalServiceHandler
	mu      sync.Mutex
	req     *hubv1.ResolveApprovalRequest
	resolve *hubv1.ResolveApprovalResponse
	err     error
}

func (f *fakeApprovalService) ResolveApproval(_ context.Context, req *connect.Request[hubv1.ResolveApprovalRequest]) (*connect.Response[hubv1.ResolveApprovalResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.req = req.Msg
	if f.err != nil {
		return nil, f.err
	}
	return connect.NewResponse(f.resolve), nil
}

func TestResolveApproval(t *testing.T) {
	svc := &fakeApprovalService{resolve: &hubv1.ResolveApprovalResponse{
		Approval: &hubv1.ToolApproval{Id: "a1", Status: hubv1.ApprovalStatus_APPROVAL_STATUS_MODIFIED_APPROVED},
		WonCas:   true, RemainingPendingInBatch: 0, BatchWoken: true,
	}}
	mux := http.NewServeMux()
	path, handler := hubv1connect.NewApprovalServiceHandler(svc)
	mux.Handle(path, handler)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c, err := New(Config{BaseURL: srv.URL, Store: &MemoryTokenStore{}, DeviceID: "dev"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.SaveTokens(ctx, Tokens{AccessToken: "a"}); err != nil {
		t.Fatal(err)
	}
	res, err := c.ResolveApproval(ctx, "ws-1", "a1", "modified_approved", `{"path":"b"}`, "tested locally", "idem-1")
	if err != nil {
		t.Fatal(err)
	}
	if res.Approval.ID != "a1" || !res.WonCAS || !res.BatchWoken {
		t.Fatalf("result = %+v", res)
	}
	svc.mu.Lock()
	req := svc.req
	svc.mu.Unlock()
	if req.GetWorkspaceId() != "ws-1" || req.GetApprovalId() != "a1" {
		t.Fatalf("request = %+v", req)
	}
	if req.GetDecision() != hubv1.ApprovalDecision_APPROVAL_DECISION_MODIFIED_APPROVED {
		t.Fatalf("decision = %v", req.GetDecision())
	}
	if req.GetModifiedArgumentsJson() != `{"path":"b"}` || req.GetIdempotencyKey() != "idem-1" {
		t.Fatalf("request = %+v", req)
	}
	if req.GetDecisionNote() != "tested locally" {
		t.Fatalf("decision note = %q, want forwarded", req.GetDecisionNote())
	}
	if _, err := c.ResolveApproval(ctx, "ws-1", "a1", "maybe", "", "", ""); !errors.Is(err, ErrInvalidDecision) {
		t.Fatalf("invalid decision err = %v", err)
	}
}

type fakeCheckpointService struct {
	hubv1connect.UnimplementedCheckpointServiceHandler
	mu           sync.Mutex
	req          *hubv1.RestoreCheckpointRequest
	preflightReq *hubv1.PreflightRestoreCheckpointRequest
	listReq      *hubv1.ListCheckpointsRequest
	createReq    *hubv1.CreateCheckpointRequest
}

func (f *fakeCheckpointService) ListCheckpoints(_ context.Context, req *connect.Request[hubv1.ListCheckpointsRequest]) (*connect.Response[hubv1.ListCheckpointsResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listReq = req.Msg
	created := time.Unix(1700000000, 0)
	return connect.NewResponse(&hubv1.ListCheckpointsResponse{
		Checkpoints: []*hubv1.Checkpoint{
			{
				Id: "cp-2", WorkspaceId: "ws-1", SessionId: "s1", Label: "after fix",
				GitBranchName: "feat/x", GitTreeSha: "tree2", GitHeadSha: "head2",
				SessionSummarySnapshot: "sum", CreatedAt: timestamppb.New(created),
			},
			{
				Id: "cp-1", WorkspaceId: "ws-1", SessionId: "s1",
				IsSafetySnapshot: true, CreatedAt: timestamppb.New(created.Add(-time.Minute)),
			},
		},
		NextPageToken: "cursor-2",
	}), nil
}

func (f *fakeCheckpointService) CreateCheckpoint(_ context.Context, req *connect.Request[hubv1.CreateCheckpointRequest]) (*connect.Response[hubv1.CreateCheckpointResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createReq = req.Msg
	return connect.NewResponse(&hubv1.CreateCheckpointResponse{Checkpoint: &hubv1.Checkpoint{
		Id: "cp-new", WorkspaceId: req.Msg.GetWorkspaceId(), SessionId: req.Msg.GetSessionId(),
		MessageId: req.Msg.GetMessageId(), WorktreeId: req.Msg.GetWorktreeId(),
		Label: req.Msg.GetLabel(), CreatedAt: timestamppb.New(time.Unix(1700000000, 0)),
	}}), nil
}

func (f *fakeCheckpointService) PreflightRestoreCheckpoint(_ context.Context, req *connect.Request[hubv1.PreflightRestoreCheckpointRequest]) (*connect.Response[hubv1.PreflightRestoreCheckpointResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.preflightReq = req.Msg
	return connect.NewResponse(&hubv1.PreflightRestoreCheckpointResponse{
		Checkpoint: &hubv1.Checkpoint{
			Id: req.Msg.GetCheckpointId(), WorkspaceId: req.Msg.GetWorkspaceId(),
			SessionId: req.Msg.GetSessionId(), WorktreeId: req.Msg.GetWorktreeId(),
			Label: "before", GitTreeSha: "tree-pre", GitHeadSha: "head-pre",
		},
		CurrentHeadMessageId: "m-head",
		SessionStatus:        "waiting_input",
		WorktreeId:           req.Msg.GetWorktreeId(),
	}), nil
}

func (f *fakeCheckpointService) RestoreCheckpoint(_ context.Context, req *connect.Request[hubv1.RestoreCheckpointRequest]) (*connect.Response[hubv1.RestoreCheckpointResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.req = req.Msg
	return connect.NewResponse(&hubv1.RestoreCheckpointResponse{
		RestoredCheckpoint: &hubv1.Checkpoint{Id: req.Msg.GetCheckpointId(), Label: "before"},
		NewHeadMessageId:   "m-new",
		RestoredSummary:    "restored",
		SummaryRestored:    true,
	}), nil
}

func TestRestoreCheckpoint(t *testing.T) {
	svc := &fakeCheckpointService{}
	mux := http.NewServeMux()
	path, handler := hubv1connect.NewCheckpointServiceHandler(svc)
	mux.Handle(path, handler)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c, err := New(Config{BaseURL: srv.URL, Store: &MemoryTokenStore{}, DeviceID: "dev"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.SaveTokens(ctx, Tokens{AccessToken: "a"}); err != nil {
		t.Fatal(err)
	}
	res, err := c.RestoreCheckpoint(ctx, "ws-1", "s1", "cp-1", 42, true, "idem-2")
	if err != nil {
		t.Fatal(err)
	}
	if res.NewHeadMessageID != "m-new" || !res.SummaryRestored || res.Checkpoint.ID != "cp-1" {
		t.Fatalf("result = %+v", res)
	}
	svc.mu.Lock()
	req := svc.req
	svc.mu.Unlock()
	if req.GetFencingToken() != 42 || !req.GetCreateSafetySnapshot() || req.GetIdempotencyKey() != "idem-2" {
		t.Fatalf("request = %+v", req)
	}
	if req.GetSessionId() != "s1" || req.GetCheckpointId() != "cp-1" {
		t.Fatalf("request = %+v", req)
	}
}

func TestListCheckpoints(t *testing.T) {
	svc := &fakeCheckpointService{}
	mux := http.NewServeMux()
	path, handler := hubv1connect.NewCheckpointServiceHandler(svc)
	mux.Handle(path, handler)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c, err := New(Config{BaseURL: srv.URL, Store: &MemoryTokenStore{}, DeviceID: "dev"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.SaveTokens(ctx, Tokens{AccessToken: "a"}); err != nil {
		t.Fatal(err)
	}

	res, err := c.ListCheckpoints(ctx, "ws-1", "s1", "wt-1", true, 25, "cursor-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Checkpoints) != 2 || res.NextPageToken != "cursor-2" {
		t.Fatalf("result = %+v", res)
	}
	first := res.Checkpoints[0]
	if first.ID != "cp-2" || first.Label != "after fix" || first.GitBranchName != "feat/x" ||
		first.GitTreeSHA != "tree2" || first.SessionSummarySnapshot != "sum" || first.CreatedAt.Unix() != 1700000000 {
		t.Fatalf("checkpoint = %+v", first)
	}
	if !res.Checkpoints[1].IsSafetySnapshot {
		t.Fatalf("safety flag lost: %+v", res.Checkpoints[1])
	}

	svc.mu.Lock()
	req := svc.listReq
	svc.mu.Unlock()
	if req.GetWorkspaceId() != "ws-1" || req.GetSessionId() != "s1" || req.GetWorktreeId() != "wt-1" {
		t.Fatalf("request ids = %+v", req)
	}
	if !req.GetIncludeSafetySnapshots() || req.GetPageSize() != 25 || req.GetPageToken() != "cursor-1" {
		t.Fatalf("request paging = %+v", req)
	}

	if _, err := c.ListCheckpoints(ctx, "", "s1", "", false, 0, ""); err == nil {
		t.Fatal("missing workspace must fail locally")
	}
}

func TestCreateCheckpointSendsMinimalFields(t *testing.T) {
	svc := &fakeCheckpointService{}
	mux := http.NewServeMux()
	path, handler := hubv1connect.NewCheckpointServiceHandler(svc)
	mux.Handle(path, handler)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c, err := New(Config{BaseURL: srv.URL, Store: &MemoryTokenStore{}, DeviceID: "dev"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.SaveTokens(ctx, Tokens{AccessToken: "a"}); err != nil {
		t.Fatal(err)
	}
	cp, err := c.CreateCheckpoint(ctx, CreateCheckpointInput{
		WorkspaceID: "ws-1", SessionID: "s1", MessageID: "m1",
		WorktreeID: "wt-1", Label: "before refactor", IdempotencyKey: "idem-cp",
	})
	if err != nil {
		t.Fatal(err)
	}
	req := svc.createReq
	if req.GetWorkspaceId() != "ws-1" || req.GetSessionId() != "s1" || req.GetMessageId() != "m1" ||
		req.GetWorktreeId() != "wt-1" || req.GetLabel() != "before refactor" || req.GetIdempotencyKey() != "idem-cp" {
		t.Fatalf("request = %+v", req)
	}
	if cp.ID != "cp-new" || cp.Label != "before refactor" || cp.WorktreeID != "wt-1" || cp.CreatedAt.IsZero() {
		t.Fatalf("checkpoint = %+v", cp)
	}

	if _, err := c.CreateCheckpoint(ctx, CreateCheckpointInput{WorkspaceID: "ws-1", SessionID: "s1"}); err == nil {
		t.Fatal("missing message id must fail before the RPC")
	}
}
