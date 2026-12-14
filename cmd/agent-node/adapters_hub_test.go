package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	"github.com/devcxl/agent-mesh/internal/node/gitops"
	"github.com/devcxl/agent-mesh/internal/node/runtime"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

func startHubClient(t *testing.T, handler hubv1connect.HubControlServiceHandler) hubv1connect.HubControlServiceClient {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(hubv1connect.NewHubControlServiceHandler(handler))
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return hubv1connect.NewHubControlServiceClient(ts.Client(), ts.URL)
}

func startApprovalClient(t *testing.T, handler hubv1connect.ApprovalServiceHandler) hubv1connect.ApprovalServiceClient {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(hubv1connect.NewApprovalServiceHandler(handler))
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return hubv1connect.NewApprovalServiceClient(ts.Client(), ts.URL)
}

// ---- block sink ------------------------------------------------------------

type fakeBlockPushHandler struct {
	hubv1connect.UnimplementedHubControlServiceHandler
	mu       sync.Mutex
	requests []*hubv1.PushMessageBlocksRequest
}

func (h *fakeBlockPushHandler) PushMessageBlocks(_ context.Context, req *connect.Request[hubv1.PushMessageBlocksRequest]) (*connect.Response[hubv1.PushMessageBlocksResponse], error) {
	h.mu.Lock()
	h.requests = append(h.requests, req.Msg)
	h.mu.Unlock()
	out := make([]*hubv1.PersistedMessageBlock, 0, len(req.Msg.GetBlocks()))
	for _, b := range req.Msg.GetBlocks() {
		out = append(out, &hubv1.PersistedMessageBlock{
			BlockId:    uuid.NewSHA1(uuid.NameSpaceOID, []byte("block:"+b.GetMessageId()+":"+b.GetToolCallId())).String(),
			MessageId:  b.GetMessageId(),
			SeqIndex:   b.GetSeqIndex(),
			IsFinal:    b.GetIsFinal(),
			ToolCallId: b.GetToolCallId(),
		})
	}
	return connect.NewResponse(&hubv1.PushMessageBlocksResponse{PersistedBlocks: out}), nil
}

func TestBlockSinkAdapterRemembersPersistedIDs(t *testing.T) {
	handler := &fakeBlockPushHandler{}
	adapter := &blockSinkAdapter{
		client:    startHubClient(t, handler),
		sessionID: uuid.New().String(),
		prefix:    "test-",
	}
	msgID := uuid.New()
	err := adapter.Push(context.Background(), []runtime.OutboundBlock{{
		AssembledBlock: protocol.AssembledBlock{
			MessageID:  msgID,
			SeqIndex:   0,
			BlockType:  protocol.BlockTypeToolUse,
			ToolCallID: "call_1",
			InputJSON:  `{"command":"echo hi"}`,
		},
		ToolName: "bash",
		Final:    true,
		Status:   runtime.MessageStatusCompleted,
	}})
	if err != nil {
		t.Fatalf("Push: %v", err)
	}
	blockID, ok := adapter.BlockIDForToolCall("call_1")
	if !ok || blockID == "" {
		t.Fatalf("block id not remembered: %q %v", blockID, ok)
	}
	want := uuid.NewSHA1(uuid.NameSpaceOID, []byte("block:"+msgID.String()+":call_1")).String()
	if blockID != want {
		t.Fatalf("block id = %s, want %s", blockID, want)
	}
	if _, ok := adapter.BlockIDForToolCall("missing"); ok {
		t.Fatal("unexpected id for unknown tool call")
	}
}

