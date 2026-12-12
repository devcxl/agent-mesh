package gateway

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

func appendTextBlock(text string) *hubv1.MessageBlockInput {
	return &hubv1.MessageBlockInput{
		BlockType: hubv1.BlockType_BLOCK_TYPE_TEXT,
		Content:   text,
	}
}

func appendAttachmentBlock(id uuid.UUID) *hubv1.MessageBlockInput {
	return &hubv1.MessageBlockInput{
		BlockType:    hubv1.BlockType_BLOCK_TYPE_ATTACHMENT,
		AttachmentId: id.String(),
	}
}

func appendRequest(workspace, session, key string, blocks ...*hubv1.MessageBlockInput) *connect.Request[hubv1.AppendUserMessageRequest] {
	return connect.NewRequest(&hubv1.AppendUserMessageRequest{
		WorkspaceId:    workspace,
		SessionId:      session,
		IdempotencyKey: key,
		Blocks:         blocks,
	})
}

// TestAppendUserMessageIntegration covers the happy path, idempotent replay,
// head/pending bookkeeping, attachment enrichment, role-bearing broadcast and
// the ListSessions waiting_input filter.
func TestAppendUserMessageIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedMultiTurnFixture(t, sysPool)
	ctx := context.Background()

	scope := db.Scope{UserID: &f.userID, DeviceID: &f.deviceID, WorkspaceID: &f.workspace}
	client, srv := startMultiTurnServer(t, appPool, scope, nil)

	sub, err := srv.Broker().Subscribe(protocol.SessionTopic(f.waitingSession.String()), "")
	if err != nil {
		t.Fatalf("subscribe session topic: %v", err)
	}
	defer sub.Close()

	key := "append-" + uuid.NewString()
	resp, err := client.AppendUserMessage(ctx, appendRequest(
		f.workspace.String(), f.waitingSession.String(), key,
		appendTextBlock("please continue"),
		appendAttachmentBlock(f.attachments[attachVerifiedPNG]),
	))
	if err != nil {
		t.Fatalf("AppendUserMessage: %v", err)
	}
	msg := resp.Msg
	if msg.GetDeduplicated() {
		t.Fatal("first append must not be deduplicated")
	}
	if msg.GetMessageId() == "" || msg.GetMessageId() != msg.GetHeadMessageId() {
		t.Fatalf("message_id/head = %q/%q, want same non-empty id", msg.GetMessageId(), msg.GetHeadMessageId())
	}
	if msg.GetStatus() != hubv1.SessionStatus_SESSION_STATUS_WAITING_INPUT {
		t.Fatalf("status = %s, want waiting_input", msg.GetStatus())
	}
	if msg.GetPendingTurnAt() == nil || msg.GetPersistedAt() == nil {
		t.Fatalf("pending_turn_at/persisted_at missing: %+v", msg)
	}
	messageID := uuid.MustParse(msg.GetMessageId())

	var (
		role, status string
		parentID     *uuid.UUID
		headID       *uuid.UUID
		pendingAt    *time.Time
	)
	if err := sysPool.QueryRow(ctx, `
		SELECT role, status, parent_id FROM messages WHERE id = $1`, messageID,
	).Scan(&role, &status, &parentID); err != nil {
		t.Fatalf("read appended message: %v", err)
	}
	if role != "user" || status != "completed" {
		t.Fatalf("message role/status = %s/%s, want user/completed", role, status)
	}
	if parentID == nil || *parentID != f.headMessage {
		t.Fatalf("message parent = %v, want current head %s", parentID, f.headMessage)
	}
	if err := sysPool.QueryRow(ctx, `
		SELECT head_message_id, pending_turn_at FROM sessions WHERE id = $1`, f.waitingSession,
	).Scan(&headID, &pendingAt); err != nil {
		t.Fatalf("read session head: %v", err)
	}
	if headID == nil || *headID != messageID {
		t.Fatalf("session head = %v, want %s", headID, messageID)
	}
	if pendingAt == nil {
		t.Fatal("pending_turn_at was not set")
	}

	type blockRow struct {
		seqIndex     int32
		blockType    string
		content      string
		payload      []byte
		attachmentID *uuid.UUID
	}
	rows, err := sysPool.Query(ctx, `
		SELECT seq_index, block_type, COALESCE(content, ''), payload, attachment_id
		FROM message_blocks WHERE message_id = $1 ORDER BY seq_index`, messageID)
	if err != nil {
		t.Fatalf("read blocks: %v", err)
	}
	var blocks []blockRow
	for rows.Next() {
		var b blockRow
		if err := rows.Scan(&b.seqIndex, &b.blockType, &b.content, &b.payload, &b.attachmentID); err != nil {
			t.Fatalf("scan block: %v", err)
		}
		blocks = append(blocks, b)
	}
	rows.Close()
	if len(blocks) != 2 {
		t.Fatalf("block count = %d, want 2", len(blocks))
	}
	if blocks[0].blockType != "text" || blocks[0].content != "please continue" {
		t.Fatalf("text block = %+v", blocks[0])
	}
	if blocks[1].blockType != "attachment" || blocks[1].attachmentID == nil ||
		*blocks[1].attachmentID != f.attachments[attachVerifiedPNG] {
		t.Fatalf("attachment block = %+v", blocks[1])
	}
	var payload map[string]any
	if err := json.Unmarshal(blocks[1].payload, &payload); err != nil {
		t.Fatalf("attachment payload: %v", err)
	}
	if payload["mime_type"] != "image/png" || payload["size_bytes"].(float64) != 1024 {
		t.Fatalf("attachment payload metadata = %v", payload)
	}
	if !strings.HasSuffix(blocks[1].content, ".bin") {
		t.Fatalf("attachment content = %q, want filename", blocks[1].content)
	}

	// The broadcast must carry the user role so clients do not default the
	// message to the assistant side.
	sawDelta := false
	deadline := time.After(2 * time.Second)
	for !sawDelta {
		select {
		case brokerMsg := <-sub.C:
			delta := brokerMsg.SessionEvent.GetBlockDelta()
			if delta == nil || delta.GetMessageId() != messageID.String() {
				continue
			}
			if delta.GetRole() != hubv1.MessageRole_MESSAGE_ROLE_USER {
				t.Fatalf("delta role = %s, want user", delta.GetRole())
			}
			if !strings.Contains(string(brokerMsg.Event.Payload), `"role":"MESSAGE_ROLE_USER"`) {
				t.Fatalf("SSE payload lost the role: %s", brokerMsg.Event.Payload)
			}
			sawDelta = true
		case <-deadline:
			t.Fatal("timed out waiting for a block_delta broadcast")
		}
	}

	// Replaying the same key returns the same message and never appends twice.
	var beforeCount int
	if err := sysPool.QueryRow(ctx, `SELECT count(*)::int FROM messages WHERE session_id = $1`, f.waitingSession).Scan(&beforeCount); err != nil {
		t.Fatalf("count messages: %v", err)
	}
	replay, err := client.AppendUserMessage(ctx, appendRequest(
		f.workspace.String(), f.waitingSession.String(), key,
		appendTextBlock("please continue"),
		appendAttachmentBlock(f.attachments[attachVerifiedPNG]),
	))
	if err != nil {
		t.Fatalf("replayed append: %v", err)
	}
	if !replay.Msg.GetDeduplicated() || replay.Msg.GetMessageId() != msg.GetMessageId() {
		t.Fatalf("replay = %+v, want deduplicated same message", replay.Msg)
	}
	var afterCount int
	if err := sysPool.QueryRow(ctx, `SELECT count(*)::int FROM messages WHERE session_id = $1`, f.waitingSession).Scan(&afterCount); err != nil {
		t.Fatalf("count messages after replay: %v", err)
	}
	if afterCount != beforeCount {
		t.Fatalf("replay appended a message: before=%d after=%d", beforeCount, afterCount)
	}

	// Only one follow-up may be pending at a time.
	_, err = client.AppendUserMessage(ctx, appendRequest(
		f.workspace.String(), f.waitingSession.String(), "append-second-"+uuid.NewString(),
		appendTextBlock("second follow-up"),
	))
	if got := connect.CodeOf(err); got != connect.CodeFailedPrecondition {
		t.Fatalf("second pending append code = %v, want failed_precondition", got)
	}

	// ListSessions must expose the new status filter.
	list, err := client.ListSessions(ctx, connect.NewRequest(&hubv1.ListSessionsRequest{
		WorkspaceId: f.workspace.String(),
		Status:      hubv1.SessionStatus_SESSION_STATUS_WAITING_INPUT,
		Limit:       50,
	}))
	if err != nil {
		t.Fatalf("ListSessions(waiting_input): %v", err)
	}
	found := false
	for _, s := range list.Msg.GetSessions() {
		if s.GetId() == f.waitingSession.String() {
			found = true
		}
		if s.GetStatus() != hubv1.SessionStatus_SESSION_STATUS_WAITING_INPUT {
			t.Fatalf("filter returned %s session %s", s.GetStatus(), s.GetId())
		}
	}
	if !found {
		t.Fatalf("waiting_input filter did not return %s (%d rows)", f.waitingSession, len(list.Msg.GetSessions()))
	}
}

