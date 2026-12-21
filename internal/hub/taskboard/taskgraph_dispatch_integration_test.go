package taskboard

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	"github.com/devcxl/agent-mesh/internal/db"
)

type recordingInstructionPublisher struct {
	mu     sync.Mutex
	events []SessionInstruction
}

func (p *recordingInstructionPublisher) publish(_ context.Context, sessionID, messageID uuid.UUID, content string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = append(p.events, SessionInstruction{SessionID: sessionID, MessageID: messageID, Content: content})
}

func (p *recordingInstructionPublisher) snapshot() []SessionInstruction {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]SessionInstruction(nil), p.events...)
}

type queueDispatchHarness struct {
	board        *BoardService
	svc          *TaskGraphService
	pub          *taskGraphRecordingPublisher
	instructions *recordingInstructionPublisher
	f            taskGraphFixture
	sysPool      *pgxpool.Pool
	appPool      *pgxpool.Pool
}

func newQueueDispatchHarness(t *testing.T) *queueDispatchHarness {
	t.Helper()
	sysPool, appPool := db.OpenTestPools(t)
	f := seedTaskGraphFixture(t, sysPool)
	pub := &taskGraphRecordingPublisher{}
	instructions := &recordingInstructionPublisher{}
	svc, err := NewTaskGraphService(appPool, WithTaskGraphEventPublisher(pub))
	if err != nil {
		t.Fatalf("NewTaskGraphService: %v", err)
	}
	board, err := NewBoardService(appPool,
		WithBoardEventPublisher(pub),
		WithBoardDependencyService(svc),
		WithBoardSessionInstructionPublisher(instructions.publish))
	if err != nil {
		t.Fatalf("NewBoardService: %v", err)
	}
	return &queueDispatchHarness{board: board, svc: svc, pub: pub, instructions: instructions, f: f, sysPool: sysPool, appPool: appPool}
}

func (h *queueDispatchHarness) start(t *testing.T, req *taskv1.StartTaskSessionRequest) (*taskv1.StartTaskSessionResponse, error) {
	t.Helper()
	resp, err := h.board.StartTaskSession(h.f.ctx(), connect.NewRequest(req))
	if err != nil {
		return nil, err
	}
	return resp.Msg, nil
}

func TestBoardStartQueuesOfflineDeviceAndIsIdempotent(t *testing.T) {
	h := newQueueDispatchHarness(t)
	task := taskGraphAddTask(t, h.sysPool, h.f, "queued", "ready", nil, &h.f.offlineDev)

	req := &taskv1.StartTaskSessionRequest{
		WorkspaceId:       h.f.wsID.String(),
		TaskId:            task.String(),
		PreferredDeviceId: h.f.offlineDev.String(),
		IdempotencyKey:    "queue-start-1",
	}
	resp, err := h.start(t, req)
	if err != nil {
		t.Fatalf("StartTaskSession: %v", err)
	}
	if !resp.GetQueued() || resp.GetSessionStatus() != "queued" {
		t.Fatalf("response not queued: %+v", resp)
	}
	if resp.GetQueuedSessionId() == "" || resp.GetQueuedSessionId() != resp.GetSessionId() {
		t.Fatalf("queued session id = %q / session id = %q", resp.GetQueuedSessionId(), resp.GetSessionId())
	}
	if resp.GetQueueReason() == "" {
		t.Fatal("missing queue reason")
	}
	if resp.GetExecutionDeadlineAt() != nil {
		t.Fatal("queued start must not set an execution deadline")
	}
	if resp.GetTask().GetActiveSessionId() != "" {
		t.Fatalf("queued start claimed the task: %s", resp.GetTask().GetActiveSessionId())
	}

	queuedID := uuid.MustParse(resp.GetQueuedSessionId())
	if status := taskGraphScalar[string](t, h.sysPool, `SELECT status FROM sessions WHERE id = $1`, queuedID); status != "queued" {
		t.Fatalf("session status = %s", status)
	}
	if !taskGraphScalar[bool](t, h.sysPool, `SELECT execution_deadline_at IS NULL AND execution_started_at IS NULL FROM sessions WHERE id = $1`, queuedID) {
		t.Fatal("queued session must not claim execution")
	}
	if n := taskGraphScalar[int64](t, h.sysPool, `SELECT count(*) FROM sessions WHERE task_id = $1`, task); n != 1 {
		t.Fatalf("queued sessions = %d, want 1", n)
	}
	if n := taskGraphScalar[int64](t, h.sysPool,
		`SELECT count(*) FROM task_events WHERE task_id = $1 AND payload->>'kind' = $2`, task, TaskGraphEventKindSessionQueued); n != 1 {
		t.Fatalf("session_queued events = %d, want 1", n)
	}
	if h.pub.count() == 0 {
		t.Fatal("expected published board events")
	}

	// Same idempotency key replays the cached queued response.
	replay, err := h.start(t, req)
	if err != nil {
		t.Fatalf("idempotent replay: %v", err)
	}
	if replay.GetQueuedSessionId() != resp.GetQueuedSessionId() {
		t.Fatalf("replay session id = %q, want %q", replay.GetQueuedSessionId(), resp.GetQueuedSessionId())
	}

	// A different key still reuses the existing queued row instead of duplicating it.
	again, err := h.start(t, &taskv1.StartTaskSessionRequest{
		WorkspaceId:       h.f.wsID.String(),
		TaskId:            task.String(),
		PreferredDeviceId: h.f.offlineDev.String(),
		IdempotencyKey:    "queue-start-2",
	})
	if err != nil {
		t.Fatalf("second start: %v", err)
	}
	if again.GetQueuedSessionId() != resp.GetQueuedSessionId() {
		t.Fatalf("second start created a new queued session: %q vs %q", again.GetQueuedSessionId(), resp.GetQueuedSessionId())
	}
	if n := taskGraphScalar[int64](t, h.sysPool, `SELECT count(*) FROM sessions WHERE task_id = $1 AND status = 'queued'`, task); n != 1 {
		t.Fatalf("duplicate queued rows: %d", n)
	}
}

