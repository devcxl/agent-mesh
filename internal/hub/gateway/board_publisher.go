package gateway

import (
	"context"
	"sync"

	"github.com/devcxl/agent-mesh/internal/protocol"
)

// BoardEventPublisher adapts Broker to the orchestrator's BoardEventPublisher
// interface. Orchestrator board deltas (task upserts, dependency/review events,
// issue #44) are published onto the same workspace topics the HTTP SSE handlers
// subscribe to, so every board delta shares one fan-out path, one replay ring
// and one Last-Event-ID cursor space.
//
// The struct is duck-typed against orchestrator.BoardEventPublisher; importing
// the orchestrator package here would invert the dependency direction.
type BoardEventPublisher struct {
	broker *Broker
}

// NewBoardEventPublisher wraps broker. A nil broker yields a publisher whose
// Publish fails with ErrBrokerClosed and whose Subscribe fails the same way.
func NewBoardEventPublisher(broker *Broker) *BoardEventPublisher {
	return &BoardEventPublisher{broker: broker}
}

// Publish forwards an orchestrator SSEEvent to the broker. Broker assigns the
// authoritative topic cursor, so the incoming ID/Timestamp are informational.
func (p *BoardEventPublisher) Publish(ctx context.Context, event protocol.SSEEvent) error {
	if p == nil || p.broker == nil {
		return ErrBrokerClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	kind := event.Kind
	if kind == "" {
		kind = protocol.SSEKindDelta
	}
	_, err := p.broker.Publish(event.Topic, kind, event.Payload, nil)
	return err
}

// Subscribe adapts the broker subscription to a plain SSEEvent channel.
func (p *BoardEventPublisher) Subscribe(ctx context.Context, topic string) (<-chan protocol.SSEEvent, func(), error) {
	if p == nil || p.broker == nil {
		return nil, nil, ErrBrokerClosed
	}
	sub, err := p.broker.Subscribe(topic, "")
	if err != nil {
		return nil, nil, err
	}

	bufSize := p.broker.subscriberQueueSize
	if bufSize <= 0 {
		bufSize = DefaultSubscriberQueueSize
	}
	out := make(chan protocol.SSEEvent, bufSize)

	var closeOnce sync.Once
	done := make(chan struct{})
	closeSub := func() {
		closeOnce.Do(func() {
			close(done)
			sub.Close()
		})
	}

	go func() {
		defer close(out)
		for {
			select {
			case <-ctx.Done():
				closeSub()
				return
			case <-done:
				return
			case msg, ok := <-sub.C:
				if !ok {
					return
				}
				select {
				case out <- msg.Event:
				case <-ctx.Done():
					closeSub()
					return
				case <-done:
					return
				}
			}
		}
	}()

	return out, closeSub, nil
}
