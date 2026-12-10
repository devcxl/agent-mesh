package sessions

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
)

func delta(messageID string, seq int32, blockType, text string, final bool) hubclient.SessionBlockDelta {
	return hubclient.SessionBlockDelta{
		Type:      hubclient.SessionEventBlockDelta,
		MessageID: messageID,
		SeqIndex:  seq,
		BlockType: blockType,
		Delta:     text,
		IsFinal:   final,
	}
}

func TestAssemblerOrdersBlocksBySeqAndDedupesReplay(t *testing.T) {
	var st Store
	st.Reset("s1", "ws-1")
	if !st.ApplyDelta(delta("m1", 1, BlockText, "second", true), "2:b") {
		t.Fatal("first delta should apply")
	}
	if st.ApplyDelta(delta("m1", 1, BlockText, "second", true), "2:b") {
		t.Fatal("replayed cursor must be ignored")
	}
	if !st.ApplyDelta(delta("m1", 0, BlockText, "first", false), "") {
		t.Fatal("out-of-order seq still applies")
	}
	state := st.Snapshot()
	if len(state.Blocks) != 2 {
		t.Fatalf("blocks = %+v", state.Blocks)
	}
	if state.Blocks[0].SeqIndex != 0 || state.Blocks[1].SeqIndex != 1 {
		t.Fatalf("blocks not ordered by seq: %+v", state.Blocks)
	}
	if state.Blocks[0].Content != "first" || state.Blocks[1].Content != "second" {
		t.Fatalf("content = %+v", state.Blocks)
	}
	if state.Blocks[0].Status != BlockStreaming || state.Blocks[1].Status != BlockCompleted {
		t.Fatalf("status = %+v", state.Blocks)
	}
	if state.LastEventID != "2:b" {
		t.Fatalf("cursor = %q", state.LastEventID)
	}
}

func TestThinkingPayloadKeepsSignature(t *testing.T) {
	var st Store
	st.Reset("s1", "ws-1")
	st.ApplyDelta(hubclient.SessionBlockDelta{
		MessageID: "m1", SeqIndex: 0, BlockType: BlockThinking, Delta: "step one",
		Payload: `{"provider":"anthropic","thinking":"step one","signature":"sig-1"}`,
	}, "")
	st.ApplyDelta(hubclient.SessionBlockDelta{
		MessageID: "m1", SeqIndex: 0, BlockType: BlockThinking, Delta: " then two",
		Payload: `{"thinking":"step one then two"}`,
	}, "")
	block := st.Snapshot().Blocks[0]
	if block.Thinking == nil {
		t.Fatal("thinking payload lost")
	}
	if block.Thinking.Signature != "sig-1" || block.Thinking.Provider != "anthropic" {
		t.Fatalf("thinking = %+v", block.Thinking)
	}
	if !strings.Contains(block.Thinking.Text, "then two") {
		t.Fatalf("thinking text = %q", block.Thinking.Text)
	}
}

func TestSnapshotRestoresMessagesAndParentMetadata(t *testing.T) {
	var st Store
	st.Reset("s1", "ws-1")
	st.ApplySnapshot(hubclient.SessionSnapshot{
		SessionID: "s1", WorkspaceID: "ws-1", Status: "SESSION_STATUS_WAITING_APPROVAL",
		HeadMessage: "m2", Summary: "working",
		Messages: []hubclient.SessionMessage{
			{ID: "m1", Role: "MESSAGE_ROLE_USER", Status: "MESSAGE_STATUS_COMPLETED"},
			{ID: "m2", ParentID: "m1", Role: "MESSAGE_ROLE_ASSISTANT", Status: "MESSAGE_STATUS_STREAMING",
				Blocks: []hubclient.SessionBlock{{ID: "b1", SeqIndex: 0, BlockType: "BLOCK_TYPE_TEXT", Content: "hi"}}},
		},
	}, "4:snap")
	state := st.Snapshot()
	if state.HeadMessageID != "m2" || state.Summary != "working" {
		t.Fatalf("state = %+v", state)
	}
	if len(state.Messages) != 2 || state.Messages[1].ParentID != "m1" {
		t.Fatalf("messages = %+v", state.Messages)
	}
	if state.Messages[0].Role != "user" || state.Messages[1].Role != "assistant" {
		t.Fatalf("roles = %+v", state.Messages)
	}
	if len(state.Blocks) != 1 || state.Blocks[0].Type != BlockText || state.Blocks[0].Status != BlockStreaming {
		t.Fatalf("blocks = %+v", state.Blocks)
	}
	if !state.Streaming {
		t.Fatal("waiting approval should still be streaming")
	}
	if state.LastEventID != "4:snap" {
		t.Fatalf("cursor = %q", state.LastEventID)
	}
}

