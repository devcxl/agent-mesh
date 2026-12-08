package wgclient

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// ErrOutboxFull is returned when an idempotent request cannot be retained.
var ErrOutboxFull = errors.New("wgclient: idempotency outbox full")

// OutboxItem is a single idempotent control-plane request awaiting acknowledgement.
type OutboxItem struct {
	Key        string
	Payload    []byte
	EnqueuedAt time.Time
}

// Outbox persists idempotent control-plane requests across control-plane switches.
//
// Implementations MUST be safe for concurrent use and MUST NOT drop entries on Enqueue
// errors — returning an error is how callers learn that a request was not safely retained.
type Outbox interface {
	// Enqueue retains item until Ack. Re-enqueueing the same key is a no-op.
	Enqueue(ctx context.Context, item OutboxItem) error
	// Ack removes a durably delivered entry.
	Ack(ctx context.Context, key string) error
	// Pending returns unacknowledged entries in enqueue order.
	Pending(ctx context.Context) ([]OutboxItem, error)
}

// MemoryOutbox is a bounded, process-local Outbox. It survives control-plane switches but not
// a node restart; the Hub idempotency keys make replay safe either way.
type MemoryOutbox struct {
	mu       sync.Mutex
	maxItems int
	maxBytes int
	now      func() time.Time
	order    []string
	items    map[string]OutboxItem
}

// DefaultOutboxMaxBytes bounds total retained payload bytes (8 MiB).
const DefaultOutboxMaxBytes = 8 << 20

// NewMemoryOutbox constructs a bounded in-memory outbox. maxItems <= 0 uses 1024.
func NewMemoryOutbox(maxItems int, now func() time.Time) *MemoryOutbox {
	if maxItems <= 0 {
		maxItems = 1024
	}
	if now == nil {
		now = time.Now
	}
	return &MemoryOutbox{
		maxItems: maxItems,
		maxBytes: DefaultOutboxMaxBytes,
		now:      now,
		items:    make(map[string]OutboxItem, maxItems),
	}
}

// Enqueue implements Outbox.
func (o *MemoryOutbox) Enqueue(_ context.Context, item OutboxItem) error {
	if item.Key == "" {
		return errors.New("wgclient: outbox item key is required")
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, exists := o.items[item.Key]; exists {
		return nil
	}
	if len(o.items) >= o.maxItems {
		return fmt.Errorf("%w: %d entries", ErrOutboxFull, len(o.items))
	}
	if total := o.totalBytesLocked() + len(item.Payload); total > o.maxBytes {
		return fmt.Errorf("%w: %d bytes", ErrOutboxFull, total)
	}
	stored := OutboxItem{
		Key:        item.Key,
		Payload:    append([]byte(nil), item.Payload...),
		EnqueuedAt: o.now(),
	}
	o.items[item.Key] = stored
	o.order = append(o.order, item.Key)
	return nil
}

// Ack implements Outbox.
func (o *MemoryOutbox) Ack(_ context.Context, key string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, exists := o.items[key]; !exists {
		return nil
	}
	delete(o.items, key)
	for i, k := range o.order {
		if k == key {
			o.order = append(o.order[:i], o.order[i+1:]...)
			break
		}
	}
	return nil
}

// Pending implements Outbox.
func (o *MemoryOutbox) Pending(_ context.Context) ([]OutboxItem, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]OutboxItem, 0, len(o.order))
	for _, key := range o.order {
		item, ok := o.items[key]
		if !ok {
			continue
		}
		copied := item
		copied.Payload = append([]byte(nil), item.Payload...)
		out = append(out, copied)
	}
	return out, nil
}

func (o *MemoryOutbox) totalBytesLocked() int {
	total := 0
	for _, item := range o.items {
		total += len(item.Payload)
	}
	return total
}

// Send enqueues an idempotent control-plane request in the outbox, attempts delivery through the
// caller-selected transport, and acknowledges it on success. On transport failure the entry stays
// pending so it can be replayed with Flush after a plane switch — in-flight idempotency data is
// never lost.
func (c *FallbackController) Send(
	ctx context.Context,
	key string,
	payload []byte,
	deliver func(context.Context) error,
) error {
	if deliver == nil {
		return errors.New("wgclient: deliver function is required")
	}
	if err := c.outbox.Enqueue(ctx, OutboxItem{Key: key, Payload: payload}); err != nil {
		return err
	}
	err := deliver(ctx)
	if err == nil {
		if ackErr := c.outbox.Ack(ctx, key); ackErr != nil {
			return fmt.Errorf("wgclient: ack idempotency key %q: %w", key, ackErr)
		}
		return nil
	}
	if c.Plane() == PlaneDirectWG && isTransportError(err) {
		c.ReportTransportError(err)
	}
	return err
}

// Flush replays all pending outbox entries in enqueue order. It stops at the first failure to
// preserve per-session ordering.
func (c *FallbackController) Flush(ctx context.Context, deliver func(context.Context, OutboxItem) error) error {
	if deliver == nil {
		return errors.New("wgclient: deliver function is required")
	}
	pending, err := c.outbox.Pending(ctx)
	if err != nil {
		return err
	}
	for _, item := range pending {
		if err := deliver(ctx, item); err != nil {
			return err
		}
		if err := c.outbox.Ack(ctx, item.Key); err != nil {
			return fmt.Errorf("wgclient: ack idempotency key %q: %w", item.Key, err)
		}
	}
	return nil
}

// PendingCount reports how many idempotent requests are awaiting acknowledgement.
func (c *FallbackController) PendingCount(ctx context.Context) (int, error) {
	pending, err := c.outbox.Pending(ctx)
	if err != nil {
		return 0, err
	}
	return len(pending), nil
}
