package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/node/lease"
	"github.com/devcxl/agent-mesh/internal/node/runtime"
	"github.com/devcxl/agent-mesh/internal/node/toolhost/mcp"
)

// ---- fakes ------------------------------------------------------------------

type workerFinishCall struct {
	status string
	reason string
	token  int64
}

type fakeSessionControl struct {
	mu sync.Mutex

	claimResult claimResult
	claimErr    error
	claimCalls  []struct {
		taskID  string
		timeout int32
	}

	endCalls []endCall
	endErr   error

	finishCalls []workerFinishCall
	finishErr   error
}

func (c *fakeSessionControl) Claim(_ context.Context, taskID, _ string, timeoutSeconds int32, _ string) (claimResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.claimCalls = append(c.claimCalls, struct {
		taskID  string
		timeout int32
	}{taskID: taskID, timeout: timeoutSeconds})
	return c.claimResult, c.claimErr
}

func (c *fakeSessionControl) EndTurn(_ context.Context, token int64, messageID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.endCalls = append(c.endCalls, endCall{token: token, messageID: messageID})
	return c.endErr
}

func (c *fakeSessionControl) Finish(_ context.Context, status, reason string, token int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.finishCalls = append(c.finishCalls, workerFinishCall{status: status, reason: reason, token: token})
	return c.finishErr
}

func (c *fakeSessionControl) snapshotFinish() []workerFinishCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]workerFinishCall(nil), c.finishCalls...)
}

type fakeWorkLease struct {
	mu sync.Mutex

	owner       string
	nextToken   int64
	token       int64
	acquireErr  error
	releaseErr  error
	acquireHits int
	releaseHits int
	stopHits    int
	primed      []int64
	primeErr    error
}

func (l *fakeWorkLease) ExpectFencingToken(token int64) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.primed = append(l.primed, token)
	return l.primeErr
}

func (l *fakeWorkLease) Acquire(context.Context) (int64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.acquireHits++
	if l.acquireErr != nil {
		return 0, l.acquireErr
	}
	if l.nextToken > 0 {
		l.token = l.nextToken
	} else {
		l.token++
	}
	return l.token, nil
}

func (l *fakeWorkLease) Release(context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.releaseHits++
	return l.releaseErr
}

func (l *fakeWorkLease) FencingToken() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.token
}

func (l *fakeWorkLease) StopHeartbeat() {
	l.mu.Lock()
	l.stopHits++
	l.mu.Unlock()
}

func (l *fakeWorkLease) OwnerID() string { return l.owner }

func (l *fakeWorkLease) Snapshot() lease.Snapshot {
	l.mu.Lock()
	defer l.mu.Unlock()
	expires := time.Time{}
	if l.token > 0 {
		expires = time.Now().Add(time.Minute)
	}
	return lease.Snapshot{
		OwnerID:        l.owner,
		Held:           l.token > 0,
		FencingToken:   l.token,
		LeaseExpiresAt: expires,
	}
}

type workerScriptedEngine struct {
	mu          sync.Mutex
	runFn       func(context.Context) (*runtime.TurnResult, error)
	runCalls    int
	finishCalls []finishCall
}

func (e *workerScriptedEngine) RunTurn(ctx context.Context, _ runtime.TurnInput) (*runtime.TurnResult, error) {
	e.mu.Lock()
	e.runCalls++
	fn := e.runFn
	e.mu.Unlock()
	if fn != nil {
		return fn(ctx)
	}
	return &runtime.TurnResult{MessageID: uuid.New(), State: runtime.StateDone}, nil
}

func (e *workerScriptedEngine) Finish(_ context.Context, status, reason string) (runtime.FinishResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.finishCalls = append(e.finishCalls, finishCall{status: status, reason: reason})
	return runtime.FinishResult{}, nil
}

func (e *workerScriptedEngine) snapshotFinish() []finishCall {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]finishCall(nil), e.finishCalls...)
}

type fakeLock struct {
	mu     sync.Mutex
	releas int
}

func (l *fakeLock) Release() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.releas++
	return nil
}

// workerHarness wires a daemonWorker with fakes and records seam calls.
type workerHarness struct {
	worker  *daemonWorker
	status  *daemonStatusStore
	control *fakeSessionControl
	lease   *fakeWorkLease
	engine  *workerScriptedEngine
	lock    *fakeLock

	mu           sync.Mutex
	guardConfigs []lease.Config
	lockPaths    []string
	sleeps       []time.Duration
	cleanupCalls int
	events       []string
	lockBusy     bool
}