func addDepsWorktree(t *testing.T, sysPool *pgxpool.Pool, f taskGraphFixture, deviceID uuid.UUID, name string, isMain bool) uuid.UUID {
	t.Helper()
	id := uuid.New()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO worktrees (
				id, workspace_id, device_id, name, local_path, branch_name,
				base_branch, base_commit_sha, is_main
			) VALUES ($1, $2, $3, $4, $5, 'main', 'main', $6, $7)`,
			id, f.wsID, deviceID, name, "/tmp/deps-wt-"+id.String(),
			"0123456789abcdef0123456789abcdef01234567", isMain,
		)
		return err
	})
	if err != nil {
		t.Fatalf("insert worktree %q: %v", name, err)
	}
	return id
}

func TestBoardStartSelectsDefaultWorktreeWhenTaskHasNone(t *testing.T) {
	h := newQueueDispatchHarness(t)
	offlineWT := addDepsWorktree(t, h.sysPool, h.f, h.f.offlineDev, "offline-main", true)
	onlineWT := addDepsWorktree(t, h.sysPool, h.f, h.f.onlineDev, "online-checkout", false)

	task := taskGraphAddTask(t, h.sysPool, h.f, "auto worktree", "ready", nil, nil)
	resp, err := h.start(t, &taskv1.StartTaskSessionRequest{
		WorkspaceId:    h.f.wsID.String(),
		TaskId:         task.String(),
		IdempotencyKey: "auto-worktree-online",
	})
	if err != nil {
		t.Fatalf("StartTaskSession: %v", err)
	}
	if resp.GetQueued() || resp.GetSessionStatus() != "active" {
		t.Fatalf("expected active start, got %+v", resp)
	}
	sessionID := uuid.MustParse(resp.GetSessionId())
	gotWT := taskGraphNullableUUID(t, h.sysPool, `SELECT worktree_id FROM sessions WHERE id = $1`, sessionID)
	if gotWT == nil || *gotWT != onlineWT {
		t.Fatalf("session worktree = %v, want online worktree %s", gotWT, onlineWT)
	}
	gotDev := taskGraphNullableUUID(t, h.sysPool, `SELECT device_id FROM sessions WHERE id = $1`, sessionID)
	if gotDev == nil || *gotDev != h.f.onlineDev {
		t.Fatalf("session device = %v, want online device %s", gotDev, h.f.onlineDev)
	}

	// An explicit preferred device keeps its own worktree and queues offline.
	preferredTask := taskGraphAddTask(t, h.sysPool, h.f, "preferred worktree", "ready", nil, nil)
	preferredResp, err := h.start(t, &taskv1.StartTaskSessionRequest{
		WorkspaceId:       h.f.wsID.String(),
		TaskId:            preferredTask.String(),
		PreferredDeviceId: h.f.offlineDev.String(),
		IdempotencyKey:    "auto-worktree-preferred",
	})
	if err != nil {
		t.Fatalf("StartTaskSession preferred: %v", err)
	}
	if !preferredResp.GetQueued() {
		t.Fatalf("expected queued start for offline preferred device: %+v", preferredResp)
	}
	queuedID := uuid.MustParse(preferredResp.GetQueuedSessionId())
	queuedWT := taskGraphNullableUUID(t, h.sysPool, `SELECT worktree_id FROM sessions WHERE id = $1`, queuedID)
	if queuedWT == nil || *queuedWT != offlineWT {
		t.Fatalf("queued session worktree = %v, want offline worktree %s", queuedWT, offlineWT)
	}
}

func TestBoardStartDeniesReadOnlyDevice(t *testing.T) {
	h := newQueueDispatchHarness(t)
	task := taskGraphAddTask(t, h.sysPool, h.f, "read-only", "ready", nil, &h.f.roDev)

	_, err := h.start(t, &taskv1.StartTaskSessionRequest{
		WorkspaceId:       h.f.wsID.String(),
		TaskId:            task.String(),
		PreferredDeviceId: h.f.roDev.String(),
	})
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("read_only start code = %v (%v)", connect.CodeOf(err), err)
	}
	if !errors.Is(err, ErrDeviceNotEligible) {
		t.Fatalf("read_only start error = %v", err)
	}
	if n := taskGraphScalar[int64](t, h.sysPool, `SELECT count(*) FROM sessions WHERE task_id = $1`, task); n != 0 {
		t.Fatalf("read_only device created %d sessions", n)
	}
}

func TestQueueStartPrefersWorkspaceAgentOverGlobal(t *testing.T) {
	h := newQueueDispatchHarness(t)
	globalAgentID := uuid.New()
	if _, err := h.sysPool.Exec(context.Background(), `
		INSERT INTO agents (id, workspace_id, name, model_id, is_default)
		VALUES ($1, NULL, 'deps-global-agent', $2, true)`,
		globalAgentID, h.f.modelID); err != nil {
		t.Fatalf("seed global agent: %v", err)
	}
	t.Cleanup(func() {
		_, _ = h.sysPool.Exec(context.Background(), `DELETE FROM agents WHERE id = $1`, globalAgentID)
	})

	task := taskGraphAddTask(t, h.sysPool, h.f, "prefer-workspace-agent", "ready", nil, &h.f.offlineDev)
	resp, err := h.start(t, &taskv1.StartTaskSessionRequest{
		WorkspaceId:       h.f.wsID.String(),
		TaskId:            task.String(),
		PreferredDeviceId: h.f.offlineDev.String(),
	})
	if err != nil {
		t.Fatalf("queue start: %v", err)
	}
	sessionID := uuid.MustParse(resp.GetQueuedSessionId())
	if agentID := taskGraphScalar[uuid.UUID](t, h.sysPool, `SELECT agent_id FROM sessions WHERE id = $1`, sessionID); agentID != h.f.agentID {
		t.Fatalf("session agent = %s, want workspace agent %s (global agent must not shadow it)", agentID, h.f.agentID)
	}
}

func TestQueueDispatcherClaimsOnceAndSetsActiveSession(t *testing.T) {
	h := newQueueDispatchHarness(t)
	task := taskGraphAddTask(t, h.sysPool, h.f, "dispatch", "ready", nil, &h.f.offlineDev)
	resp, err := h.start(t, &taskv1.StartTaskSessionRequest{
		WorkspaceId:       h.f.wsID.String(),
		TaskId:            task.String(),
		PreferredDeviceId: h.f.offlineDev.String(),
	})
	if err != nil {
		t.Fatalf("queue start: %v", err)
	}
	sessionID := uuid.MustParse(resp.GetQueuedSessionId())

	dispatcher, err := NewQueueDispatcher(h.svc, QueueDispatcherConfig{Interval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	report, err := dispatcher.DispatchOnce(context.Background())
	if err != nil {
		t.Fatalf("dispatch while offline: %v", err)
	}
	if len(report.Claimed) != 0 {
		t.Fatalf("offline device was dispatched: %+v", report)
	}

	taskGraphSetDeviceStatus(t, h.sysPool, h.f.offlineDev, "online")
	report, err = dispatcher.DispatchOnce(context.Background())
	if err != nil {
		t.Fatalf("dispatch after online: %v", err)
	}
	if len(report.Claimed) != 1 || report.Claimed[0].SessionID != sessionID || report.Claimed[0].Status != "active" {
		t.Fatalf("dispatch report = %+v", report)
	}
	if report.Claimed[0].DeadlineAt == nil {
		t.Fatal("claimed session missing execution deadline")
	}
	active := taskGraphNullableUUID(t, h.sysPool, `SELECT active_session_id FROM tasks WHERE id = $1`, task)
	if active == nil || *active != sessionID {
		t.Fatalf("active_session_id = %v, want %s", active, sessionID)
	}
	if status := taskGraphScalar[string](t, h.sysPool, `SELECT status FROM sessions WHERE id = $1`, sessionID); status != "active" {
		t.Fatalf("session status = %s", status)
	}
	if h.pub.count() == 0 {
		t.Fatal("expected published dispatch events")
	}

	// A second pass must not claim the already-active session again.
	report, err = dispatcher.DispatchOnce(context.Background())
	if err != nil {
		t.Fatalf("second dispatch: %v", err)
	}
	if len(report.Claimed) != 0 {
		t.Fatalf("session claimed twice: %+v", report.Claimed)
	}
}

func TestQueueDispatchConcurrentClaimsOnce(t *testing.T) {
	h := newQueueDispatchHarness(t)
	task := taskGraphAddTask(t, h.sysPool, h.f, "concurrent", "ready", nil, &h.f.offlineDev)
	if _, err := h.start(t, &taskv1.StartTaskSessionRequest{
		WorkspaceId:       h.f.wsID.String(),
		TaskId:            task.String(),
		PreferredDeviceId: h.f.offlineDev.String(),
	}); err != nil {
		t.Fatalf("queue start: %v", err)
	}
	taskGraphSetDeviceStatus(t, h.sysPool, h.f.offlineDev, "online")

	var wg sync.WaitGroup
	reports := make([]DispatchReport, 2)
	errs := make([]error, 2)
	start := make(chan struct{})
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
		t.Fatalf("claimed %d sessions, want exactly 1 (%+v)", claimed, reports)
	}
	if n := taskGraphScalar[int64](t, h.sysPool,
		`SELECT count(*) FROM sessions WHERE task_id = $1 AND status = 'active'`, task); n != 1 {
		t.Fatalf("active sessions = %d, want 1", n)
	}
}

func TestAutoRouteQueuesWhenAllDevicesOffline(t *testing.T) {
	h := newQueueDispatchHarness(t)
	taskGraphSetDeviceStatus(t, h.sysPool, h.f.onlineDev, "offline")
	task := taskGraphAddTask(t, h.sysPool, h.f, "auto-offline", "ready", nil, nil)

	resp, err := h.start(t, &taskv1.StartTaskSessionRequest{
		WorkspaceId: h.f.wsID.String(),
		TaskId:      task.String(),
	})
	if err != nil {
		t.Fatalf("auto-route queue start: %v", err)
	}
	if !resp.GetQueued() || resp.GetQueueReason() == "" {
		t.Fatalf("auto route did not queue: %+v", resp)
	}
	sessionID := uuid.MustParse(resp.GetQueuedSessionId())
	deviceID := taskGraphScalar[uuid.UUID](t, h.sysPool, `SELECT device_id FROM sessions WHERE id = $1`, sessionID)
	if deviceID != h.f.onlineDev && deviceID != h.f.offlineDev {
		t.Fatalf("queued on unexpected device %s", deviceID)
	}
	if n := taskGraphScalar[int64](t, h.sysPool,
		`SELECT count(*) FROM sessions WHERE task_id = $1 AND status = 'queued'`, task); n != 1 {
		t.Fatalf("queued rows = %d, want 1", n)
	}

	// Bring the queued target device back and the dispatcher claims it.
	taskGraphSetDeviceStatus(t, h.sysPool, deviceID, "online")
	report, err := h.svc.DispatchQueued(context.Background(), h.f.wsID, 10)
	if err != nil || len(report.Claimed) != 1 {
		t.Fatalf("dispatch auto-queued: %v %+v", err, report)
	}
	if active := taskGraphNullableUUID(t, h.sysPool, `SELECT active_session_id FROM tasks WHERE id = $1`, task); active == nil || *active != sessionID {
		t.Fatalf("active_session_id = %v, want %s", active, sessionID)
	}
}

func TestQueuedSessionsAreRLSIsolated(t *testing.T) {
	h := newQueueDispatchHarness(t)
	task := taskGraphAddTask(t, h.sysPool, h.f, "rls-queued", "ready", nil, &h.f.offlineDev)
	resp, err := h.start(t, &taskv1.StartTaskSessionRequest{
		WorkspaceId:       h.f.wsID.String(),
		TaskId:            task.String(),
		PreferredDeviceId: h.f.offlineDev.String(),
	})
	if err != nil {
		t.Fatalf("queue start: %v", err)
	}
	sessionID := uuid.MustParse(resp.GetQueuedSessionId())

	user, otherWS := h.f.userID, h.f.otherWSID
	otherScope := db.Scope{UserID: &user, WorkspaceID: &otherWS}
	var visible int
	err = db.WithScopeReadOnlyTx(context.Background(), h.appPool, otherScope, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM sessions WHERE id = $1`, sessionID).Scan(&visible)
	})
	if err != nil {
		t.Fatalf("cross-workspace read: %v", err)
	}
	if visible != 0 {
		t.Fatalf("cross-workspace scope saw %d queued session rows", visible)
	}
	if n := taskGraphScalar[int64](t, h.sysPool, `SELECT count(*) FROM sessions WHERE id = $1`, sessionID); n != 1 {
		t.Fatalf("system scope sees %d rows, want 1", n)
	}
}
