package real_e2e

import (
	"context"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
)

// testFollowModeNode proves the real agent-node --follow process runs multiple
// turns in one session: turn 1 from the seeded prompt, turn 2 from a public
// AppendUserMessage, turn 3 from an appended image attachment, then exits when a
// public CloseSession makes the session terminal. Between turns it must release
// the worktree lease and stay alive in waiting_input.
func testFollowModeNode(t *testing.T, f *e2eFixture) {
	// The task description is the first user instruction; the node reads it from
	// the persisted branch, so no prompt is injected test-side.
	taskID, sessionID := f.newSession(t, "Follow-mode node task", realE2EPrompt)

	args := f.nodeArgs(sessionID, "follow")
	args.follow = true
	node := f.startNode(t, args)

	waitForAssistantCount(t, f, sessionID, 1)
	state := f.h.readSessionState(sessionID, f.worktree)
	assertWaitingInput(t, state)
	if state.headMessageID == nil {
		t.Fatal("turn 1 did not set a session head")
	}
	messages := listMessages(t, f.clients.hub, sessionID)
	assertRoles(t, messages, []hubv1.MessageRole{
		hubv1.MessageRole_MESSAGE_ROLE_USER,
		hubv1.MessageRole_MESSAGE_ROLE_ASSISTANT,
	})
	if got := messageText(messages[1]); got != realE2EReply {
		t.Fatalf("turn 1 assistant text = %q, want %q", got, realE2EReply)
	}
	firstAssistantID := state.headMessageID.String()
	if node.exited() {
		t.Fatalf("follow node exited after turn 1\n%s", f.h.logTail(node.name))
	}

	// Turn 2: the public plane appends a text follow-up. The node must re-acquire
	// the lease and continue from the appended head without duplicating history.
	public := newClients(f.publicURL, f.ownerCfg.AccessToken, f.boot.WorkspaceID)
	followUpID := appendFollowUp(t, public.hub, f, sessionID, "real-e2e-follow-"+uuid.NewString(),
		[]*hubv1.MessageBlockInput{{BlockType: hubv1.BlockType_BLOCK_TYPE_TEXT, Content: realE2EFollowPrompt}})
	waitForAssistantCount(t, f, sessionID, 2)
	state = f.h.readSessionState(sessionID, f.worktree)
	assertWaitingInput(t, state)
	messages = listMessages(t, f.clients.hub, sessionID)
	if len(messages) != 4 {
		t.Fatalf("after turn 2 ListMessages has %d messages, want 4: %s", len(messages), messageSummary(messages))
	}
	assertRoles(t, messages, []hubv1.MessageRole{
		hubv1.MessageRole_MESSAGE_ROLE_USER,
		hubv1.MessageRole_MESSAGE_ROLE_ASSISTANT,
		hubv1.MessageRole_MESSAGE_ROLE_USER,
		hubv1.MessageRole_MESSAGE_ROLE_ASSISTANT,
	})
	if messages[2].GetId() != followUpID {
		t.Fatalf("appended user message = %s, want %s", messages[2].GetId(), followUpID)
	}
	if got := messageText(messages[2]); got != realE2EFollowPrompt {
		t.Fatalf("follow-up text = %q", got)
	}
	if got := messageText(messages[3]); got != realE2EFollowReply {
		t.Fatalf("turn 2 assistant text = %q, want %q", got, realE2EFollowReply)
	}
	if messages[3].GetId() == firstAssistantID {
		t.Fatal("turn 2 reused the turn 1 assistant message id")
	}
	if state.headMessageID == nil || state.headMessageID.String() != messages[3].GetId() {
		t.Fatalf("session head = %v, want turn 2 assistant %s", uuidPtr(state.headMessageID), messages[3].GetId())
	}
	userIDs := map[string]bool{}
	for _, m := range messages {
		if m.GetRole() != hubv1.MessageRole_MESSAGE_ROLE_USER {
			continue
		}
		if userIDs[m.GetId()] {
			t.Fatalf("duplicate user message %s in transcript", m.GetId())
		}
		userIDs[m.GetId()] = true
	}
	if len(userIDs) != 2 {
		t.Fatalf("user messages = %d, want 2: %s", len(userIDs), messageSummary(messages))
	}
	if node.exited() {
		t.Fatalf("follow node exited after turn 2\n%s", f.h.logTail(node.name))
	}

	// Turn 3: a verified PNG attachment must reach the model stub as an
	// OpenAI image part and persist as an attachment block on the user message.
	pngData := fixturePayload("\x89PNG\r\n\x1a\nfollow", 96, 0x66)
	att := f.uploadAndConfirm(t, sessionID, "follow-up.png", "image/png", pngData,
		hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD)
	attachmentMessageID := appendFollowUp(t, public.hub, f, sessionID, "real-e2e-attach-"+uuid.NewString(),
		[]*hubv1.MessageBlockInput{
			{BlockType: hubv1.BlockType_BLOCK_TYPE_TEXT, Content: realE2EAttachmentFollowPrompt},
			{BlockType: hubv1.BlockType_BLOCK_TYPE_ATTACHMENT, AttachmentId: att.GetId()},
		})
	waitForAssistantCount(t, f, sessionID, 3)
	assertWaitingInput(t, f.h.readSessionState(sessionID, f.worktree))
	if got := f.stub.Count(stubKindImage); got < 1 {
		t.Fatalf("model stub saw %d image requests, want >= 1 (stub error: %s)", got, f.stub.LastError())
	}
	if errText := f.stub.LastError(); errText != "" {
		t.Fatalf("model stub rejected the attachment request: %s", errText)
	}
	messages = listMessages(t, f.clients.hub, sessionID)
	if len(messages) != 6 {
		t.Fatalf("after attachment turn ListMessages has %d messages, want 6: %s", len(messages), messageSummary(messages))
	}
	if got := messageText(messages[5]); got != realE2EAttachmentFollowReply {
		t.Fatalf("attachment assistant text = %q, want %q", got, realE2EAttachmentFollowReply)
	}
	attachmentMessage := findMessage(t, messages, attachmentMessageID)
	if attachmentMessage.GetRole() != hubv1.MessageRole_MESSAGE_ROLE_USER {
		t.Fatalf("attachment message role = %s, want user", attachmentMessage.GetRole())
	}
	var persistedAttachment *hubv1.MessageBlock
	for _, block := range attachmentMessage.GetBlocks() {
		if block.GetBlockType() == hubv1.BlockType_BLOCK_TYPE_ATTACHMENT {
			persistedAttachment = block
		}
	}
	if persistedAttachment == nil || persistedAttachment.GetAttachmentId() != att.GetId() {
		t.Fatalf("attachment block = %+v, want attachment_id %s", persistedAttachment, att.GetId())
	}
	if !strings.Contains(persistedAttachment.GetPayloadJson(), "image/png") {
		t.Fatalf("attachment payload = %s, want mime_type image/png", persistedAttachment.GetPayloadJson())
	}
	if node.exited() {
		t.Fatalf("follow node exited after attachment turn\n%s", f.h.logTail(node.name))
	}

	// Rejections happen at append time, before the node is dispatched: an
	// unsupported MIME type and a cross-workspace attachment both fail while the
	// session stays idle with no pending turn.
	headBeforeRejects := messages[5].GetId()
	assistantCallsBefore := f.stub.Count(stubKindText)

	binData := fixturePayload("not-an-image", 64, 0x33)
	unsupported := f.uploadAndConfirm(t, sessionID, "notes.bin", "application/octet-stream", binData,
		hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD)
	_, err := public.hub.AppendUserMessage(context.Background(), connect.NewRequest(&hubv1.AppendUserMessageRequest{
		WorkspaceId:    f.boot.WorkspaceID,
		SessionId:      sessionID,
		IdempotencyKey: "real-e2e-reject-mime-" + uuid.NewString(),
		Blocks: []*hubv1.MessageBlockInput{
			{BlockType: hubv1.BlockType_BLOCK_TYPE_ATTACHMENT, AttachmentId: unsupported.GetId()},
		},
	}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("unsupported mime append code = %v, want InvalidArgument (err=%v)", connect.CodeOf(err), err)
	}

	foreignWorkspaceID, foreignSessionID := seedForeignWorkspaceSession(t, f)
	foreignAttachmentID := seedForeignAttachment(t, f, foreignWorkspaceID, foreignSessionID)
	_, err = public.hub.AppendUserMessage(context.Background(), connect.NewRequest(&hubv1.AppendUserMessageRequest{
		WorkspaceId:    f.boot.WorkspaceID,
		SessionId:      sessionID,
		IdempotencyKey: "real-e2e-reject-foreign-" + uuid.NewString(),
		Blocks: []*hubv1.MessageBlockInput{
			{BlockType: hubv1.BlockType_BLOCK_TYPE_ATTACHMENT, AttachmentId: foreignAttachmentID},
		},
	}))
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("cross-workspace append code = %v, want NotFound (err=%v)", connect.CodeOf(err), err)
	}

	state = f.h.readSessionState(sessionID, f.worktree)
	assertWaitingInput(t, state)
	if state.headMessageID == nil || state.headMessageID.String() != headBeforeRejects {
		t.Fatalf("rejected appends moved head to %v, want %s", uuidPtr(state.headMessageID), headBeforeRejects)
	}
	if state.messageCount != 6 || state.assistantCount != 3 {
		t.Fatalf("rejected appends changed transcript: messages=%d assistants=%d", state.messageCount, state.assistantCount)
	}
	assertNoPendingTurn(t, f, sessionID)
	time.Sleep(300 * time.Millisecond)
	if got := f.stub.Count(stubKindText); got != assistantCallsBefore {
		t.Fatalf("rejected append dispatched a turn: text requests %d -> %d", assistantCallsBefore, got)
	}
	if node.exited() {
		t.Fatalf("follow node exited during append rejections\n%s", f.h.logTail(node.name))
	}

	// A public CloseSession terminalizes the idle session; the follow loop must
	// observe closed and exit 0 instead of calling SessionFinish again.
	closed, err := public.hub.CloseSession(context.Background(), connect.NewRequest(&hubv1.CloseSessionRequest{
		WorkspaceId:    f.boot.WorkspaceID,
		SessionId:      sessionID,
		IdempotencyKey: "real-e2e-follow-close-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("public CloseSession: %v", err)
	}
	if !closed.Msg.GetTransitioned() || closed.Msg.GetStatus() != hubv1.SessionStatus_SESSION_STATUS_COMPLETED {
		t.Fatalf("close = %+v, want completed", closed.Msg)
	}
	if err := node.wait(60 * time.Second); err != nil {
		t.Fatalf("follow node did not exit cleanly after close: %v\n%s", err, f.h.logTail(node.name))
	}

	final := f.h.readSessionState(sessionID, f.worktree)
	if final.status != "completed" {
		t.Fatalf("session status = %s, want completed", final.status)
	}
	if final.leaseSessionID != nil || final.leaseExpiresAt != nil {
		t.Fatalf("worktree lease still held after close: session=%v expires=%v", final.leaseSessionID, final.leaseExpiresAt)
	}
	if final.assistantCount != 3 || final.messageCount != 6 {
		t.Fatalf("close changed transcript: messages=%d assistants=%d", final.messageCount, final.assistantCount)
	}

	var active *uuid.UUID
	if err := f.h.adminPool.QueryRow(context.Background(),
		`SELECT active_session_id FROM tasks WHERE id = $1`, taskID).Scan(&active); err != nil {
		t.Fatalf("read task claim: %v", err)
	}
	if active != nil {
		t.Fatalf("task active_session_id = %s after close, want NULL", *active)
	}
	var completedEvents int
	if err := f.h.adminPool.QueryRow(context.Background(),
		`SELECT count(*)::int FROM task_events WHERE task_id = $1 AND event_type = 'session_completed'`, taskID,
	).Scan(&completedEvents); err != nil {
		t.Fatalf("count session_completed events: %v", err)
	}
	if completedEvents != 1 {
		t.Fatalf("session_completed events = %d, want 1", completedEvents)
	}
	if !strings.Contains(f.h.logTail(node.name), "session closed") {
		t.Fatalf("follow log does not record the closed session:\n%s", f.h.logTail(node.name))
	}
	if f.stub.Count(stubKindImage) != 1 {
		t.Fatalf("image requests = %d, want exactly 1", f.stub.Count(stubKindImage))
	}
}

// appendFollowUp appends one public follow-up and asserts the Hub queued it.
func appendFollowUp(t *testing.T, client hubv1connect.HubControlServiceClient, f *e2eFixture, sessionID, key string, blocks []*hubv1.MessageBlockInput) string {
	t.Helper()
	resp, err := client.AppendUserMessage(context.Background(), connect.NewRequest(&hubv1.AppendUserMessageRequest{
		WorkspaceId:    f.boot.WorkspaceID,
		SessionId:      sessionID,
		IdempotencyKey: key,
		Blocks:         blocks,
	}))
	if err != nil {
		t.Fatalf("public AppendUserMessage: %v", err)
	}
	if resp.Msg.GetDeduplicated() || resp.Msg.GetMessageId() == "" {
		t.Fatalf("append = %+v", resp.Msg)
	}
	if resp.Msg.GetStatus() != hubv1.SessionStatus_SESSION_STATUS_WAITING_INPUT {
		t.Fatalf("append status = %s, want waiting_input", resp.Msg.GetStatus())
	}
	if resp.Msg.GetPendingTurnAt() == nil {
		t.Fatal("append did not queue a pending turn")
	}
	return resp.Msg.GetMessageId()
}

// waitForAssistantCount waits until the session has at least want assistant
// messages and is idle again, so the assertions see a completed turn.
func waitForAssistantCount(t *testing.T, f *e2eFixture, sessionID string, want int) {
	t.Helper()
	waitFor(t, 2*time.Minute, 100*time.Millisecond, "follow-mode assistant reply", func() (bool, error) {
		state := f.h.readSessionState(sessionID, f.worktree)
		return state.assistantCount >= want && state.status == "waiting_input" && state.leaseSessionID == nil, nil
	})
}

func assertWaitingInput(t *testing.T, state sessionState) {
	t.Helper()
	if state.status != "waiting_input" {
		t.Fatalf("session status = %s, want waiting_input", state.status)
	}
	if state.leaseSessionID != nil || state.leaseExpiresAt != nil {
		t.Fatalf("idle session still holds a lease: session=%v expires=%v", state.leaseSessionID, state.leaseExpiresAt)
	}
}

func assertNoPendingTurn(t *testing.T, f *e2eFixture, sessionID string) {
	t.Helper()
	var pending *time.Time
	if err := f.h.adminPool.QueryRow(context.Background(),
		`SELECT pending_turn_at FROM sessions WHERE id = $1`, sessionID).Scan(&pending); err != nil {
		t.Fatalf("read pending_turn_at: %v", err)
	}
	if pending != nil {
		t.Fatalf("rejected append left pending_turn_at = %s", *pending)
	}
}

func assertRoles(t *testing.T, messages []*hubv1.SessionMessage, want []hubv1.MessageRole) {
	t.Helper()
	if len(messages) != len(want) {
		t.Fatalf("message count = %d, want %d: %s", len(messages), len(want), messageSummary(messages))
	}
	for i, role := range want {
		if got := messages[i].GetRole(); got != role {
			t.Fatalf("message[%d] role = %s, want %s: %s", i, got, role, messageSummary(messages))
		}
	}
}

func messageText(message *hubv1.SessionMessage) string {
	for _, block := range message.GetBlocks() {
		if block.GetBlockType() == hubv1.BlockType_BLOCK_TYPE_TEXT {
			return block.GetContent()
		}
	}
	return ""
}

func findMessage(t *testing.T, messages []*hubv1.SessionMessage, id string) *hubv1.SessionMessage {
	t.Helper()
	for _, message := range messages {
		if message.GetId() == id {
			return message
		}
	}
	t.Fatalf("message %s missing from ListMessages: %s", id, messageSummary(messages))
	return nil
}

func messageSummary(messages []*hubv1.SessionMessage) string {
	parts := make([]string, 0, len(messages))
	for _, message := range messages {
		parts = append(parts, message.GetId()+":"+message.GetRole().String())
	}
	return "[" + strings.Join(parts, " ") + "]"
}

// seedForeignAttachment inserts a verified attachment owned by another
// workspace so AppendUserMessage's cross-workspace lookup is exercised.
func seedForeignAttachment(t *testing.T, f *e2eFixture, workspaceID uuid.UUID, sessionID string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	attachmentID := uuid.New()
	if _, err := f.h.adminPool.Exec(ctx, `
		INSERT INTO attachments (
			id, workspace_id, session_id, kind, filename, mime_type, size_bytes, sha256,
			storage_backend, storage_uri, upload_status, verified_at
		) VALUES ($1, $2, $3, 'user_upload', 'foreign.png', 'image/png', 16, $4,
			'local', $5, 'verified', now())`,
		attachmentID, workspaceID, sessionID, strings.Repeat("a", 64), "e2e/foreign-"+attachmentID.String(),
	); err != nil {
		t.Fatalf("seed foreign attachment: %v", err)
	}
	return attachmentID.String()
}
