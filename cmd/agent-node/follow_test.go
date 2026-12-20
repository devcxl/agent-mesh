package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/node/runtime"
)

// ---- fakes ----------------------------------------------------------------

type finishCall struct {
	status string
	reason string
}

type fakeTurnEngine struct {
	results     []*runtime.TurnResult
	runErr      error
	runCalls    int
	finishCalls []finishCall
	finishErr   error
}

func (e *fakeTurnEngine) RunTurn(_ context.Context, _ runtime.TurnInput) (*runtime.TurnResult, error) {
	e.runCalls++
	if e.runErr != nil {
		return nil, e.runErr
	}
	if len(e.results) == 0 {
		return &runtime.TurnResult{MessageID: uuid.New(), State: runtime.StateDone}, nil
	}
	idx := e.runCalls - 1
	if idx >= len(e.results) {
		idx = len(e.results) - 1
	}
	return e.results[idx], nil
}

func (e *fakeTurnEngine) Finish(_ context.Context, status, reason string) (runtime.FinishResult, error) {
	e.finishCalls = append(e.finishCalls, finishCall{status: status, reason: reason})
	return runtime.FinishResult{}, e.finishErr
}

type endCall struct {
	token     int64
	messageID string
}

type waitCall struct {
	after   string
	timeout int32
}

type fakeTurnControl struct {
	endCalls  []endCall
	endErr    error
	waitCalls []waitCall
	waitFn    func(call int, after string) (turnWait, error)
}

func (c *fakeTurnControl) EndTurn(_ context.Context, token int64, messageID string) error {
	c.endCalls = append(c.endCalls, endCall{token: token, messageID: messageID})
	return c.endErr
}

func (c *fakeTurnControl) WaitForTurn(ctx context.Context, afterMessageID string, timeoutSeconds int32) (turnWait, error) {
	c.waitCalls = append(c.waitCalls, waitCall{after: afterMessageID, timeout: timeoutSeconds})
	if c.waitFn == nil {
		return turnWait{}, nil
	}
	return c.waitFn(len(c.waitCalls), afterMessageID)
}

type fakeLease struct {
	token        int64
	nextToken    int64
	acquireCalls int
	releaseCalls int
	resetCalls   int
	acquireErr   error
	acquireErrs  []error
	releaseErr   error
	held         bool
}

func newFakeLease(token int64) *fakeLease {
	return &fakeLease{token: token, nextToken: token, held: token > 0}
}

func (l *fakeLease) Acquire(_ context.Context) (int64, error) {
	l.acquireCalls++
	if len(l.acquireErrs) > 0 {
		err := l.acquireErrs[0]
		l.acquireErrs = l.acquireErrs[1:]
		if err != nil {
			return 0, err
		}
	}
	if l.acquireErr != nil {
		return 0, l.acquireErr
	}
	l.nextToken++
	l.token = l.nextToken
	l.held = true
	return l.token, nil
}

func (l *fakeLease) Release(_ context.Context) error {
	l.releaseCalls++
	l.held = false
	return l.releaseErr
}

func (l *fakeLease) FencingToken() int64 { return l.token }

func (l *fakeLease) ResetForNextTurn() {
	l.resetCalls++
	l.token = 0
	l.held = false
}

type fakeHeartbeat struct {
	starts int
	stops  int
}

func (h *fakeHeartbeat) Start(context.Context) { h.starts++ }
func (h *fakeHeartbeat) Stop()                 { h.stops++ }

// ---- helpers ---------------------------------------------------------------

func testRunner(engine *fakeTurnEngine, control *fakeTurnControl, lease *fakeLease, heartbeat *fakeHeartbeat, follow bool) (*sessionRunner, *statusStore) {
	store := newStatusStore(StatusSnapshot{}, time.Now)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	r := newSessionRunner(sessionRunnerConfig{
		Engine:    engine,
		Control:   control,
		Lease:     lease,
		Heartbeat: heartbeat,
		Store:     store,
		Logger:    logger,
		Follow:    follow,
	})
	return r, store
}

func readyWait(messageID string) turnWait {
	return turnWait{Ready: true, Status: "SESSION_STATUS_WAITING_INPUT", HeadMessageID: messageID}
}

func closedWait(status string) turnWait {
	return turnWait{Closed: true, Status: status}
}

// ---- config ----------------------------------------------------------------