func TestBlockSinkIdempotencyKeyIncludesFullBlockIdentity(t *testing.T) {
	adapter := &blockSinkAdapter{sessionID: uuid.NewString(), prefix: "test-"}
	msgID := uuid.New()
	base := runtime.OutboundBlock{
		AssembledBlock: protocol.AssembledBlock{
			MessageID:  msgID,
			SeqIndex:   0,
			BlockType:  protocol.BlockTypeToolUse,
			ToolCallID: "call_1",
			InputJSON:  `{"command":"echo one"}`,
		},
		ToolName: "bash",
		Final:    true,
		Status:   runtime.MessageStatusCompleted,
	}
	key := func(mut func(*runtime.OutboundBlock)) string {
		b := base
		mut(&b)
		return adapter.idempotencyKey([]runtime.OutboundBlock{b})
	}
	orig := key(func(*runtime.OutboundBlock) {})

	variants := map[string]func(*runtime.OutboundBlock){
		"tool_call_id": func(b *runtime.OutboundBlock) { b.ToolCallID = "call_2" },
		"input_json":   func(b *runtime.OutboundBlock) { b.InputJSON = `{"command":"echo two"}` },
		"final":        func(b *runtime.OutboundBlock) { b.Final = false },
		"status":       func(b *runtime.OutboundBlock) { b.Status = runtime.MessageStatusStreaming },
		"block_type":   func(b *runtime.OutboundBlock) { b.BlockType = protocol.BlockTypeToolResult },
		"tool_name":    func(b *runtime.OutboundBlock) { b.ToolName = "pwsh" },
	}
	for name, mut := range variants {
		if got := key(mut); got == orig {
			t.Fatalf("%s variant collided with the base idempotency key", name)
		}
	}
	// The same batch must hash identically so a retry is actually idempotent.
	if again := key(func(*runtime.OutboundBlock) {}); again != orig {
		t.Fatalf("identical block hashed differently: %q vs %q", orig, again)
	}
}

// ---- approval --------------------------------------------------------------

type fakeApprovalHandler struct {
	hubv1connect.UnimplementedApprovalServiceHandler
	mu            sync.Mutex
	statuses      map[string][]hubv1.ApprovalStatus
	calls         map[string]int
	batchID       string
	approvals     []*hubv1.ToolApproval
	sessionFence  int64
	sessionStatus string
}

func (h *fakeApprovalHandler) ListSessionApprovals(_ context.Context, _ *connect.Request[hubv1.ListSessionApprovalsRequest]) (*connect.Response[hubv1.ListSessionApprovalsResponse], error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return connect.NewResponse(&hubv1.ListSessionApprovalsResponse{
		Approvals:                    append([]*hubv1.ToolApproval(nil), h.approvals...),
		SessionExecutionFencingToken: h.sessionFence,
		SessionStatus:                h.sessionStatus,
	}), nil
}

func (h *fakeApprovalHandler) CreateApprovalBatch(_ context.Context, req *connect.Request[hubv1.CreateApprovalBatchRequest]) (*connect.Response[hubv1.CreateApprovalBatchResponse], error) {
	h.mu.Lock()
	h.batchID = req.Msg.GetApprovalBatchId()
	if h.batchID == "" {
		h.batchID = uuid.New().String()
	}
	h.mu.Unlock()
	out := make([]*hubv1.ToolApproval, 0, len(req.Msg.GetItems()))
	for i, item := range req.Msg.GetItems() {
		out = append(out, &hubv1.ToolApproval{
			Id:        "approval-" + item.GetToolName() + "-" + string(rune('a'+i)),
			ToolName:  item.GetToolName(),
			Status:    hubv1.ApprovalStatus_APPROVAL_STATUS_PENDING,
			SessionId: req.Msg.GetSessionId(),
		})
	}
	return connect.NewResponse(&hubv1.CreateApprovalBatchResponse{
		ApprovalBatchId: h.batchID,
		Approvals:       out,
	}), nil
}

func (h *fakeApprovalHandler) GetApproval(_ context.Context, req *connect.Request[hubv1.GetApprovalRequest]) (*connect.Response[hubv1.GetApprovalResponse], error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	id := req.Msg.GetApprovalId()
	seq := h.statuses[id]
	idx := h.calls[id]
	if idx >= len(seq) {
		idx = len(seq) - 1
	}
	status := hubv1.ApprovalStatus_APPROVAL_STATUS_PENDING
	if len(seq) > 0 {
		status = seq[idx]
	}
	h.calls[id] = idx + 1
	appr := &hubv1.ToolApproval{Id: id, Status: status}
	switch status {
	case hubv1.ApprovalStatus_APPROVAL_STATUS_MODIFIED_APPROVED:
		appr.ModifiedArgumentsJson = `{"command":"echo modified"}`
		appr.DecisionNote = "edited"
	case hubv1.ApprovalStatus_APPROVAL_STATUS_REJECTED:
		appr.DecisionNote = "too risky"
	}
	return connect.NewResponse(&hubv1.GetApprovalResponse{Approval: appr, BatchPendingCount: 1, BatchTotalCount: int32(len(seq))}), nil
}

