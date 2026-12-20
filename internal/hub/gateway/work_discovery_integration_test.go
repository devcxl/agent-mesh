package gateway

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
)

func TestWaitForWorkQueuedAssignedIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedWorkDiscoveryFixture(t, sysPool)

	taskID := wdTask(t, sysPool, f, "Assigned queued task", "backlog")
	sessionID, headID := wdSession(t, sysPool, f, wdSessionOpts{
		status:     "queued",
		deviceID:   &f.devExec,
		worktreeID: &f.wtExec,
		taskID:     &taskID,
		head:       true,
	})
	client := startHubControlClient(t, appPool, wdScope(f, f.devExec))

	started := time.Now()
	work := wdWait(t, client, 1, 1)
	if elapsed := time.Since(started); elapsed >= time.Second {
		t.Fatalf("WaitForWork did not return immediately with work present: %s", elapsed)
	}
	if len(work) != 1 {
		t.Fatalf("work count = %d, want 1", len(work))
	}
	item := work[0]
	if item.GetKind() != hubv1.WorkKind_WORK_KIND_QUEUED {
		t.Fatalf("kind = %v, want QUEUED", item.GetKind())
	}
	if item.GetSessionId() != sessionID.String() || item.GetTaskId() != taskID.String() {
		t.Fatalf("session/task = %s/%s, want %s/%s", item.GetSessionId(), item.GetTaskId(), sessionID, taskID)
	}
	if item.GetWorkspaceId() != f.workspace.String() || item.GetAgentId() != f.agentID.String() {
		t.Fatalf("workspace/agent = %s/%s", item.GetWorkspaceId(), item.GetAgentId())
	}
	if item.GetWorktreeId() != f.wtExec.String() {
		t.Fatalf("worktree_id = %s, want %s", item.GetWorktreeId(), f.wtExec)
	}
	if item.GetWorktreePath() != "/srv/work-discovery/exec" {
		t.Fatalf("worktree_path = %q", item.GetWorktreePath())
	}
	if item.GetModelId() != f.modelID.String() {
		t.Fatalf("model_id = %s, want %s", item.GetModelId(), f.modelID)
	}
	if item.GetSystemPrompt() != "You are the work-discovery agent." {
		t.Fatalf("system_prompt = %q", item.GetSystemPrompt())
	}
	if item.GetHeadMessageId() != headID.String() {
		t.Fatalf("head_message_id = %s, want %s", item.GetHeadMessageId(), headID)
	}
	if item.GetExecutionTimeoutSeconds() != 300 {
		t.Fatalf("execution_timeout_seconds = %d, want 300", item.GetExecutionTimeoutSeconds())
	}
	if item.GetTitle() == "" {
		t.Fatal("title is empty")
	}

	// Discovery must not claim or mutate anything; the daemon does that later.
	var (
		status      string
		activeSess  *uuid.UUID
		pending     *time.Time
		statusAt    time.Time
		activeAt    *time.Time
		eventCount  int
		statusCount int
	)
	if err := db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT status, updated_at FROM sessions WHERE id = $1`, sessionID).Scan(&status, &statusAt); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT active_session_id FROM tasks WHERE id = $1`, taskID).Scan(&activeSess); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT pending_turn_at FROM sessions WHERE id = $1`, sessionID).Scan(&pending); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT execution_started_at FROM sessions WHERE id = $1`, sessionID).Scan(&activeAt); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM task_events WHERE task_id = $1`, taskID).Scan(&eventCount); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT count(*) FROM sessions WHERE id = $1 AND status = 'queued'`, sessionID).Scan(&statusCount)
	}); err != nil {
		t.Fatalf("read post-call state: %v", err)
	}
	if status != "queued" || statusCount != 1 {
		t.Fatalf("session mutated by discovery: status=%q queued_rows=%d", status, statusCount)
	}
	if activeSess != nil {
		t.Fatalf("task active_session_id mutated by discovery: %s", *activeSess)
	}
	if pending != nil {
		t.Fatalf("pending_turn_at mutated by discovery: %s", *pending)
	}
	if activeAt != nil {
		t.Fatalf("execution_started_at mutated by discovery: %s", *activeAt)
	}
	if eventCount != 0 {
		t.Fatalf("discovery emitted %d task events", eventCount)
	}
}