func TestLoadConfigFollowFlags(t *testing.T) {
	for _, key := range []string{"AGENT_MESH_FOLLOW", "AGENT_MESH_MAX_TURNS"} {
		t.Setenv(key, "")
	}
	cfg, err := LoadConfig([]string{"--follow", "--max-turns=4"}, io.Discard)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if !cfg.Follow || cfg.MaxTurns != 4 {
		t.Fatalf("follow config = %v/%d, want true/4", cfg.Follow, cfg.MaxTurns)
	}

	defaults, err := LoadConfig(nil, io.Discard)
	if err != nil {
		t.Fatalf("LoadConfig defaults: %v", err)
	}
	if defaults.Follow || defaults.MaxTurns != 0 {
		t.Fatalf("default follow config = %v/%d, want false/0", defaults.Follow, defaults.MaxTurns)
	}

	negative := Config{
		HubURL:                  "https://hub.example.com",
		Token:                   "token",
		Workspace:               uuid.NewString(),
		SessionID:               uuid.NewString(),
		WorktreeID:              uuid.NewString(),
		WorktreeDir:             t.TempDir(),
		LeaseSeconds:            60,
		ExecutionTimeoutSeconds: 300,
		MaxTurns:                -1,
	}
	if err := negative.Validate(); err == nil || !strings.Contains(err.Error(), "max turns") {
		t.Fatalf("Validate(-1) error = %v, want max turns error", err)
	}
}

// ---- tests -----------------------------------------------------------------

func TestFollowRunsNextTurnAfterQueuedAppendAndExitsOnClose(t *testing.T) {
	msg1, msg2 := uuid.New(), uuid.New()
	engine := &fakeTurnEngine{results: []*runtime.TurnResult{
		{MessageID: msg1, State: runtime.StateDone},
		{MessageID: msg2, State: runtime.StateDone},
	}}
	control := &fakeTurnControl{waitFn: func(call int, _ string) (turnWait, error) {
		if call == 1 {
			return readyWait(msg1.String()), nil
		}
		return closedWait("SESSION_STATUS_COMPLETED"), nil
	}}
	lease := newFakeLease(7)
	heartbeat := &fakeHeartbeat{}
	runner, store := testRunner(engine, control, lease, heartbeat, true)

	if err := runner.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if engine.runCalls != 2 {
		t.Fatalf("RunTurn calls = %d, want 2", engine.runCalls)
	}
	if len(control.endCalls) != 2 {
		t.Fatalf("EndTurn calls = %d, want 2", len(control.endCalls))
	}
	if control.endCalls[0].token != 7 || control.endCalls[0].messageID != msg1.String() {
		t.Fatalf("first EndTurn = %+v", control.endCalls[0])
	}
	if control.endCalls[1].token != 8 || control.endCalls[1].messageID != msg2.String() {
		t.Fatalf("second EndTurn = %+v", control.endCalls[1])
	}
	if lease.acquireCalls != 1 || lease.releaseCalls != 2 || lease.resetCalls != 2 {
		t.Fatalf("lease acquire/release/reset = %d/%d/%d, want 1/2/2",
			lease.acquireCalls, lease.releaseCalls, lease.resetCalls)
	}
	if heartbeat.starts != 1 {
		t.Fatalf("heartbeat starts = %d, want 1 (only after re-acquire)", heartbeat.starts)
	}
	if heartbeat.stops != 2 {
		t.Fatalf("heartbeat stops = %d, want 2 (once per turn end)", heartbeat.stops)
	}
	if len(control.waitCalls) != 2 {
		t.Fatalf("WaitForTurn calls = %d, want 2", len(control.waitCalls))
	}
	if control.waitCalls[0].after != msg1.String() || control.waitCalls[1].after != msg2.String() {
		t.Fatalf("WaitForTurn cursors = %+v", control.waitCalls)
	}
	if len(engine.finishCalls) != 0 {
		t.Fatalf("follow mode called Finish: %+v", engine.finishCalls)
	}
	snapshot := store.Snapshot()
	if snapshot.State != "completed" {
		t.Fatalf("status state = %q, want completed", snapshot.State)
	}
	if snapshot.FencingToken != 0 {
		t.Fatalf("status fencing token = %d, want 0 while idle", snapshot.FencingToken)
	}
}

