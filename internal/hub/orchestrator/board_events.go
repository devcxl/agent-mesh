package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

const (
	defaultSubscriberBuffer = 128
	maxReplayEvents         = 500
)

// BoardEventPublisher abstracts board event fan-out so Wave 3's gateway.PubSub
// can plug directly into BoardService without changing orchestrator logic.
type BoardEventPublisher interface {
	Publish(ctx context.Context, event protocol.SSEEvent) error
	Subscribe(ctx context.Context, topic string) (<-chan protocol.SSEEvent, func(), error)
}

type subscriberEntry struct {
	ch     chan protocol.SSEEvent
	closed atomic.Bool
}

// InMemoryBoardEventPublisher is a bounded, lock-safe default BoardEventPublisher
// used when no external gateway.PubSub is injected.
type InMemoryBoardEventPublisher struct {
	mu      sync.RWMutex
	nextID  atomic.Uint64
	lastSeq atomic.Int64
	subs    map[string]map[uint64]*subscriberEntry
	bufSize int
}

// NewInMemoryBoardEventPublisher constructs an InMemoryBoardEventPublisher with bounded subscriber queues.
func NewInMemoryBoardEventPublisher(bufferSize int) *InMemoryBoardEventPublisher {
	if bufferSize <= 0 {
		bufferSize = defaultSubscriberBuffer
	}
	return &InMemoryBoardEventPublisher{
		subs:    make(map[string]map[uint64]*subscriberEntry),
		bufSize: bufferSize,
	}
}

func (p *InMemoryBoardEventPublisher) nextMonotonicSeq(ts time.Time) int64 {
	candidate := ts.UTC().UnixMicro()
	if candidate <= 0 {
		candidate = time.Now().UTC().UnixMicro()
	}
	for {
		prev := p.lastSeq.Load()
		next := candidate
		if next <= prev {
			next = prev + 1
		}
		if p.lastSeq.CompareAndSwap(prev, next) {
			return next
		}
	}
}

// Publish fans out an SSEEvent to active subscribers of event.Topic without blocking slow consumers.
func (p *InMemoryBoardEventPublisher) Publish(_ context.Context, event protocol.SSEEvent) error {
	if event.Topic == "" {
		return errors.New("orchestrator: board event topic must not be empty")
	}
	if event.Timestamp.IsZero() {
		event.Timestamp = time.Now().UTC()
	}
	if event.ID.Seq <= 0 {
		event.ID.Seq = p.nextMonotonicSeq(event.Timestamp)
	}
	if event.ID.ID == "" {
		event.ID.ID = uuid.NewString()
	}
	if err := event.Validate(); err != nil {
		return err
	}

	p.mu.RLock()
	topicSubs := p.subs[event.Topic]
	entries := make([]*subscriberEntry, 0, len(topicSubs))
	for _, entry := range topicSubs {
		entries = append(entries, entry)
	}
	p.mu.RUnlock()

	for _, entry := range entries {
		if entry.closed.Load() {
			continue
		}
		select {
		case entry.ch <- event:
		default:
			// Slow consumer: drop delta rather than blocking publishers or growing unboundedly.
			// Best-effort deliver a reconnect hint if space permits, or drain one oldest item.
			select {
			case <-entry.ch:
			default:
			}
			hintPayload, _ := protojson.Marshal(&taskv1.SubscribeBoardEventsResponse{
				EventId:     event.ID.Encode(),
				WorkspaceId: extractWorkspaceIDFromTopic(event.Topic),
				Timestamp:   timestamppb.New(event.Timestamp),
				Payload: &taskv1.SubscribeBoardEventsResponse_ReconnectHint{
					ReconnectHint: &taskv1.BoardReconnectHint{
						Reason:       "slow_consumer_buffer_overflow",
						RetryAfterMs: 250,
					},
				},
			})
			hintEvt := protocol.SSEEvent{
				ID:        event.ID,
				Topic:     event.Topic,
				Kind:      protocol.SSEKindReconnect,
				Timestamp: event.Timestamp,
				Payload:   hintPayload,
			}
			select {
			case entry.ch <- hintEvt:
			default:
			}
		}
	}
	return nil
}

