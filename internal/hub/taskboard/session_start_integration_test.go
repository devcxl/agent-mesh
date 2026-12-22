package taskboard

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	"github.com/devcxl/agent-mesh/internal/db"
)

func setTaskDescription(t *testing.T, h *queueDispatchHarness, taskID uuid.UUID, description string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.WithSystemTx(ctx, h.sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE tasks SET description = $2 WHERE id = $1`, taskID, description)
		return err
	}); err != nil {
		t.Fatalf("set task description: %v", err)
	}
}

func setWorkspaceSessionLimit(t *testing.T, h *queueDispatchHarness, limit int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.WithSystemTx(ctx, h.sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE workspaces SET max_concurrent_sessions = $2 WHERE id = $1`, h.f.wsID, limit)
		return err
	}); err != nil {
		t.Fatalf("set workspace limit: %v", err)
	}
}

func countOpenTaskSessions(t *testing.T, h *queueDispatchHarness, taskID uuid.UUID) int {
	t.Helper()
	return taskGraphScalar[int](t, h.sysPool, `
		SELECT count(*)::int FROM sessions
		WHERE task_id = $1
		  AND status IN ('queued','active','waiting_approval','paused','waiting_input')`, taskID)
}

func activeSessionCount(t *testing.T, h *queueDispatchHarness) int {
	t.Helper()
	return taskGraphScalar[int](t, h.sysPool, `
		SELECT count(*)::int FROM sessions
		WHERE workspace_id = $1 AND status IN ('active','waiting_approval','paused')`, h.f.wsID)
}

type persistedInstruction struct {
	messageID uuid.UUID
	role      string
	status    string
	parentID  *uuid.UUID
	headID    *uuid.UUID
	blockType string
	seqIndex  int32
	content   string
	blocks    int
}

func readInstruction(t *testing.T, h *queueDispatchHarness, sessionID uuid.UUID) persistedInstruction {
	t.Helper()
	var out persistedInstruction
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := h.sysPool.QueryRow(ctx, `
		SELECT m.id, m.role, m.status, m.parent_id, s.head_message_id,
		       mb.block_type, mb.seq_index, mb.content,
		       (SELECT count(*)::int FROM message_blocks b WHERE b.message_id = m.id)
		FROM messages m
		JOIN sessions s ON s.id = m.session_id
		JOIN message_blocks mb ON mb.message_id = m.id AND mb.seq_index = 0
		WHERE m.session_id = $1 AND m.role = 'user'
		ORDER BY m.created_at ASC, m.id ASC
		LIMIT 1`,
		sessionID,
	).Scan(&out.messageID, &out.role, &out.status, &out.parentID, &out.headID,
		&out.blockType, &out.seqIndex, &out.content, &out.blocks); err != nil {
		t.Fatalf("read instruction: %v", err)
	}
	return out
}