func TestFollowStopsAfterMaxTurnsLeavingSessionIdle(t *testing.T) {
	msg1 := uuid.New()
	engine := &fakeTurnEngine{results: []*runtime.TurnResult{{MessageID: msg1, State: runtime.StateDone}}}
	control := &fakeTurnControl{}
	lease := newFakeLease(3)
	heartbeat := &fakeHeartbeat{}
	runner, store := testRunner(engine, control, lease, heartbeat, true)
	runner.maxTurns = 1

	if err := runner.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if engine.runCalls != 1 {
		t.Fatalf("RunTurn calls = %d, want 1", engine.runCalls)
	}
	if len(control.endCalls) != 1 {
		t.Fatalf("EndTurn calls = %d, want 1", len(control.endCalls))
	}
	if len(control.waitCalls) != 0 {
		t.Fatalf("WaitForTurn calls = %d, want 0 after hitting max-turns", len(control.waitCalls))
	}
	if len(engine.finishCalls) != 0 {
		t.Fatalf("max-turns terminalized the session: %+v", engine.finishCalls)
	}
	if got := store.Snapshot().State; got != statusWaitingInput {
		t.Fatalf("status state = %q, want %q", got, statusWaitingInput)
	}
}

func TestFollowExitsWithoutFinishWhenClosed(t *testing.T) {
	engine := &fakeTurnEngine{results: []*runtime.TurnResult{{MessageID: uuid.New(), State: runtime.StateDone}}}
	control := &fakeTurnControl{waitFn: func(int, string) (turnWait, error) {
		return closedWait("SESSION_STATUS_ABORTED"), nil
	}}
	lease := newFakeLease(1)
	runner, store := testRunner(engine, control, lease, &fakeHeartbeat{}, true)

	if err := runner.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if lease.acquireCalls != 0 {
		t.Fatalf("acquired a lease after close: %d", lease.acquireCalls)
	}
	if len(engine.finishCalls) != 0 {
		t.Fatalf("closed session was finished again: %+v", engine.finishCalls)
	}
	if got := store.Snapshot().State; got != "aborted" {
		t.Fatalf("status state = %q, want aborted", got)
	}
}

func TestFollowRetriesTransientWaitErrorsWithBackoff(t *testing.T) {
	msg1, msg2 := uuid.New(), uuid.New()
	engine := &fakeTurnEngine{results: []*runtime.TurnResult{
		{MessageID: msg1, State: runtime.StateDone},
		{MessageID: msg2, State: runtime.StateDone},
	}}
	control := &fakeTurnControl{waitFn: func(call int, _ string) (turnWait, error) {
		switch call {
		case 1, 2:
			return turnWait{}, connect.NewError(connect.CodeUnavailable, errors.New("hub restarting"))
		default:
			return readyWait(msg1.String()), nil
		}
	}}
	lease := newFakeLease(4)
	runner, _ := testRunner(engine, control, lease, &fakeHeartbeat{}, true)
	runner.maxTurns = 2
	var slept []time.Duration
	runner.sleep = func(_ context.Context, d time.Duration) error {
		slept = append(slept, d)
		return nil
	}

	if err := runner.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(slept) != 2 {
		t.Fatalf("retry sleeps = %v, want 2", slept)
	}
	if slept[1] <= slept[0] {
		t.Fatalf("backoff did not grow: %v", slept)
	}
	if engine.runCalls != 2 {
		t.Fatalf("RunTurn calls = %d, want 2", engine.runCalls)
	}
	if len(control.waitCalls) != 3 {
		t.Fatalf("WaitForTurn calls = %d, want 3 (two errors + one ready)", len(control.waitCalls))
	}
}

func TestFollowFailsSessionOnNonRetryableWaitError(t *testing.T) {
	engine := &fakeTurnEngine{results: []*runtime.TurnResult{{MessageID: uuid.New(), State: runtime.StateDone}}}
	control := &fakeTurnControl{waitFn: func(int, string) (turnWait, error) {
		return turnWait{}, connect.NewError(connect.CodePermissionDenied, errors.New("device mismatch"))
	}}
	lease := newFakeLease(2)
	runner, _ := testRunner(engine, control, lease, &fakeHeartbeat{}, true)

	err := runner.Run(context.Background())
	if err == nil {
		t.Fatal("Run succeeded on a non-retryable wait error")
	}
	if len(engine.finishCalls) != 1 || engine.finishCalls[0].status != "failed" {
		t.Fatalf("Finish calls = %+v, want one failed", engine.finishCalls)
	}
	if len(engine.finishCalls[0].reason) == 0 {
		t.Fatal("Finish reason is empty")
	}
}