func newWorkerHarness(t *testing.T) *workerHarness {
	t.Helper()
	h := &workerHarness{
		status:  testDaemonStatus(),
		control: &fakeSessionControl{claimResult: claimResult{Claimed: true, Reason: "claimed"}},
		lease:   &fakeWorkLease{nextToken: 7},
		engine:  &workerScriptedEngine{},
		lock:    &fakeLock{},
	}
	clients := &hubClientFactory{hubURL: "http://127.0.0.1:1"}
	h.worker = newDaemonWorker(daemonWorkerConfig{
		Config: &Config{
			LeaseSeconds:            60,
			ExecutionTimeoutSeconds: 300,
			StateDir:                t.TempDir(),
		},
		Status:  h.status,
		Clients: clients,
		AcquireLocal: func(path string) (lockHandle, error) {
			h.mu.Lock()
			h.lockPaths = append(h.lockPaths, path)
			busy := h.lockBusy
			h.mu.Unlock()
			if busy {
				return nil, lease.ErrLocalLockHeld
			}
			return h.lock, nil
		},
		NewGuard: func(cfg lease.Config) (workLease, error) {
			h.mu.Lock()
			h.guardConfigs = append(h.guardConfigs, cfg)
			h.events = append(h.events, "lease")
			h.mu.Unlock()
			return h.lease, nil
		},
		BuildEngine: func(context.Context, sessionWork, workLease) (turnEngine, func(), error) {
			return h.engine, func() {
				h.mu.Lock()
				h.cleanupCalls++
				h.mu.Unlock()
			}, nil
		},
		Control: func(string, string) daemonSessionControl {
			h.mu.Lock()
			h.events = append(h.events, "control")
			h.mu.Unlock()
			return h.control
		},
		Sleep: func(_ context.Context, d time.Duration) error {
			h.mu.Lock()
			h.sleeps = append(h.sleeps, d)
			h.mu.Unlock()
			return nil
		},
		ClaimAttempts: 2,
		LeaseAttempts: 2,
	})
	return h
}

func (h *workerHarness) runWork(work sessionWork) {
	h.status.Begin(work)
	h.worker.Run(context.Background(), work)
}

func (h *workerHarness) lastSessionState(t *testing.T, work sessionWork) DaemonSessionStatus {
	t.Helper()
	snap := h.status.Snapshot()
	for _, entry := range snap.Sessions {
		if entry.SessionID == work.SessionID {
			return entry
		}
	}
	t.Fatalf("session %s missing from status %+v", work.SessionID, snap.Sessions)
	return DaemonSessionStatus{}
}

func queuedWork() sessionWork {
	work := testWorker("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa")
	work.Kind = workKindQueued
	work.TaskID = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	return work
}

func (h *workerHarness) assertNoTerminalOutcome(t *testing.T) {
	t.Helper()
	if got := h.control.snapshotFinish(); len(got) != 0 {
		t.Fatalf("worker terminalized a deferrable work item: %+v", got)
	}
	if got := h.engine.snapshotFinish(); len(got) != 0 {
		t.Fatalf("engine finished a deferrable work item: %+v", got)
	}
}

// ---- tests ------------------------------------------------------------------

func TestDaemonWorkerQueuedClaimsThenParks(t *testing.T) {
	h := newWorkerHarness(t)
	work := queuedWork()
	msg := uuid.New()
	h.engine.runFn = func(context.Context) (*runtime.TurnResult, error) {
		return &runtime.TurnResult{MessageID: msg, State: runtime.StateDone}, nil
	}
	h.runWork(work)

	if len(h.control.claimCalls) != 1 || h.control.claimCalls[0].taskID != work.TaskID {
		t.Fatalf("claim calls = %+v, want task %s", h.control.claimCalls, work.TaskID)
	}
	if len(h.control.endCalls) != 1 || h.control.endCalls[0].token != 7 || h.control.endCalls[0].messageID != msg.String() {
		t.Fatalf("end turn calls = %+v", h.control.endCalls)
	}
	if got := h.control.snapshotFinish(); len(got) != 0 {
		t.Fatalf("successful turn called SessionFinish: %+v", got)
	}
	if h.lease.acquireHits != 1 || h.lease.releaseHits != 1 || h.lease.stopHits != 1 {
		t.Fatalf("lease acquire/release/stop = %d/%d/%d", h.lease.acquireHits, h.lease.releaseHits, h.lease.stopHits)
	}
	if h.lock.releas != 1 {
		t.Fatalf("local lock releases = %d, want 1", h.lock.releas)
	}
	if h.cleanupCalls != 1 {
		t.Fatalf("engine cleanup calls = %d, want 1", h.cleanupCalls)
	}
	if entry := h.lastSessionState(t, work); entry.State != "parked" || entry.LastError != "" {
		t.Fatalf("session status = %+v, want parked", entry)
	}
	if len(h.guardConfigs) != 1 || h.guardConfigs[0].SessionID != work.SessionID || h.guardConfigs[0].WorktreeID != work.WorktreeID {
		t.Fatalf("guard config = %+v", h.guardConfigs)
	}
	if !strings.Contains(h.lockPaths[0], work.WorktreeID) {
		t.Fatalf("local lock path = %q, want worktree id", h.lockPaths[0])
	}
}

