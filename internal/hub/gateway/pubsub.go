package gateway

import (
	"container/list"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

const (
	DefaultReplayBufferSize    = 256
	DefaultSubscriberQueueSize = 64
	DefaultMaxTopics           = 4096
)

var (
	ErrBrokerClosed = errors.New("gateway: pubsub broker is closed")
	ErrInvalidTopic = errors.New("gateway: invalid pubsub topic")
)

// BrokerConfig configures the in-process PubSub fan-out broker.
type BrokerConfig struct {
	ReplayBufferSize    int
	SubscriberQueueSize int
	MaxTopics           int
	Now                 func() time.Time
}

// BrokerMessage wraps a canonical protocol.SSEEvent and optional typed ConnectRPC stream response.
type BrokerMessage struct {
	Event        protocol.SSEEvent
	SessionEvent *hubv1.SubscribeSessionStreamResponse
}

// Subscription represents an active topic subscription with optional Last-Event-ID replay.
type Subscription struct {
	Topic        string
	Replay       []BrokerMessage
	ReplayGap    bool
	LatestCursor protocol.Cursor
	C            <-chan BrokerMessage
	Close        func()
}

type subscriber struct {
	id        uint64
	ch        chan BrokerMessage
	closeOnce sync.Once
	closed    bool
}

func (s *subscriber) closeChan() {
	s.closeOnce.Do(func() {
		s.closed = true
		close(s.ch)
	})
}

type topicState struct {
	topic   string
	nextSeq int64
	ring    []BrokerMessage
	subs    map[uint64]*subscriber
	lruElem *list.Element
}

// Broker provides in-process fan-out for session/{id} and workspace/{id}/board topics
// with a bounded per-topic replay buffer for Last-Event-ID resume.
type Broker struct {
	mu                  sync.RWMutex
	topics              map[string]*topicState
	idleLRU             *list.List
	replayBufferSize    int
	subscriberQueueSize int
	maxTopics           int
	nextSubID           uint64
	closed              bool
	now                 func() time.Time
}

// NewBroker creates a new bounded PubSub broker.
func NewBroker(cfg BrokerConfig) *Broker {
	replaySize := cfg.ReplayBufferSize
	if replaySize <= 0 {
		replaySize = DefaultReplayBufferSize
	}
	subQueueSize := cfg.SubscriberQueueSize
	if subQueueSize <= 0 {
		subQueueSize = DefaultSubscriberQueueSize
	}
	maxTopics := cfg.MaxTopics
	if maxTopics <= 0 {
		maxTopics = DefaultMaxTopics
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	return &Broker{
		topics:              make(map[string]*topicState),
		idleLRU:             list.New(),
		replayBufferSize:    replaySize,
		subscriberQueueSize: subQueueSize,
		maxTopics:           maxTopics,
		now:                 nowFn,
	}
}

// Publish publishes an event to topic, appends it to the bounded replay buffer, and fans out
// non-blockingly to active subscribers. Slow subscribers whose queues overflow are disconnected
// so they can reconnect cleanly with a fresh snapshot.
func (b *Broker) Publish(
	topic string,
	kind string,
	payload json.RawMessage,
	sessionProto *hubv1.SubscribeSessionStreamResponse,
) (protocol.SSEEvent, error) {
	if strings.TrimSpace(topic) == "" || strings.ContainsAny(topic, "\r\n") {
		return protocol.SSEEvent{}, ErrInvalidTopic
	}
	if !protocol.IsValidSSEKind(kind) {
		return protocol.SSEEvent{}, fmt.Errorf("%w: unsupported kind %q", protocol.ErrInvalidSSE, kind)
	}

	now := b.now().UTC()
	evID := uuid.NewString()

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return protocol.SSEEvent{}, ErrBrokerClosed
	}

	st := b.getOrCreateTopicLocked(topic)
	seq := st.nextSeq
	st.nextSeq++
	cursor := protocol.Cursor{Seq: seq, ID: evID}

	var payloadCopy json.RawMessage
	if len(payload) > 0 {
		payloadCopy = make(json.RawMessage, len(payload))
		copy(payloadCopy, payload)
	}

	sseEvent := protocol.SSEEvent{
		ID:        cursor,
		Topic:     topic,
		Kind:      kind,
		Timestamp: now,
		Payload:   payloadCopy,
	}

	var protoCopy *hubv1.SubscribeSessionStreamResponse
	if sessionProto != nil {
		protoCopy = proto.Clone(sessionProto).(*hubv1.SubscribeSessionStreamResponse)
		protoCopy.EventId = cursor.Encode()
		if protoCopy.SessionId == "" {
			if sid, ok := strings.CutPrefix(topic, "session/"); ok {
				protoCopy.SessionId = sid
			}
		}
		protoCopy.Timestamp = timestamppb.New(now)
	}

	msg := BrokerMessage{
		Event:        sseEvent,
		SessionEvent: protoCopy,
	}

	if len(st.ring) >= b.replayBufferSize {
		copy(st.ring, st.ring[1:])
		st.ring[len(st.ring)-1] = msg
	} else {
		st.ring = append(st.ring, msg)
	}

	var slowSubs []*subscriber
	for id, sub := range st.subs {
		if sub.closed {
			delete(st.subs, id)
			continue
		}
		select {
		case sub.ch <- msg:
		default:
			slowSubs = append(slowSubs, sub)
			delete(st.subs, id)
		}
	}
	if len(st.subs) == 0 {
		b.touchIdleLocked(st)
	}
	b.evictIdleIfNeededLocked()
	b.mu.Unlock()

	for _, sub := range slowSubs {
		sub.closeChan()
	}

	return sseEvent, nil
}

// PublishSessionDelta publishes a BlockDeltaEvent to session/{sessionID}.
func (b *Broker) PublishSessionDelta(sessionID string, delta *hubv1.BlockDeltaEvent) (protocol.SSEEvent, error) {
	raw, err := json.Marshal(struct {
		Type       string `json:"type"`
		MessageID  string `json:"message_id"`
		SeqIndex   int32  `json:"seq_index"`
		BlockType  string `json:"block_type"`
		Delta      string `json:"content_delta,omitempty"`
		Payload    string `json:"payload_json,omitempty"`
		ToolCallID string `json:"tool_call_id,omitempty"`
		IsFinal    bool   `json:"is_final"`
		Role       string `json:"role,omitempty"`
	}{
		Type:       "block_delta",
		MessageID:  delta.GetMessageId(),
		SeqIndex:   delta.GetSeqIndex(),
		BlockType:  delta.GetBlockType().String(),
		Delta:      delta.GetContentDelta(),
		Payload:    delta.GetPayloadJson(),
		ToolCallID: delta.GetToolCallId(),
		IsFinal:    delta.GetIsFinal(),
		Role:       delta.GetRole().String(),
	})
	if err != nil {
		return protocol.SSEEvent{}, err
	}
	return b.Publish(
		protocol.SessionTopic(sessionID),
		protocol.SSEKindDelta,
		raw,
		&hubv1.SubscribeSessionStreamResponse{
			SessionId: sessionID,
			Payload: &hubv1.SubscribeSessionStreamResponse_BlockDelta{
				BlockDelta: delta,
			},
		},
	)
}

// PublishSessionStatus publishes a SessionStatusEvent to session/{sessionID}.
func (b *Broker) PublishSessionStatus(sessionID string, ev *hubv1.SessionStatusEvent) (protocol.SSEEvent, error) {
	raw, err := json.Marshal(struct {
		Type           string `json:"type"`
		PreviousStatus string `json:"previous_status"`
		NewStatus      string `json:"new_status"`
		Reason         string `json:"reason,omitempty"`
		HeadMessageID  string `json:"head_message_id,omitempty"`
	}{
		Type:           "status_changed",
		PreviousStatus: ev.GetPreviousStatus().String(),
		NewStatus:      ev.GetNewStatus().String(),
		Reason:         ev.GetReason(),
		HeadMessageID:  ev.GetHeadMessageId(),
	})
	if err != nil {
		return protocol.SSEEvent{}, err
	}
	return b.Publish(
		protocol.SessionTopic(sessionID),
		protocol.SSEKindDelta,
		raw,
		&hubv1.SubscribeSessionStreamResponse{
			SessionId: sessionID,
			Payload: &hubv1.SubscribeSessionStreamResponse_StatusChanged{
				StatusChanged: ev,
			},
		},
	)
}

// PublishApprovalRequired publishes an ApprovalRequiredEvent to session/{sessionID}.
func (b *Broker) PublishApprovalRequired(sessionID string, ev *hubv1.ApprovalRequiredEvent) (protocol.SSEEvent, error) {
	raw, err := json.Marshal(struct {
		Type            string `json:"type"`
		ApprovalBatchID string `json:"approval_batch_id"`
		Count           int    `json:"count"`
	}{
		Type:            "approval_required",
		ApprovalBatchID: ev.GetApprovalBatchId(),
		Count:           len(ev.GetApprovals()),
	})
	if err != nil {
		return protocol.SSEEvent{}, err
	}
	return b.Publish(
		protocol.SessionTopic(sessionID),
		protocol.SSEKindDelta,
		raw,
		&hubv1.SubscribeSessionStreamResponse{
			SessionId: sessionID,
			Payload: &hubv1.SubscribeSessionStreamResponse_ApprovalRequired{
				ApprovalRequired: ev,
			},
		},
	)
}

// PublishWorkspaceBoardEvent publishes a Kanban board delta event to workspace/{workspaceID}/board.
func (b *Broker) PublishWorkspaceBoardEvent(workspaceID string, eventType string, payload json.RawMessage) (protocol.SSEEvent, error) {
	env, err := json.Marshal(struct {
		Type string          `json:"type"`
		Data json.RawMessage `json:"data,omitempty"`
	}{
		Type: eventType,
		Data: payload,
	})
	if err != nil {
		return protocol.SSEEvent{}, err
	}
	return b.Publish(protocol.WorkspaceBoardTopic(workspaceID), protocol.SSEKindDelta, env, nil)
}

// Subscribe subscribes to topic and returns any buffered events after lastEventID.
// If lastEventID is non-empty and falls behind the bounded replay buffer (or exceeds the
// current broker sequence after a restart), ReplayGap is true so callers emit a Snapshot first.
func (b *Broker) Subscribe(topic string, lastEventID string) (Subscription, error) {
	if strings.TrimSpace(topic) == "" || strings.ContainsAny(topic, "\r\n") {
		return Subscription{}, ErrInvalidTopic
	}

	var hasLast bool
	var lastCursor protocol.Cursor
	if strings.TrimSpace(lastEventID) != "" {
		parsed, err := protocol.ParseLastEventID(lastEventID)
		if err != nil {
			return Subscription{}, err
		}
		hasLast = true
		lastCursor = parsed
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	if b.closed {
		return Subscription{}, ErrBrokerClosed
	}

	st := b.getOrCreateTopicLocked(topic)
	b.removeIdleLocked(st)

	b.nextSubID++
	subID := b.nextSubID
	sub := &subscriber{
		id: subID,
		ch: make(chan BrokerMessage, b.subscriberQueueSize),
	}
	st.subs[subID] = sub

	var replay []BrokerMessage
	replayGap := false
	var latestCursor protocol.Cursor
	if len(st.ring) > 0 {
		latestCursor = st.ring[len(st.ring)-1].Event.ID
	}

	if hasLast {
		latestSeq := st.nextSeq - 1
		switch {
		case len(st.ring) == 0:
			// Nothing buffered (or broker restarted with empty ring): require snapshot.
			replayGap = true
		case lastCursor.Seq > latestSeq:
			// Client cursor came from an earlier server incarnation with a higher seq.
			replayGap = true
		case lastCursor.Seq < st.ring[0].Event.ID.Seq-1:
			// Ring buffer wrapped past lastCursor.Seq.
			replayGap = true
		default:
			for _, msg := range st.ring {
				if msg.Event.ID.Seq > lastCursor.Seq {
					replay = append(replay, msg)
				}
			}
		}
	}

	unsub := func() {
		b.mu.Lock()
		if curTopic, ok := b.topics[topic]; ok {
			if s, exists := curTopic.subs[subID]; exists {
				delete(curTopic.subs, subID)
				s.closeChan()
			}
			if len(curTopic.subs) == 0 {
				b.touchIdleLocked(curTopic)
				b.evictIdleIfNeededLocked()
			}
		}
		b.mu.Unlock()
	}

	return Subscription{
		Topic:        topic,
		Replay:       replay,
		ReplayGap:    replayGap,
		LatestCursor: latestCursor,
		C:            sub.ch,
		Close:        unsub,
	}, nil
}

// BroadcastReconnectHint emits a ReconnectHintEvent / SSEKindReconnect to every topic with active subscribers.
func (b *Broker) BroadcastReconnectHint(reason string, retryAfterMs int32) int {
	if reason == "" {
		reason = "server_restarting"
	}
	if retryAfterMs <= 0 {
		retryAfterMs = 1500
	}

	raw, _ := json.Marshal(struct {
		Type         string `json:"type"`
		Reason       string `json:"reason"`
		RetryAfterMs int32  `json:"retry_after_ms"`
	}{
		Type:         "reconnect_hint",
		Reason:       reason,
		RetryAfterMs: retryAfterMs,
	})

	b.mu.RLock()
	activeTopics := make([]string, 0, len(b.topics))
	for topic, st := range b.topics {
		if len(st.subs) > 0 {
			activeTopics = append(activeTopics, topic)
		}
	}
	b.mu.RUnlock()

	delivered := 0
	for _, topic := range activeTopics {
		var sessionProto *hubv1.SubscribeSessionStreamResponse
		if sid, ok := strings.CutPrefix(topic, "session/"); ok {
			sessionProto = &hubv1.SubscribeSessionStreamResponse{
				SessionId: sid,
				Payload: &hubv1.SubscribeSessionStreamResponse_ReconnectHint{
					ReconnectHint: &hubv1.ReconnectHintEvent{
						Reason:       reason,
						RetryAfterMs: retryAfterMs,
					},
				},
			}
		}
		if _, err := b.Publish(topic, protocol.SSEKindReconnect, raw, sessionProto); err == nil {
			delivered++
		}
	}
	return delivered
}

// ActiveSubscriberCount returns the total number of active topic subscribers.
func (b *Broker) ActiveSubscriberCount() int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	total := 0
	for _, st := range b.topics {
		total += len(st.subs)
	}
	return total
}

// Close closes the broker and terminates all active subscriber channels.
func (b *Broker) Close() {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.closed = true
	var toClose []*subscriber
	for _, st := range b.topics {
		for _, sub := range st.subs {
			toClose = append(toClose, sub)
		}
		st.subs = nil
	}
	b.mu.Unlock()

	for _, sub := range toClose {
		sub.closeChan()
	}
}

func (b *Broker) getOrCreateTopicLocked(topic string) *topicState {
	st, ok := b.topics[topic]
	if ok {
		return st
	}
	st = &topicState{
		topic:   topic,
		nextSeq: 1,
		subs:    make(map[uint64]*subscriber),
	}
	b.topics[topic] = st
	b.evictIdleIfNeededLocked()
	return st
}

func (b *Broker) touchIdleLocked(st *topicState) {
	if st.lruElem != nil {
		b.idleLRU.MoveToFront(st.lruElem)
		return
	}
	st.lruElem = b.idleLRU.PushFront(st.topic)
}

func (b *Broker) removeIdleLocked(st *topicState) {
	if st.lruElem != nil {
		b.idleLRU.Remove(st.lruElem)
		st.lruElem = nil
	}
}

func (b *Broker) evictIdleIfNeededLocked() {
	for len(b.topics) > b.maxTopics && b.idleLRU.Len() > 0 {
		back := b.idleLRU.Back()
		if back == nil {
			break
		}
		topic := back.Value.(string)
		b.idleLRU.Remove(back)
		if st, ok := b.topics[topic]; ok {
			st.lruElem = nil
			if len(st.subs) == 0 {
				delete(b.topics, topic)
			}
		}
	}
}