// Subscribe registers a bounded channel for topic and returns an idempotent unsubscribe function.
func (p *InMemoryBoardEventPublisher) Subscribe(ctx context.Context, topic string) (<-chan protocol.SSEEvent, func(), error) {
	if topic == "" {
		return nil, nil, errors.New("orchestrator: subscribe topic must not be empty")
	}
	id := p.nextID.Add(1)
	entry := &subscriberEntry{
		ch: make(chan protocol.SSEEvent, p.bufSize),
	}

	p.mu.Lock()
	if p.subs[topic] == nil {
		p.subs[topic] = make(map[uint64]*subscriberEntry)
	}
	p.subs[topic][id] = entry
	p.mu.Unlock()

	var once sync.Once
	unsub := func() {
		once.Do(func() {
			p.mu.Lock()
			if topicSubs, ok := p.subs[topic]; ok {
				delete(topicSubs, id)
				if len(topicSubs) == 0 {
					delete(p.subs, topic)
				}
			}
			entry.closed.Store(true)
			close(entry.ch)
			p.mu.Unlock()
		})
	}

	if ctx != nil {
		go func() {
			<-ctx.Done()
			unsub()
		}()
	}

	return entry.ch, unsub, nil
}

func extractWorkspaceIDFromTopic(topic string) string {
	// Canonical topic format: "workspace/<workspace_id>/board"
	const prefix = "workspace/"
	const suffix = "/board"
	if len(topic) > len(prefix)+len(suffix) &&
		topic[:len(prefix)] == prefix &&
		topic[len(topic)-len(suffix):] == suffix {
		return topic[len(prefix) : len(topic)-len(suffix)]
	}
	return ""
}

func pendingBoardEventToSSEEvent(workspaceID uuid.UUID, ev PendingBoardEvent) (protocol.SSEEvent, error) {
	if len(ev.Payload) == 0 {
		return boardResponseToSSEEvent(workspaceID, ev.Kind, ev.Cursor, ev.Response)
	}
	kind := ev.Kind
	if kind == "" {
		kind = protocol.SSEKindDelta
	}
	cursor := ev.Cursor
	if cursor.Seq <= 0 {
		cursor.Seq = time.Now().UTC().UnixMicro()
	}
	if cursor.ID == "" {
		cursor.ID = uuid.NewString()
	}
	ts := time.UnixMicro(cursor.Seq).UTC()
	return protocol.SSEEvent{
		ID:        cursor,
		Topic:     protocol.WorkspaceBoardTopic(workspaceID.String()),
		Kind:      kind,
		Timestamp: ts,
		Payload:   ev.Payload,
	}, nil
}

func boardResponseToSSEEvent(workspaceID uuid.UUID, kind string, cursor protocol.Cursor, resp *taskv1.SubscribeBoardEventsResponse) (protocol.SSEEvent, error) {
	if resp == nil {
		return protocol.SSEEvent{}, errors.New("orchestrator: nil board event response")
	}
	ts := time.Now().UTC()
	if resp.Timestamp != nil {
		ts = resp.Timestamp.AsTime().UTC()
	} else {
		resp.Timestamp = timestamppb.New(ts)
	}
	if resp.WorkspaceId == "" {
		resp.WorkspaceId = workspaceID.String()
	}
	if cursor.Seq <= 0 {
		cursor.Seq = ts.UnixMicro()
	}
	if cursor.ID == "" {
		cursor.ID = uuid.NewString()
	}
	if resp.EventId == "" {
		resp.EventId = cursor.Encode()
	}

	raw, err := protojson.Marshal(resp)
	if err != nil {
		return protocol.SSEEvent{}, fmt.Errorf("marshal board event: %w", err)
	}
	return protocol.SSEEvent{
		ID:        cursor,
		Topic:     protocol.WorkspaceBoardTopic(workspaceID.String()),
		Kind:      kind,
		Timestamp: ts,
		Payload:   json.RawMessage(raw),
	}, nil
}

func sseEventToBoardResponse(evt protocol.SSEEvent) (*taskv1.SubscribeBoardEventsResponse, error) {
	var resp taskv1.SubscribeBoardEventsResponse
	if len(evt.Payload) > 0 {
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(evt.Payload, &resp); err != nil {
			return nil, fmt.Errorf("unmarshal board event payload: %w", err)
		}
	}
	if resp.EventId == "" && !evt.ID.IsZero() {
		resp.EventId = evt.ID.Encode()
	}
	if resp.WorkspaceId == "" {
		resp.WorkspaceId = extractWorkspaceIDFromTopic(evt.Topic)
	}
	if resp.Timestamp == nil && !evt.Timestamp.IsZero() {
		resp.Timestamp = timestamppb.New(evt.Timestamp)
	}
	return &resp, nil
}