// TestUnifiedStartQueuedDispatchHonoursWorkspaceCapacity pins that a queued
// backlog cannot all become active when max_concurrent_sessions is 1, and that
// releasing the first session lets exactly the next one start.
func TestUnifiedStartQueuedDispatchHonoursWorkspaceCapacity(t *testing.T) {
	h := newQueueDispatchHarness(t)
	setWorkspaceSessionLimit(t, h, 1)

	taskA := taskGraphAddTask(t, h.sysPool, h.f, "capacity A", "ready", nil, &h.f.offlineDev)
	taskB := taskGraphAddTask(t, h.sysPool, h.f, "capacity B", "ready", nil, &h.f.offlineDev)
	for _, id := range []uuid.UUID{taskA, taskB} {
		resp, err := h.start(t, &taskv1.StartTaskSessionRequest{
			WorkspaceId:       h.f.wsID.String(),
			TaskId:            id.String(),
			PreferredDeviceId: h.f.offlineDev.String(),
			IdempotencyKey:    "capacity-queue-" + id.String(),
		})
		if err != nil {
			t.Fatalf("queue start %s: %v", id, err)
		}
		if !resp.GetQueued() {
			t.Fatalf("start %s was not queued: %+v", id, resp)
		}
	}
	if got := activeSessionCount(t, h); got != 0 {
		t.Fatalf("queued starts became active: %d", got)
	}

	taskGraphSetDeviceStatus(t, h.sysPool, h.f.offlineDev, "online")

	first, err := h.svc.DispatchQueued(context.Background(), h.f.wsID, 10)
	if err != nil {
		t.Fatalf("first dispatch: %v", err)
	}
	if len(first.Claimed) != 1 {
		t.Fatalf("first dispatch claimed %d sessions, want 1: %+v", len(first.Claimed), first)
	}
	if got := activeSessionCount(t, h); got != 1 {
		t.Fatalf("active sessions after first dispatch = %d, want 1", got)
	}
	if len(first.Failures) == 0 || !strings.Contains(first.Failures[0].Reason, "workspace concurrency") {
		t.Fatalf("capacity-blocked row was not surfaced: %+v", first.Failures)
	}

	// Two queued rows remain dispatchable; the blocked one is still queued.
	var queued int
	if err := h.sysPool.QueryRow(context.Background(), `
		SELECT count(*)::int FROM sessions
		WHERE workspace_id = $1 AND status = 'queued'`, h.f.wsID).Scan(&queued); err != nil {
		t.Fatalf("count queued: %v", err)
	}
	if queued != 1 {
		t.Fatalf("queued rows = %d, want 1 (the blocked task stays queued)", queued)
	}

	// Release the running session and dispatch again: the second task starts.
	firstSession := first.Claimed[0].SessionID
	if _, err := h.board.FinishTaskSession(context.Background(), h.f.wsID, firstSession, "completed", "capacity test", nil, nil); err != nil {
		t.Fatalf("finish first session: %v", err)
	}
	second, err := h.svc.DispatchQueued(context.Background(), h.f.wsID, 10)
	if err != nil {
		t.Fatalf("second dispatch: %v", err)
	}
	if len(second.Claimed) != 1 {
		t.Fatalf("second dispatch claimed %d sessions, want 1: %+v", len(second.Claimed), second)
	}
	if got := activeSessionCount(t, h); got != 1 {
		t.Fatalf("active sessions after second dispatch = %d, want 1", got)
	}
	if got := countOpenTaskSessions(t, h, taskA) + countOpenTaskSessions(t, h, taskB); got > 2 {
		t.Fatalf("open sessions across both tasks = %d", got)
	}
}

// TestUnifiedStartConcurrentDispatchNeverExceedsLimit runs two dispatch passes
// at once against the same backlog.
func TestUnifiedStartConcurrentDispatchNeverExceedsLimit(t *testing.T) {
	h := newQueueDispatchHarness(t)
	setWorkspaceSessionLimit(t, h, 1)

	for i := 0; i < 2; i++ {
		task := taskGraphAddTask(t, h.sysPool, h.f, "concurrent capacity", "ready", nil, &h.f.offlineDev)
		if _, err := h.start(t, &taskv1.StartTaskSessionRequest{
			WorkspaceId:       h.f.wsID.String(),
			TaskId:            task.String(),
			PreferredDeviceId: h.f.offlineDev.String(),
		}); err != nil {
			t.Fatalf("queue start: %v", err)
		}
	}
	taskGraphSetDeviceStatus(t, h.sysPool, h.f.offlineDev, "online")

	var (
		wg      sync.WaitGroup
		reports [2]DispatchReport
		errs    [2]error
		start   = make(chan struct{})
	)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			reports[i], errs[i] = h.svc.DispatchQueued(context.Background(), h.f.wsID, 10)
		}(i)
	}
	close(start)
	wg.Wait()

	claimed := 0
	for i := range reports {
		if errs[i] != nil {
			t.Fatalf("concurrent dispatch %d: %v", i, errs[i])
		}
		claimed += len(reports[i].Claimed)
	}
	if claimed != 1 {
		t.Fatalf("concurrent dispatch claimed %d sessions, want 1: %+v", claimed, reports)
	}
	if got := activeSessionCount(t, h); got != 1 {
		t.Fatalf("active sessions = %d, want 1", got)
	}
}

