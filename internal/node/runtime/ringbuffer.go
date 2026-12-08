package runtime

import (
	"sync"

	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/protocol"
)

// DefaultRingBufferCapacity bounds unacked block memory per session turn.
const DefaultRingBufferCapacity = 512

// OutboundBlock couples an assembled block with the message metadata required by
// Hub PushMessageBlocks (role, parent, finality, status).
type OutboundBlock struct {
	protocol.AssembledBlock
	Role            Role
	ParentMessageID uuid.UUID
	ToolName        string
	Final           bool
	Status          MessageStatus
}

// RingBuffer is a bounded, insertion-ordered buffer of unacked streamed blocks.
// It lets agent-node replay blocks that the Hub did not acknowledge across Hub
// rolling restarts without unbounded memory growth.
type RingBuffer struct {
	mu       sync.Mutex
	capacity int
	entries  []OutboundBlock
	dropped  int
}

// NewRingBuffer constructs a bounded ring buffer. Non-positive capacity uses the default.
func NewRingBuffer(capacity int) *RingBuffer {
	if capacity <= 0 {
		capacity = DefaultRingBufferCapacity
	}
	return &RingBuffer{capacity: capacity, entries: make([]OutboundBlock, 0, capacity)}
}

// Record inserts or replaces a block keyed by (message_id, seq_index).
// Completed blocks replace partial versions in place. When the buffer is full,
// the oldest unacked block is evicted.
func (r *RingBuffer) Record(block OutboundBlock) {
	if r == nil {
		return
	}
	key := protocol.BlockKey{MessageID: block.MessageID, SeqIndex: block.SeqIndex}
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.entries {
		if sameKey(r.entries[i], key) {
			r.entries[i] = cloneBlock(block)
			return
		}
	}
	if len(r.entries) >= r.capacity {
		copy(r.entries, r.entries[1:])
		r.entries[len(r.entries)-1] = cloneBlock(block)
		r.dropped++
		return
	}
	r.entries = append(r.entries, cloneBlock(block))
}

// Ack removes acknowledged blocks by key.
func (r *RingBuffer) Ack(keys []protocol.BlockKey) {
	if r == nil || len(keys) == 0 {
		return
	}
	remove := make(map[protocol.BlockKey]struct{}, len(keys))
	for _, k := range keys {
		remove[k] = struct{}{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	kept := r.entries[:0]
	for _, e := range r.entries {
		if _, ok := remove[protocol.BlockKey{MessageID: e.MessageID, SeqIndex: e.SeqIndex}]; ok {
			continue
		}
		kept = append(kept, e)
	}
	r.entries = kept
}

// Unacked returns a copy of all unacked blocks in insertion order.
func (r *RingBuffer) Unacked() []OutboundBlock {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]OutboundBlock, len(r.entries))
	for i, e := range r.entries {
		out[i] = cloneBlock(e)
	}
	return out
}

// Len returns the number of buffered unacked blocks.
func (r *RingBuffer) Len() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.entries)
}

// Capacity returns the configured maximum.
func (r *RingBuffer) Capacity() int {
	if r == nil {
		return 0
	}
	return r.capacity
}

// Dropped returns how many oldest blocks were evicted due to capacity pressure.
func (r *RingBuffer) Dropped() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dropped
}

// Clear removes all buffered blocks.
func (r *RingBuffer) Clear() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries = r.entries[:0]
}

func sameKey(b OutboundBlock, key protocol.BlockKey) bool {
	return b.MessageID == key.MessageID && b.SeqIndex == key.SeqIndex
}

func cloneBlock(b OutboundBlock) OutboundBlock {
	cp := b
	if b.Payload != nil {
		cp.Payload = append([]byte(nil), b.Payload...)
	}
	if b.Thinking != nil {
		t := *b.Thinking
		cp.Thinking = &t
	}
	if b.ToolID != nil {
		id := *b.ToolID
		cp.ToolID = &id
	}
	if b.AttachmentID != nil {
		id := *b.AttachmentID
		cp.AttachmentID = &id
	}
	return cp
}
