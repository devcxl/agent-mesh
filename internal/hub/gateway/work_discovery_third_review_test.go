package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
)

func seedWaiterRow(t *testing.T, sysPool *pgxpool.Pool, f *workDiscoveryFixture, sessionID, batchID uuid.UUID, expires time.Time) {
	t.Helper()
	if err := db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO approval_waiters (session_id, workspace_id, device_id, approval_batch_id, expires_at, updated_at)
			VALUES ($1,$2,$3,$4,$5,now())
			ON CONFLICT (session_id) DO UPDATE
			SET approval_batch_id=EXCLUDED.approval_batch_id, expires_at=EXCLUDED.expires_at, updated_at=now()`,
			sessionID, f.workspace, f.devExec, batchID, expires)
		return err
	}); err != nil {
		t.Fatalf("seed waiter row: %v", err)
	}
}

func TestWaitForWorkReconcileRequiresCurrentDeviceAuthorization(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedWorkDiscoveryFixture(t, sysPool)
	ctx := context.Background()

	approvalSession, _ := wdSession(t, sysPool, f, wdSessionOpts{
		status: "waiting_approval", deviceID: &f.devExec, worktreeID: &f.wtExec,
	})
	batchID, _ := seedDanglingApproval(t, sysPool, f, approvalSession)
	wdExec(t, sysPool, `UPDATE tool_approvals SET status='approved' WHERE session_id=$1`, approvalSession)
	wdExec(t, sysPool, `UPDATE worktrees SET fencing_token=5 WHERE id=$1`, f.wtExec)
	seedWaiterRow(t, sysPool, f, approvalSession, batchID, time.Now().Add(time.Minute))
	client := startHubControlClient(t, appPool, wdScope(f, f.devExec))

	assertUnchanged := func(label string) {
		t.Helper()
		var (
			sessionStatus  string
			approvalStatus string
			waiterCount    int
		)
		if err := sysPool.QueryRow(ctx, `SELECT status FROM sessions WHERE id=$1`, approvalSession).Scan(&sessionStatus); err != nil {
			t.Fatal(err)
		}
		if err := sysPool.QueryRow(ctx, `SELECT status FROM tool_approvals WHERE session_id=$1`, approvalSession).Scan(&approvalStatus); err != nil {
			t.Fatal(err)
		}
		if err := sysPool.QueryRow(ctx, `SELECT count(*) FROM approval_waiters WHERE session_id=$1`, approvalSession).Scan(&waiterCount); err != nil {
			t.Fatal(err)
		}
		if sessionStatus != "waiting_approval" || approvalStatus != "approved" || waiterCount != 1 {
			t.Fatalf("%s: unauthorized reconciliation mutated state: session=%s approval=%s waiters=%d",
				label, sessionStatus, approvalStatus, waiterCount)
		}
	}

	// Revoked device cannot trigger stale reconciliation.
	wdExec(t, sysPool, `UPDATE devices SET status='revoked' WHERE id=$1`, f.devExec)
	if work := wdWait(t, client, 1, 1); len(work) != 0 {
		t.Fatalf("revoked device got work: %+v", work)
	}
	assertUnchanged("revoked device")
	wdExec(t, sysPool, `UPDATE devices SET status='online' WHERE id=$1`, f.devExec)

	// Downgraded workspace grant (read_only) cannot trigger reconciliation.
	wdExec(t, sysPool, `UPDATE device_workspaces SET access_mode='read_only' WHERE device_id=$1 AND workspace_id=$2`, f.devExec, f.workspace)
	if work := wdWait(t, client, 1, 1); len(work) != 0 {
		t.Fatalf("read_only device got work: %+v", work)
	}
	assertUnchanged("downgraded grant")
	wdExec(t, sysPool, `UPDATE device_workspaces SET access_mode='execute' WHERE device_id=$1 AND workspace_id=$2`, f.devExec, f.workspace)

	// Device that no longer owns the worktree host cannot trigger reconciliation.
	wdExec(t, sysPool, `UPDATE worktrees SET device_id=$2 WHERE id=$1`, f.wtExec, f.devSecond)
	_ = wdWait(t, client, 1, 1)
	assertUnchanged("worktree ownership mismatch")
}

func TestWaitForWorkReconcilesResolvedStaleApprovalAndExcludesFromOffer(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedWorkDiscoveryFixture(t, sysPool)
	ctx := context.Background()

	approvalSession, _ := wdSession(t, sysPool, f, wdSessionOpts{
		status: "waiting_approval", deviceID: &f.devExec, worktreeID: &f.wtExec,
	})
	seedDanglingApproval(t, sysPool, f, approvalSession)
	wdExec(t, sysPool, `UPDATE tool_approvals SET status='rejected', decision_note='nope' WHERE session_id=$1`, approvalSession)
	wdExec(t, sysPool, `UPDATE worktrees SET fencing_token=5 WHERE id=$1`, f.wtExec)
	wdExec(t, sysPool, `UPDATE worktrees SET device_id=$2 WHERE id=$1`, f.wtSecond, f.devExec)
	otherWork, _ := wdSession(t, sysPool, f, wdSessionOpts{
		status: "waiting_input", deviceID: &f.devExec, worktreeID: &f.wtSecond, pending: true,
	})
	client := startHubControlClient(t, appPool, wdScope(f, f.devExec))

	// Lock the stale session so bounded reconciliation SKIP LOCKED skips it;
	// the offering query must independently exclude the permanently stale epoch
	// so limit=1 polls still return the other runnable worktree.
	lockTx, err := sysPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockTx.Exec(ctx, `SELECT id FROM sessions WHERE id=$1 FOR UPDATE`, approvalSession); err != nil {
		_ = lockTx.Rollback(ctx)
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		resp, err := client.WaitForWork(ctx, connect.NewRequest(&hubv1.WaitForWorkRequest{TimeoutSeconds: 1, Limit: 1}))
		if err != nil {
			_ = lockTx.Rollback(ctx)
			t.Fatalf("poll %d: %v", i, err)
		}
		if len(resp.Msg.GetWork()) != 1 || resp.Msg.GetWork()[0].GetSessionId() != otherWork.String() {
			_ = lockTx.Rollback(ctx)
			t.Fatalf("poll %d work = %+v, want runnable worktree session %s (stale excluded)", i, resp.Msg.GetWork(), otherWork)
		}
	}
	if err := lockTx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if work := wdWait(t, client, 1, 1); len(work) != 1 || work[0].GetSessionId() != otherWork.String() {
		t.Fatalf("post-reconcile work = %+v, want %s", work, otherWork)
	}
	var (
		sessionStatus  string
		sessionReason  *string
		approvalStatus string
		note           string
	)
	if err := sysPool.QueryRow(ctx, `SELECT status, terminal_reason FROM sessions WHERE id=$1`, approvalSession).Scan(&sessionStatus, &sessionReason); err != nil {
		t.Fatal(err)
	}
	if sessionStatus != "failed" || sessionReason == nil || !strings.Contains(*sessionReason, "approval_execution_epoch_stale") {
		t.Fatalf("resolved stale session = status:%s reason:%v, want failed stale", sessionStatus, sessionReason)
	}
	if err := sysPool.QueryRow(ctx, `SELECT status, COALESCE(decision_note,'') FROM tool_approvals WHERE session_id=$1`, approvalSession).Scan(&approvalStatus, &note); err != nil {
		t.Fatal(err)
	}
	if approvalStatus != "rejected" || note != "nope" {
		t.Fatalf("resolved approval was rewritten: status=%s note=%q, want rejected/nope preserved", approvalStatus, note)
	}
	if work := wdWait(t, client, 1, 1); len(work) != 1 || work[0].GetSessionId() != otherWork.String() {
		t.Fatalf("repeated poll work = %+v, want %s", work, otherWork)
	}
}

func TestWaitForWorkReconcilePreservesHistoricalAndCompletedApprovals(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedWorkDiscoveryFixture(t, sysPool)
	ctx := context.Background()

	sessionID, headID := wdSession(t, sysPool, f, wdSessionOpts{
		status: "waiting_approval", deviceID: &f.devExec, worktreeID: &f.wtExec,
	})
	var (
		historicalApproval, currentUnexecuted, currentCompleted, currentClaimed uuid.UUID
		batchID                                                                 = uuid.New()
	)
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		prevMsg, oldBlock := uuid.New(), uuid.New()
		newBlock1, newBlock2, newBlock3 := uuid.New(), uuid.New(), uuid.New()
		historicalApproval, currentUnexecuted, currentCompleted, currentClaimed = uuid.New(), uuid.New(), uuid.New(), uuid.New()
		if _, err := tx.Exec(ctx, `INSERT INTO messages (id, session_id, workspace_id, role, status) VALUES ($1,$2,$3,'assistant','completed')`, prevMsg, sessionID, f.workspace); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO messages (id, session_id, workspace_id, role, status) VALUES ($1,$2,$3,'assistant','completed')`, headID, sessionID, f.workspace); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE sessions SET head_message_id=$2, execution_fencing_token=4 WHERE id=$1`, sessionID, headID); err != nil {
			return err
		}
		insertBlock := func(id, msg uuid.UUID, seq int, call string) error {
			_, err := tx.Exec(ctx, `
				INSERT INTO message_blocks (id, message_id, session_id, workspace_id, seq_index, block_type, tool_call_id, payload)
				VALUES ($1,$2,$3,$4,$5,'tool_use',$6,'{"tool_name":"write_file","arguments":{"path":"x"}}'::jsonb)`,
				id, msg, sessionID, f.workspace, seq, call)
			return err
		}
		if err := insertBlock(oldBlock, prevMsg, 0, "hist-call"); err != nil {
			return err
		}
		for i, b := range []uuid.UUID{newBlock1, newBlock2, newBlock3} {
			if err := insertBlock(b, headID, i, "cur-call-"+string(rune('a'+i))); err != nil {
				return err
			}
		}
		insertApproval := func(id, block uuid.UUID, status, note string) error {
			_, err := tx.Exec(ctx, `
				INSERT INTO tool_approvals (
					id, workspace_id, session_id, message_block_id, tool_name, arguments_snapshot,
					status, decision_note, approval_batch_id, checkpoint_id, expected_git_tree_sha,
					expected_fencing_token, expires_at
				) VALUES ($1,$2,$3,$4,'write_file','{"path":"x"}'::jsonb,$5,$6,$7, NULL, 'tree', 3, now()+interval '15 minutes')`,
				id, f.workspace, sessionID, block, status, note, batchID)
			return err
		}
		if err := insertApproval(historicalApproval, oldBlock, "approved", "historical keep"); err != nil {
			return err
		}
		if err := insertApproval(currentUnexecuted, newBlock1, "pending", ""); err != nil {
			return err
		}
		if err := insertApproval(currentCompleted, newBlock2, "approved", "completed keep"); err != nil {
			return err
		}
		if err := insertApproval(currentClaimed, newBlock3, "approved", "claimed original"); err != nil {
			return err
		}
		insertClaim := func(approvalID, block uuid.UUID, call, status string) error {
			if status == "completed" {
				_, err := tx.Exec(ctx, `
					INSERT INTO approval_execution_claims (
						approval_id, workspace_id, session_id, device_id, message_block_id,
						tool_call_id, tool_name, arguments_fingerprint, status, result, completed_at
					) VALUES ($1,$2,$3,$4,$5,$6,'write_file',$7,'completed',
					          '{"content":"prior","truncated":false,"is_error":false,"metadata_json":""}'::jsonb, now())`,
					approvalID, f.workspace, sessionID, f.devExec, block, call, strings.Repeat("a", 64))
				return err
			}
			_, err := tx.Exec(ctx, `
				INSERT INTO approval_execution_claims (
					approval_id, workspace_id, session_id, device_id, message_block_id,
					tool_call_id, tool_name, arguments_fingerprint, status
				) VALUES ($1,$2,$3,$4,$5,$6,'write_file',$7,$8)`,
				approvalID, f.workspace, sessionID, f.devExec, block, call, strings.Repeat("a", 64), status)
			return err
		}
		if err := insertClaim(historicalApproval, oldBlock, "hist-call", "completed"); err != nil {
			return err
		}
		if err := insertClaim(currentCompleted, newBlock2, "cur-call-b", "completed"); err != nil {
			return err
		}
		if err := insertClaim(currentClaimed, newBlock3, "cur-call-c", "claimed"); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE worktrees SET fencing_token=5 WHERE id=$1`, f.wtExec)
		return err
	}); err != nil {
		t.Fatalf("seed stranded batch: %v", err)
	}
	client := startHubControlClient(t, appPool, wdScope(f, f.devExec))
	if work := wdWait(t, client, 1, 1); len(work) != 0 {
		t.Fatalf("stranded stale session was offered: %+v", work)
	}
	check := func(id uuid.UUID, wantStatus, wantNoteContains string, wantNoteEqual string) {
		t.Helper()
		var status, note string
		if err := sysPool.QueryRow(ctx, `SELECT status, COALESCE(decision_note,'') FROM tool_approvals WHERE id=$1`, id).Scan(&status, &note); err != nil {
			t.Fatal(err)
		}
		if status != wantStatus {
			t.Fatalf("approval %s status=%q, want %q (note=%q)", id, status, wantStatus, note)
		}
		if wantNoteEqual != "" && note != wantNoteEqual {
			t.Fatalf("approval %s note=%q, want unchanged %q", id, note, wantNoteEqual)
		}
		if wantNoteContains != "" && !strings.Contains(note, wantNoteContains) {
			t.Fatalf("approval %s note=%q, want contains %q", id, note, wantNoteContains)
		}
	}
	check(historicalApproval, "approved", "", "historical keep")
	check(currentUnexecuted, "cancelled", "approval_execution_epoch_stale", "")
	check(currentCompleted, "approved", "", "completed keep")
	check(currentClaimed, "approved", "approval_execution_ambiguous_claim", "")
	// Historical completed claim and current completed/claimed claim rows survive.
	var claims int
	if err := sysPool.QueryRow(ctx, `SELECT count(*) FROM approval_execution_claims WHERE approval_id = ANY($1)`,
		[]uuid.UUID{historicalApproval, currentCompleted, currentClaimed}).Scan(&claims); err != nil {
		t.Fatal(err)
	}
	if claims != 3 {
		t.Fatalf("claim rows = %d, want 3 preserved", claims)
	}
	_ = batchID
}