func TestStatusTracksStreamingUnreadAndCompletion(t *testing.T) {
	var st Store
	st.Reset("s1", "ws-1")
	st.SetFocused(false)
	st.ApplyStatus(hubclient.SessionStatusEvent{NewStatus: "SESSION_STATUS_ACTIVE"}, "1:a")
	if !st.Snapshot().Streaming {
		t.Fatal("active should stream")
	}
	st.ApplyStatus(hubclient.SessionStatusEvent{NewStatus: "SESSION_STATUS_WAITING_APPROVAL"}, "2:b")
	snap := st.Snapshot()
	if !snap.Unread || snap.ApprovalPending == 0 {
		t.Fatalf("waiting approval should mark unread: %+v", snap)
	}
	st.ApplyStatus(hubclient.SessionStatusEvent{NewStatus: "SESSION_STATUS_COMPLETED"}, "3:c")
	snap = st.Snapshot()
	if snap.Streaming || snap.ApprovalPending != 0 {
		t.Fatalf("completed should stop streaming: %+v", snap)
	}
	st.MarkRead()
	if st.Snapshot().Unread {
		t.Fatal("MarkRead should clear unread")
	}
}

func TestApprovalLinkByBlockAndTool(t *testing.T) {
	var st Store
	st.Reset("s1", "ws-1")
	st.ApplyDelta(hubclient.SessionBlockDelta{
		MessageID: "m1", SeqIndex: 0, BlockType: BlockToolUse, ToolID: "tool-1", ToolCallID: "call-1",
	}, "")
	st.ApplySnapshot(hubclient.SessionSnapshot{
		SessionID: "s1",
		Messages: []hubclient.SessionMessage{{
			ID: "m1", Role: "MESSAGE_ROLE_ASSISTANT",
			Blocks: []hubclient.SessionBlock{{ID: "block-1", SeqIndex: 0, BlockType: BlockToolUse, ToolID: "tool-2"}},
		}},
	}, "")
	st.LinkApprovals([]hubclient.Approval{
		{ID: "a-block", MessageBlockID: "block-1"},
		{ID: "a-tool", ToolID: "tool-1"},
	})
	blocks := st.Snapshot().Blocks
	if blocks[0].ApprovalID != "a-block" {
		t.Fatalf("block link = %+v", blocks[0])
	}
}

func TestReconnectState(t *testing.T) {
	var st Store
	st.Reset("s1", "ws-1")
	st.ApplyStatus(hubclient.SessionStatusEvent{NewStatus: "SESSION_STATUS_ACTIVE"}, "1:a")
	st.NoteReconnect(errString("boom"))
	snap := st.Snapshot()
	if !snap.Reconnecting || snap.RetryAttempts != 1 || snap.Streaming {
		t.Fatalf("reconnect state = %+v", snap)
	}
	if !strings.Contains(snap.Err, "boom") {
		t.Fatalf("err = %q", snap.Err)
	}
	st.NoteConnected()
	if st.Snapshot().Reconnecting || st.Snapshot().Err != "" {
		t.Fatal("connected should clear retry state")
	}
}

func TestExtractDiffFromPayloads(t *testing.T) {
	unified := "--- a/main.go\n+++ b/main.go\n@@ -1,2 +1,2 @@\n-old\n+new\n same\n"
	got := ExtractDiff(`{"diff":`+quote(unified)+`}`, "")
	if got == nil || got.Unified == "" {
		t.Fatalf("unified diff not extracted: %+v", got)
	}
	old, new := got.Pair()
	if !strings.Contains(old, "old") || !strings.Contains(new, "new") {
		t.Fatalf("pair = %q / %q", old, new)
	}

	got = ExtractDiff(`{"result":{"old_string":"before","new_string":"after"}}`, "")
	if got == nil || got.Old != "before" || got.New != "after" {
		t.Fatalf("old/new diff not extracted: %+v", got)
	}

	got = ExtractDiff(`{"old":"a","new":"b"}`, "")
	if got == nil || got.Old != "a" || got.New != "b" {
		t.Fatalf("content diff not extracted: %+v", got)
	}

	got = ExtractDiff(`{"status":"ok"}`, "plain output")
	if got != nil {
		t.Fatalf("unexpected diff: %+v", got)
	}
}

func quote(s string) string {
	raw, _ := json.Marshal(s)
	return string(raw)
}

type errString string

func (e errString) Error() string { return string(e) }

func TestToolUsePayloadExposesNameAndArguments(t *testing.T) {
	st := Store{}
	st.ApplySnapshot(hubclient.SessionSnapshot{
		SessionID: "s1",
		Messages: []hubclient.SessionMessage{{
			ID: "m1", Role: "MESSAGE_ROLE_ASSISTANT",
			Blocks: []hubclient.SessionBlock{{
				ID: "b1", SeqIndex: 0, BlockType: "tool_use",
				PayloadJSON: `{"tool_name":"bash","arguments":{"command":"go test"}}`,
			}},
		}},
	}, "")
	snap := st.Snapshot()
	if len(snap.Blocks) != 1 {
		t.Fatalf("blocks = %+v", snap.Blocks)
	}
	if snap.Blocks[0].ToolName != "bash" || snap.Blocks[0].ToolArguments != `{"command":"go test"}` {
		t.Fatalf("tool meta = %+v", snap.Blocks[0])
	}
}