func TestFollowRunTurnErrorFinishesFailedWithoutEndTurn(t *testing.T) {
	engine := &fakeTurnEngine{runErr: errors.New("llm exploded")}
	control := &fakeTurnControl{}
	lease := newFakeLease(5)
	runner, _ := testRunner(engine, control, lease, &fakeHeartbeat{}, true)

	if err := runner.Run(context.Background()); err == nil {
		t.Fatal("Run succeeded despite a turn error")
	}
	if len(control.endCalls) != 0 {
		t.Fatalf("EndTurn called after a failed turn: %+v", control.endCalls)
	}
	if len(engine.finishCalls) != 1 || engine.finishCalls[0].status != "failed" {
		t.Fatalf("Finish calls = %+v, want one failed", engine.finishCalls)
	}
}

func TestFollowCancelledContextFinishesAborted(t *testing.T) {
	engine := &fakeTurnEngine{}
	control := &fakeTurnControl{}
	lease := newFakeLease(6)
	runner, _ := testRunner(engine, control, lease, &fakeHeartbeat{}, true)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := runner.Run(ctx); err == nil {
		t.Fatal("Run succeeded with a cancelled context")
	}
	if engine.runCalls != 0 {
		t.Fatalf("RunTurn calls = %d, want 0", engine.runCalls)
	}
	if len(engine.finishCalls) != 1 || engine.finishCalls[0].status != "aborted" {
		t.Fatalf("Finish calls = %+v, want one aborted", engine.finishCalls)
	}
}

func TestFollowRequiresAcquiredLease(t *testing.T) {
	engine := &fakeTurnEngine{}
	runner, _ := testRunner(engine, &fakeTurnControl{}, newFakeLease(0), &fakeHeartbeat{}, true)

	if err := runner.Run(context.Background()); err == nil {
		t.Fatal("Run succeeded without a lease")
	}
	if engine.runCalls != 0 {
		t.Fatalf("RunTurn calls = %d, want 0", engine.runCalls)
	}
	if len(engine.finishCalls) != 1 || engine.finishCalls[0].status != "failed" {
		t.Fatalf("Finish calls = %+v, want one failed", engine.finishCalls)
	}
}

func TestFollowRetriesTransientReacquireErrorsWithBackoff(t *testing.T) {
	msg1, msg2 := uuid.New(), uuid.New()
	engine := &fakeTurnEngine{results: []*runtime.TurnResult{
		{MessageID: msg1, State: runtime.StateDone},
		{MessageID: msg2, State: runtime.StateDone},
	}}
	control := &fakeTurnControl{waitFn: func(call int, _ string) (turnWait, error) {
		if call == 1 {
			return readyWait(msg1.String()), nil
		}
		return closedWait("SESSION_STATUS_COMPLETED"), nil
	}}
	lease := newFakeLease(4)
	lease.acquireErrs = []error{
		connect.NewError(connect.CodeUnavailable, errors.New("hub restarting")),
		errors.New("network unreachable"),
	}
	runner, _ := testRunner(engine, control, lease, &fakeHeartbeat{}, true)
	var slept []time.Duration
	runner.sleep = func(_ context.Context, d time.Duration) error {
		slept = append(slept, d)
		return nil
	}

	if err := runner.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if lease.acquireCalls != 3 {
		t.Fatalf("Acquire calls = %d, want 3 (two transient failures + success)", lease.acquireCalls)
	}
	if len(slept) != 2 {
		t.Fatalf("retry sleeps = %v, want 2", slept)
	}
	if slept[1] <= slept[0] {
		t.Fatalf("backoff did not grow: %v", slept)
	}
	if engine.runCalls != 2 {
		t.Fatalf("RunTurn calls = %d, want 2", engine.runCalls)
	}
	if len(engine.finishCalls) != 0 {
		t.Fatalf("transient reacquire errors terminalized the session: %+v", engine.finishCalls)
	}
	if len(control.endCalls) != 2 || control.endCalls[1].token != 5 {
		t.Fatalf("EndTurn calls = %+v, want second token 5", control.endCalls)
	}
}

