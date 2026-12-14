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
	"google.golang.org/protobuf/types/known/timestamppb"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	hubv1connect "github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	"github.com/devcxl/agent-mesh/internal/node/runtime"
	"github.com/devcxl/agent-mesh/internal/protocol"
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
	mu               sync.Mutex
	getFound         bool
	getExec          *hubv1.ApprovalExecution
	claimState       hubv1.ApprovalExecutionClaimState
	claimExec        *hubv1.ApprovalExecution
	claimWhy         string
	lastClaim        *hubv1.ClaimApprovalExecutionRequest
	lastGet          *hubv1.GetApprovalExecutionRequest
	lastDone         *hubv1.CompleteApprovalExecutionRequest
	doneExec         *hubv1.ApprovalExecution
	err              error
	completeDropNext int
	completeCalls    int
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
	h.completeCalls++
	if h.err != nil {
		return nil, h.err
	}
	if h.completeDropNext > 0 {
		// Simulate Hub committing the completion then losing the response.
		h.completeDropNext--
		if h.doneExec == nil {
			h.doneExec = &hubv1.ApprovalExecution{
				ApprovalId: req.Msg.GetApprovalId(), WorkspaceId: req.Msg.GetWorkspaceId(),
				SessionId: req.Msg.GetSessionId(), Status: hubv1.ApprovalExecutionStatus_APPROVAL_EXECUTION_STATUS_COMPLETED,
				ResultContent: req.Msg.GetResultContent(), ResultFullOutput: req.Msg.GetResultFullOutput(),
				ResultTruncated: req.Msg.GetResultTruncated(), ResultIsError: req.Msg.GetResultIsError(),
				ResultMetadataJson: req.Msg.GetResultMetadataJson(),
				CompletedAt:        timestamppb.New(time.Now().UTC()),
			}
		}
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("response lost after commit"))
	}
	return connect.NewResponse(&hubv1.CompleteApprovalExecutionResponse{Execution: h.doneExec}), nil
}