func TestDaemonWorkerTasklessQueuedSkipsClaim(t *testing.T) {
	h := newWorkerHarness(t)
	work := queuedWork()
	work.TaskID = ""
	msg := uuid.New()
	h.engine.runFn = func(context.Context) (*runtime.TurnResult, error) {
		return &runtime.TurnResult{MessageID: msg, State: runtime.StateDone}, nil
	}
	h.runWork(work)

	if len(h.control.claimCalls) != 0 {
		t.Fatalf("task-less queued session called SessionClaim: %+v", h.control.claimCalls)
	}
	if len(h.control.endCalls) != 1 || h.control.endCalls[0].messageID != msg.String() {
		t.Fatalf("end turn calls = %+v", h.control.endCalls)
	}
	if h.lease.acquireHits != 1 || h.lease.releaseHits != 1 || h.lease.stopHits != 1 {
		t.Fatalf("lease acquire/release/stop = %d/%d/%d", h.lease.acquireHits, h.lease.releaseHits, h.lease.stopHits)
	}
	if entry := h.lastSessionState(t, work); entry.State != "parked" || entry.LastError != "" {
		t.Fatalf("session status = %+v, want parked", entry)
	}
}

func TestDaemonWorkerPendingTurnSkipsClaim(t *testing.T) {
	h := newWorkerHarness(t)
	work := testWorker("cccccccc-cccc-cccc-cccc-cccccccccccc")
	h.runWork(work)

	if len(h.control.claimCalls) != 0 {
		t.Fatalf("pending turn called SessionClaim: %+v", h.control.claimCalls)
	}
	if len(h.control.endCalls) != 1 {
		t.Fatalf("end turn calls = %d, want 1", len(h.control.endCalls))
	}
	if h.lease.acquireHits != 1 {
		t.Fatalf("lease acquire hits = %d", h.lease.acquireHits)
	}
	if entry := h.lastSessionState(t, work); entry.State != "parked" {
		t.Fatalf("session status = %+v, want parked", entry)
	}
}

func TestDaemonWorkerApprovalResumePrimesEpochAndParks(t *testing.T) {
	h := newWorkerHarness(t)
	h.lease.nextToken = 8
	work := testWorker("abababab-abab-4bab-8bab-abababababab")
	work.Kind = workKindApprovalResume
	work.ApprovalBatchID = "batch-1"
	work.ApprovalExpectedFencingToken = 7
	msg := uuid.New()
	h.engine.runFn = func(context.Context) (*runtime.TurnResult, error) {
		return &runtime.TurnResult{MessageID: msg, State: runtime.StateDone}, nil
	}
	h.runWork(work)

	if len(h.lease.primed) != 1 || h.lease.primed[0] != 7 {
		t.Fatalf("primed epochs = %v, want [7]", h.lease.primed)
	}
	if len(h.control.claimCalls) != 0 {
		t.Fatalf("approval resume called SessionClaim: %+v", h.control.claimCalls)
	}
	if h.lease.acquireHits != 1 || h.engine.runCalls != 1 {
		t.Fatalf("acquire/run = %d/%d, want 1/1", h.lease.acquireHits, h.engine.runCalls)
	}
	if len(h.control.endCalls) != 1 || h.control.endCalls[0].token != 8 {
		t.Fatalf("end turn calls = %+v, want token 8", h.control.endCalls)
	}
	if entry := h.lastSessionState(t, work); entry.State != "parked" {
		t.Fatalf("session status = %+v, want parked", entry)
	}
}

func TestDaemonWorkerApprovalResumePrimingFailureRetriesWithoutLease(t *testing.T) {
	h := newWorkerHarness(t)
	h.lease.primeErr = errors.New("stale_fencing_token")
	work := testWorker("acacacac-acac-4cac-8cac-acacacacacac")
	work.Kind = workKindApprovalResume
	work.ApprovalBatchID = "batch-1"
	work.ApprovalExpectedFencingToken = 7
	h.runWork(work)

	if len(h.lease.primed) != 1 || h.lease.acquireHits != 0 {
		t.Fatalf("failed resume epoch primed/acquired: primed=%v acquire=%d", h.lease.primed, h.lease.acquireHits)
	}
	if entry := h.lastSessionState(t, work); entry.State != "retry" {
		t.Fatalf("session status = %+v, want retry", entry)
	}
	h.assertNoTerminalOutcome(t)
}

