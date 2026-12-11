package sessions

import (
	"testing"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
)

func snapshotWith(messages ...hubclient.SessionMessage) hubclient.SessionSnapshot {
	return hubclient.SessionSnapshot{
		SessionID:   "s1",
		WorkspaceID: "ws1",
		Status:      "SESSION_STATUS_ACTIVE",
		HeadMessage: messages[len(messages)-1].ID,
		Messages:    messages,
	}
}

func TestPrependMessagesKeepsOrderAndDeduplicates(t *testing.T) {
	var store Store
	store.Reset("s1", "ws1")
	store.ApplySnapshot(snapshotWith(
		hubclient.SessionMessage{ID: "m2", Role: "assistant", Status: "completed", Blocks: []hubclient.SessionBlock{
			{ID: "b2", SeqIndex: 0, BlockType: "text", Content: "two"},
		}},
		hubclient.SessionMessage{ID: "m3", Role: "assistant", Status: "completed", Blocks: []hubclient.SessionBlock{
			{ID: "b3", SeqIndex: 0, BlockType: "text", Content: "three"},
		}},
	), "")

	added := store.PrependMessages([]hubclient.SessionMessage{
		{ID: "m1", Role: "user", Status: "completed", Blocks: []hubclient.SessionBlock{
			{ID: "b1", SeqIndex: 0, BlockType: "text", Content: "one"},
		}},
		// m2 overlaps the loaded transcript and gains a second block.
		{ID: "m2", Role: "assistant", Status: "completed", Blocks: []hubclient.SessionBlock{
			{ID: "b2", SeqIndex: 0, BlockType: "text", Content: "two"},
			{ID: "b2b", SeqIndex: 1, BlockType: "text", Content: "two-b"},
		}},
	})
	if added != 1 {
		t.Fatalf("added = %d, want 1", added)
	}
	state := store.Snapshot()
	var ids []string
	for _, m := range state.Messages {
		ids = append(ids, m.ID)
	}
	want := []string{"m1", "m2", "m3"}
	if len(ids) != len(want) {
		t.Fatalf("message order = %v, want %v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("message order = %v, want %v", ids, want)
		}
	}
	if len(state.Blocks) != 4 {
		t.Fatalf("blocks = %+v", state.Blocks)
	}
	seen := map[string]int{}
	for _, b := range state.Blocks {
		seen[b.MessageID+":"+b.Content]++
	}
	if seen["m2:two"] != 1 || seen["m2:two-b"] != 1 || seen["m1:one"] != 1 || seen["m3:three"] != 1 {
		t.Fatalf("blocks = %+v", seen)
	}
	if got := state.Blocks[0]; got.MessageID != "m1" {
		t.Fatalf("first block = %+v", got)
	}
}

func TestPrependMessagesIgnoresEmptyAndDuplicates(t *testing.T) {
	var store Store
	store.Reset("s1", "ws1")
	store.ApplySnapshot(snapshotWith(
		hubclient.SessionMessage{ID: "m1", Role: "user", Status: "completed"},
	), "")
	if added := store.PrependMessages(nil); added != 0 {
		t.Fatalf("empty prepend added %d", added)
	}
	if added := store.PrependMessages([]hubclient.SessionMessage{
		{ID: "m1", Role: "user", Status: "completed", Blocks: []hubclient.SessionBlock{
			{ID: "b1", SeqIndex: 0, BlockType: "text", Content: "one"},
		}},
	}); added != 0 {
		t.Fatalf("duplicate prepend added %d", added)
	}
	if store.MessageCount() != 1 {
		t.Fatalf("count = %d", store.MessageCount())
	}
	if store.OldestMessageID() != "m1" || store.NewestMessageID() != "m1" {
		t.Fatalf("oldest/newest = %q/%q", store.OldestMessageID(), store.NewestMessageID())
	}
}

func TestPrependMessagesSetsCompletedStatus(t *testing.T) {
	var store Store
	store.Reset("s1", "ws1")
	store.ApplySnapshot(snapshotWith(
		hubclient.SessionMessage{ID: "m2", Role: "assistant", Status: "completed"},
	), "")
	store.PrependMessages([]hubclient.SessionMessage{
		{ID: "m1", Role: "user", Status: "completed", Blocks: []hubclient.SessionBlock{
			{ID: "b1", SeqIndex: 0, BlockType: "tool_use", Content: "{}", PayloadJSON: `{"tool_name":"bash","arguments":{}}`},
		}},
	})
	state := store.Snapshot()
	if len(state.Blocks) != 1 || state.Blocks[0].Status != BlockCompleted {
		t.Fatalf("blocks = %+v", state.Blocks)
	}
	if state.Blocks[0].ToolName != "bash" {
		t.Fatalf("tool name = %q", state.Blocks[0].ToolName)
	}
}