// TestAppendUserMessageRejectionsIntegration pins the status/tenant/attachment
// gates. Each case gets a fresh idle session so ordering cannot matter.
func TestAppendUserMessageRejectionsIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedMultiTurnFixture(t, sysPool)
	ctx := context.Background()

	scope := db.Scope{UserID: &f.userID, DeviceID: &f.deviceID, WorkspaceID: &f.workspace}
	client, _ := startMultiTurnServer(t, appPool, scope, nil)

	cases := []struct {
		name    string
		session uuid.UUID
		blocks  []*hubv1.MessageBlockInput
		key     string
		want    connect.Code
	}{
		{"terminal_session", f.completedSession, []*hubv1.MessageBlockInput{appendTextBlock("hi")}, "", connect.CodeFailedPrecondition},
		{"active_session", f.activeSession, []*hubv1.MessageBlockInput{appendTextBlock("hi")}, "", connect.CodeFailedPrecondition},
		{"waiting_approval_session", f.approvalSession, []*hubv1.MessageBlockInput{appendTextBlock("hi")}, "", connect.CodeFailedPrecondition},
		{"queued_session", f.queuedSession, []*hubv1.MessageBlockInput{appendTextBlock("hi")}, "", connect.CodeFailedPrecondition},
		{"budget_exhausted", f.brokeSession, []*hubv1.MessageBlockInput{appendTextBlock("hi")}, "", connect.CodeResourceExhausted},
		{"pending_already", f.pendingSession, []*hubv1.MessageBlockInput{appendTextBlock("hi")}, "", connect.CodeFailedPrecondition},
		{"empty_blocks", f.waitingSession, nil, "", connect.CodeInvalidArgument},
		{"missing_idempotency", f.waitingSession, []*hubv1.MessageBlockInput{appendTextBlock("hi")}, "", connect.CodeInvalidArgument},
		{"blank_text", f.waitingSession, []*hubv1.MessageBlockInput{appendTextBlock("   ")}, "", connect.CodeInvalidArgument},
		{"tool_use_block", f.waitingSession, []*hubv1.MessageBlockInput{{BlockType: hubv1.BlockType_BLOCK_TYPE_TOOL_USE, Content: "x"}}, "", connect.CodeInvalidArgument},
		{"attachment_missing_id", f.waitingSession, []*hubv1.MessageBlockInput{{BlockType: hubv1.BlockType_BLOCK_TYPE_ATTACHMENT}}, "", connect.CodeInvalidArgument},
		{"attachment_pending", f.waitingSession, []*hubv1.MessageBlockInput{appendAttachmentBlock(f.attachments[attachPending])}, "", connect.CodeFailedPrecondition},
		{"attachment_deleted", f.waitingSession, []*hubv1.MessageBlockInput{appendAttachmentBlock(f.attachments[attachDeleted])}, "", connect.CodeFailedPrecondition},
		{"attachment_mime", f.waitingSession, []*hubv1.MessageBlockInput{appendAttachmentBlock(f.attachments[attachBadMIME])}, "", connect.CodeInvalidArgument},
		{"attachment_oversized", f.waitingSession, []*hubv1.MessageBlockInput{appendAttachmentBlock(f.attachments[attachOversized])}, "", connect.CodeResourceExhausted},
		{"attachment_cross_workspace", f.waitingSession, []*hubv1.MessageBlockInput{appendAttachmentBlock(f.attachments[attachCrossWS])}, "", connect.CodeNotFound},
		{"attachment_unknown", f.waitingSession, []*hubv1.MessageBlockInput{appendAttachmentBlock(uuid.Must(uuid.NewV7()))}, "", connect.CodeNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key := tc.key
			if key == "" && tc.name != "missing_idempotency" {
				key = "reject-" + uuid.NewString()
			}
			req := connect.NewRequest(&hubv1.AppendUserMessageRequest{
				WorkspaceId:    f.workspace.String(),
				SessionId:      tc.session.String(),
				IdempotencyKey: key,
				Blocks:         tc.blocks,
			})
			_, err := client.AppendUserMessage(ctx, req)
			if got := connect.CodeOf(err); got != tc.want {
				t.Fatalf("code = %v (%v), want %v", got, err, tc.want)
			}
		})
	}

	t.Run("too_many_blocks", func(t *testing.T) {
		blocks := make([]*hubv1.MessageBlockInput, 0, maxAppendBlocks+1)
		for i := 0; i <= maxAppendBlocks; i++ {
			blocks = append(blocks, appendTextBlock("block"))
		}
		_, err := client.AppendUserMessage(ctx, appendRequest(
			f.workspace.String(), f.waitingSession.String(), "too-many-"+uuid.NewString(), blocks...))
		if got := connect.CodeOf(err); got != connect.CodeInvalidArgument {
			t.Fatalf("code = %v, want invalid_argument", got)
		}
	})

	t.Run("cross_workspace_session", func(t *testing.T) {
		otherScope := db.Scope{UserID: &f.otherUser, WorkspaceID: &f.otherWS}
		otherClient, _ := startMultiTurnServer(t, appPool, otherScope, nil)
		_, err := otherClient.AppendUserMessage(ctx, appendRequest(
			f.otherWS.String(), f.waitingSession.String(), "cross-"+uuid.NewString(), appendTextBlock("hi")))
		if got := connect.CodeOf(err); got != connect.CodeNotFound {
			t.Fatalf("code = %v, want not_found", got)
		}
	})

	// A plain workspace writer (no device actor) may append: the public plane is
	// for Web/Desktop, not just nodes.
	t.Run("workspace_writer_without_device", func(t *testing.T) {
		idle := f.newWaitingSession(t, sysPool, "waiting_input")
		writerScope := db.Scope{UserID: &f.userID, WorkspaceID: &f.workspace}
		writerClient, _ := startMultiTurnServer(t, appPool, writerScope, nil)
		resp, err := writerClient.AppendUserMessage(ctx, appendRequest(
			f.workspace.String(), idle.String(), "writer-"+uuid.NewString(), appendTextBlock("from web")))
		if err != nil {
			t.Fatalf("workspace writer append: %v", err)
		}
		if resp.Msg.GetMessageId() == "" {
			t.Fatal("workspace writer append returned no message id")
		}
	})
}