func TestApprovalAdapterWaitReturnsDecisions(t *testing.T) {
	handler := &fakeApprovalHandler{
		statuses: map[string][]hubv1.ApprovalStatus{
			"approval-bash-a": {
				hubv1.ApprovalStatus_APPROVAL_STATUS_PENDING,
				hubv1.ApprovalStatus_APPROVAL_STATUS_MODIFIED_APPROVED,
			},
			"approval-rm-b": {
				hubv1.ApprovalStatus_APPROVAL_STATUS_PENDING,
				hubv1.ApprovalStatus_APPROVAL_STATUS_REJECTED,
			},
		},
		calls: make(map[string]int),
	}
	adapter := newApprovalAdapter(startApprovalClient(t, handler), "ws-1", "sess-1")
	adapter.interval = 5 * time.Millisecond

	batch, err := adapter.CreateBatch(context.Background(), runtime.ApprovalBatchRequest{
		Items: []runtime.ApprovalItem{
			{ToolCallID: "call_bash", ToolName: "bash", MessageBlockID: uuid.NewString(), ArgumentsSnapshotJSON: `{}`},
			{ToolCallID: "call_rm", ToolName: "rm", MessageBlockID: uuid.NewString(), ArgumentsSnapshotJSON: `{}`},
		},
	})
	if err != nil {
		t.Fatalf("CreateBatch: %v", err)
	}
	if batch.BatchID == "" || len(batch.ApprovalIDs) != 2 {
		t.Fatalf("unexpected batch result: %+v", batch)
	}
	if batch.ApprovalIDs["call_bash"] != "approval-bash-a" {
		t.Fatalf("approval ids = %+v", batch.ApprovalIDs)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	resolutions, err := adapter.Wait(ctx, batch.BatchID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if len(resolutions) != 2 {
		t.Fatalf("resolutions = %+v", resolutions)
	}
	byCall := map[string]runtime.ApprovalResolution{}
	for _, r := range resolutions {
		byCall[r.ToolCallID] = r
	}
	bash := byCall["call_bash"]
	if !bash.Approved || !bash.Modified || bash.ModifiedArgumentsJSON != `{"command":"echo modified"}` {
		t.Fatalf("unexpected modified approval: %+v", bash)
	}
	rm := byCall["call_rm"]
	if !rm.Rejected || rm.Note != "too risky" {
		t.Fatalf("unexpected rejection: %+v", rm)
	}
}

func TestApprovalAdapterWaitHonoursContextDeadline(t *testing.T) {
	handler := &fakeApprovalHandler{
		statuses: map[string][]hubv1.ApprovalStatus{
			"approval-bash-a": {hubv1.ApprovalStatus_APPROVAL_STATUS_PENDING},
		},
		calls: make(map[string]int),
	}
	adapter := newApprovalAdapter(startApprovalClient(t, handler), "ws-1", "sess-1")
	adapter.interval = 5 * time.Millisecond
	batch, err := adapter.CreateBatch(context.Background(), runtime.ApprovalBatchRequest{
		Items: []runtime.ApprovalItem{{ToolCallID: "call_bash", ToolName: "bash", MessageBlockID: uuid.NewString()}},
	})
	if err != nil {
		t.Fatalf("CreateBatch: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	if _, err := adapter.Wait(ctx, batch.BatchID); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline exceeded, got %v", err)
	}
}

func TestApprovalAdapterWaitUnknownBatch(t *testing.T) {
	adapter := newApprovalAdapter(startApprovalClient(t, &fakeApprovalHandler{calls: map[string]int{}}), "ws", "sess")
	if _, err := adapter.Wait(context.Background(), "missing"); err == nil {
		t.Fatal("expected error for unknown batch")
	}
}

func TestApprovalAdapterRecoversBatchAfterRestart(t *testing.T) {
	blockID := uuid.NewString()
	handler := &fakeApprovalHandler{
		statuses: map[string][]hubv1.ApprovalStatus{
			"approval-bash-a": {
				hubv1.ApprovalStatus_APPROVAL_STATUS_PENDING,
				hubv1.ApprovalStatus_APPROVAL_STATUS_APPROVED,
			},
		},
		calls: make(map[string]int),
		approvals: []*hubv1.ToolApproval{{
			Id:                   "approval-bash-a",
			SessionId:            "sess-1",
			MessageBlockId:       blockID,
			ToolName:             "bash",
			Status:               hubv1.ApprovalStatus_APPROVAL_STATUS_PENDING,
			ApprovalBatchId:      "batch-1",
			ExpectedFencingToken: 4,
			CheckpointId:         "cp-1",
			ExpectedGitTreeSha:   "tree-1",
			CreatedAt:            timestamppb.Now(),
		}},
		sessionFence:  4,
		sessionStatus: "waiting_approval",
	}
	adapter := newApprovalAdapter(startApprovalClient(t, handler), "ws-1", "sess-1")
	adapter.interval = 5 * time.Millisecond

	records, err := adapter.ListSessionApprovals(context.Background())
	if err != nil {
		t.Fatalf("ListSessionApprovals: %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("records = %+v", records)
	}
	if records[0].BatchID != "batch-1" || records[0].MessageBlockID != blockID ||
		records[0].ExpectedFencingToken != 4 || records[0].Status != runtime.ApprovalStatusPending {
		t.Fatalf("recovered record = %+v", records[0])
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	resolutions, err := adapter.Wait(ctx, "batch-1")
	if err != nil {
		t.Fatalf("Wait after restart: %v", err)
	}
	if len(resolutions) != 1 {
		t.Fatalf("resolutions = %+v", resolutions)
	}
	if resolutions[0].ApprovalID != "approval-bash-a" || resolutions[0].MessageBlockID != blockID || !resolutions[0].Approved {
		t.Fatalf("recovered resolution = %+v", resolutions[0])
	}
}

type fakeCheckpointListHandler struct {
	hubv1connect.UnimplementedCheckpointServiceHandler
	checkpoints []*hubv1.Checkpoint
}

func (h *fakeCheckpointListHandler) ListCheckpoints(_ context.Context, _ *connect.Request[hubv1.ListCheckpointsRequest]) (*connect.Response[hubv1.ListCheckpointsResponse], error) {
	return connect.NewResponse(&hubv1.ListCheckpointsResponse{Checkpoints: h.checkpoints}), nil
}

func (h *fakeCheckpointListHandler) CreateCheckpoint(_ context.Context, req *connect.Request[hubv1.CreateCheckpointRequest]) (*connect.Response[hubv1.CreateCheckpointResponse], error) {
	id := "cp-anchor"
	ref := gitops.CheckpointRefPrefix + id
	return connect.NewResponse(&hubv1.CreateCheckpointResponse{Checkpoint: &hubv1.Checkpoint{
		Id: id, SessionId: req.Msg.GetSessionId(), WorktreeId: req.Msg.GetWorktreeId(),
		GitTreeSha: req.Msg.GetGitTreeSha(), GitRefName: ref, Label: req.Msg.GetLabel(),
	}}), nil
}

func TestCheckpointAdapterAnchorsReturnedTreeWithCheckpointID(t *testing.T) {
	repo := newRestoreRepo(t)
	if err := os.WriteFile(filepath.Join(repo.dir, "tracked.txt"), []byte("anchor-v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	snap, err := gitops.CreateSnapshot(context.Background(), repo.dir, gitops.SnapshotOptions{CheckpointID: "transient"})
	if err != nil {
		t.Fatal(err)
	}
	adapter := &checkpointAdapter{
		client:      startCheckpointListClient(t, &fakeCheckpointListHandler{}),
		workspaceID: "ws-1",
		sessionID:   "sess-1",
		worktreeID:  "wt-1",
		repoDir:     repo.dir,
	}
	res, err := adapter.CreateCheckpoint(context.Background(), runtime.CheckpointRequest{
		Label: "anchor-test",
		Tree: runtime.TreeState{
			HeadSHA: snap.HeadSHA, TreeSHA: snap.TreeSHA, Branch: snap.BranchName,
			HeadDetached: snap.HeadDetached, StageTreeSHA: snap.StageTreeSHA,
		},
	})
	if err != nil {
		t.Fatalf("CreateCheckpoint: %v", err)
	}
	if res.ID != "cp-anchor" || res.TreeSHA != snap.TreeSHA {
		t.Fatalf("result = %+v", res)
	}
	refSHA := strings.TrimSpace(runGitTest(t, repo.dir, "rev-parse", "refs/agent-checkpoints/cp-anchor"))
	if refSHA != snap.TreeSHA {
		t.Fatalf("anchor ref target = %q, want %q", refSHA, snap.TreeSHA)
	}
}

func startCheckpointListClient(t *testing.T, handler hubv1connect.CheckpointServiceHandler) hubv1connect.CheckpointServiceClient {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(hubv1connect.NewCheckpointServiceHandler(handler))
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return hubv1connect.NewCheckpointServiceClient(ts.Client(), ts.URL)
}

func TestCheckpointAdapterVerifyCheckpoint(t *testing.T) {
	handler := &fakeCheckpointListHandler{checkpoints: []*hubv1.Checkpoint{{
		Id:         "cp-1",
		SessionId:  "sess-1",
		GitTreeSha: "tree-1",
	}}}
	adapter := &checkpointAdapter{
		client:      startCheckpointListClient(t, handler),
		workspaceID: "ws-1",
		sessionID:   "sess-1",
		worktreeID:  "wt-1",
	}
	if err := adapter.VerifyCheckpoint(context.Background(), "cp-1", "tree-1"); err != nil {
		t.Fatalf("VerifyCheckpoint matching: %v", err)
	}
	if err := adapter.VerifyCheckpoint(context.Background(), "cp-1", "tree-2"); err == nil {
		t.Fatal("expected tree mismatch error")
	}
	if err := adapter.VerifyCheckpoint(context.Background(), "cp-missing", "tree-1"); err == nil {
		t.Fatal("expected missing checkpoint error")
	}
}

// ---- history ---------------------------------------------------------------

type fakeHistoryHandler struct {
	hubv1connect.UnimplementedHubControlServiceHandler
	snapshot *hubv1.SessionSnapshot
	pages    []*hubv1.ListMessagesResponse
	mu       sync.Mutex
	calls    int
}

func (h *fakeHistoryHandler) SubscribeSessionStream(_ context.Context, _ *connect.Request[hubv1.SubscribeSessionStreamRequest], stream *connect.ServerStream[hubv1.SubscribeSessionStreamResponse]) error {
	return stream.Send(&hubv1.SubscribeSessionStreamResponse{
		Payload: &hubv1.SubscribeSessionStreamResponse_Snapshot{Snapshot: h.snapshot},
	})
}

func (h *fakeHistoryHandler) ListMessages(_ context.Context, _ *connect.Request[hubv1.ListMessagesRequest]) (*connect.Response[hubv1.ListMessagesResponse], error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.calls >= len(h.pages) {
		return connect.NewResponse(&hubv1.ListMessagesResponse{}), nil
	}
	page := h.pages[h.calls]
	h.calls++
	return connect.NewResponse(page), nil
}

func TestHistoryAdapterFillsOlderPages(t *testing.T) {
	m1, m2, m3 := uuid.New(), uuid.New(), uuid.New()
	handler := &fakeHistoryHandler{
		snapshot: &hubv1.SessionSnapshot{
			SessionId:     uuid.New().String(),
			HeadMessageId: m3.String(),
			// Intentionally empty: force the ListMessages fallback.
		},
		pages: []*hubv1.ListMessagesResponse{
			{
				Messages: []*hubv1.SessionMessage{
					{Id: m2.String(), SessionId: uuid.New().String(), ParentId: m1.String(), Role: hubv1.MessageRole_MESSAGE_ROLE_USER},
					{Id: m3.String(), SessionId: uuid.New().String(), ParentId: m2.String(), Role: hubv1.MessageRole_MESSAGE_ROLE_ASSISTANT},
				},
				NextPageToken: "page-2",
			},
			{
				Messages: []*hubv1.SessionMessage{
					{Id: m1.String(), SessionId: uuid.New().String(), Role: hubv1.MessageRole_MESSAGE_ROLE_USER},
				},
			},
		},
	}
	adapter := &historyAdapter{client: startHubClient(t, handler), sessionID: uuid.New().String()}
	snap, err := adapter.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if len(snap.Messages) != 3 {
		t.Fatalf("messages = %d, want 3", len(snap.Messages))
	}
	if snap.Messages[0].ID != m1 || snap.Messages[1].ID != m2 || snap.Messages[2].ID != m3 {
		t.Fatalf("unexpected order: %+v", snap.Messages)
	}
	if handler.calls != 2 {
		t.Fatalf("ListMessages calls = %d, want 2", handler.calls)
	}
}