func TestDaemonWorkerTurnFailureFinishesFailed(t *testing.T) {
	h := newWorkerHarness(t)
	work := queuedWork()
	h.engine.runFn = func(context.Context) (*runtime.TurnResult, error) {
		return nil, errors.New("llm exploded")
	}
	h.runWork(work)

	if len(h.control.endCalls) != 0 {
		t.Fatalf("end turn called after a failed turn: %+v", h.control.endCalls)
	}
	finishes := h.engine.snapshotFinish()
	if len(finishes) != 1 || finishes[0].status != "failed" {
		t.Fatalf("engine finishes = %+v, want one failed", finishes)
	}
	if entry := h.lastSessionState(t, work); entry.State != "failed" {
		t.Fatalf("session status = %+v, want failed", entry)
	}
}

func TestDaemonWorkerCancelledTurnFinishesAborted(t *testing.T) {
	h := newWorkerHarness(t)
	work := queuedWork()
	ctx, cancel := context.WithCancel(context.Background())
	h.engine.runFn = func(ctx context.Context) (*runtime.TurnResult, error) {
		cancel()
		<-ctx.Done()
		return nil, ctx.Err()
	}
	h.status.Begin(work)
	h.worker.Run(ctx, work)

	finishes := h.engine.snapshotFinish()
	if len(finishes) != 1 || finishes[0].status != "aborted" {
		t.Fatalf("engine finishes = %+v, want one aborted", finishes)
	}
	if entry := h.lastSessionState(t, work); entry.State != "aborted" {
		t.Fatalf("session status = %+v, want aborted", entry)
	}
}

func TestDaemonWorkerLocalLockContentionDefers(t *testing.T) {
	h := newWorkerHarness(t)
	h.lockBusy = true
	work := queuedWork()
	h.runWork(work)

	if len(h.control.claimCalls) != 0 || h.lease.acquireHits != 0 || len(h.control.endCalls) != 0 {
		t.Fatalf("busy worktree still progressed: claims=%d leases=%d ends=%d",
			len(h.control.claimCalls), h.lease.acquireHits, len(h.control.endCalls))
	}
	h.assertNoTerminalOutcome(t)
	if entry := h.lastSessionState(t, work); entry.State != "retry" {
		t.Fatalf("session status = %+v, want retry", entry)
	}
	if len(h.sleeps) != 0 {
		t.Fatalf("busy worktree slept in the worker slot instead of excluding it: %v", h.sleeps)
	}
	blocked := h.worker.busyWorktrees.Unavailable()
	found := false
	for _, id := range blocked {
		if id == work.WorktreeID {
			found = true
		}
	}
	if !found {
		t.Fatalf("busy worktree %s was not excluded from discovery: %v", work.WorktreeID, blocked)
	}
}

func TestDaemonWorkerClaimCapacityDefers(t *testing.T) {
	h := newWorkerHarness(t)
	h.control.claimResult = claimResult{Claimed: false, Reason: "workspace_concurrency_reached"}
	work := queuedWork()
	h.runWork(work)

	if len(h.control.claimCalls) != 2 {
		t.Fatalf("claim attempts = %d, want 2", len(h.control.claimCalls))
	}
	if h.lease.acquireHits != 0 || len(h.control.endCalls) != 0 {
		t.Fatal("capacity-deferred work acquired a lease or ran a turn")
	}
	h.assertNoTerminalOutcome(t)
	if entry := h.lastSessionState(t, work); entry.State != "retry" {
		t.Fatalf("session status = %+v, want retry", entry)
	}
}

func TestDaemonWorkerClaimTerminalSkips(t *testing.T) {
	h := newWorkerHarness(t)
	h.control.claimResult = claimResult{Claimed: false, Reason: "session_terminal"}
	work := queuedWork()
	h.runWork(work)

	if len(h.control.claimCalls) != 1 {
		t.Fatalf("claim attempts = %d, want 1", len(h.control.claimCalls))
	}
	if h.lease.acquireHits != 0 {
		t.Fatal("terminal session acquired a lease")
	}
	h.assertNoTerminalOutcome(t)
	if entry := h.lastSessionState(t, work); entry.State != "skipped" {
		t.Fatalf("session status = %+v, want skipped", entry)
	}
}