// TestAppendUserMessageAttachmentCapsIntegration proves the 40 MiB turn cap: two
// 19 MiB verified PNGs pass the per-attachment cap but not the total cap.
func TestAppendUserMessageAttachmentCapsIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedMultiTurnFixture(t, sysPool)
	ctx := context.Background()

	bigOne := uuid.Must(uuid.NewV7())
	bigTwo := uuid.Must(uuid.NewV7())
	bigThree := uuid.Must(uuid.NewV7())
	if _, err := sysPool.Exec(ctx, `
		INSERT INTO attachments (
			id, workspace_id, kind, filename, mime_type, size_bytes, sha256,
			storage_backend, storage_uri, upload_status, verified_at
		) VALUES
			($1, $4, 'user_upload', 'one.png', 'image/png', $5, repeat('a', 64), 'local', '/objects/one', 'verified', now()),
			($2, $4, 'user_upload', 'two.png', 'image/png', $5, repeat('b', 64), 'local', '/objects/two', 'verified', now()),
			($3, $4, 'user_upload', 'three.png', 'image/png', $5, repeat('c', 64), 'local', '/objects/three', 'verified', now())`,
		bigOne, bigTwo, bigThree, f.workspace, 15*1024*1024,
	); err != nil {
		t.Fatalf("seed large attachments: %v", err)
	}

	scope := db.Scope{UserID: &f.userID, DeviceID: &f.deviceID, WorkspaceID: &f.workspace}
	client, _ := startMultiTurnServer(t, appPool, scope, nil)
	_, err := client.AppendUserMessage(ctx, appendRequest(
		f.workspace.String(), f.waitingSession.String(), "caps-"+uuid.NewString(),
		appendAttachmentBlock(bigOne),
		appendAttachmentBlock(bigTwo),
		appendAttachmentBlock(bigThree),
	))
	if got := connect.CodeOf(err); got != connect.CodeResourceExhausted {
		t.Fatalf("code = %v (%v), want resource_exhausted", got, err)
	}
}
