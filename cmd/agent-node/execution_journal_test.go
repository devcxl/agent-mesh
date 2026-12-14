package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	hubv1connect "github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	"github.com/devcxl/agent-mesh/internal/node/runtime"
)

type heartbeatFailureHandler struct {
	hubv1connect.UnimplementedHubControlServiceHandler
	calls    atomic.Int64
	err      error
	accepted bool
	reason   string
}

func (h *heartbeatFailureHandler) SessionHeartbeat(context.Context, *connect.Request[hubv1.SessionHeartbeatRequest]) (*connect.Response[hubv1.SessionHeartbeatResponse], error) {
	h.calls.Add(1)
	if h.err != nil {
		return nil, h.err
	}
	return connect.NewResponse(&hubv1.SessionHeartbeatResponse{Accepted: h.accepted, Reason: h.reason}), nil
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestApprovalWaiterSurfacesRepeatedHeartbeatErrors(t *testing.T) {
	cases := []struct {
		name     string
		handler  *heartbeatFailureHandler
		wantText string
	}{
		{
			name:     "rpc failure",
			handler:  &heartbeatFailureHandler{err: connect.NewError(connect.CodeUnavailable, errors.New("hub unavailable"))},
			wantText: "hub unavailable",
		},
		{
			name:     "rejected heartbeat",
			handler:  &heartbeatFailureHandler{accepted: false, reason: "approval_batch_not_current"},
			wantText: "approval_batch_not_current",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := startHubClient(t, tc.handler)
			var logs syncBuffer
			adapter := newApprovalAdapterWithHub(nil, client, "ws", "sess")
			adapter.logger = slog.New(slog.NewTextHandler(&logs, nil))
			adapter.waiterInterval = 5 * time.Millisecond
			reported := make(chan error, 32)
			adapter.onWaiterError = func(err error) {
				select {
				case reported <- err:
				default:
				}
			}
			cancel := adapter.startApprovalWaiter(context.Background(), uuid.NewString())
			defer cancel()

			select {
			case err := <-reported:
				if !strings.Contains(err.Error(), tc.wantText) {
					t.Fatalf("waiter error = %v, want %q", err, tc.wantText)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("waiter heartbeat failure was not surfaced")
			}
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				if tc.handler.calls.Load() >= 5 && strings.Contains(logs.String(), "approval waiter heartbeat failed") &&
					strings.Contains(logs.String(), "consecutive_failures=5") {
					return
				}
				time.Sleep(5 * time.Millisecond)
			}
			t.Fatalf("repeated heartbeat errors not surfaced in logs (calls=%d): %s", tc.handler.calls.Load(), logs.String())
		})
	}
}

type fakeExecutionClaimHandler struct {
	hubv1connect.UnimplementedApprovalServiceHandler
	mu         sync.Mutex
	getFound   bool
	getExec    *hubv1.ApprovalExecution
	claimState hubv1.ApprovalExecutionClaimState
	claimExec  *hubv1.ApprovalExecution
	claimWhy   string
	lastClaim  *hubv1.ClaimApprovalExecutionRequest
	lastGet    *hubv1.GetApprovalExecutionRequest
	lastDone   *hubv1.CompleteApprovalExecutionRequest
	doneExec   *hubv1.ApprovalExecution
	err        error
}

func (h *fakeExecutionClaimHandler) GetApprovalExecution(_ context.Context, req *connect.Request[hubv1.GetApprovalExecutionRequest]) (*connect.Response[hubv1.GetApprovalExecutionResponse], error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lastGet = req.Msg
	if h.err != nil {
		return nil, h.err
	}
	return connect.NewResponse(&hubv1.GetApprovalExecutionResponse{Found: h.getFound, Execution: h.getExec}), nil
}

func (h *fakeExecutionClaimHandler) ClaimApprovalExecution(_ context.Context, req *connect.Request[hubv1.ClaimApprovalExecutionRequest]) (*connect.Response[hubv1.ClaimApprovalExecutionResponse], error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lastClaim = req.Msg
	if h.err != nil {
		return nil, h.err
	}
	return connect.NewResponse(&hubv1.ClaimApprovalExecutionResponse{
		State: h.claimState, Execution: h.claimExec, Reason: h.claimWhy,
	}), nil
}

func (h *fakeExecutionClaimHandler) CompleteApprovalExecution(_ context.Context, req *connect.Request[hubv1.CompleteApprovalExecutionRequest]) (*connect.Response[hubv1.CompleteApprovalExecutionResponse], error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lastDone = req.Msg
	if h.err != nil {
		return nil, h.err
	}
	return connect.NewResponse(&hubv1.CompleteApprovalExecutionResponse{Execution: h.doneExec}), nil
}

