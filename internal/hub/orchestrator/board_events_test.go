package orchestrator

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

func receiveBoardEvent(t *testing.T, ch <-chan protocol.SSEEvent) protocol.SSEEvent {
	t.Helper()
	select {
	case ev, ok := <-ch:
		if !ok {
			t.Fatal("board subscriber channel closed unexpectedly")
		}
		return ev
	case <-time.After(100 * time.Millisecond):
		t.Fatal("timed out waiting for board event")
		return protocol.SSEEvent{}
	}
}

func TestInMemoryBoardEventPublisherFanoutAndCursor(t *testing.T) {
	p := NewInMemoryBoardEventPublisher(4)
	if p.bufSize != 4 {
		t.Fatalf("buffer size = %d, want 4", p.bufSize)
	}
	if NewInMemoryBoardEventPublisher(0).bufSize != defaultSubscriberBuffer {
		t.Fatal("zero buffer should fall back to default")
	}

	chA, unsubA, err := p.Subscribe(context.Background(), "workspace/w-1/board")
	if err != nil {
		t.Fatalf("subscribe A: %v", err)
	}
	defer unsubA()
	chB, unsubB, err := p.Subscribe(context.Background(), "workspace/w-1/board")
	if err != nil {
		t.Fatalf("subscribe B: %v", err)
	}
	defer unsubB()

	ts := time.Date(2026, 6, 7, 8, 9, 10, 0, time.UTC)
	ev := protocol.SSEEvent{
		Topic:     "workspace/w-1/board",
		Kind:      protocol.SSEKindDelta,
		Timestamp: ts,
		Payload:   json.RawMessage(`{"type":"task_moved"}`),
	}
	if err := p.Publish(context.Background(), ev); err != nil {
		t.Fatalf("publish: %v", err)
	}
	gotA := receiveBoardEvent(t, chA)
	gotB := receiveBoardEvent(t, chB)
	if gotA.ID.Seq <= 0 || gotA.ID.ID == "" {
		t.Fatalf("cursor not assigned: %+v", gotA.ID)
	}
	if gotA.ID.Compare(gotB.ID) != 0 {
		t.Fatalf("subscribers saw different cursors: %+v vs %+v", gotA.ID, gotB.ID)
	}
	if !gotA.Timestamp.Equal(ts) || string(gotA.Payload) != `{"type":"task_moved"}` {
		t.Fatalf("unexpected fanout event %+v", gotA)
	}

	// A supplied cursor is preserved; subsequent auto cursors stay strictly monotonic.
	explicit := protocol.Cursor{Seq: 1, ID: "explicit"}
	if err := p.Publish(context.Background(), protocol.SSEEvent{
		ID: explicit, Topic: "workspace/w-1/board", Kind: protocol.SSEKindDelta, Timestamp: ts,
	}); err != nil {
		t.Fatalf("publish explicit: %v", err)
	}
	gotExplicit := receiveBoardEvent(t, chA)
	if gotExplicit.ID != explicit {
		t.Fatalf("explicit cursor = %+v, want %+v", gotExplicit.ID, explicit)
	}
	receiveBoardEvent(t, chB)

	if err := p.Publish(context.Background(), protocol.SSEEvent{
		Topic: "workspace/w-1/board", Kind: protocol.SSEKindDelta, Timestamp: ts,
	}); err != nil {
		t.Fatalf("publish auto: %v", err)
	}
	auto := receiveBoardEvent(t, chA)
	receiveBoardEvent(t, chB)
	if auto.ID.Seq <= explicit.Seq {
		t.Fatalf("auto cursor %d not monotonic after %d", auto.ID.Seq, explicit.Seq)
	}

	if err := p.Publish(context.Background(), protocol.SSEEvent{}); err == nil {
		t.Fatal("empty topic should fail")
	}
	if _, _, err := p.Subscribe(context.Background(), ""); err == nil {
		t.Fatal("empty subscribe topic should fail")
	}
}

func TestInMemoryBoardEventPublisherBackpressureReconnectHint(t *testing.T) {
	p := NewInMemoryBoardEventPublisher(1)
	ch, unsub, err := p.Subscribe(context.Background(), "workspace/w-2/board")
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer unsub()

	for i := 0; i < 3; i++ {
		if err := p.Publish(context.Background(), protocol.SSEEvent{
			Topic:     "workspace/w-2/board",
			Kind:      protocol.SSEKindDelta,
			Timestamp: time.Now().UTC(),
			Payload:   json.RawMessage(`{"i":1}`),
		}); err != nil {
			t.Fatalf("publish %d: %v", i, err)
		}
	}

	// The slow consumer receives a reconnect hint instead of unbounded delta growth.
	ev := <-ch
	if ev.Kind != protocol.SSEKindReconnect {
		t.Fatalf("kind = %q, want reconnect hint", ev.Kind)
	}
	if !strings.Contains(string(ev.Payload), "slow_consumer_buffer_overflow") {
		t.Fatalf("hint payload missing reason: %s", ev.Payload)
	}
	var resp taskv1.SubscribeBoardEventsResponse
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(ev.Payload, &resp); err != nil {
		t.Fatalf("hint payload is not protojson: %v", err)
	}
	if resp.GetReconnectHint().GetRetryAfterMs() != 250 {
		t.Fatalf("retry_after_ms = %d", resp.GetReconnectHint().GetRetryAfterMs())
	}
}

