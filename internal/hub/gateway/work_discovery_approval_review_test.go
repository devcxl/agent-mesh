package gateway

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
)

func seedDanglingApproval(t *testing.T, sysPool *pgxpool.Pool, f *workDiscoveryFixture, sessionID uuid.UUID) (batchID, msgID uuid.UUID) {
	t.Helper()
	batchID = uuid.New()
	blockID := uuid.New()
	msgID = uuid.New()
	ctx := context.Background()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO messages (id, session_id, workspace_id, role, status)
			VALUES ($1, $2, $3, 'assistant', 'completed')`,
			msgID, sessionID, f.workspace); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE sessions SET head_message_id = $2, execution_fencing_token = 4 WHERE id = $1`,
			sessionID, msgID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO message_blocks (
				id, message_id, session_id, workspace_id, seq_index, block_type, tool_call_id,
				payload
			) VALUES ($1, $2, $3, $4, 0, 'tool_use', 'call_1',
			          '{"tool_name":"write_file","arguments":{"path":"x"}}')`,
			blockID, msgID, sessionID, f.workspace); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO tool_approvals (
				id, workspace_id, session_id, message_block_id, tool_name,
				arguments_snapshot, status, approval_batch_id, expected_fencing_token, expires_at
			) VALUES ($1, $2, $3, $4, 'write_file', '{"path":"x"}', 'pending', $5, 3, now() + interval '15 minutes')`,
			uuid.New(), f.workspace, sessionID, blockID, batchID)
		return err
	}); err != nil {
		t.Fatalf("seed dangling approval: %v", err)
	}
	return batchID, msgID
}

func TestWaitForWorkApprovalWaiterHeartbeatAndExclusions(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedWorkDiscoveryFixture(t, sysPool)
	ctx := context.Background()

	approvalSession, _ := wdSession(t, sysPool, f, wdSessionOpts{
		status:     "waiting_approval",
		deviceID:   &f.devExec,
		worktreeID: &f.wtExec,
	})
	batchID, _ := seedDanglingApproval(t, sysPool, f, approvalSession)
	// Another session's pending turn must still be discoverable while the
	// approval waiter is live and excluded.
	otherSession, _ := wdSession(t, sysPool, f, wdSessionOpts{
		status:     "waiting_input",
		deviceID:   &f.devExec,
		worktreeID: &f.wtExec,
		pending:    true,
	})
	client := startHubControlClient(t, appPool, wdScope(f, f.devExec))

	// A healthy waiter refreshes the short-TTL durable waiter lease.
	if _, err := client.SessionHeartbeat(ctx, connect.NewRequest(&hubv1.SessionHeartbeatRequest{
		SessionId:       approvalSession.String(),
		ApprovalBatchId: batchID.String(),
	})); err != nil {
		t.Fatalf("SessionHeartbeat waiter: %v", err)
	}
	var waiterLive bool
	if err := sysPool.QueryRow(ctx, `
		SELECT exists(SELECT 1 FROM approval_waiters
		              WHERE session_id = $1 AND expires_at > clock_timestamp())`,
		approvalSession).Scan(&waiterLive); err != nil {
		t.Fatalf("check waiter row: %v", err)
	}
	if !waiterLive {
		t.Fatal("SessionHeartbeat did not upsert a live approval_waiter row")
	}

	// limit=16 with MaxSessions>1: the live waiter is excluded but the other
	// pending session still proceeds (no starvation).
	resp, err := client.WaitForWork(ctx, connect.NewRequest(&hubv1.WaitForWorkRequest{
		TimeoutSeconds: 1,
		Limit:          16,
	}))
	if err != nil {
		t.Fatalf("WaitForWork while live waiter: %v", err)
	}
	if len(resp.Msg.GetWork()) != 1 || resp.Msg.GetWork()[0].GetSessionId() != otherSession.String() {
		t.Fatalf("work while waiter live = %+v, want only pending session %s", resp.Msg.GetWork(), otherSession)
	}

	// Local active-session exclusion still prevents repeatedly returning an
	// orphaned approval session even without a waiter row.
	wdExec(t, sysPool, `UPDATE approval_waiters SET expires_at = clock_timestamp() - interval '1 second' WHERE session_id = $1`, approvalSession)
	// Exclude both the other session and verify the approval resume itself can
	// be returned when the waiter lease has lapsed (orphan recovery).
	resp, err = client.WaitForWork(ctx, connect.NewRequest(&hubv1.WaitForWorkRequest{
		TimeoutSeconds:    1,
		Limit:             1,
		ExcludeSessionIds: []string{otherSession.String()},
	}))
	if err != nil {
		t.Fatalf("WaitForWork after waiter expiry: %v", err)
	}
	if len(resp.Msg.GetWork()) != 1 || resp.Msg.GetWork()[0].GetSessionId() != approvalSession.String() ||
		resp.Msg.GetWork()[0].GetKind() != hubv1.WorkKind_WORK_KIND_APPROVAL_RESUME {
		t.Fatalf("work after waiter expiry = %+v, want APPROVAL_RESUME %s", resp.Msg.GetWork(), approvalSession)
	}
	// The same awaiting session is not repeatedly returned when its local
	// owner explicitly excludes it.
	resp, err = client.WaitForWork(ctx, connect.NewRequest(&hubv1.WaitForWorkRequest{
		TimeoutSeconds:    1,
		Limit:             16,
		ExcludeSessionIds: []string{approvalSession.String(), otherSession.String()},
	}))
	if err != nil {
		t.Fatalf("WaitForWork with exclusions: %v", err)
	}
	if len(resp.Msg.GetWork()) != 0 {
		t.Fatalf("excluded sessions returned: %+v", resp.Msg.GetWork())
	}

	// Another session holding the worktree lease also hides the approval pause
	// (the worktree is busy), while its own lease is still alive.
	wdExec(t, sysPool, `UPDATE worktrees SET lease_session_id = $2, lease_device_id = $3,
		lease_expires_at = now() + interval '1 minute' WHERE id = $1`,
		f.wtExec, otherSession, f.devExec)
	resp, err = client.WaitForWork(ctx, connect.NewRequest(&hubv1.WaitForWorkRequest{
		TimeoutSeconds:    1,
		Limit:             16,
		ExcludeSessionIds: []string{otherSession.String()},
	}))
	if err != nil {
		t.Fatalf("WaitForWork with worktree lease conflict: %v", err)
	}
	if len(resp.Msg.GetWork()) != 0 {
		t.Fatalf("approval resume offered while another session holds worktree lease: %+v", resp.Msg.GetWork())
	}
	wdExec(t, sysPool, `UPDATE worktrees SET lease_session_id = NULL, lease_device_id = NULL,
		lease_expires_at = NULL WHERE id = $1`, f.wtExec)
	resp, err = client.WaitForWork(ctx, connect.NewRequest(&hubv1.WaitForWorkRequest{
		TimeoutSeconds:    1,
		Limit:             1,
		ExcludeSessionIds: []string{otherSession.String()},
	}))
	if err != nil || len(resp.Msg.GetWork()) != 1 || resp.Msg.GetWork()[0].GetSessionId() != approvalSession.String() {
		t.Fatalf("approval resume after lease clear = %+v err=%v", resp.Msg.GetWork(), err)
	}
}