func TestRejectedApprovalWaiterHeartbeatDoesNotMutateSession(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedWorkDiscoveryFixture(t, sysPool)
	ctx := context.Background()

	sessionID, _ := wdSession(t, sysPool, f, wdSessionOpts{
		status: "waiting_approval", deviceID: &f.devExec, worktreeID: &f.wtExec,
	})
	batchID, _ := seedDanglingApproval(t, sysPool, f, sessionID)
	wdExec(t, sysPool, `
		UPDATE sessions SET execution_deadline_at=clock_timestamp()+interval '10 minutes',
		       lease_owner_id='owner-before', last_heartbeat_at='2026-01-01 00:00:00+00'
		WHERE id=$1`, sessionID)
	var (
		beforeDeadline, beforeHB time.Time
		beforeOwner              *string
	)
	if err := sysPool.QueryRow(ctx, `
		SELECT execution_deadline_at, last_heartbeat_at, lease_owner_id FROM sessions WHERE id=$1`, sessionID,
	).Scan(&beforeDeadline, &beforeHB, &beforeOwner); err != nil {
		t.Fatal(err)
	}
	client := startHubControlClient(t, appPool, wdScope(f, f.devExec))

	assertSessionUnchanged := func(label string, wantDevice *uuid.UUID) {
		t.Helper()
		var (
			device   *uuid.UUID
			deadline time.Time
			hb       time.Time
			owner    *string
		)
		if err := sysPool.QueryRow(ctx, `
			SELECT device_id, execution_deadline_at, last_heartbeat_at, lease_owner_id FROM sessions WHERE id=$1`, sessionID,
		).Scan(&device, &deadline, &hb, &owner); err != nil {
			t.Fatal(err)
		}
		deviceOK := (wantDevice == nil && device == nil) || (wantDevice != nil && device != nil && *device == *wantDevice)
		ownerOK := (beforeOwner == nil && owner == nil) || (beforeOwner != nil && owner != nil && *beforeOwner == *owner)
		if !deviceOK || !deadline.Equal(beforeDeadline) || !hb.Equal(beforeHB) || !ownerOK {
			t.Fatalf("%s: rejected waiter heartbeat mutated session: device=%v deadline=%v hb=%v owner=%v",
				label, device, deadline, hb, owner)
		}
	}

	// Wrong batch: rejected without mutation.
	resp, err := client.SessionHeartbeat(ctx, connect.NewRequest(&hubv1.SessionHeartbeatRequest{
		SessionId: sessionID.String(), ApprovalBatchId: uuid.NewString(), LeaseOwnerId: "new-owner",
	}))
	if err != nil || resp.Msg.GetAccepted() || resp.Msg.GetReason() != "approval_batch_not_current" {
		t.Fatalf("wrong-batch heartbeat = %+v err=%v", resp, err)
	}
	assertSessionUnchanged("wrong batch", &f.devExec)

	// Session not waiting_approval: rejected without mutation.
	wdExec(t, sysPool, `UPDATE sessions SET status='active' WHERE id=$1`, sessionID)
	resp, err = client.SessionHeartbeat(ctx, connect.NewRequest(&hubv1.SessionHeartbeatRequest{
		SessionId: sessionID.String(), ApprovalBatchId: batchID.String(), LeaseOwnerId: "new-owner",
	}))
	if err != nil || resp.Msg.GetAccepted() || resp.Msg.GetReason() != "session_not_waiting_approval" {
		t.Fatalf("non-waiting heartbeat = %+v err=%v", resp, err)
	}
	assertSessionUnchanged("non-waiting status", &f.devExec)
	wdExec(t, sysPool, `UPDATE sessions SET status='waiting_approval' WHERE id=$1`, sessionID)

	// Unassigned session must not be assigned or extended by wrong-device waiter.
	wdExec(t, sysPool, `UPDATE sessions SET device_id=NULL WHERE id=$1`, sessionID)
	wrongClient := startHubControlClient(t, appPool, wdScope(f, f.devSecond))
	_, err = wrongClient.SessionHeartbeat(ctx, connect.NewRequest(&hubv1.SessionHeartbeatRequest{
		SessionId: sessionID.String(), ApprovalBatchId: batchID.String(), LeaseOwnerId: "new-owner",
	}))
	if err == nil || connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("wrong-device unassigned heartbeat error = %v, want PermissionDenied", err)
	}
	assertSessionUnchanged("unassigned wrong device", nil)
	// Assigned-to-other device also rejected without mutation.
	wdExec(t, sysPool, `UPDATE sessions SET device_id=$2 WHERE id=$1`, sessionID, f.devExec)
	_, err = wrongClient.SessionHeartbeat(ctx, connect.NewRequest(&hubv1.SessionHeartbeatRequest{
		SessionId: sessionID.String(), ApprovalBatchId: batchID.String(), LeaseOwnerId: "new-owner",
	}))
	if err == nil || connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("wrong-device assigned heartbeat error = %v, want PermissionDenied", err)
	}
	assertSessionUnchanged("wrong device", &f.devExec)
}