// TestUnifiedStartNewKeyReusesQueuedSession proves a second start with a fresh
// idempotency key does not create a duplicate: it returns the queued row (and
// promotes it when the device is online), and the partial unique index also
// blocks a manual duplicate.
func TestUnifiedStartNewKeyReusesQueuedSession(t *testing.T) {
	h := newQueueDispatchHarness(t)
	task := taskGraphAddTask(t, h.sysPool, h.f, "reuse queued", "ready", nil, &h.f.offlineDev)

	queued, err := h.start(t, &taskv1.StartTaskSessionRequest{
		WorkspaceId:       h.f.wsID.String(),
		TaskId:            task.String(),
		PreferredDeviceId: h.f.offlineDev.String(),
		IdempotencyKey:    "reuse-key-a",
	})
	if err != nil || !queued.GetQueued() {
		t.Fatalf("queue start = %+v, %v", queued, err)
	}
	queuedID := queued.GetQueuedSessionId()

	again, err := h.start(t, &taskv1.StartTaskSessionRequest{
		WorkspaceId:       h.f.wsID.String(),
		TaskId:            task.String(),
		PreferredDeviceId: h.f.offlineDev.String(),
		IdempotencyKey:    "reuse-key-b",
	})
	if err != nil {
		t.Fatalf("second start while offline: %v", err)
	}
	if !again.GetReused() || again.GetExistingSessionId() != queuedID || again.GetSessionId() != queuedID {
		t.Fatalf("second start did not reuse the queued session: %+v", again)
	}
	if !again.GetQueued() {
		t.Fatalf("offline reuse should stay queued: %+v", again)
	}
	if got := countOpenTaskSessions(t, h, task); got != 1 {
		t.Fatalf("open sessions = %d, want 1", got)
	}

	// Same task, now online, new key: the queued row is promoted in place.
	taskGraphSetDeviceStatus(t, h.sysPool, h.f.offlineDev, "online")
	promoted, err := h.start(t, &taskv1.StartTaskSessionRequest{
		WorkspaceId:       h.f.wsID.String(),
		TaskId:            task.String(),
		PreferredDeviceId: h.f.offlineDev.String(),
		IdempotencyKey:    "reuse-key-c",
	})
	if err != nil {
		t.Fatalf("online start reusing queued session: %v", err)
	}
	if !promoted.GetReused() || promoted.GetExistingSessionId() != queuedID || promoted.GetSessionId() != queuedID {
		t.Fatalf("online start did not reuse the queued session: %+v", promoted)
	}
	if promoted.GetQueued() || promoted.GetSessionStatus() != "active" {
		t.Fatalf("online reuse did not promote: %+v", promoted)
	}
	if got := countOpenTaskSessions(t, h, task); got != 1 {
		t.Fatalf("open sessions after promotion = %d, want 1", got)
	}

	// The database invariant rejects a second open row even if a caller bypasses
	// the service.
	err = db.WithSystemTx(context.Background(), h.sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO sessions (id, workspace_id, agent_id, device_id, task_id, title, status)
			VALUES ($1, $2, $3, $4, $5, 'duplicate', 'queued')`,
			uuid.New(), h.f.wsID, h.f.agentID, h.f.offlineDev, task)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "uq_sessions_open_task") {
		t.Fatalf("duplicate open session insert = %v, want unique-index violation", err)
	}
}

// TestUnifiedStartPersistsFirstUserInstruction covers online and queued paths,
// redaction, title fallback, the size bound and idempotent replay.
func TestUnifiedStartPersistsFirstUserInstruction(t *testing.T) {
	h := newQueueDispatchHarness(t)
	// Built at runtime so the secret-shaped test value is not committed as a
	// literal (the CI gitleaks scan would flag it); the redactor still matches it.
	secret := "ghp_" + "1234567890abcdef12345678"
	task := taskGraphAddTask(t, h.sysPool, h.f, "instruction task", "ready", nil, &h.f.onlineDev)
	setTaskDescription(t, h, task, "Start with token "+secret+" and explain the plan.")

	resp, err := h.start(t, &taskv1.StartTaskSessionRequest{
		WorkspaceId:    h.f.wsID.String(),
		TaskId:         task.String(),
		IdempotencyKey: "instruction-online",
	})
	if err != nil || resp.GetQueued() {
		t.Fatalf("online start = %+v, %v", resp, err)
	}
	sessionID := uuid.MustParse(resp.GetSessionId())
	instr := readInstruction(t, h, sessionID)
	if instr.role != "user" || instr.status != "completed" {
		t.Fatalf("instruction = %+v, want user/completed", instr)
	}
	if instr.parentID != nil {
		t.Fatalf("instruction parent = %v, want NULL", instr.parentID)
	}
	if instr.headID == nil || *instr.headID != instr.messageID {
		t.Fatalf("head = %v, want instruction %s", instr.headID, instr.messageID)
	}
	if instr.blockType != "text" || instr.seqIndex != 0 || instr.blocks != 1 {
		t.Fatalf("instruction block = %+v", instr)
	}
	if !strings.Contains(instr.content, "[REDACTED]") || strings.Contains(instr.content, secret) {
		t.Fatalf("instruction was not redacted: %q", instr.content)
	}
	if instr.content != "Start with token [REDACTED] and explain the plan." {
		t.Fatalf("instruction content = %q", instr.content)
	}
	events := h.instructions.snapshot()
	if len(events) != 1 || events[0].SessionID != sessionID || events[0].MessageID != instr.messageID || events[0].Content != instr.content {
		t.Fatalf("post-commit instruction events = %+v, want one for %s", events, sessionID)
	}

	// Replay with the same and then a new key: both reuse the row and must not
	// duplicate the message/block.
	for _, key := range []string{"instruction-online", "instruction-online-2"} {
		replay, err := h.start(t, &taskv1.StartTaskSessionRequest{
			WorkspaceId:    h.f.wsID.String(),
			TaskId:         task.String(),
			IdempotencyKey: key,
		})
		if err != nil {
			t.Fatalf("replay %s: %v", key, err)
		}
		if replay.GetSessionId() != resp.GetSessionId() {
			t.Fatalf("replay %s created a different session: %s", key, replay.GetSessionId())
		}
	}
	var messageCount, blockCount int
	if err := h.sysPool.QueryRow(context.Background(), `
		SELECT (SELECT count(*)::int FROM messages WHERE session_id = $1),
		       (SELECT count(*)::int FROM message_blocks WHERE session_id = $1)`,
		sessionID).Scan(&messageCount, &blockCount); err != nil {
		t.Fatalf("count instruction rows: %v", err)
	}
	if messageCount != 1 || blockCount != 1 {
		t.Fatalf("replay duplicated the instruction: messages=%d blocks=%d", messageCount, blockCount)
	}

	// Empty description falls back to the title and survives queued dispatch.
	fallback := taskGraphAddTask(t, h.sysPool, h.f, "title fallback task", "ready", nil, &h.f.offlineDev)
	queued, err := h.start(t, &taskv1.StartTaskSessionRequest{
		WorkspaceId:       h.f.wsID.String(),
		TaskId:            fallback.String(),
		PreferredDeviceId: h.f.offlineDev.String(),
	})
	if err != nil || !queued.GetQueued() {
		t.Fatalf("fallback queue start = %+v, %v", queued, err)
	}
	fallbackSession := uuid.MustParse(queued.GetQueuedSessionId())
	fallbackInstr := readInstruction(t, h, fallbackSession)
	if fallbackInstr.content != "title fallback task" {
		t.Fatalf("fallback content = %q, want title", fallbackInstr.content)
	}
	taskGraphSetDeviceStatus(t, h.sysPool, h.f.offlineDev, "online")
	if report, err := h.svc.DispatchQueued(context.Background(), h.f.wsID, 10); err != nil || len(report.Claimed) == 0 {
		t.Fatalf("dispatch fallback: %v %+v", err, report)
	}
	afterDispatch := readInstruction(t, h, fallbackSession)
	if afterDispatch.messageID != fallbackInstr.messageID || afterDispatch.content != fallbackInstr.content {
		t.Fatalf("dispatch changed the instruction: before=%+v after=%+v", fallbackInstr, afterDispatch)
	}
	queuedEvents := 0
	for _, ev := range h.instructions.snapshot() {
		if ev.SessionID == fallbackSession {
			queuedEvents++
		}
	}
	if queuedEvents != 1 {
		t.Fatalf("fallback session instruction events = %d, want 1 (queue creation only)", queuedEvents)
	}

	// Oversized descriptions are bounded at 256 KiB.
	big := taskGraphAddTask(t, h.sysPool, h.f, "big instruction", "ready", nil, &h.f.onlineDev)
	setTaskDescription(t, h, big, strings.Repeat("x", maxInitialInstructionBytes+4096))
	bigResp, err := h.start(t, &taskv1.StartTaskSessionRequest{
		WorkspaceId: h.f.wsID.String(),
		TaskId:      big.String(),
	})
	if err != nil {
		t.Fatalf("big start: %v", err)
	}
	bigInstr := readInstruction(t, h, uuid.MustParse(bigResp.GetSessionId()))
	if len(bigInstr.content) > maxInitialInstructionBytes {
		t.Fatalf("instruction length = %d, want <= %d", len(bigInstr.content), maxInitialInstructionBytes)
	}
}

// TestUnifiedStartChildDispatchHonoursCapacity proves task-less child sessions
// created by session_create share the same ceiling.
func TestUnifiedStartChildDispatchHonoursCapacity(t *testing.T) {
	h := newQueueDispatchHarness(t)
	setWorkspaceSessionLimit(t, h, 1)
	taskGraphSetDeviceStatus(t, h.sysPool, h.f.onlineDev, "online")

	task := taskGraphAddTask(t, h.sysPool, h.f, "child capacity parent", "ready", nil, &h.f.onlineDev)
	parent, err := h.start(t, &taskv1.StartTaskSessionRequest{
		WorkspaceId: h.f.wsID.String(),
		TaskId:      task.String(),
	})
	if err != nil || parent.GetQueued() {
		t.Fatalf("parent start = %+v, %v", parent, err)
	}
	parentID := uuid.MustParse(parent.GetSessionId())

	childID := uuid.New()
	if err := db.WithSystemTx(context.Background(), h.sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO sessions (id, workspace_id, agent_id, device_id, parent_session_id, title, status)
			VALUES ($1, $2, $3, $4, $5, 'queued child', 'queued')`,
			childID, h.f.wsID, h.f.agentID, h.f.onlineDev, parentID)
		return err
	}); err != nil {
		t.Fatalf("insert queued child: %v", err)
	}

	report, err := h.svc.DispatchQueued(context.Background(), h.f.wsID, 10)
	if err != nil {
		t.Fatalf("dispatch child over capacity: %v", err)
	}
	if len(report.Claimed) != 0 {
		t.Fatalf("child was claimed over capacity: %+v", report.Claimed)
	}
	if got := taskGraphScalar[string](t, h.sysPool, `SELECT status FROM sessions WHERE id = $1`, childID); got != "queued" {
		t.Fatalf("child status = %s, want queued", got)
	}

	if _, err := h.board.FinishTaskSession(context.Background(), h.f.wsID, parentID, "completed", "child capacity", nil, nil); err != nil {
		t.Fatalf("finish parent: %v", err)
	}
	report, err = h.svc.DispatchQueued(context.Background(), h.f.wsID, 10)
	if err != nil {
		t.Fatalf("dispatch child after release: %v", err)
	}
	if len(report.Claimed) != 1 || report.Claimed[0].SessionID != childID {
		t.Fatalf("child dispatch after release = %+v", report)
	}
	if got := taskGraphScalar[string](t, h.sysPool, `SELECT status FROM sessions WHERE id = $1`, childID); got != "active" {
		t.Fatalf("child status = %s, want active", got)
	}
}