func TestWaitForWorkApprovalResumePairsResultByBranchAndMessageIdentity(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedWorkDiscoveryFixture(t, sysPool)
	ctx := context.Background()

	approvalSession, _ := wdSession(t, sysPool, f, wdSessionOpts{
		status:     "waiting_approval",
		deviceID:   &f.devExec,
		worktreeID: &f.wtExec,
	})
	_, headAssistantID := seedDanglingApproval(t, sysPool, f, approvalSession)
	otherAssistantID := uuid.New()
	otherUserID := uuid.New()
	resultMsgID := uuid.New()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		// A forked branch has an assistant message with the same call id and a
		// tool_result paired with that other assistant. It must not satisfy the
		// active head assistant's identical call id.
		if _, err := tx.Exec(ctx, `
			INSERT INTO messages (id, session_id, workspace_id, role, status, parent_id)
			VALUES ($1, $2, $3, 'user', 'completed', NULL)`, otherUserID, approvalSession, f.workspace); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO messages (id, session_id, workspace_id, role, status, parent_id)
			VALUES ($1, $2, $3, 'assistant', 'completed', $4)`, otherAssistantID, approvalSession, f.workspace, otherUserID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO message_blocks (
				id, message_id, session_id, workspace_id, seq_index, block_type, tool_call_id, payload
			) VALUES ($1, $2, $3, $4, 0, 'tool_use', 'call_1', '{"tool_name":"write_file","arguments":{"path":"x"}}')`,
			uuid.New(), otherAssistantID, approvalSession, f.workspace); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO messages (id, session_id, workspace_id, role, status, parent_id)
			VALUES ($1, $2, $3, 'tool', 'completed', $4)`, resultMsgID, approvalSession, f.workspace, otherAssistantID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO message_blocks (
				id, message_id, session_id, workspace_id, seq_index, block_type, tool_call_id
			) VALUES ($1, $2, $3, $4, 0, 'tool_result', 'call_1')`,
			uuid.New(), resultMsgID, approvalSession, f.workspace)
		return err
	}); err != nil {
		t.Fatalf("seed forked branch result: %v", err)
	}
	client := startHubControlClient(t, appPool, wdScope(f, f.devExec))
	work := wdWait(t, client, 1, 1)
	if len(work) != 1 || work[0].GetSessionId() != approvalSession.String() ||
		work[0].GetKind() != hubv1.WorkKind_WORK_KIND_APPROVAL_RESUME ||
		work[0].GetHeadMessageId() != headAssistantID.String() {
		t.Fatalf("forked branch result suppressed active approval resume: %+v (head %s)", work, headAssistantID)
	}

	// Once the active head advances to its own paired result, discovery hides it.
	activeResultID := uuid.New()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO messages (id, session_id, workspace_id, role, status, parent_id)
			VALUES ($1, $2, $3, 'tool', 'completed', $4)`, activeResultID, approvalSession, f.workspace, headAssistantID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO message_blocks (
				id, message_id, session_id, workspace_id, seq_index, block_type, tool_call_id
			) VALUES ($1, $2, $3, $4, 0, 'tool_result', 'call_1')`,
			uuid.New(), activeResultID, approvalSession, f.workspace); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE sessions SET head_message_id = $2 WHERE id = $1`, approvalSession, activeResultID)
		return err
	}); err != nil {
		t.Fatalf("advance active head to paired result: %v", err)
	}
	wdExpectNone(t, client)
}