func TestDaemonWorkerLeaseRejectionDefers(t *testing.T) {
	h := newWorkerHarness(t)
	h.lease.acquireErr = fmt.Errorf("%w: lease_held", lease.ErrAcquireRejected)
	work := testWorker("dddddddd-dddd-dddd-dddd-dddddddddddd")
	h.runWork(work)

	if h.lease.acquireHits != 2 {
		t.Fatalf("lease attempts = %d, want 2", h.lease.acquireHits)
	}
	if h.engine.runCalls != 0 {
		t.Fatalf("engine ran without a lease: %d", h.engine.runCalls)
	}
	h.assertNoTerminalOutcome(t)
	if entry := h.lastSessionState(t, work); entry.State != "retry" {
		t.Fatalf("session status = %+v, want retry", entry)
	}
}

func TestDaemonWorkerEndTurnFailureFinishes(t *testing.T) {
	h := newWorkerHarness(t)
	h.control.endErr = connect.NewError(connect.CodePermissionDenied, errors.New("device does not own session"))
	work := queuedWork()
	h.runWork(work)

	if len(h.control.endCalls) != 1 {
		t.Fatalf("end turn calls = %d, want 1 (non-retryable)", len(h.control.endCalls))
	}
	finishes := h.engine.snapshotFinish()
	if len(finishes) != 1 || finishes[0].status != "failed" {
		t.Fatalf("engine finishes = %+v, want one failed", finishes)
	}
	if entry := h.lastSessionState(t, work); entry.State != "failed" {
		t.Fatalf("session status = %+v, want failed", entry)
	}
}

func TestDaemonWorkerInvalidWorkFailsExplicitly(t *testing.T) {
	h := newWorkerHarness(t)
	work := queuedWork()
	work.ModelID = ""
	h.runWork(work)

	finishes := h.control.snapshotFinish()
	if len(finishes) != 1 || finishes[0].status != "failed" || !strings.Contains(finishes[0].reason, "model_id") {
		t.Fatalf("control finishes = %+v, want one failed with model_id", finishes)
	}
	if h.lease.acquireHits != 0 || h.lock.releas != 0 {
		t.Fatal("invalid work acquired a lease or local lock")
	}
	if entry := h.lastSessionState(t, work); entry.State != "failed" {
		t.Fatalf("session status = %+v, want failed", entry)
	}
}

func TestDaemonWorkerFreshOwnerAndEpochPerRun(t *testing.T) {
	h := newWorkerHarness(t)
	h.lease.nextToken = 0
	workA := testWorker("eeeeeeee-eeee-eeee-eeee-eeeeeeeeeeee")
	workB := testWorker("ffffffff-ffff-ffff-ffff-ffffffffffff")
	h.runWork(workA)
	firstToken := h.lease.FencingToken()
	h.runWork(workB)

	if len(h.guardConfigs) != 2 {
		t.Fatalf("guard configs = %d, want 2", len(h.guardConfigs))
	}
	if h.guardConfigs[0].OwnerID == h.guardConfigs[1].OwnerID {
		t.Fatalf("owner id reused across workers: %q", h.guardConfigs[0].OwnerID)
	}
	if h.guardConfigs[0].SessionID == h.guardConfigs[1].SessionID {
		t.Fatal("guard reused a session id across workers")
	}
	if !strings.Contains(h.guardConfigs[0].OwnerID, strings.ReplaceAll(workA.SessionID, "-", "")[:8]) {
		t.Fatalf("owner id %q does not include the session", h.guardConfigs[0].OwnerID)
	}
	if firstToken == 0 {
		t.Fatal("first run did not hold a fencing token")
	}
}

func TestDaemonWorkerHoldsSharedRugPullGuard(t *testing.T) {
	cfg := &Config{
		LeaseSeconds:            60,
		ExecutionTimeoutSeconds: 300,
		StateDir:                t.TempDir(),
	}
	injected := mcp.NewRugPullGuard()
	worker := newDaemonWorker(daemonWorkerConfig{Config: cfg, RugPull: injected})
	if worker.rugPull != injected {
		t.Fatalf("worker did not retain the injected RugPullGuard")
	}

	defaultWorker := newDaemonWorker(daemonWorkerConfig{Config: cfg})
	if defaultWorker.rugPull == nil {
		t.Fatalf("worker without an injected guard must create one")
	}
	otherWorker := newDaemonWorker(daemonWorkerConfig{Config: cfg})
	if otherWorker.rugPull == defaultWorker.rugPull {
		t.Fatalf("separate workers must not share a default RugPullGuard")
	}
}