func TestHubExecutionJournalAdapterMapsStatesAndResults(t *testing.T) {
	blockID := uuid.NewString()
	approvalID := uuid.NewString()
	handler := &fakeExecutionClaimHandler{
		getFound: true,
		getExec: &hubv1.ApprovalExecution{
			ApprovalId: approvalID, WorkspaceId: "ws-1", SessionId: "sess-1",
			MessageBlockId: blockID, ToolCallId: "call_1",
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
		state       hubv1.ApprovalExecutionClaimState
		recordState hubv1.ApprovalExecutionStatus
		want        runtime.ClaimState
	}{
		{hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_CREATED, hubv1.ApprovalExecutionStatus_APPROVAL_EXECUTION_STATUS_CLAIMED, runtime.ClaimCreated},
		{hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_IN_FLIGHT, hubv1.ApprovalExecutionStatus_APPROVAL_EXECUTION_STATUS_CLAIMED, runtime.ClaimInFlight},
		{hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_COMPLETED, hubv1.ApprovalExecutionStatus_APPROVAL_EXECUTION_STATUS_COMPLETED, runtime.ClaimCompleted},
	} {
		handler.claimState = tc.state
		handler.claimExec = &hubv1.ApprovalExecution{
			ApprovalId: approvalID, WorkspaceId: "ws-1", SessionId: "sess-1",
			MessageBlockId: blockID, ToolCallId: "call_1",
			ToolName: "write_file", ArgumentsFingerprint: strings.Repeat("b", 64),
			Status: tc.recordState,
		}
		if tc.want == runtime.ClaimCompleted {
			handler.claimExec.ResultContent = "done"
			handler.claimExec.ResultFullOutput = "done-full"
			handler.claimExec.ResultIsError = true
			handler.claimExec.ResultMetadataJson = `{"k":"v"}`
			handler.claimExec.CompletedAt = timestamppb.New(time.Now().UTC())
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

	handler.err = nil
	handler.doneExec = &hubv1.ApprovalExecution{
		ApprovalId: approvalID, WorkspaceId: "ws-1", SessionId: "sess-1",
		MessageBlockId: blockID, ToolCallId: "call_1", ToolName: "write_file",
		ArgumentsFingerprint: strings.Repeat("b", 64),
		Status:               hubv1.ApprovalExecutionStatus_APPROVAL_EXECUTION_STATUS_COMPLETED,
		ResultContent:        "out", ResultFullOutput: "full", ResultTruncated: true,
		ResultMetadataJson: `{"rows":2}`, CompletedAt: timestamppb.New(time.Now().UTC()),
	}
	meta := map[string]any{"rows": float64(2)}
	persisted, doneErr := adapter.CompleteExecution(context.Background(), approvalID, runtime.ToolResult{
		Content: "out", FullOutput: "full", Truncated: true, IsError: false, Metadata: meta,
	})
	if doneErr != nil {
		t.Fatalf("CompleteExecution: %v", doneErr)
	}
	if persisted.Content != "out" || persisted.FullOutput != "full" || !persisted.Truncated {
		t.Fatalf("authoritative completion result = %+v", persisted)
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

func TestHubExecutionJournalClaimResponseIdentityAndStatusValidated(t *testing.T) {
	blockID := uuid.NewString()
	approvalID := uuid.NewString()
	claim := runtime.ExecutionClaim{
		ApprovalID: approvalID, ToolCallID: "call_1", BlockID: blockID,
		ToolName: "write_file", ArgumentsFingerprint: strings.Repeat("b", 64),
	}
	valid := func() *hubv1.ApprovalExecution {
		return &hubv1.ApprovalExecution{
			ApprovalId: approvalID, WorkspaceId: "ws-1", SessionId: "sess-1",
			MessageBlockId: blockID, ToolCallId: "call_1",
			ToolName: "write_file", ArgumentsFingerprint: strings.Repeat("b", 64),
			Status: hubv1.ApprovalExecutionStatus_APPROVAL_EXECUTION_STATUS_CLAIMED,
		}
	}
	cases := []struct {
		name  string
		state hubv1.ApprovalExecutionClaimState
		exec  func() *hubv1.ApprovalExecution
	}{
		{name: "missing record", state: hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_CREATED, exec: func() *hubv1.ApprovalExecution { return nil }},
		{name: "created conflicting completed", state: hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_CREATED, exec: func() *hubv1.ApprovalExecution {
			e := valid()
			e.Status = hubv1.ApprovalExecutionStatus_APPROVAL_EXECUTION_STATUS_COMPLETED
			return e
		}},
		{name: "in flight wrong status", state: hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_IN_FLIGHT, exec: func() *hubv1.ApprovalExecution {
			e := valid()
			e.Status = hubv1.ApprovalExecutionStatus_APPROVAL_EXECUTION_STATUS_COMPLETED
			return e
		}},
		{name: "completed missing result record", state: hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_COMPLETED, exec: func() *hubv1.ApprovalExecution {
			e := valid()
			e.Status = hubv1.ApprovalExecutionStatus_APPROVAL_EXECUTION_STATUS_COMPLETED
			return e
		}},
		{name: "wrong workspace", state: hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_CREATED, exec: func() *hubv1.ApprovalExecution {
			e := valid()
			e.WorkspaceId = "other"
			return e
		}},
		{name: "wrong session", state: hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_CREATED, exec: func() *hubv1.ApprovalExecution {
			e := valid()
			e.SessionId = "other"
			return e
		}},
		{name: "wrong approval", state: hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_CREATED, exec: func() *hubv1.ApprovalExecution {
			e := valid()
			e.ApprovalId = uuid.NewString()
			return e
		}},
		{name: "wrong block", state: hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_CREATED, exec: func() *hubv1.ApprovalExecution {
			e := valid()
			e.MessageBlockId = uuid.NewString()
			return e
		}},
		{name: "wrong call", state: hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_CREATED, exec: func() *hubv1.ApprovalExecution {
			e := valid()
			e.ToolCallId = "other"
			return e
		}},
		{name: "wrong tool", state: hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_CREATED, exec: func() *hubv1.ApprovalExecution {
			e := valid()
			e.ToolName = "bash"
			return e
		}},
		{name: "wrong fingerprint", state: hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_CREATED, exec: func() *hubv1.ApprovalExecution {
			e := valid()
			e.ArgumentsFingerprint = strings.Repeat("c", 64)
			return e
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handler := &fakeExecutionClaimHandler{claimState: tc.state, claimExec: tc.exec()}
			adapter := newHubExecutionJournal(startApprovalClient(t, handler), "ws-1", "sess-1", func() int64 { return 9 })
			if _, state, err := adapter.ClaimExecution(context.Background(), claim); err == nil {
				t.Fatalf("ClaimExecution accepted invalid response state=%v", state)
			}
		})
	}
}

func TestHubExecutionJournalCompletionResponseLossReconcilesAuthoritativeResult(t *testing.T) {
	approvalID := uuid.NewString()
	blockID := uuid.NewString()
	stored := &hubv1.ApprovalExecution{
		ApprovalId: approvalID, WorkspaceId: "ws-1", SessionId: "sess-1",
		MessageBlockId: blockID, ToolCallId: "call_1", ToolName: "write_file",
		ArgumentsFingerprint: strings.Repeat("a", 64),
		Status:               hubv1.ApprovalExecutionStatus_APPROVAL_EXECUTION_STATUS_COMPLETED,
		ResultContent:        "authoritative-stored", ResultFullOutput: "full",
		ResultMetadataJson: `{"k":"v"}`, CompletedAt: timestamppb.New(time.Now().UTC()),
	}

	// Case 1: response lost after commit; bounded retry returns the stored record.
	handler := &fakeExecutionClaimHandler{doneExec: stored, completeDropNext: 1}
	adapter := newHubExecutionJournal(startApprovalClient(t, handler), "ws-1", "sess-1", func() int64 { return 9 })
	persisted, err := adapter.CompleteExecution(context.Background(), approvalID, runtime.ToolResult{Content: "local-result"})
	if err != nil {
		t.Fatalf("CompleteExecution with dropped response: %v", err)
	}
	if persisted.Content != "authoritative-stored" || handler.completeCalls != 2 {
		t.Fatalf("persisted=%+v calls=%d, want authoritative stored after one retry", persisted, handler.completeCalls)
	}

	// Case 2: completion stays unavailable, but authoritative lookup succeeds.
	combo := &completionFailsLookupWorks{stored: stored}
	adapter2 := newHubExecutionJournal(startApprovalClient(t, combo), "ws-1", "sess-1", func() int64 { return 9 })
	persisted2, err := adapter2.CompleteExecution(context.Background(), approvalID, runtime.ToolResult{Content: "local-result"})
	if err != nil || persisted2.Content != "authoritative-stored" {
		t.Fatalf("CompleteExecution lookup reconciliation = %+v err=%v", persisted2, err)
	}

	// Case 3: both completion and lookup unavailable -> explicit ambiguous error.
	ambiguity := newHubExecutionJournal(startApprovalClient(t, &hubv1connect.UnimplementedApprovalServiceHandler{}), "ws-1", "sess-1", func() int64 { return 9 })
	if _, err := ambiguity.CompleteExecution(context.Background(), approvalID, runtime.ToolResult{Content: "local-result"}); err == nil ||
		!strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("ambiguous completion error = %v", err)
	}
}

type completionFailsLookupWorks struct {
	hubv1connect.UnimplementedApprovalServiceHandler
	stored *hubv1.ApprovalExecution
}

func (h *completionFailsLookupWorks) GetApprovalExecution(context.Context, *connect.Request[hubv1.GetApprovalExecutionRequest]) (*connect.Response[hubv1.GetApprovalExecutionResponse], error) {
	return connect.NewResponse(&hubv1.GetApprovalExecutionResponse{Found: true, Execution: h.stored}), nil
}

func (h *completionFailsLookupWorks) CompleteApprovalExecution(context.Context, *connect.Request[hubv1.CompleteApprovalExecutionRequest]) (*connect.Response[hubv1.CompleteApprovalExecutionResponse], error) {
	return nil, connect.NewError(connect.CodeUnavailable, errors.New("hub unavailable"))
}

func TestBoundApprovalResultForHubClampsAllFields(t *testing.T) {
	huge := strings.Repeat("x", protocol.ApprovalExecutionFullOutputLimit+8192)
	bounded := boundApprovalResultForHub(runtime.ToolResult{
		Content:    strings.Repeat("c", protocol.ApprovalExecutionContentLimit+1024),
		FullOutput: huge,
		IsError:    true,
		Metadata: map[string]any{
			"detail": strings.Repeat("m", protocol.ApprovalExecutionMetadataLimit+2048),
		},
	})
	if !bounded.Truncated || !bounded.IsError {
		t.Fatalf("bounded flags = truncated:%v is_error:%v, want true/true", bounded.Truncated, bounded.IsError)
	}
	if len(bounded.Content) > protocol.ApprovalExecutionContentLimit {
		t.Fatalf("content len = %d, want <= %d", len(bounded.Content), protocol.ApprovalExecutionContentLimit)
	}
	if len(bounded.FullOutput) > protocol.ApprovalExecutionFullOutputLimit {
		t.Fatalf("full output len = %d, want <= %d", len(bounded.FullOutput), protocol.ApprovalExecutionFullOutputLimit)
	}
	if len(bounded.MetadataJSON) > protocol.ApprovalExecutionMetadataLimit {
		t.Fatalf("metadata len = %d, want <= %d", len(bounded.MetadataJSON), protocol.ApprovalExecutionMetadataLimit)
	}
	if len(bounded.Content)+len(bounded.FullOutput)+len(bounded.MetadataJSON) > protocol.ApprovalExecutionAggregateLimit {
		t.Fatalf("aggregate len = %d, want <= %d",
			len(bounded.Content)+len(bounded.FullOutput)+len(bounded.MetadataJSON),
			protocol.ApprovalExecutionAggregateLimit)
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(bounded.MetadataJSON), &meta); err != nil || meta == nil {
		t.Fatalf("bounded metadata is not a JSON object: %q err=%v", bounded.MetadataJSON, err)
	}
	if meta["truncated"] != true {
		t.Fatalf("bounded metadata marker = %+v", meta)
	}
	// Small results keep their exact fields and preserve an explicit truncated flag.
	small := boundApprovalResultForHub(runtime.ToolResult{
		Content: "ok", FullOutput: "full", Truncated: true,
		Metadata: map[string]any{"k": "v"},
	})
	if small.Content != "ok" || small.FullOutput != "full" || !small.Truncated {
		t.Fatalf("small result changed: %+v", small)
	}
}

type deterministicRejectClient struct {
	hubv1connect.UnimplementedApprovalServiceHandler
	mu            sync.Mutex
	completeCalls int
	lastDone      *hubv1.CompleteApprovalExecutionRequest
	lookupFound   bool
	lookupExec    *hubv1.ApprovalExecution
	err           error
}

func (h *deterministicRejectClient) CompleteApprovalExecution(_ context.Context, req *connect.Request[hubv1.CompleteApprovalExecutionRequest]) (*connect.Response[hubv1.CompleteApprovalExecutionResponse], error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.completeCalls++
	h.lastDone = req.Msg
	return nil, h.err
}

func (h *deterministicRejectClient) GetApprovalExecution(context.Context, *connect.Request[hubv1.GetApprovalExecutionRequest]) (*connect.Response[hubv1.GetApprovalExecutionResponse], error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return connect.NewResponse(&hubv1.GetApprovalExecutionResponse{Found: h.lookupFound, Execution: h.lookupExec}), nil
}

func TestHubExecutionJournalCompleteDeterministicErrorIsNonRetryable(t *testing.T) {
	approvalID := uuid.NewString()
	handler := &deterministicRejectClient{
		err:         connect.NewError(connect.CodeInvalidArgument, errors.New("result_full_output exceeds 1048576 bytes")),
		lookupFound: true,
		lookupExec: &hubv1.ApprovalExecution{
			ApprovalId: approvalID, WorkspaceId: "ws-1", SessionId: "sess-1",
			Status: hubv1.ApprovalExecutionStatus_APPROVAL_EXECUTION_STATUS_CLAIMED,
		},
	}
	adapter := newHubExecutionJournal(startApprovalClient(t, handler), "ws-1", "sess-1", func() int64 { return 9 })
	_, err := adapter.CompleteExecution(context.Background(), approvalID, runtime.ToolResult{
		Content: "ok", FullOutput: strings.Repeat("z", protocol.ApprovalExecutionFullOutputLimit+4096),
	})
	if err == nil {
		t.Fatal("deterministic completion rejection unexpectedly succeeded")
	}
	if !strings.Contains(err.Error(), "non-retryable") || !strings.Contains(err.Error(), "manual reconciliation") {
		t.Fatalf("deterministic rejection error is not actionable: %v", err)
	}
	if handler.completeCalls != 1 {
		t.Fatalf("deterministic 4xx completion retried %d times, want 1", handler.completeCalls)
	}
	if handler.lastDone == nil {
		t.Fatal("completion request was not observed")
	}
	if len(handler.lastDone.GetResultFullOutput()) > protocol.ApprovalExecutionFullOutputLimit {
		t.Fatalf("node sent oversized full output %d > %d", len(handler.lastDone.GetResultFullOutput()), protocol.ApprovalExecutionFullOutputLimit)
	}
	if !handler.lastDone.GetResultTruncated() {
		t.Fatal("node did not mark the clamped result truncated before completion")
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
	if _, err := adapter.CompleteExecution(context.Background(), claim.ApprovalID, runtime.ToolResult{Content: "x"}); err == nil {
		t.Fatal("unimplemented CompleteExecution succeeded")
	}
}