// TestUnifiedStartDeviceCapacityIsEnforced covers the per-device ceiling at the
// claim point, including queued dispatch.
func TestUnifiedStartDeviceCapacityIsEnforced(t *testing.T) {
	h := newQueueDispatchHarness(t)
	if err := db.WithSystemTx(context.Background(), h.sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE devices SET max_concurrent_sessions = 1 WHERE id = $1`, h.f.onlineDev)
		return err
	}); err != nil {
		t.Fatalf("set device limit: %v", err)
	}

	taskA := taskGraphAddTask(t, h.sysPool, h.f, "device A", "ready", nil, &h.f.onlineDev)
	taskB := taskGraphAddTask(t, h.sysPool, h.f, "device B", "ready", nil, &h.f.onlineDev)
	if _, err := h.start(t, &taskv1.StartTaskSessionRequest{
		WorkspaceId:    h.f.wsID.String(),
		TaskId:         taskA.String(),
		IdempotencyKey: "device-a",
	}); err != nil {
		t.Fatalf("first start: %v", err)
	}
	_, err := h.start(t, &taskv1.StartTaskSessionRequest{
		WorkspaceId:    h.f.wsID.String(),
		TaskId:         taskB.String(),
		IdempotencyKey: "device-b",
	})
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "device concurrency") {
		t.Fatalf("second start on full device = %v, want device concurrency FailedPrecondition", err)
	}
	if got := countOpenTaskSessions(t, h, taskB); got != 0 {
		t.Fatalf("failed start left %d open sessions for task B", got)
	}
}

// TestStartTaskSessionResponseCarriesResolvedBinding pins that a desktop receives
// the effective worktree and routed device from the start response instead of
// having to read Hub tables to build manual agent-node arguments.
func TestStartTaskSessionResponseCarriesResolvedBinding(t *testing.T) {
	h := newQueueDispatchHarness(t)
	wtID := uuid.New()
	if err := db.WithSystemTx(context.Background(), h.sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO worktrees (id, workspace_id, device_id, name, local_path, branch_name, base_branch, base_commit_sha, is_main)
			VALUES ($1, $2, $3, 'binding-wt', '/tmp/binding-wt', 'main', 'main', 'abc1234', true)`,
			wtID, h.f.wsID, h.f.onlineDev)
		return err
	}); err != nil {
		t.Fatalf("insert worktree: %v", err)
	}
	task := taskGraphAddTask(t, h.sysPool, h.f, "binding task", "ready", nil, &h.f.onlineDev)
	resp, err := h.start(t, &taskv1.StartTaskSessionRequest{
		WorkspaceId:       h.f.wsID.String(),
		TaskId:            task.String(),
		PreferredDeviceId: h.f.onlineDev.String(),
		IdempotencyKey:    "binding-start-" + task.String(),
	})
	if err != nil {
		t.Fatalf("StartTaskSession: %v", err)
	}
	if resp.GetQueued() {
		t.Fatalf("online start queued unexpectedly: %+v", resp)
	}
	if resp.GetWorktreeId() != wtID.String() || resp.GetDeviceId() != h.f.onlineDev.String() {
		t.Fatalf("binding worktree/device = %q/%q, want %s/%s",
			resp.GetWorktreeId(), resp.GetDeviceId(), wtID, h.f.onlineDev)
	}

	// A reused start returns the same binding without creating another session.
	again, err := h.start(t, &taskv1.StartTaskSessionRequest{
		WorkspaceId:       h.f.wsID.String(),
		TaskId:            task.String(),
		PreferredDeviceId: h.f.onlineDev.String(),
		IdempotencyKey:    "binding-start-reuse-" + task.String(),
	})
	if err != nil {
		t.Fatalf("reused StartTaskSession: %v", err)
	}
	if !again.GetReused() || again.GetWorktreeId() != wtID.String() || again.GetDeviceId() != h.f.onlineDev.String() {
		t.Fatalf("reused binding = %+v", again)
	}
}
