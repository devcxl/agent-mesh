package e2e

import (
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"

	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	"github.com/devcxl/agent-mesh/gen/proto/auth/v1/authv1connect"
	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	"github.com/devcxl/agent-mesh/gen/proto/task/v1/taskv1connect"
)

type e2eClients struct {
	auth       authv1connect.AuthServiceClient
	board      taskv1connect.TaskBoardServiceClient
	hub        hubv1connect.HubControlServiceClient
	publicHub  hubv1connect.HubControlServiceClient
	approval   hubv1connect.ApprovalServiceClient
	checkpoint hubv1connect.CheckpointServiceClient
}

// authHeaders stamps every RPC with the access token and workspace scope. The
// internal node RPCs (PushMessageBlocks, SessionFinish) have no workspace_id in
// their bodies, so the X-Workspace-Id header is what binds the request scope.
type authHeaders struct {
	token       string
	workspaceID string
}

func (a authHeaders) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		req.Header().Set("Authorization", "Bearer "+a.token)
		if a.workspaceID != "" {
			req.Header().Set("X-Workspace-Id", a.workspaceID)
		}
		return next(ctx, req)
	}
}

func (a authHeaders) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return func(ctx context.Context, spec connect.Spec) connect.StreamingClientConn {
		conn := next(ctx, spec)
		conn.RequestHeader().Set("Authorization", "Bearer "+a.token)
		if a.workspaceID != "" {
			conn.RequestHeader().Set("X-Workspace-Id", a.workspaceID)
		}
		return conn
	}
}

func (a authHeaders) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return next
}

func pushBlocks(t *testing.T, ctx context.Context, client hubv1connect.HubControlServiceClient, sessionID, idem string, blocks []*hubv1.MessageBlockInput) *hubv1.PushMessageBlocksResponse {
	t.Helper()
	resp, err := client.PushMessageBlocks(ctx, connect.NewRequest(&hubv1.PushMessageBlocksRequest{
		SessionId:      sessionID,
		IdempotencyKey: idem,
		Blocks:         blocks,
	}))
	if err != nil {
		t.Fatalf("PushMessageBlocks(%s): %v", idem, err)
	}
	return resp.Msg
}

func waitForBoardEvent(t *testing.T, stream *streamPump[taskv1.SubscribeBoardEventsResponse], match func(*taskv1.SubscribeBoardEventsResponse) bool) *taskv1.SubscribeBoardEventsResponse {
	t.Helper()
	deadline := time.Now().Add(eventTimeout)
	for {
		ev := stream.next(t)
		if match(ev) {
			return ev
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for matching board event")
		}
	}
}

func waitForDelta(t *testing.T, stream *streamPump[hubv1.SubscribeSessionStreamResponse], messageID string) (*hubv1.BlockDeltaEvent, string) {
	t.Helper()
	deadline := time.Now().Add(eventTimeout)
	for {
		ev := stream.next(t)
		if delta := ev.GetBlockDelta(); delta != nil && delta.GetMessageId() == messageID {
			return delta, ev.GetEventId()
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for delta of message %s", messageID)
		}
	}
}

func waitForStatus(t *testing.T, stream *streamPump[hubv1.SubscribeSessionStreamResponse], reason string) *hubv1.SessionStatusEvent {
	t.Helper()
	deadline := time.Now().Add(eventTimeout)
	for {
		ev := stream.next(t)
		if status := ev.GetStatusChanged(); status != nil && status.GetReason() == reason {
			return status
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for session status reason %q", reason)
		}
	}
}

func containsWorkspace(workspaces []*authv1.Workspace, want string) bool {
	for _, ws := range workspaces {
		if ws.GetId() == want {
			return true
		}
	}
	return false
}

func containsCheckpoint(checkpoints []*hubv1.Checkpoint, want string) bool {
	for _, cp := range checkpoints {
		if cp.GetId() == want {
			return true
		}
	}
	return false
}

// streamPump turns a blocking Connect server stream into a channel so tests can
// apply deterministic deadlines and fail with a useful message.
type streamPump[T any] struct {
	ch     <-chan *T
	errs   <-chan error
	cancel context.CancelFunc
	closed bool
}

func openStream[T any](parent context.Context, open func(context.Context) (*connect.ServerStreamForClient[T], error)) *streamPump[T] {
	ctx, cancel := context.WithCancel(parent)
	ch := make(chan *T, 32)
	errs := make(chan error, 1)
	go func() {
		stream, err := open(ctx)
		if err != nil {
			errs <- err
			return
		}
		defer stream.Close()
		for stream.Receive() {
			select {
			case ch <- stream.Msg():
			case <-ctx.Done():
				return
			}
		}
		if err := stream.Err(); err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			errs <- err
		}
	}()
	return &streamPump[T]{ch: ch, errs: errs, cancel: cancel}
}

func (p *streamPump[T]) next(t *testing.T) *T {
	t.Helper()
	select {
	case msg, ok := <-p.ch:
		if !ok || msg == nil {
			t.Fatal("stream closed while waiting for an event")
		}
		return msg
	case err := <-p.errs:
		t.Fatalf("stream failed: %v", err)
	case <-time.After(eventTimeout):
		t.Fatal("timed out waiting for a stream event")
	}
	return nil
}

func (p *streamPump[T]) close() {
	if p.closed {
		return
	}
	p.closed = true
	p.cancel()
}
