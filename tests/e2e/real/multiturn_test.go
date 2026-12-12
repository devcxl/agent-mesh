package real_e2e

import (
	"context"
	"fmt"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
)

// testMultiTurnSession proves the public append/close contract and the internal
// node turn-end/wait contract over the real Hub process and PostgreSQL, without
// starting a node. The full follow-mode node loop lives in the node lane.
func testMultiTurnSession(t *testing.T, f *e2eFixture) {
	ctx := context.Background()
	taskID, sessionID := f.newSession(t, "Multi-turn real E2E task", "append follow-up over the public plane")

	// Park the freshly created session as an idle interactive session. The
	// session_execution_claim from StartTaskSession left a deadline but no lease.
	if err := f.h.setSessionWaitingInput(sessionID); err != nil {
		t.Fatalf("park session as waiting_input: %v", err)
	}

	// Upload a small verified PNG exactly like a Web client would, then append a
	// text + attachment follow-up over the public listener.
	pngData := fixturePayload("\x89PNG\r\n\x1a\nmulti-turn", 64, 0x55)
	att := f.uploadAndConfirm(t, sessionID, "follow-up.png", "image/png", pngData,
		hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD)

	public := newClients(f.publicURL, f.ownerCfg.AccessToken, f.boot.WorkspaceID)
	appendKey := "real-e2e-append-" + uuid.NewString()
	appended, err := public.hub.AppendUserMessage(ctx, connect.NewRequest(&hubv1.AppendUserMessageRequest{
		WorkspaceId:    f.boot.WorkspaceID,
		SessionId:      sessionID,
		IdempotencyKey: appendKey,
		Blocks: []*hubv1.MessageBlockInput{
			{BlockType: hubv1.BlockType_BLOCK_TYPE_TEXT, Content: "please continue"},
			{BlockType: hubv1.BlockType_BLOCK_TYPE_ATTACHMENT, AttachmentId: att.GetId()},
		},
	}))
	if err != nil {
		t.Fatalf("public AppendUserMessage: %v", err)
	}
	if appended.Msg.GetDeduplicated() || appended.Msg.GetMessageId() == "" {
		t.Fatalf("append = %+v", appended.Msg)
	}
	if appended.Msg.GetStatus() != hubv1.SessionStatus_SESSION_STATUS_WAITING_INPUT {
		t.Fatalf("append status = %s, want waiting_input", appended.Msg.GetStatus())
	}
	if appended.Msg.GetPendingTurnAt() == nil {
		t.Fatal("append did not queue a pending turn")
	}
	messageID := appended.Msg.GetMessageId()

	replayed, err := public.hub.AppendUserMessage(ctx, connect.NewRequest(&hubv1.AppendUserMessageRequest{
		WorkspaceId:    f.boot.WorkspaceID,
		SessionId:      sessionID,
		IdempotencyKey: appendKey,
		Blocks: []*hubv1.MessageBlockInput{
			{BlockType: hubv1.BlockType_BLOCK_TYPE_TEXT, Content: "please continue"},
			{BlockType: hubv1.BlockType_BLOCK_TYPE_ATTACHMENT, AttachmentId: att.GetId()},
		},
	}))
	if err != nil {
		t.Fatalf("replayed public append: %v", err)
	}
	if !replayed.Msg.GetDeduplicated() || replayed.Msg.GetMessageId() != messageID {
		t.Fatalf("replay = %+v, want deduplicated same message", replayed.Msg)
	}

	// The internal node plane sees the queued turn.
	node := newClients(f.hubURL, f.device.SessionToken, f.boot.WorkspaceID)
	ready, err := node.hub.WaitForTurn(ctx, connect.NewRequest(&hubv1.WaitForTurnRequest{
		SessionId:      sessionID,
		TimeoutSeconds: 5,
	}))
	if err != nil {
		t.Fatalf("internal WaitForTurn: %v", err)
	}
	if !ready.Msg.GetReady() || ready.Msg.GetHeadMessageId() != messageID {
		t.Fatalf("wait = %+v, want ready head %s", ready.Msg, messageID)
	}

	// A node acquires the next epoch, then ends the turn without a terminal
	// transition; the session must stay alive.
	acquired, err := node.hub.AcquireWorktreeLease(ctx, connect.NewRequest(&hubv1.AcquireWorktreeLeaseRequest{
		WorktreeId:              f.worktree,
		SessionId:               sessionID,
		LeaseSeconds:            60,
		ExecutionTimeoutSeconds: 120,
		IdempotencyKey:          "real-e2e-mt-acquire-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("internal AcquireWorktreeLease: %v", err)
	}
	if !acquired.Msg.GetAcquired() {
		t.Fatalf("acquire = %+v", acquired.Msg)
	}
	ended, err := node.hub.SessionTurnEnd(ctx, connect.NewRequest(&hubv1.SessionTurnEndRequest{
		SessionId:            sessionID,
		ExpectedFencingToken: acquired.Msg.GetFencingToken(),
		TurnMessageId:        messageID,
		IdempotencyKey:       "real-e2e-mt-end-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("internal SessionTurnEnd: %v", err)
	}
	if !ended.Msg.GetTransitioned() || ended.Msg.GetStatus() != hubv1.SessionStatus_SESSION_STATUS_WAITING_INPUT {
		t.Fatalf("turn end = %+v, want waiting_input", ended.Msg)
	}

	// The public plane must reject the node-only RPC.
	if _, err := public.hub.WaitForTurn(ctx, connect.NewRequest(&hubv1.WaitForTurnRequest{
		SessionId:      sessionID,
		TimeoutSeconds: 1,
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("public WaitForTurn code = %v, want permission_denied", connect.CodeOf(err))
	}

	// The transcript the client reads is user-owned and carries the enrichment.
	messages := listMessages(t, f.clients.hub, sessionID)
	var followUp *hubv1.SessionMessage
	for _, m := range messages {
		if m.GetId() == messageID {
			followUp = m
		}
	}
	if followUp == nil {
		t.Fatalf("follow-up message %s missing from ListMessages", messageID)
	}
	if followUp.GetRole() != hubv1.MessageRole_MESSAGE_ROLE_USER || followUp.GetStatus() != hubv1.MessageStatus_MESSAGE_STATUS_COMPLETED {
		t.Fatalf("follow-up = role %s status %s", followUp.GetRole(), followUp.GetStatus())
	}
	if len(followUp.GetBlocks()) != 2 {
		t.Fatalf("follow-up blocks = %d, want 2", len(followUp.GetBlocks()))
	}
	attachmentBlock := followUp.GetBlocks()[1]
	if attachmentBlock.GetAttachmentId() != att.GetId() {
		t.Fatalf("attachment block id = %q, want %q", attachmentBlock.GetAttachmentId(), att.GetId())
	}

	// A user closes the session terminally from the public plane.
	closed, err := public.hub.CloseSession(ctx, connect.NewRequest(&hubv1.CloseSessionRequest{
		WorkspaceId:    f.boot.WorkspaceID,
		SessionId:      sessionID,
		IdempotencyKey: "real-e2e-mt-close-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("public CloseSession: %v", err)
	}
	if !closed.Msg.GetTransitioned() || closed.Msg.GetStatus() != hubv1.SessionStatus_SESSION_STATUS_COMPLETED {
		t.Fatalf("close = %+v, want completed", closed.Msg)
	}

	after, err := node.hub.WaitForTurn(ctx, connect.NewRequest(&hubv1.WaitForTurnRequest{
		SessionId:      sessionID,
		TimeoutSeconds: 2,
	}))
	if err != nil {
		t.Fatalf("WaitForTurn after close: %v", err)
	}
	if !after.Msg.GetClosed() || after.Msg.GetStatus() != hubv1.SessionStatus_SESSION_STATUS_COMPLETED {
		t.Fatalf("wait after close = %+v, want closed completed", after.Msg)
	}

	// The task claim was released by the close path.
	var active *uuid.UUID
	if err := f.h.adminPool.QueryRow(ctx, `SELECT active_session_id FROM tasks WHERE id = $1`, taskID).Scan(&active); err != nil {
		t.Fatalf("read task claim: %v", err)
	}
	if active != nil {
		t.Fatalf("task active_session_id = %s after close, want NULL", *active)
	}

	// The one-shot flow is unchanged: a node cannot restart the closed session.
	if err := f.h.setSessionWaitingInput(sessionID); err == nil {
		t.Fatal("terminal session was reopened by the fixture helper; the guard should reject it")
	}
}

// setSessionWaitingInput parks a freshly claimed session as an idle interactive
// session for the multi-turn API test. It fails when the session is terminal,
// because the UPDATE matches only active rows.
func (h *harness) setSessionWaitingInput(sessionID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	id, err := uuid.Parse(sessionID)
	if err != nil {
		return err
	}
	return db.WithSystemTx(ctx, h.adminPool, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE sessions
			SET status = 'waiting_input',
			    execution_started_at = NULL,
			    execution_deadline_at = NULL,
			    execution_fencing_token = NULL,
			    pending_turn_at = NULL,
			    lease_owner_id = NULL
			WHERE id = $1 AND status = 'active'`,
			id,
		)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return fmt.Errorf("session %s is not an active session", sessionID)
		}
		return nil
	})
}
