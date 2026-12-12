package gateway

import (
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

func brokerClock(ts time.Time) func() time.Time {
	return func() time.Time { return ts }
}

func receiveBrokerMessage(t *testing.T, ch <-chan BrokerMessage) BrokerMessage {
	t.Helper()
	select {
	case msg, ok := <-ch:
		if !ok {
			t.Fatal("subscriber channel closed unexpectedly")
		}
		return msg
	case <-time.After(100 * time.Millisecond):
		t.Fatal("timed out waiting for broker message")
		return BrokerMessage{}
	}
}

func TestBrokerPublishSubscribeAndPayloadIsolation(t *testing.T) {
	ts := time.Date(2026, 2, 3, 4, 5, 6, 7, time.UTC)
	b := NewBroker(BrokerConfig{ReplayBufferSize: 8, SubscriberQueueSize: 4, Now: brokerClock(ts)})
	t.Cleanup(b.Close)

	sub, err := b.Subscribe("session/s-1", "")
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer sub.Close()

	payload := json.RawMessage(`{"text":"hello"}`)
	ev, err := b.Publish("session/s-1", protocol.SSEKindDelta, payload, nil)
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	if ev.ID.Seq != 1 || ev.ID.ID == "" {
		t.Fatalf("unexpected cursor %+v", ev.ID)
	}
	if ev.Topic != "session/s-1" || ev.Kind != protocol.SSEKindDelta {
		t.Fatalf("unexpected envelope %+v", ev)
	}
	if !ev.Timestamp.Equal(ts.UTC()) {
		t.Fatalf("timestamp = %v, want %v", ev.Timestamp, ts.UTC())
	}

	// Mutating the caller's payload after Publish must not mutate the buffered event.
	payload[2] = 'X'

	msg := receiveBrokerMessage(t, sub.C)
	if string(msg.Event.Payload) != `{"text":"hello"}` {
		t.Fatalf("payload not isolated: %s", msg.Event.Payload)
	}
	if msg.Event.ID.Compare(ev.ID) != 0 {
		t.Fatalf("delivered cursor %+v, want %+v", msg.Event.ID, ev.ID)
	}

	if _, err := b.Publish("", protocol.SSEKindDelta, nil, nil); !errors.Is(err, ErrInvalidTopic) {
		t.Fatalf("empty topic error = %v, want ErrInvalidTopic", err)
	}
	if _, err := b.Publish("session/a\nb", protocol.SSEKindDelta, nil, nil); !errors.Is(err, ErrInvalidTopic) {
		t.Fatalf("newline topic error = %v, want ErrInvalidTopic", err)
	}
	if _, err := b.Publish("session/s-1", "bogus", nil, nil); !errors.Is(err, protocol.ErrInvalidSSE) {
		t.Fatalf("invalid kind error = %v, want protocol.ErrInvalidSSE", err)
	}
}

func TestBrokerReplayResumeAndCursorMonotonicity(t *testing.T) {
	b := NewBroker(BrokerConfig{ReplayBufferSize: 16, SubscriberQueueSize: 4})
	t.Cleanup(b.Close)

	var events []protocol.SSEEvent
	for i := 0; i < 5; i++ {
		ev, err := b.Publish("session/s-2", protocol.SSEKindDelta, json.RawMessage(`{}`), nil)
		if err != nil {
			t.Fatalf("publish %d: %v", i, err)
		}
		events = append(events, ev)
	}
	for i := 1; i < len(events); i++ {
		if events[i].ID.Seq != events[i-1].ID.Seq+1 {
			t.Fatalf("cursor not monotonic: %d then %d", events[i-1].ID.Seq, events[i].ID.Seq)
		}
		if events[i].ID.ID == events[i-1].ID.ID {
			t.Fatalf("cursor id reused at seq %d", events[i].ID.Seq)
		}
	}

	sub, err := b.Subscribe("session/s-2", events[1].ID.Encode())
	if err != nil {
		t.Fatalf("subscribe resume: %v", err)
	}
	defer sub.Close()
	if sub.ReplayGap {
		t.Fatal("unexpected replay gap for in-buffer cursor")
	}
	if len(sub.Replay) != 3 {
		t.Fatalf("replay length = %d, want 3", len(sub.Replay))
	}
	for i, msg := range sub.Replay {
		if msg.Event.ID.Seq != events[i+2].ID.Seq {
			t.Fatalf("replay[%d] seq = %d, want %d", i, msg.Event.ID.Seq, events[i+2].ID.Seq)
		}
	}
	if sub.LatestCursor.Compare(events[len(events)-1].ID) != 0 {
		t.Fatalf("latest cursor = %+v, want %+v", sub.LatestCursor, events[len(events)-1].ID)
	}

	// Resuming exactly at the latest cursor yields no replay.
	subLatest, err := b.Subscribe("session/s-2", protocol.FormatLastEventID(events[len(events)-1].ID))
	if err != nil {
		t.Fatalf("subscribe latest: %v", err)
	}
	defer subLatest.Close()
	if subLatest.ReplayGap || len(subLatest.Replay) != 0 {
		t.Fatalf("latest resume: gap=%v replay=%d", subLatest.ReplayGap, len(subLatest.Replay))
	}

	// Header-style Last-Event-ID is accepted.
	subHeader, err := b.Subscribe("session/s-2", "  "+events[3].ID.Encode()+"  ")
	if err != nil {
		t.Fatalf("subscribe header cursor: %v", err)
	}
	defer subHeader.Close()
	if subHeader.ReplayGap || len(subHeader.Replay) != 1 {
		t.Fatalf("header resume: gap=%v replay=%d", subHeader.ReplayGap, len(subHeader.Replay))
	}

	if _, err := b.Subscribe("session/s-2", "not-a-cursor"); !errors.Is(err, protocol.ErrInvalidCursor) {
		t.Fatalf("invalid cursor error = %v, want protocol.ErrInvalidCursor", err)
	}
}

func TestBrokerReplayGapOnBufferEvictionAndRestart(t *testing.T) {
	b := NewBroker(BrokerConfig{ReplayBufferSize: 3, SubscriberQueueSize: 2})
	t.Cleanup(b.Close)

	var events []protocol.SSEEvent
	for i := 0; i < 6; i++ {
		ev, err := b.Publish("t-evic", protocol.SSEKindDelta, nil, nil)
		if err != nil {
			t.Fatalf("publish %d: %v", i, err)
		}
		events = append(events, ev)
	}

	// Ring must retain only the last three events.
	if len(b.topics["t-evic"].ring) != 3 {
		t.Fatalf("ring length = %d, want 3", len(b.topics["t-evic"].ring))
	}
	if b.topics["t-evic"].ring[0].Event.ID.Seq != 4 {
		t.Fatalf("ring head seq = %d, want 4", b.topics["t-evic"].ring[0].Event.ID.Seq)
	}

	evicted, err := b.Subscribe("t-evic", events[0].ID.Encode())
	if err != nil {
		t.Fatalf("subscribe evicted: %v", err)
	}
	defer evicted.Close()
	if !evicted.ReplayGap {
		t.Fatal("expected replay gap for evicted cursor")
	}
	if len(evicted.Replay) != 0 {
		t.Fatalf("evicted cursor replay = %d, want 0", len(evicted.Replay))
	}

	// Cursor from a previous broker incarnation (higher seq) requires a snapshot.
	higher := protocol.Cursor{Seq: 999, ID: "old"}
	future, err := b.Subscribe("t-evic", higher.Encode())
	if err != nil {
		t.Fatalf("subscribe future: %v", err)
	}
	defer future.Close()
	if !future.ReplayGap {
		t.Fatal("expected replay gap for cursor ahead of broker sequence")
	}

	// Empty topic plus Last-Event-ID also requires a snapshot.
	empty, err := b.Subscribe("t-empty", events[0].ID.Encode())
	if err != nil {
		t.Fatalf("subscribe empty: %v", err)
	}
	defer empty.Close()
	if !empty.ReplayGap {
		t.Fatal("expected replay gap for empty topic")
	}
}

func TestBrokerBoundedTopicEvictionPreservesActiveSubscribers(t *testing.T) {
	b := NewBroker(BrokerConfig{ReplayBufferSize: 2, SubscriberQueueSize: 2, MaxTopics: 2})
	t.Cleanup(b.Close)

	active, err := b.Subscribe("topic-a", "")
	if err != nil {
		t.Fatalf("subscribe active: %v", err)
	}
	defer active.Close()

	for _, topic := range []string{"topic-b", "topic-c"} {
		if _, err := b.Publish(topic, protocol.SSEKindDelta, nil, nil); err != nil {
			t.Fatalf("publish %s: %v", topic, err)
		}
	}

	b.mu.RLock()
	_, hasA := b.topics["topic-a"]
	_, hasB := b.topics["topic-b"]
	_, hasC := b.topics["topic-c"]
	topicCount := len(b.topics)
	b.mu.RUnlock()

	if !hasA {
		t.Fatal("active topic-a was evicted")
	}
	if hasB {
		t.Fatal("idle topic-b should have been evicted")
	}
	if !hasC || topicCount != 2 {
		t.Fatalf("topic count = %d hasC=%v, want 2 and true", topicCount, hasC)
	}

	if _, err := b.Publish("topic-a", protocol.SSEKindDelta, nil, nil); err != nil {
		t.Fatalf("publish active: %v", err)
	}
	msg := receiveBrokerMessage(t, active.C)
	if msg.Event.Topic != "topic-a" {
		t.Fatalf("active subscriber got topic %q", msg.Event.Topic)
	}
}

func TestBrokerSlowSubscriberDisconnected(t *testing.T) {
	b := NewBroker(BrokerConfig{SubscriberQueueSize: 1})
	t.Cleanup(b.Close)

	sub, err := b.Subscribe("slow", "")
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer sub.Close()

	if _, err := b.Publish("slow", protocol.SSEKindDelta, nil, nil); err != nil {
		t.Fatalf("publish 1: %v", err)
	}
	if _, err := b.Publish("slow", protocol.SSEKindDelta, nil, nil); err != nil {
		t.Fatalf("publish 2: %v", err)
	}
	if got := b.ActiveSubscriberCount(); got != 0 {
		t.Fatalf("active subscribers = %d, want 0 after overflow", got)
	}

	// Buffered message remains readable, then the channel is closed.
	if _, ok := <-sub.C; !ok {
		t.Fatal("expected buffered message before close")
	}
	if _, ok := <-sub.C; ok {
		t.Fatal("expected subscriber channel to be closed")
	}
}

func TestBrokerCloseAndBroadcastReconnectHint(t *testing.T) {
	b := NewBroker(BrokerConfig{ReplayBufferSize: 4, SubscriberQueueSize: 2})

	sessionSub, err := b.Subscribe(protocol.SessionTopic("s-b"), "")
	if err != nil {
		t.Fatalf("subscribe session: %v", err)
	}
	defer sessionSub.Close()
	boardSub, err := b.Subscribe(protocol.WorkspaceBoardTopic("w-b"), "")
	if err != nil {
		t.Fatalf("subscribe board: %v", err)
	}
	defer boardSub.Close()

	if got := b.BroadcastReconnectHint("", 0); got != 2 {
		t.Fatalf("reconnect hint deliveries = %d, want 2", got)
	}

	sessionMsg := receiveBrokerMessage(t, sessionSub.C)
	if sessionMsg.Event.Kind != protocol.SSEKindReconnect {
		t.Fatalf("session hint kind = %q", sessionMsg.Event.Kind)
	}
	if sessionMsg.SessionEvent == nil || sessionMsg.SessionEvent.GetReconnectHint() == nil {
		t.Fatal("session hint proto missing")
	}
	if sessionMsg.SessionEvent.GetReconnectHint().GetReason() != "server_restarting" ||
		sessionMsg.SessionEvent.GetReconnectHint().GetRetryAfterMs() != 1500 {
		t.Fatalf("unexpected hint defaults %+v", sessionMsg.SessionEvent.GetReconnectHint())
	}

	boardMsg := receiveBrokerMessage(t, boardSub.C)
	if boardMsg.Event.Kind != protocol.SSEKindReconnect || boardMsg.SessionEvent != nil {
		t.Fatalf("unexpected board hint %+v", boardMsg)
	}

	b.Close()
	if _, err := b.Publish("session/s-b", protocol.SSEKindDelta, nil, nil); !errors.Is(err, ErrBrokerClosed) {
		t.Fatalf("publish after close = %v, want ErrBrokerClosed", err)
	}
	if _, err := b.Subscribe("session/s-b", ""); !errors.Is(err, ErrBrokerClosed) {
		t.Fatalf("subscribe after close = %v, want ErrBrokerClosed", err)
	}
	if _, ok := <-sessionSub.C; ok {
		t.Fatal("expected subscription channel to be closed after broker close")
	}
	// Close is idempotent.
	b.Close()
}

func TestBrokerTypedPublishHelpers(t *testing.T) {
	ts := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	b := NewBroker(BrokerConfig{Now: brokerClock(ts)})
	t.Cleanup(b.Close)

	sessionID := uuid.NewString()
	sub, err := b.Subscribe(protocol.SessionTopic(sessionID), "")
	if err != nil {
		t.Fatalf("subscribe session: %v", err)
	}
	defer sub.Close()

	if _, err := b.PublishSessionDelta(sessionID, &hubv1.BlockDeltaEvent{
		MessageId:    "m-1",
		SeqIndex:     2,
		BlockType:    hubv1.BlockType_BLOCK_TYPE_TEXT,
		ContentDelta: "hi",
		IsFinal:      true,
		Role:         hubv1.MessageRole_MESSAGE_ROLE_ASSISTANT,
	}); err != nil {
		t.Fatalf("publish delta: %v", err)
	}
	delta := receiveBrokerMessage(t, sub.C)
	if delta.SessionEvent == nil || delta.SessionEvent.GetBlockDelta() == nil {
		t.Fatal("delta proto missing")
	}
	if delta.SessionEvent.EventId != delta.Event.ID.Encode() {
		t.Fatalf("event id = %q, want %q", delta.SessionEvent.EventId, delta.Event.ID.Encode())
	}
	if delta.SessionEvent.SessionId != sessionID {
		t.Fatalf("session id = %q, want %q", delta.SessionEvent.SessionId, sessionID)
	}
	if !delta.SessionEvent.Timestamp.AsTime().Equal(ts) {
		t.Fatalf("proto timestamp = %v, want %v", delta.SessionEvent.Timestamp.AsTime(), ts)
	}
	var deltaEnvelope map[string]any
	if err := json.Unmarshal(delta.Event.Payload, &deltaEnvelope); err != nil {
		t.Fatalf("delta payload: %v", err)
	}
	if deltaEnvelope["type"] != "block_delta" || deltaEnvelope["content_delta"] != "hi" {
		t.Fatalf("unexpected delta payload %s", delta.Event.Payload)
	}
	if deltaEnvelope["role"] != "MESSAGE_ROLE_ASSISTANT" {
		t.Fatalf("delta role = %v, want MESSAGE_ROLE_ASSISTANT (%s)", deltaEnvelope["role"], delta.Event.Payload)
	}

	if _, err := b.PublishSessionStatus(sessionID, &hubv1.SessionStatusEvent{
		PreviousStatus: hubv1.SessionStatus_SESSION_STATUS_ACTIVE,
		NewStatus:      hubv1.SessionStatus_SESSION_STATUS_COMPLETED,
		Reason:         "done",
	}); err != nil {
		t.Fatalf("publish status: %v", err)
	}
	status := receiveBrokerMessage(t, sub.C)
	if status.SessionEvent.GetStatusChanged() == nil {
		t.Fatal("status proto missing")
	}

	if _, err := b.PublishApprovalRequired(sessionID, &hubv1.ApprovalRequiredEvent{
		ApprovalBatchId: "batch-1",
		Approvals:       []*hubv1.ToolApproval{{}, {}},
	}); err != nil {
		t.Fatalf("publish approval: %v", err)
	}
	approval := receiveBrokerMessage(t, sub.C)
	if approval.SessionEvent.GetApprovalRequired() == nil {
		t.Fatal("approval proto missing")
	}
	var approvalEnvelope map[string]any
	if err := json.Unmarshal(approval.Event.Payload, &approvalEnvelope); err != nil {
		t.Fatalf("approval payload: %v", err)
	}
	if approvalEnvelope["type"] != "approval_required" || approvalEnvelope["count"].(float64) != 2 {
		t.Fatalf("unexpected approval payload %s", approval.Event.Payload)
	}

	wsID := uuid.NewString()
	boardSub, err := b.Subscribe(protocol.WorkspaceBoardTopic(wsID), "")
	if err != nil {
		t.Fatalf("subscribe board: %v", err)
	}
	defer boardSub.Close()
	if _, err := b.PublishWorkspaceBoardEvent(wsID, "task_moved", json.RawMessage(`{"task_id":"t-1"}`)); err != nil {
		t.Fatalf("publish board: %v", err)
	}
	board := receiveBrokerMessage(t, boardSub.C)
	if board.SessionEvent != nil {
		t.Fatal("board event should not carry a session proto")
	}
	var boardEnvelope map[string]json.RawMessage
	if err := json.Unmarshal(board.Event.Payload, &boardEnvelope); err != nil {
		t.Fatalf("board payload: %v", err)
	}
	if string(boardEnvelope["type"]) != `"task_moved"` || string(boardEnvelope["data"]) != `{"task_id":"t-1"}` {
		t.Fatalf("unexpected board payload %s", board.Event.Payload)
	}
}

func TestBrokerConcurrentPublishAndSubscribe(t *testing.T) {
	b := NewBroker(BrokerConfig{
		ReplayBufferSize:    32,
		SubscriberQueueSize: 16,
		MaxTopics:           64,
	})
	t.Cleanup(b.Close)

	const (
		publishers        = 4
		eventsPerProducer = 100
		subscribers       = 4
	)

	var wg sync.WaitGroup
	for p := 0; p < publishers; p++ {
		wg.Add(1)
		go func(p int) {
			defer wg.Done()
			topic := protocol.SessionTopic("race-" + string(rune('a'+p)))
			for i := 0; i < eventsPerProducer; i++ {
				if _, err := b.Publish(topic, protocol.SSEKindDelta, json.RawMessage(`{"i":1}`), nil); err != nil {
					t.Errorf("publish: %v", err)
					return
				}
			}
		}(p)
	}

	for s := 0; s < subscribers; s++ {
		wg.Add(1)
		go func(s int) {
			defer wg.Done()
			topic := protocol.SessionTopic("race-" + string(rune('a'+s%publishers)))
			for i := 0; i < 25; i++ {
				sub, err := b.Subscribe(topic, "")
				if err != nil {
					t.Errorf("subscribe: %v", err)
					return
				}
				select {
				case <-sub.C:
				case <-time.After(2 * time.Millisecond):
				}
				sub.Close()
			}
		}(s)
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("concurrent broker workload did not terminate")
	}
}