func TestWaitForWorkUnleasedActiveOnlineStartIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedWorkDiscoveryFixture(t, sysPool)

	taskID := wdTask(t, sysPool, f, "Online-started active task", "backlog")
	sessionID, headID := wdSession(t, sysPool, f, wdSessionOpts{
		status:     "active",
		deviceID:   &f.devExec,
		worktreeID: &f.wtExec,
		taskID:     &taskID,
		head:       true,
	})
	wdExec(t, sysPool, `UPDATE tasks SET active_session_id = $2 WHERE id = $1`, taskID, sessionID)
	wdExec(t, sysPool, `UPDATE sessions SET execution_started_at = now(), execution_deadline_at = now() + interval '5 minutes' WHERE id = $1`, sessionID)
	client := startHubControlClient(t, appPool, wdScope(f, f.devExec))

	work := wdWait(t, client, 1, 1)
	if len(work) != 1 {
		t.Fatalf("work count = %d, want 1", len(work))
	}
	item := work[0]
	if item.GetKind() != hubv1.WorkKind_WORK_KIND_QUEUED ||
		item.GetSessionId() != sessionID.String() ||
		item.GetTaskId() != taskID.String() ||
		item.GetHeadMessageId() != headID.String() ||
		item.GetWorktreeId() != f.wtExec.String() ||
		item.GetWorktreePath() != "/srv/work-discovery/exec" {
		t.Fatalf("unleased active work = %+v", item)
	}

	// The daemon follows discovery with SessionClaim + AcquireWorktreeLease;
	// an online-started row is already claimed on the task, so the claim is
	// idempotent and the lease acquisition takes the executor epoch.
	claim, err := client.SessionClaim(context.Background(), connect.NewRequest(&hubv1.SessionClaimRequest{
		TaskId:                  taskID.String(),
		SessionId:               sessionID.String(),
		ExecutionTimeoutSeconds: 300,
		IdempotencyKey:          "claim-active-" + uuid.NewString(),
	}))
	if err != nil || !claim.Msg.GetClaimed() {
		t.Fatalf("SessionClaim on unleased active session = %+v err=%v", claim, err)
	}
	lease, err := client.AcquireWorktreeLease(context.Background(), connect.NewRequest(&hubv1.AcquireWorktreeLeaseRequest{
		WorktreeId:     f.wtExec.String(),
		SessionId:      sessionID.String(),
		LeaseSeconds:   60,
		LeaseOwnerId:   "active-start-worker",
		IdempotencyKey: "lease-active-" + uuid.NewString(),
	}))
	if err != nil || !lease.Msg.GetAcquired() || lease.Msg.GetFencingToken() != 1 {
		t.Fatalf("AcquireWorktreeLease on unleased active session = %+v err=%v", lease, err)
	}

	// Once leased, the session carries a fencing token and is no longer offered
	// by discovery (the active worker owns it).
	wdExpectNone(t, client)
}

func TestWaitForWorkTasklessChildIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedWorkDiscoveryFixture(t, sysPool)

	queuedID, queuedHead := wdSession(t, sysPool, f, wdSessionOpts{
		status:     "queued",
		deviceID:   &f.devExec,
		worktreeID: &f.wtExec,
		head:       true,
	})
	activeID, activeHead := wdSession(t, sysPool, f, wdSessionOpts{
		status:     "active",
		deviceID:   &f.devExec,
		worktreeID: &f.wtExec,
		head:       true,
	})
	wdExec(t, sysPool,
		`UPDATE sessions SET execution_started_at = now(), execution_deadline_at = now() + interval '5 minutes' WHERE id = $1`,
		activeID)

	client := startHubControlClient(t, appPool, wdScope(f, f.devExec))
	work := wdWait(t, client, 1, 16)
	if len(work) != 2 {
		t.Fatalf("work count = %d, want 2: %+v", len(work), work)
	}
	want := map[string]uuid.UUID{queuedID.String(): queuedHead, activeID.String(): activeHead}
	for _, item := range work {
		if item.GetKind() != hubv1.WorkKind_WORK_KIND_QUEUED {
			t.Fatalf("kind = %v, want QUEUED", item.GetKind())
		}
		head, ok := want[item.GetSessionId()]
		if !ok {
			t.Fatalf("unexpected session %s", item.GetSessionId())
		}
		if item.GetTaskId() != "" {
			t.Fatalf("task_id = %q, want empty for task-less child", item.GetTaskId())
		}
		if item.GetHeadMessageId() != head.String() ||
			item.GetWorktreeId() != f.wtExec.String() ||
			item.GetWorktreePath() != "/srv/work-discovery/exec" {
			t.Fatalf("task-less child work = %+v", item)
		}
	}

	// Child sessions assigned to devExec must not be offered to another device.
	other := startHubControlClient(t, appPool, wdScope(f, f.devSecond))
	wdExpectNone(t, other)

	// Leasing a task-less queued child promotes it to active and records the
	// execution epoch; the active child is leased in place. Neither is offered
	// again once it carries a fencing token.
	for _, sessionID := range []uuid.UUID{queuedID, activeID} {
		lease, err := client.AcquireWorktreeLease(context.Background(), connect.NewRequest(&hubv1.AcquireWorktreeLeaseRequest{
			WorktreeId:     f.wtExec.String(),
			SessionId:      sessionID.String(),
			LeaseSeconds:   60,
			LeaseOwnerId:   "taskless-worker",
			IdempotencyKey: "lease-taskless-" + sessionID.String(),
		}))
		if err != nil || !lease.Msg.GetAcquired() || lease.Msg.GetFencingToken() == 0 {
			t.Fatalf("AcquireWorktreeLease(%s) = %+v err=%v", sessionID, lease, err)
		}
		var status string
		if err := db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT status FROM sessions WHERE id = $1`, sessionID).Scan(&status)
		}); err != nil {
			t.Fatalf("read promoted status: %v", err)
		}
		if status != "active" {
			t.Fatalf("session %s status = %q, want active", sessionID, status)
		}
		// Release lease so the next session in this loop can lease the shared
		// worktree; a leased session stays excluded from discovery.
		if _, err := client.ReleaseWorktreeLease(context.Background(), connect.NewRequest(&hubv1.ReleaseWorktreeLeaseRequest{
			WorktreeId:     f.wtExec.String(),
			SessionId:      sessionID.String(),
			FencingToken:   lease.Msg.GetFencingToken(),
			IdempotencyKey: "release-taskless-" + sessionID.String(),
		})); err != nil {
			t.Fatalf("ReleaseWorktreeLease(%s): %v", sessionID, err)
		}
	}
}

func TestWaitForWorkUnassignedQueuedIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedWorkDiscoveryFixture(t, sysPool)

	taskID := wdTask(t, sysPool, f, "Unassigned queued task", "backlog")
	sessionID, _ := wdSession(t, sysPool, f, wdSessionOpts{
		status:     "queued",
		worktreeID: &f.wtExec,
		taskID:     &taskID,
	})
	client := startHubControlClient(t, appPool, wdScope(f, f.devExec))

	work := wdWait(t, client, 1, 1)
	if len(work) != 1 || work[0].GetSessionId() != sessionID.String() {
		t.Fatalf("unassigned queued work = %+v, want session %s", work, sessionID)
	}
	if work[0].GetWorktreePath() != "/srv/work-discovery/exec" {
		t.Fatalf("worktree_path = %q", work[0].GetWorktreePath())
	}
}

func TestWaitForWorkPendingTurnIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedWorkDiscoveryFixture(t, sysPool)

	sessionID, headID := wdSession(t, sysPool, f, wdSessionOpts{
		status:     "waiting_input",
		deviceID:   &f.devExec,
		worktreeID: &f.wtExec,
		pending:    true,
		head:       true,
	})
	var beforePending time.Time
	if err := db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT pending_turn_at FROM sessions WHERE id = $1`, sessionID).Scan(&beforePending)
	}); err != nil {
		t.Fatalf("read pending_turn_at: %v", err)
	}

	client := startHubControlClient(t, appPool, wdScope(f, f.devExec))
	work := wdWait(t, client, 1, 1)
	if len(work) != 1 {
		t.Fatalf("work count = %d, want 1", len(work))
	}
	item := work[0]
	if item.GetKind() != hubv1.WorkKind_WORK_KIND_PENDING_TURN {
		t.Fatalf("kind = %v, want PENDING_TURN", item.GetKind())
	}
	if item.GetSessionId() != sessionID.String() || item.GetHeadMessageId() != headID.String() {
		t.Fatalf("session/head = %s/%s", item.GetSessionId(), item.GetHeadMessageId())
	}
	if item.GetWorktreePath() != "/srv/work-discovery/exec" || item.GetModelId() != f.modelID.String() ||
		item.GetSystemPrompt() != "You are the work-discovery agent." {
		t.Fatalf("projection = %+v", item)
	}
	if item.GetTaskId() != "" {
		t.Fatalf("task_id = %q, want empty for a task-less follow-up", item.GetTaskId())
	}

	// The follow-up must not be handed to a different device.
	other := startHubControlClient(t, appPool, wdScope(f, f.devSecond))
	wdExpectNone(t, other)

	// Discovery leaves the session idle; the lease acquire owns promotion.
	var (
		status  string
		pending time.Time
	)
	if err := db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT status, pending_turn_at FROM sessions WHERE id = $1`, sessionID).Scan(&status, &pending)
	}); err != nil {
		t.Fatalf("read post-call state: %v", err)
	}
	if status != "waiting_input" {
		t.Fatalf("status mutated by discovery: %q", status)
	}
	if !pending.Equal(beforePending) {
		t.Fatalf("pending_turn_at mutated: %s -> %s", beforePending, pending)
	}
}

func TestWaitForWorkExclusionsIntegration(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, sysPool *pgxpool.Pool, f *workDiscoveryFixture)
		call  func(t *testing.T, sysPool *pgxpool.Pool, f *workDiscoveryFixture) uuid.UUID
	}{
		{
			name: "offline device",
			setup: func(t *testing.T, sysPool *pgxpool.Pool, f *workDiscoveryFixture) {
				wdExec(t, sysPool, `UPDATE devices SET status = 'offline' WHERE id = $1`, f.devExec)
			},
			call: func(t *testing.T, sysPool *pgxpool.Pool, f *workDiscoveryFixture) uuid.UUID {
				taskID := wdTask(t, sysPool, f, "Offline device task", "backlog")
				_, _ = wdSession(t, sysPool, f, wdSessionOpts{status: "queued", deviceID: &f.devExec, worktreeID: &f.wtExec, taskID: &taskID})
				return f.devExec
			},
		},
		{
			name: "read-only grant",
			call: func(t *testing.T, sysPool *pgxpool.Pool, f *workDiscoveryFixture) uuid.UUID {
				taskID := wdTask(t, sysPool, f, "Read-only task", "backlog")
				_, _ = wdSession(t, sysPool, f, wdSessionOpts{status: "queued", deviceID: &f.devRO, worktreeID: &f.wtExec, taskID: &taskID})
				return f.devRO
			},
		},
		{
			name: "dependency blocked",
			call: func(t *testing.T, sysPool *pgxpool.Pool, f *workDiscoveryFixture) uuid.UUID {
				dep := wdTask(t, sysPool, f, "Unfinished dependency", "backlog")
				taskID := wdTask(t, sysPool, f, "Blocked task", "backlog")
				wdExec(t, sysPool, `INSERT INTO task_dependencies (task_id, depends_on_task_id, workspace_id) VALUES ($1, $2, $3)`, taskID, dep, f.workspace)
				_, _ = wdSession(t, sysPool, f, wdSessionOpts{status: "queued", deviceID: &f.devExec, worktreeID: &f.wtExec, taskID: &taskID})
				return f.devExec
			},
		},
		{
			name: "archived task",
			call: func(t *testing.T, sysPool *pgxpool.Pool, f *workDiscoveryFixture) uuid.UUID {
				taskID := wdTask(t, sysPool, f, "Archived task", "backlog")
				wdExec(t, sysPool, `UPDATE tasks SET archived_at = now() WHERE id = $1`, taskID)
				_, _ = wdSession(t, sysPool, f, wdSessionOpts{status: "queued", deviceID: &f.devExec, worktreeID: &f.wtExec, taskID: &taskID})
				return f.devExec
			},
		},
		{
			name: "task already has an active session",
			call: func(t *testing.T, sysPool *pgxpool.Pool, f *workDiscoveryFixture) uuid.UUID {
				taskID := wdTask(t, sysPool, f, "Claimed task", "backlog")
				_, _ = wdSession(t, sysPool, f, wdSessionOpts{status: "queued", deviceID: &f.devExec, worktreeID: &f.wtExec, taskID: &taskID})
				activeID, _ := wdSession(t, sysPool, f, wdSessionOpts{status: "completed", taskID: &taskID})
				wdExec(t, sysPool, `UPDATE tasks SET active_session_id = $2 WHERE id = $1`, taskID, activeID)
				return f.devExec
			},
		},
		{
			name: "waiting_input without a pending turn",
			call: func(t *testing.T, sysPool *pgxpool.Pool, f *workDiscoveryFixture) uuid.UUID {
				_, _ = wdSession(t, sysPool, f, wdSessionOpts{status: "waiting_input", deviceID: &f.devExec, worktreeID: &f.wtExec})
				return f.devExec
			},
		},
		{
			name: "workspace capacity full",
			setup: func(t *testing.T, sysPool *pgxpool.Pool, f *workDiscoveryFixture) {
				wdExec(t, sysPool, `UPDATE workspaces SET max_concurrent_sessions = 1 WHERE id = $1`, f.workspace)
			},
			call: func(t *testing.T, sysPool *pgxpool.Pool, f *workDiscoveryFixture) uuid.UUID {
				_, _ = wdSession(t, sysPool, f, wdSessionOpts{status: "active", deviceID: &f.devSecond})
				taskID := wdTask(t, sysPool, f, "Workspace-full task", "backlog")
				_, _ = wdSession(t, sysPool, f, wdSessionOpts{status: "queued", deviceID: &f.devExec, worktreeID: &f.wtExec, taskID: &taskID})
				return f.devExec
			},
		},
		{
			name: "device capacity full",
			setup: func(t *testing.T, sysPool *pgxpool.Pool, f *workDiscoveryFixture) {
				wdExec(t, sysPool, `UPDATE devices SET max_concurrent_sessions = 1 WHERE id = $1`, f.devExec)
			},
			call: func(t *testing.T, sysPool *pgxpool.Pool, f *workDiscoveryFixture) uuid.UUID {
				_, _ = wdSession(t, sysPool, f, wdSessionOpts{status: "active", deviceID: &f.devExec})
				taskID := wdTask(t, sysPool, f, "Device-full task", "backlog")
				_, _ = wdSession(t, sysPool, f, wdSessionOpts{status: "queued", deviceID: &f.devExec, worktreeID: &f.wtExec, taskID: &taskID})
				return f.devExec
			},
		},
		{
			name: "foreign device without a workspace grant",
			call: func(t *testing.T, sysPool *pgxpool.Pool, f *workDiscoveryFixture) uuid.UUID {
				taskID := wdTask(t, sysPool, f, "Foreign device task", "backlog")
				_, _ = wdSession(t, sysPool, f, wdSessionOpts{status: "queued", worktreeID: &f.wtExec, taskID: &taskID})
				return f.devOther
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sysPool, appPool := db.OpenTestPools(t)
			f := seedWorkDiscoveryFixture(t, sysPool)
			if tc.setup != nil {
				tc.setup(t, sysPool, f)
			}
			deviceID := tc.call(t, sysPool, f)
			client := startHubControlClient(t, appPool, wdScope(f, deviceID))
			wdExpectNone(t, client)
		})
	}
}

func wdExec(t *testing.T, pool *pgxpool.Pool, query string, args ...any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.WithSystemTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query, args...)
		return err
	}); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}

func TestWaitForWorkForeignWorktreePathNotLeaked(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedWorkDiscoveryFixture(t, sysPool)

	taskID := wdTask(t, sysPool, f, "Foreign worktree task", "backlog")
	// Assigned to devExec but the worktree is hosted by devSecond.
	sessionID, _ := wdSession(t, sysPool, f, wdSessionOpts{
		status:     "queued",
		deviceID:   &f.devExec,
		worktreeID: &f.wtSecond,
		taskID:     &taskID,
	})
	client := startHubControlClient(t, appPool, wdScope(f, f.devExec))

	work := wdWait(t, client, 1, 1)
	if len(work) != 1 || work[0].GetSessionId() != sessionID.String() {
		t.Fatalf("work = %+v", work)
	}
	if work[0].GetWorktreeId() != f.wtSecond.String() {
		t.Fatalf("worktree_id = %s, want %s", work[0].GetWorktreeId(), f.wtSecond)
	}
	if work[0].GetWorktreePath() != "" {
		t.Fatalf("leaked another device's worktree path: %q", work[0].GetWorktreePath())
	}
}

func TestWaitForWorkLimitAndPriority(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedWorkDiscoveryFixture(t, sysPool)

	taskID := wdTask(t, sysPool, f, "Queued task", "backlog")
	queuedID, _ := wdSession(t, sysPool, f, wdSessionOpts{
		status:     "queued",
		deviceID:   &f.devExec,
		worktreeID: &f.wtExec,
		taskID:     &taskID,
		createdAt:  time.Now().Add(-time.Minute),
	})
	pendingID, _ := wdSession(t, sysPool, f, wdSessionOpts{
		status:     "waiting_input",
		deviceID:   &f.devExec,
		worktreeID: &f.wtExec,
		pending:    true,
	})
	client := startHubControlClient(t, appPool, wdScope(f, f.devExec))

	// Pending turns are user-visible follow-ups and win the single slot.
	first := wdWait(t, client, 1, 1)
	if len(first) != 1 || first[0].GetSessionId() != pendingID.String() || first[0].GetKind() != hubv1.WorkKind_WORK_KIND_PENDING_TURN {
		t.Fatalf("limit=1 work = %+v, want the pending turn %s", first, pendingID)
	}
	both := wdWait(t, client, 1, 16)
	if len(both) != 2 {
		t.Fatalf("limit=16 work count = %d, want 2", len(both))
	}
	if both[0].GetSessionId() != pendingID.String() || both[1].GetSessionId() != queuedID.String() {
		t.Fatalf("priority order = %s,%s", both[0].GetSessionId(), both[1].GetSessionId())
	}
}

func TestWaitForWorkApprovalResumeLane(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedWorkDiscoveryFixture(t, sysPool)

	sessionID, _ := wdSession(t, sysPool, f, wdSessionOpts{
		status:     "waiting_approval",
		deviceID:   &f.devExec,
		worktreeID: &f.wtExec,
	})
	batchID := uuid.New()
	blockID := uuid.New()
	msgID := uuid.New()
	if err := db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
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
				id, message_id, session_id, workspace_id, seq_index, block_type, tool_call_id
			) VALUES ($1, $2, $3, $4, 0, 'tool_use', 'call_1')`,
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
		t.Fatalf("seed approval resume session: %v", err)
	}
	client := startHubControlClient(t, appPool, wdScope(f, f.devExec))

	work := wdWait(t, client, 1, 1)
	if len(work) != 1 {
		t.Fatalf("work = %+v, want approval resume", work)
	}
	item := work[0]
	if item.GetSessionId() != sessionID.String() || item.GetKind() != hubv1.WorkKind_WORK_KIND_APPROVAL_RESUME {
		t.Fatalf("item = %+v, want APPROVAL_RESUME for %s", item, sessionID)
	}
	if item.GetApprovalBatchId() != batchID.String() {
		t.Fatalf("approval batch = %q, want %s", item.GetApprovalBatchId(), batchID)
	}
	if item.GetApprovalExpectedFencingToken() != 4 {
		t.Fatalf("approval fencing token = %d, want session epoch 4", item.GetApprovalExpectedFencingToken())
	}
	if item.GetWorktreePath() == "" {
		t.Fatalf("worktree path missing for hosted worktree: %+v", item)
	}

	// While a live node holds the worktree lease, discovery must not hand the
	// same approval pause to another worker.
	wdExec(t, sysPool, `UPDATE worktrees SET lease_session_id = $2, lease_device_id = $3,
		lease_expires_at = now() + interval '1 minute' WHERE id = $1`,
		f.wtExec, sessionID, f.devExec)
	wdExpectNone(t, client)
	wdExec(t, sysPool, `UPDATE worktrees SET lease_session_id = NULL, lease_device_id = NULL,
		lease_expires_at = NULL WHERE id = $1`, f.wtExec)

	// A decision that lands while no node is running (active + approved) must
	// still be discovered so the restarted node executes it exactly once.
	wdExec(t, sysPool, `UPDATE tool_approvals SET status = 'approved', decided_at = now() WHERE approval_batch_id = $1`, batchID)
	wdExec(t, sysPool, `UPDATE sessions SET status = 'active' WHERE id = $1`, sessionID)
	work = wdWait(t, client, 1, 1)
	if len(work) != 1 || work[0].GetKind() != hubv1.WorkKind_WORK_KIND_APPROVAL_RESUME {
		t.Fatalf("resolved approval work = %+v", work)
	}

	// Once a tool_result is persisted on the active branch and the head advances
	// to it, the session is no longer a dangling approval and must not be
	// offered again.
	resultMsg := uuid.New()
	wdExec(t, sysPool, `INSERT INTO messages (id, session_id, workspace_id, role, status, parent_id)
		VALUES ($1, $2, $3, 'tool', 'completed', $4)`, resultMsg, sessionID, f.workspace, msgID)
	wdExec(t, sysPool, `INSERT INTO message_blocks (
		id, message_id, session_id, workspace_id, seq_index, block_type, tool_call_id
	) VALUES ($1, $2, $3, $4, 0, 'tool_result', 'call_1')`,
		uuid.New(), resultMsg, sessionID, f.workspace)
	wdExec(t, sysPool, `UPDATE sessions SET head_message_id = $2 WHERE id = $1`, sessionID, resultMsg)
	wdExpectNone(t, client)
}

func TestWaitForWorkRequiresDevice(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedWorkDiscoveryFixture(t, sysPool)

	ws := f.workspace
	userClient := startHubControlClient(t, appPool, db.Scope{UserID: &f.userID, WorkspaceID: &ws})
	_, err := userClient.WaitForWork(context.Background(), connect.NewRequest(&hubv1.WaitForWorkRequest{TimeoutSeconds: 1}))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("user-only WaitForWork error = %v, want PermissionDenied", err)
	}
}

func TestWaitForWorkTimeoutReturnsEmpty(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedWorkDiscoveryFixture(t, sysPool)
	client := startHubControlClient(t, appPool, wdScope(f, f.devExec))

	started := time.Now()
	work := wdWait(t, client, 1, 1)
	elapsed := time.Since(started)
	if len(work) != 0 {
		t.Fatalf("expected empty work, got %+v", work)
	}
	if elapsed < 900*time.Millisecond {
		t.Fatalf("timeout ended early: %s", elapsed)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("timeout is not bounded: %s", elapsed)
	}
}
