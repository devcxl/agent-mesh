package gateway

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/devcxl/agent-mesh/internal/protocol"
)

func TestBoardEventPublisherRoutesThroughBroker(t *testing.T) {
	b := NewBroker(BrokerConfig{ReplayBufferSize: 8, SubscriberQueueSize: 4})
	t.Cleanup(b.Close)
	pub := NewBoardEventPublisher(b)

	topic := protocol.WorkspaceBoardTopic("ws-44")
	sub, unsub, err := pub.Subscribe(context.Background(), topic)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer unsub()
	// A second client on the same workspace must see the same delta.
	second, unsubSecond, err := pub.Subscribe(context.Background(), topic)
	if err != nil {
		t.Fatalf("subscribe second: %v", err)
	}
	defer unsubSecond()

	payload := json.RawMessage(`{"type":"task_dependencies_changed","data":{"task_id":"t-1"}}`)
	if err := pub.Publish(context.Background(), protocol.SSEEvent{
		Topic:   topic,
		Kind:    protocol.SSEKindDelta,
		Payload: payload,
	}); err != nil {
		t.Fatalf("publish: %v", err)
	}

	select {
	case ev := <-sub:
		if ev.Topic != topic || ev.Kind != protocol.SSEKindDelta {
			t.Fatalf("unexpected envelope: %+v", ev)
		}
		if string(ev.Payload) != string(payload) {
			t.Fatalf("payload = %s, want %s", ev.Payload, payload)
		}
		if ev.ID.Seq <= 0 || ev.ID.ID == "" {
			t.Fatalf("cursor = %+v", ev.ID)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for forwarded event")
	}
	select {
	case ev := <-second:
		if string(ev.Payload) != string(payload) {
			t.Fatalf("second client payload = %s", ev.Payload)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for second client event")
	}
}

func TestBoardEventPublisherReplayCursor(t *testing.T) {
	b := NewBroker(BrokerConfig{ReplayBufferSize: 8})
	t.Cleanup(b.Close)
	topic := protocol.WorkspaceBoardTopic("ws-44")

	first, err := b.Publish(topic, protocol.SSEKindDelta, json.RawMessage(`{"n":1}`), nil)
	if err != nil {
		t.Fatalf("publish first: %v", err)
	}
	second, err := b.Publish(topic, protocol.SSEKindDelta, json.RawMessage(`{"n":2}`), nil)
	if err != nil {
		t.Fatalf("publish second: %v", err)
	}

	replayPub := NewBoardEventPublisher(b)
	if err := replayPub.Publish(context.Background(), protocol.SSEEvent{Topic: topic, Payload: json.RawMessage(`{"n":3}`)}); err != nil {
		t.Fatalf("publish third via publisher: %v", err)
	}

	sub, err := b.Subscribe(topic, first.ID.Encode())
	if err != nil {
		t.Fatalf("subscribe replay: %v", err)
	}
	defer sub.Close()
	if sub.ReplayGap {
		t.Fatal("expected replay from cursor, got gap")
	}
	if len(sub.Replay) != 2 {
		t.Fatalf("replay length = %d, want 2", len(sub.Replay))
	}
	if sub.Replay[0].Event.ID.Compare(second.ID) != 0 {
		t.Fatalf("replay[0] cursor = %v, want %v", sub.Replay[0].Event.ID, second.ID)
	}
}

func TestBoardEventPublisherRejectsNilBroker(t *testing.T) {
	pub := NewBoardEventPublisher(nil)
	if err := pub.Publish(context.Background(), protocol.SSEEvent{Topic: "workspace/x/board"}); err != ErrBrokerClosed {
		t.Fatalf("publish err = %v, want ErrBrokerClosed", err)
	}
	if _, _, err := pub.Subscribe(context.Background(), "workspace/x/board"); err != ErrBrokerClosed {
		t.Fatalf("subscribe err = %v, want ErrBrokerClosed", err)
	}
}