func TestHeartbeatWaiterSweepAvoidsDeadlockWithTerminalCleanup(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedWorkDiscoveryFixture(t, sysPool)
	ctx := context.Background()

	sessionID, _ := wdSession(t, sysPool, f, wdSessionOpts{
		status: "waiting_approval", deviceID: &f.devExec, worktreeID: &f.wtExec,
	})
	batchID, _ := seedDanglingApproval(t, sysPool, f, sessionID)
	// Expired waiter row on the session whose row is coordinated with terminal cleanup.
	seedWaiterRow(t, sysPool, f, sessionID, batchID, time.Now().Add(-time.Minute))
	// Live waiter row (not expired) on another session that must survive.
	liveSession, _ := wdSession(t, sysPool, f, wdSessionOpts{
		status: "waiting_approval", deviceID: &f.devExec, worktreeID: &f.wtExec,
	})
	liveBatch, _ := seedDanglingApproval(t, sysPool, f, liveSession)
	seedWaiterRow(t, sysPool, f, liveSession, liveBatch, time.Now().Add(time.Minute))

	client := startHubControlClient(t, appPool, wdScope(f, f.devExec))

	// T1 simulates terminal cleanup holding the session row lock before it
	// deletes the session's waiter row.
	tx, err := sysPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT id FROM sessions WHERE id=$1 FOR UPDATE`, sessionID); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	hbDone := make(chan error, 1)
	go func() {
		_, hbErr := client.SessionHeartbeat(ctx, connect.NewRequest(&hubv1.SessionHeartbeatRequest{
			SessionId: sessionID.String(), ApprovalBatchId: batchID.String(),
		}))
		hbDone <- hbErr
	}()
	time.Sleep(150 * time.Millisecond)
	// Terminal cleanup step: should complete promptly because the sweep ran in
	// its own transaction with SKIP LOCKED and committed before the heartbeat
	// main tx blocked on the session lock.
	cleanupDone := make(chan error, 1)
	go func() {
		_, delErr := tx.Exec(ctx, `DELETE FROM approval_waiters WHERE session_id=$1`, sessionID)
		cleanupDone <- delErr
	}()
	select {
	case err := <-cleanupDone:
		if err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("terminal cleanup delete: %v", err)
		}
	case <-time.After(3 * time.Second):
		_ = tx.Rollback(ctx)
		t.Fatal("terminal cleanup deadlocked/blocked on heartbeat waiter sweep")
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-hbDone:
		if err != nil {
			t.Fatalf("heartbeat with coordinated cleanup: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("heartbeat blocked on coordinated terminal cleanup")
	}
	// The live waiter row on another session must not be deleted by the sweep.
	var live int
	if err := sysPool.QueryRow(ctx, `SELECT count(*) FROM approval_waiters WHERE session_id=$1`, liveSession).Scan(&live); err != nil {
		t.Fatal(err)
	}
	if live != 1 {
		t.Fatalf("live waiter row deleted by sweep: count=%d, want 1", live)
	}
}

func TestPushMessageBlocksExpectedHeadCAS(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedGatewayFixtures(t, sysPool)
	ctx := context.Background()
	scope := db.Scope{UserID: &f.userID, DeviceID: &f.deviceID, WorkspaceID: &f.workspace}
	client := startHubControlClient(t, appPool, scope)

	pushReq := func(msgID uuid.UUID, expectedHead uuid.UUID, key string) *connect.Request[hubv1.PushMessageBlocksRequest] {
		return connect.NewRequest(&hubv1.PushMessageBlocksRequest{
			SessionId: f.sessionID.String(), IdempotencyKey: key, FencingToken: 5,
			ExpectedHeadMessageId: expectedHead.String(),
			Blocks: []*hubv1.MessageBlockInput{{
				MessageId: msgID.String(), SeqIndex: 0, BlockType: hubv1.BlockType_BLOCK_TYPE_TOOL_RESULT,
				Content: "result", PayloadJson: `{"content":"result"}`, ToolCallId: "cas-call", IsFinal: true,
				MessageRole: hubv1.MessageRole_MESSAGE_ROLE_TOOL, ParentMessageId: f.m4.String(),
				MessageStatus: hubv1.MessageStatus_MESSAGE_STATUS_COMPLETED,
			}},
		})
	}
	newMsg := uuid.New()
	if _, err := client.PushMessageBlocks(ctx, pushReq(newMsg, f.m2, "cas-wrong-"+uuid.NewString())); connect.CodeOf(err) != connect.CodeFailedPrecondition ||
		!strings.Contains(err.Error(), "conversation_head_moved") {
		t.Fatalf("wrong expected head push error = %v, want FailedPrecondition conversation_head_moved", err)
	}
	var (
		head       uuid.UUID
		newMsgRows int
	)
	if err := sysPool.QueryRow(ctx, `SELECT head_message_id FROM sessions WHERE id=$1`, f.sessionID).Scan(&head); err != nil {
		t.Fatal(err)
	}
	if err := sysPool.QueryRow(ctx, `SELECT count(*) FROM messages WHERE id=$1`, newMsg).Scan(&newMsgRows); err != nil {
		t.Fatal(err)
	}
	if head != f.m4 || newMsgRows != 0 {
		t.Fatalf("stale CAS push mutated branch: head=%s rows=%d, want head=%s rows=0", head, newMsgRows, f.m4)
	}

	key := "cas-ok-" + uuid.NewString()
	okReq := pushReq(newMsg, f.m4, key)
	if _, err := client.PushMessageBlocks(ctx, okReq); err != nil {
		t.Fatalf("matching expected head push: %v", err)
	}
	if err := sysPool.QueryRow(ctx, `SELECT head_message_id FROM sessions WHERE id=$1`, f.sessionID).Scan(&head); err != nil {
		t.Fatal(err)
	}
	if head != newMsg {
		t.Fatalf("head after CAS push = %s, want %s", head, newMsg)
	}
	// Replaying the exact same request after its own successful head advance
	// must deduplicate on the idempotency key rather than fail the CAS guard.
	replay, err := client.PushMessageBlocks(ctx, pushReq(newMsg, f.m4, key))
	if err != nil || !replay.Msg.GetDeduplicated() {
		t.Fatalf("CAS replay = %+v err=%v, want deduplicated success", replay, err)
	}
}

func TestAcquireWorktreeLeaseRejectsOldNodeForClaimProtocolSession(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedGatewayFixtures(t, sysPool)
	ctx := context.Background()
	scope := db.Scope{UserID: &f.userID, DeviceID: &f.deviceID, WorkspaceID: &f.workspace}
	client := startHubControlClient(t, appPool, scope)

	blockID, approvalID := uuid.New(), uuid.New()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO message_blocks (id, message_id, session_id, workspace_id, seq_index, block_type, tool_call_id, payload)
			VALUES ($1,$2,$3,$4,5,'tool_use','claim-gate-call','{"tool_name":"bash","arguments":{"command":"echo hi"}}'::jsonb)`,
			blockID, f.m4, f.sessionID, f.workspace); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO tool_approvals (
				id, workspace_id, session_id, message_block_id, tool_name, arguments_snapshot,
				status, approval_batch_id, checkpoint_id, expected_git_tree_sha, expected_fencing_token, expires_at
			) VALUES ($1,$2,$3,$4,'bash','{"command":"echo hi"}'::jsonb,'approved',gen_random_uuid(),NULL,'tree',4,now()+interval '15 minutes')`,
			approvalID, f.workspace, f.sessionID, blockID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO approval_execution_claims (
				approval_id, workspace_id, session_id, device_id, message_block_id,
				tool_call_id, tool_name, arguments_fingerprint, status
			) VALUES ($1,$2,$3,$4,$5,'claim-gate-call','bash',$6,'authorized')`,
			approvalID, f.workspace, f.sessionID, f.deviceID, blockID, strings.Repeat("b", 64)); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE worktrees SET lease_session_id=NULL, lease_device_id=NULL, lease_expires_at=NULL WHERE id=$1`, f.worktreeID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	expectedToken := int64(5)
	acqReq := func(version int32) *connect.Request[hubv1.AcquireWorktreeLeaseRequest] {
		return connect.NewRequest(&hubv1.AcquireWorktreeLeaseRequest{
			WorktreeId: f.worktreeID.String(), SessionId: f.sessionID.String(),
			ExpectedFencingToken: &expectedToken,
			LeaseSeconds:         60, ExecutionTimeoutSeconds: 300,
			LeaseOwnerId: "claim-gate-owner", IdempotencyKey: uuid.NewString(),
			ExecutionClaimProtocolVersion: version,
		})
	}
	if _, err := client.AcquireWorktreeLease(ctx, acqReq(0)); connect.CodeOf(err) != connect.CodeFailedPrecondition ||
		!strings.Contains(err.Error(), "approval_claim_protocol_required") {
		t.Fatalf("old node acquire error = %v, want FailedPrecondition approval_claim_protocol_required", err)
	}
	acq, err := client.AcquireWorktreeLease(ctx, acqReq(1))
	if err != nil || !acq.Msg.GetAcquired() {
		t.Fatalf("claim-capable node acquire = %+v err=%v, want acquired", acq, err)
	}
}