func TestHubExecutionJournalAdapterMapsStatesAndResults(t *testing.T) {
	blockID := uuid.NewString()
	approvalID := uuid.NewString()
	handler := &fakeExecutionClaimHandler{
		getFound: true,
		getExec: &hubv1.ApprovalExecution{
			ApprovalId: approvalID, MessageBlockId: blockID, ToolCallId: "call_1",
			ToolName: "write_file", ArgumentsFingerprint: strings.Repeat("a", 64),
			Status: hubv1.ApprovalExecutionStatus_APPROVAL_EXECUTION_STATUS_CLAIMED,
		},
	}
	adapter := newHubExecutionJournal(startApprovalClient(t, handler), "ws-1", "sess-1", func() int64 { return 9 })
	rec, found, err := adapter.LookupExecution(context.Background(), approvalID)
	if err != nil || !found || rec.Status != "claimed" || rec.ToolCallID != "call_1" {
		t.Fatalf("LookupExecution = %+v found=%v err=%v", rec, found, err)
	}
	if handler.lastGet.GetFencingToken() != 9 || handler.lastGet.GetWorkspaceId() != "ws-1" || handler.lastGet.GetSessionId() != "sess-1" {
		t.Fatalf("Get request = %+v", handler.lastGet)
	}

	claim := runtime.ExecutionClaim{
		ApprovalID: approvalID, ToolCallID: "call_1", BlockID: blockID,
		ToolName: "write_file", ArgumentsFingerprint: strings.Repeat("b", 64),
	}
	for _, tc := range []struct {
		state hubv1.ApprovalExecutionClaimState
		want  runtime.ClaimState
	}{
		{hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_CREATED, runtime.ClaimCreated},
		{hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_IN_FLIGHT, runtime.ClaimInFlight},
		{hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_COMPLETED, runtime.ClaimCompleted},
	} {
		handler.claimState = tc.state
		handler.claimExec = &hubv1.ApprovalExecution{
			ApprovalId: approvalID, MessageBlockId: blockID, ToolCallId: "call_1",
			ToolName: "write_file", ArgumentsFingerprint: strings.Repeat("b", 64),
			Status:        hubv1.ApprovalExecutionStatus_APPROVAL_EXECUTION_STATUS_COMPLETED,
			ResultContent: "done", ResultFullOutput: "done-full", ResultIsError: true,
			ResultMetadataJson: `{"k":"v"}`,
		}
		got, state, err := adapter.ClaimExecution(context.Background(), claim)
		if err != nil || state != tc.want {
			t.Fatalf("state %v: got=%v err=%v", tc.state, state, err)
		}
		if tc.want == runtime.ClaimCompleted {
			if got.Result == nil || got.Result.Content != "done" || got.Result.FullOutput != "done-full" ||
				!got.Result.IsError || got.Result.Metadata["k"] != "v" {
				t.Fatalf("completed result mapping = %+v", got.Result)
			}
		}
	}
	if handler.lastClaim.GetFencingToken() != 9 || handler.lastClaim.GetArgumentsFingerprint() != claim.ArgumentsFingerprint ||
		handler.lastClaim.GetMessageBlockId() != blockID || handler.lastClaim.GetToolCallId() != "call_1" {
		t.Fatalf("Claim request = %+v", handler.lastClaim)
	}

	handler.claimState = hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_CONFLICT
	handler.claimWhy = "conflicting identity"
	if _, state, err := adapter.ClaimExecution(context.Background(), claim); state != runtime.ClaimConflict || err == nil || !strings.Contains(err.Error(), "conflicting identity") {
		t.Fatalf("conflict claim state=%v err=%v", state, err)
	}

	var doneErr error
	handler.err = nil
	meta := map[string]any{"rows": float64(2)}
	doneErr = adapter.CompleteExecution(context.Background(), approvalID, runtime.ToolResult{
		Content: "out", FullOutput: "full", Truncated: true, IsError: false, Metadata: meta,
	})
	if doneErr != nil {
		t.Fatalf("CompleteExecution: %v", doneErr)
	}
	if handler.lastDone.GetFencingToken() != 9 || handler.lastDone.GetResultContent() != "out" ||
		!handler.lastDone.GetResultTruncated() || handler.lastDone.GetResultMetadataJson() == "" {
		t.Fatalf("Complete request = %+v", handler.lastDone)
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(handler.lastDone.GetResultMetadataJson()), &decoded); err != nil || decoded["rows"] != float64(2) {
		t.Fatalf("metadata json = %q err=%v", handler.lastDone.GetResultMetadataJson(), err)
	}
}

func TestHubExecutionJournalFailsClosedOnUnimplementedHub(t *testing.T) {
	adapter := newHubExecutionJournal(startApprovalClient(t, &hubv1connect.UnimplementedApprovalServiceHandler{}), "ws", "sess", func() int64 { return 3 })
	claim := runtime.ExecutionClaim{
		ApprovalID: uuid.NewString(), ToolCallID: "call_1", BlockID: uuid.NewString(),
		ToolName: "write_file", ArgumentsFingerprint: strings.Repeat("a", 64),
	}
	if _, state, err := adapter.ClaimExecution(context.Background(), claim); state != 0 || err == nil || !strings.Contains(err.Error(), "failed closed") {
		t.Fatalf("unimplemented ClaimExecution state=%v err=%v", state, err)
	}
	if _, _, err := adapter.LookupExecution(context.Background(), claim.ApprovalID); err == nil || !strings.Contains(err.Error(), "failed closed") {
		t.Fatalf("unimplemented LookupExecution err=%v", err)
	}
	if err := adapter.CompleteExecution(context.Background(), claim.ApprovalID, runtime.ToolResult{Content: "x"}); err == nil {
		t.Fatal("unimplemented CompleteExecution succeeded")
	}
}
