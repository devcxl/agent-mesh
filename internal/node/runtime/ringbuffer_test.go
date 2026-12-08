package runtime

import (
	"testing"

	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/protocol"
)

func TestRingBuffer_BoundedAndDedupes(t *testing.T) {
	rb := NewRingBuffer(2)
	mid := uuid.New()
	rb.Record(OutboundBlock{AssembledBlock: protocol.AssembledBlock{MessageID: mid, SeqIndex: 0, Content: "a"}})
	rb.Record(OutboundBlock{AssembledBlock: protocol.AssembledBlock{MessageID: mid, SeqIndex: 1, Content: "b"}})
	// Replace seq 0 in place rather than growing.
	rb.Record(OutboundBlock{AssembledBlock: protocol.AssembledBlock{MessageID: mid, SeqIndex: 0, Content: "a2"}})
	if rb.Len() != 2 {
		t.Fatalf("len = %d, want 2", rb.Len())
	}
	// Overflow evicts the oldest.
	rb.Record(OutboundBlock{AssembledBlock: protocol.AssembledBlock{MessageID: mid, SeqIndex: 2, Content: "c"}})
	if rb.Len() != 2 || rb.Dropped() != 1 {
		t.Fatalf("len/dropped = %d/%d, want 2/1", rb.Len(), rb.Dropped())
	}
	unacked := rb.Unacked()
	if len(unacked) != 2 || unacked[0].SeqIndex != 1 || unacked[1].SeqIndex != 2 {
		t.Fatalf("unacked = %+v", unacked)
	}
	rb.Ack([]protocol.BlockKey{{MessageID: mid, SeqIndex: 1}})
	if rb.Len() != 1 {
		t.Fatalf("len after ack = %d, want 1", rb.Len())
	}
}