func TestInMemoryBoardEventPublisherUnsubscribeAndContextCancel(t *testing.T) {
	p := NewInMemoryBoardEventPublisher(2)
	ch, unsub, err := p.Subscribe(context.Background(), "workspace/w-3/board")
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	unsub()
	unsub() // idempotent
	if _, ok := <-ch; ok {
		t.Fatal("expected channel closed after unsubscribe")
	}
	if err := p.Publish(context.Background(), protocol.SSEEvent{
		Topic: "workspace/w-3/board", Kind: protocol.SSEKindDelta,
	}); err != nil {
		t.Fatalf("publish after unsubscribe: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	ch2, _, err := p.Subscribe(ctx, "workspace/w-4/board")
	if err != nil {
		t.Fatalf("subscribe ctx: %v", err)
	}
	cancel()
	deadline := time.Now().Add(100 * time.Millisecond)
	closed := false
	for time.Now().Before(deadline) {
		select {
		case _, ok := <-ch2:
			if !ok {
				closed = true
			}
		default:
		}
		if closed {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if !closed {
		t.Fatal("context cancellation did not unsubscribe")
	}
}

func TestExtractWorkspaceIDFromTopic(t *testing.T) {
	ws := uuid.NewString()
	if got := extractWorkspaceIDFromTopic(protocol.WorkspaceBoardTopic(ws)); got != ws {
		t.Fatalf("extracted %q, want %q", got, ws)
	}
	for _, topic := range []string{"", "workspace/", "workspace//board", "session/" + ws, "workspace/" + ws} {
		if got := extractWorkspaceIDFromTopic(topic); got != "" {
			t.Fatalf("topic %q extracted %q, want empty", topic, got)
		}
	}
}

func TestBoardEventSSEConversionRoundTrip(t *testing.T) {
	ws := uuid.New()
	ts := time.Date(2026, 7, 8, 9, 10, 11, 0, time.UTC)
	resp := &taskv1.SubscribeBoardEventsResponse{
		Timestamp: timestamppb.New(ts),
		Payload: &taskv1.SubscribeBoardEventsResponse_TaskMoved{
			TaskMoved: &taskv1.TaskMovedEvent{
				TaskId:       "task-1",
				FromColumnId: "col-a",
				ToColumnId:   "col-b",
				Position:     "1500.0000000000",
			},
		},
	}
	ev, err := boardResponseToSSEEvent(ws, protocol.SSEKindDelta, protocol.Cursor{}, resp)
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	if ev.Topic != protocol.WorkspaceBoardTopic(ws.String()) {
		t.Fatalf("topic = %q", ev.Topic)
	}
	if ev.ID.Seq == 0 || ev.ID.ID == "" {
		t.Fatalf("cursor not assigned: %+v", ev.ID)
	}
	if resp.WorkspaceId != ws.String() || resp.EventId != ev.ID.Encode() {
		t.Fatalf("response defaults not filled: %+v", resp)
	}
	if !ev.Timestamp.Equal(ts) {
		t.Fatalf("timestamp = %v, want %v", ev.Timestamp, ts)
	}

	back, err := sseEventToBoardResponse(ev)
	if err != nil {
		t.Fatalf("round trip: %v", err)
	}
	if back.GetTaskMoved().GetTaskId() != "task-1" || back.WorkspaceId != ws.String() {
		t.Fatalf("unexpected round trip %+v", back)
	}
	if back.EventId != ev.ID.Encode() {
		t.Fatalf("round trip event id = %q, want %q", back.EventId, ev.ID.Encode())
	}

	if _, err := boardResponseToSSEEvent(ws, protocol.SSEKindDelta, protocol.Cursor{}, nil); err == nil {
		t.Fatal("nil response should fail")
	}
	if _, err := sseEventToBoardResponse(protocol.SSEEvent{Payload: json.RawMessage(`{`)}); err == nil {
		t.Fatal("invalid payload should fail")
	}

	// Minimal payloads inherit topic-derived workspace and envelope metadata.
	minimal, err := sseEventToBoardResponse(protocol.SSEEvent{
		ID:        protocol.Cursor{Seq: 5, ID: "evt"},
		Topic:     protocol.WorkspaceBoardTopic(ws.String()),
		Timestamp: ts,
	})
	if err != nil {
		t.Fatalf("minimal: %v", err)
	}
	if minimal.EventId != "5:evt" || minimal.WorkspaceId != ws.String() || minimal.Timestamp == nil {
		t.Fatalf("unexpected minimal response %+v", minimal)
	}
}
