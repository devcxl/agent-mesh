package real_e2e

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
)

// testWaitForWork proves the resident-daemon discovery long-poll over the real
// internal listener with a real device token: a queued task session assigned to
// the device plus a follow-up turn already bound to it, both returned without
// claiming or mutating anything.
func testWaitForWork(t *testing.T, f *e2eFixture) {
	ctx := context.Background()
	deviceID := uuid.MustParse(f.device.DeviceID)
	workspaceID := uuid.MustParse(f.boot.WorkspaceID)
	agentID := uuid.MustParse(f.agentID)
	worktreeID := uuid.MustParse(f.worktree)

	// 1. Queue a real task session while the only device is offline, so the
	// Hub records it as `queued` instead of starting it.
	taskID := f.newTask(t, "Real E2E queued discovery", "Queued task for WaitForWork")
	if _, err := f.h.adminPool.Exec(ctx, `UPDATE devices SET status = 'offline' WHERE id = $1`, deviceID); err != nil {
		t.Fatalf("mark device offline: %v", err)
	}
	started, err := f.clients.board.StartTaskSession(ctx, connect.NewRequest(&taskv1.StartTaskSessionRequest{
		WorkspaceId:       f.boot.WorkspaceID,
		TaskId:            taskID,
		AgentId:           f.agentID,
		WorktreeId:        f.worktree,
		PreferredDeviceId: f.device.DeviceID,
		IdempotencyKey:    "real-e2e-discovery-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("StartTaskSession (offline): %v", err)
	}
	if !started.Msg.GetQueued() {
		t.Fatalf("expected a queued session with the device offline, got %+v", started.Msg)
	}
	queuedSessionID := started.Msg.GetSessionId()

	// 3. Seed one follow-up turn already pending for this device.
	pendingSessionID := uuid.New()
	headMessageID := uuid.New()
	if _, err := f.h.adminPool.Exec(ctx, `
		INSERT INTO sessions (
			id, workspace_id, agent_id, device_id, worktree_id, title, status, pending_turn_at
		) VALUES ($1, $2, $3, $4, $5, 'Real E2E pending turn', 'waiting_input', now())`,
		pendingSessionID, workspaceID, agentID, deviceID, worktreeID); err != nil {
		t.Fatalf("seed pending turn session: %v", err)
	}
	if _, err := f.h.adminPool.Exec(ctx, `
		INSERT INTO messages (id, session_id, workspace_id, role, status)
		VALUES ($1, $2, $3, 'user', 'completed')`,
		headMessageID, pendingSessionID, workspaceID); err != nil {
		t.Fatalf("seed pending head message: %v", err)
	}
	if _, err := f.h.adminPool.Exec(ctx, `UPDATE sessions SET head_message_id = $2 WHERE id = $1`,
		pendingSessionID, headMessageID); err != nil {
		t.Fatalf("set pending head message: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, _ = f.h.adminPool.Exec(cleanCtx, `DELETE FROM sessions WHERE id = ANY($1)`,
			[]uuid.UUID{pendingSessionID, uuid.MustParse(queuedSessionID)})
	})

	// 2. Hold the workspace row lock so the background dispatcher cannot claim
	// the row while WaitForWork reads it; the lock also proves discovery itself
	// takes no lock and performs no write.
	lockConn, err := f.h.adminPool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire lock connection: %v", err)
	}
	lockTx, err := lockConn.Begin(ctx)
	if err != nil {
		lockConn.Release()
		t.Fatalf("begin lock tx: %v", err)
	}
	if _, err := lockTx.Exec(ctx, `SELECT 1 FROM workspaces WHERE id = $1 FOR UPDATE`, workspaceID); err != nil {
		_ = lockTx.Rollback(ctx)
		lockConn.Release()
		t.Fatalf("lock workspace: %v", err)
	}
	defer func() {
		_ = lockTx.Rollback(context.Background())
		lockConn.Release()
	}()

	if _, err := f.h.adminPool.Exec(ctx, `UPDATE devices SET status = 'online' WHERE id = $1`, deviceID); err != nil {
		t.Fatalf("mark device online: %v", err)
	}

	// 4. Poll as the device token over the internal listener.
	deviceClients := newClients(f.hubURL, f.device.SessionToken, f.boot.WorkspaceID)
	resp, err := deviceClients.hub.WaitForWork(ctx, connect.NewRequest(&hubv1.WaitForWorkRequest{
		TimeoutSeconds: 5,
		Limit:          16,
	}))
	if err != nil {
		t.Fatalf("WaitForWork: %v", err)
	}
	work := resp.Msg.GetWork()
	if len(work) != 2 {
		t.Fatalf("WaitForWork returned %d items, want 2: %+v", len(work), work)
	}

	pending, queued := work[0], work[1]
	if pending.GetKind() != hubv1.WorkKind_WORK_KIND_PENDING_TURN || pending.GetSessionId() != pendingSessionID.String() {
		t.Fatalf("first item = %+v, want the pending turn %s", pending, pendingSessionID)
	}
	if pending.GetHeadMessageId() != headMessageID.String() {
		t.Fatalf("pending head = %s, want %s", pending.GetHeadMessageId(), headMessageID)
	}
	if pending.GetWorktreePath() != f.repoDir || pending.GetWorktreeId() != f.worktree {
		t.Fatalf("pending worktree = %s (%s), want %s (%s)", pending.GetWorktreeId(), pending.GetWorktreePath(), f.worktree, f.repoDir)
	}
	if pending.GetModelId() != f.modelID {
		t.Fatalf("pending model = %s, want %s", pending.GetModelId(), f.modelID)
	}
	if pending.GetExecutionTimeoutSeconds() != 300 {
		t.Fatalf("pending execution_timeout_seconds = %d", pending.GetExecutionTimeoutSeconds())
	}

	if queued.GetKind() != hubv1.WorkKind_WORK_KIND_QUEUED || queued.GetSessionId() != queuedSessionID {
		t.Fatalf("second item = %+v, want queued session %s", queued, queuedSessionID)
	}
	if queued.GetTaskId() != taskID || queued.GetWorkspaceId() != f.boot.WorkspaceID {
		t.Fatalf("queued task/workspace = %s/%s", queued.GetTaskId(), queued.GetWorkspaceId())
	}
	if queued.GetWorktreePath() != f.repoDir || queued.GetWorktreeId() != f.worktree {
		t.Fatalf("queued worktree = %s (%s), want %s (%s)", queued.GetWorktreeId(), queued.GetWorktreePath(), f.worktree, f.repoDir)
	}
	if queued.GetSystemPrompt() != "" {
		// The fixture agent has no system prompt; an empty value is the
		// documented "worker must fail explicitly" signal, not a bug.
		t.Fatalf("queued system_prompt = %q, want empty", queued.GetSystemPrompt())
	}

	// 5. Discovery must not claim or promote the queued row while the lock is
	// still held; the daemon owns that through SessionClaim.
	var (
		status     string
		activeID   *uuid.UUID
		pendingAt  *time.Time
		sessionNew bool
	)
	if err := lockTx.QueryRow(ctx, `SELECT status FROM sessions WHERE id = $1`, queuedSessionID).Scan(&status); err != nil {
		t.Fatalf("read queued session status: %v", err)
	}
	if err := lockTx.QueryRow(ctx, `SELECT active_session_id FROM tasks WHERE id = $1`, taskID).Scan(&activeID); err != nil {
		t.Fatalf("read task claim: %v", err)
	}
	if err := lockTx.QueryRow(ctx, `SELECT pending_turn_at FROM sessions WHERE id = $1`, pendingSessionID).Scan(&pendingAt); err != nil && err != pgx.ErrNoRows {
		t.Fatalf("read pending turn state: %v", err)
	}
	if err := lockTx.QueryRow(ctx, `SELECT status = 'waiting_input' FROM sessions WHERE id = $1`, pendingSessionID).Scan(&sessionNew); err != nil {
		t.Fatalf("read pending session status: %v", err)
	}
	if status != "queued" {
		t.Fatalf("queued session mutated by discovery: %q", status)
	}
	if activeID != nil {
		t.Fatalf("task claimed by discovery: %s", *activeID)
	}
	if pendingAt == nil || !sessionNew {
		t.Fatalf("pending turn mutated by discovery: pending=%v waiting_input=%v", pendingAt, sessionNew)
	}
}