func TestFollowFailsSessionOnNonRetryableReacquireError(t *testing.T) {
	msg1 := uuid.New()
	engine := &fakeTurnEngine{results: []*runtime.TurnResult{{MessageID: msg1, State: runtime.StateDone}}}
	control := &fakeTurnControl{waitFn: func(int, string) (turnWait, error) {
		return readyWait(msg1.String()), nil
	}}
	lease := newFakeLease(2)
	lease.acquireErrs = []error{
		connect.NewError(connect.CodePermissionDenied, errors.New("device mismatch")),
	}
	runner, _ := testRunner(engine, control, lease, &fakeHeartbeat{}, true)
	slept := 0
	runner.sleep = func(context.Context, time.Duration) error {
		slept++
		return nil
	}

	err := runner.Run(context.Background())
	if err == nil {
		t.Fatal("Run succeeded on a non-retryable reacquire error")
	}
	if lease.acquireCalls != 1 {
		t.Fatalf("Acquire calls = %d, want 1", lease.acquireCalls)
	}
	if slept != 0 {
		t.Fatalf("retry sleeps = %d, want 0 for non-retryable error", slept)
	}
	if len(engine.finishCalls) != 1 || engine.finishCalls[0].status != "failed" {
		t.Fatalf("Finish calls = %+v, want one failed", engine.finishCalls)
	}
}

func TestFollowReacquireRetryStopsOnContextCancel(t *testing.T) {
	msg1 := uuid.New()
	engine := &fakeTurnEngine{results: []*runtime.TurnResult{{MessageID: msg1, State: runtime.StateDone}}}
	control := &fakeTurnControl{waitFn: func(int, string) (turnWait, error) {
		return readyWait(msg1.String()), nil
	}}
	lease := newFakeLease(2)
	lease.acquireErrs = []error{
		connect.NewError(connect.CodeUnavailable, errors.New("hub restarting")),
		connect.NewError(connect.CodeUnavailable, errors.New("hub restarting")),
	}
	runner, _ := testRunner(engine, control, lease, &fakeHeartbeat{}, true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	slept := 0
	runner.sleep = func(sleepCtx context.Context, _ time.Duration) error {
		slept++
		cancel()
		return sleepCtx.Err()
	}

	if err := runner.Run(ctx); err == nil {
		t.Fatal("Run succeeded despite cancelled context during reacquire retry")
	}
	if lease.acquireCalls != 1 {
		t.Fatalf("Acquire calls = %d, want 1 before cancellation", lease.acquireCalls)
	}
	if slept != 1 {
		t.Fatalf("retry sleeps = %d, want 1", slept)
	}
	if len(engine.finishCalls) != 1 || engine.finishCalls[0].status != "aborted" {
		t.Fatalf("Finish calls = %+v, want one aborted", engine.finishCalls)
	}
}

func TestOneShotDoesNotUseFollowControl(t *testing.T) {
	msg := uuid.New()
	engine := &fakeTurnEngine{results: []*runtime.TurnResult{{MessageID: msg, State: runtime.StateDone}}}
	control := &fakeTurnControl{}
	lease := newFakeLease(9)
	heartbeat := &fakeHeartbeat{}
	runner, store := testRunner(engine, control, lease, heartbeat, false)

	if err := runner.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if engine.runCalls != 1 {
		t.Fatalf("RunTurn calls = %d, want 1", engine.runCalls)
	}
	if len(engine.finishCalls) != 1 || engine.finishCalls[0].status != "completed" {
		t.Fatalf("Finish calls = %+v, want one completed", engine.finishCalls)
	}
	if len(control.endCalls) != 0 || len(control.waitCalls) != 0 {
		t.Fatalf("one-shot used follow control: end=%d wait=%d", len(control.endCalls), len(control.waitCalls))
	}
	if lease.acquireCalls != 0 || lease.resetCalls != 0 {
		t.Fatalf("one-shot touched the lease: acquire=%d reset=%d", lease.acquireCalls, lease.resetCalls)
	}
	if heartbeat.starts != 0 || heartbeat.stops != 0 {
		t.Fatalf("one-shot touched the session heartbeat: starts=%d stops=%d", heartbeat.starts, heartbeat.stops)
	}
	if got := store.Snapshot().State; got != string(runtime.StateDone) {
		t.Fatalf("status state = %q, want %q", got, runtime.StateDone)
	}
}
