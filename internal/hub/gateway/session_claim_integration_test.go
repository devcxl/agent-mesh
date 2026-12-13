package gateway

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
)

// TestSessionClaimPromotesQueuedWithCapacityGate proves the daemon claim path:
// SessionClaim runs the same workspace/device capacity admission as an online
// start and promotes a queued session to active so the worker can later call
// SessionTurnEnd. Without the guarded claim the row would stay queued and every
// turn end would be rejected as non-active.
func TestSessionClaimPromotesQueuedWithCapacityGate(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedMultiTurnFixture(t, sysPool)
	ctx := context.Background()

	taskID := uuid.Must(uuid.NewV7())
	if _, err := sysPool.Exec(ctx, `
		INSERT INTO tasks (id, board_id, column_id, title, position, assignee_agent_id, worktree_id)
		VALUES ($1, $2, $3, 'daemon claim task', 1000, $4, $5)`,
		taskID, f.boardID, f.activeCol, f.agentID, f.closeWTID,
	); err != nil {
		t.Fatalf("seed queued task: %v", err)
	}
	if _, err := sysPool.Exec(ctx,
		`UPDATE sessions SET task_id = $2 WHERE id = $1`, f.queuedSession, taskID); err != nil {
		t.Fatalf("bind queued session to task: %v", err)
	}

	scope := db.Scope{UserID: &f.userID, DeviceID: &f.deviceID, WorkspaceID: &f.workspace}
	client, _ := startMultiTurnServer(t, appPool, scope, nil)

	// The fixture already has one active and one waiting_approval session, so a
	// limit of two is full.
	if _, err := sysPool.Exec(ctx,
		`UPDATE workspaces SET max_concurrent_sessions = 2 WHERE id = $1`, f.workspace); err != nil {
		t.Fatalf("set workspace limit: %v", err)
	}

	rejected, err := client.SessionClaim(ctx, connect.NewRequest(&hubv1.SessionClaimRequest{
		TaskId:                  taskID.String(),
		SessionId:               f.queuedSession.String(),
		ExecutionTimeoutSeconds: 120,
		IdempotencyKey:          "claim-capacity-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("SessionClaim over capacity: %v", err)
	}
	if rejected.Msg.GetClaimed() {
		t.Fatalf("claim over capacity = %+v, want refused", rejected.Msg)
	}
	if rejected.Msg.GetReason() != "workspace_concurrency_reached" {
		t.Fatalf("claim reason = %q, want workspace_concurrency_reached", rejected.Msg.GetReason())
	}
	assertSessionClaimState(t, ctx, sysPool, f, taskID, "queued", false)

	// Free a slot, then the same claim must claim and promote the row.
	if _, err := sysPool.Exec(ctx,
		`UPDATE workspaces SET max_concurrent_sessions = 3 WHERE id = $1`, f.workspace); err != nil {
		t.Fatalf("raise workspace limit: %v", err)
	}
	claimed, err := client.SessionClaim(ctx, connect.NewRequest(&hubv1.SessionClaimRequest{
		TaskId:                  taskID.String(),
		SessionId:               f.queuedSession.String(),
		ExecutionTimeoutSeconds: 120,
		IdempotencyKey:          "claim-promote-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("SessionClaim with capacity: %v", err)
	}
	if !claimed.Msg.GetClaimed() || claimed.Msg.GetReason() != "claimed" {
		t.Fatalf("claim with capacity = %+v, want claimed", claimed.Msg)
	}
	assertSessionClaimState(t, ctx, sysPool, f, taskID, "active", true)

	// A replay with a new idempotency key is a safe no-op.
	replay, err := client.SessionClaim(ctx, connect.NewRequest(&hubv1.SessionClaimRequest{
		TaskId:                  taskID.String(),
		SessionId:               f.queuedSession.String(),
		ExecutionTimeoutSeconds: 120,
		IdempotencyKey:          "claim-replay-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("SessionClaim replay: %v", err)
	}
	if !replay.Msg.GetClaimed() || replay.Msg.GetReason() != "already_claimed" {
		t.Fatalf("claim replay = %+v, want already_claimed", replay.Msg)
	}
	assertSessionClaimState(t, ctx, sysPool, f, taskID, "active", true)
}

func assertSessionClaimState(
	t *testing.T,
	ctx context.Context,
	sysPool *pgxpool.Pool,
	f *multiturnFixture,
	taskID uuid.UUID,
	wantStatus string,
	wantClaimed bool,
) {
	t.Helper()
	var (
		status   string
		active   *uuid.UUID
		deadline *time.Time
		fence    *int64
	)
	if err := sysPool.QueryRow(ctx, `
		SELECT s.status, t.active_session_id, s.execution_deadline_at, s.execution_fencing_token
		FROM sessions s JOIN tasks t ON t.id = $2
		WHERE s.id = $1`, f.queuedSession, taskID,
	).Scan(&status, &active, &deadline, &fence); err != nil {
		t.Fatalf("read claim state: %v", err)
	}
	if status != wantStatus {
		t.Fatalf("session status = %s, want %s", status, wantStatus)
	}
	if wantClaimed {
		if active == nil || *active != f.queuedSession {
			t.Fatalf("task active_session_id = %v, want %s", active, f.queuedSession)
		}
		if deadline == nil {
			t.Fatal("claimed session has no execution deadline")
		}
		return
	}
	if active != nil {
		t.Fatalf("task active_session_id = %s, want NULL after refused claim", *active)
	}
	if deadline != nil {
		t.Fatalf("refused claim set execution deadline %v", deadline)
	}
	if fence != nil {
		t.Fatalf("refused claim set fencing token %d", *fence)
	}
}
