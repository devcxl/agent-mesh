package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	hubv1connect "github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	"github.com/devcxl/agent-mesh/internal/node/lease"
	"github.com/devcxl/agent-mesh/internal/node/runtime"
	"github.com/devcxl/agent-mesh/internal/node/sandbox"
	"github.com/devcxl/agent-mesh/internal/node/toolhost/mcp"
)

const (
	defaultDaemonClaimAttempts = 3
	defaultDaemonFinishTimeout = 15 * time.Second
	defaultDaemonLeaseAttempts = 3
)

// claimResult is the node-side view of SessionClaimResponse.
type claimResult struct {
	Claimed bool
	Reason  string
}

// daemonSessionControl is the per-session Hub surface a worker needs.
type daemonSessionControl interface {
	Claim(ctx context.Context, taskID, sessionID string, timeoutSeconds int32, idempotencyKey string) (claimResult, error)
	EndTurn(ctx context.Context, fencingToken int64, turnMessageID string) error
	Finish(ctx context.Context, status, reason string, fencingToken int64) error
}

// workLease is the per-worker lease guard.
type workLease interface {
	Acquire(ctx context.Context) (int64, error)
	Release(ctx context.Context) error
	FencingToken() int64
	StopHeartbeat()
	OwnerID() string
}

// lockHandle is the per-worktree local lock.
type lockHandle interface {
	Release() error
}

// errWorkDeferred means the work item could not be started right now (another
// node holds the worktree, capacity is full, a claim raced) but must not be
// terminalized; discovery will offer it again.
var errWorkDeferred = errors.New("agent-node: work deferred")

// workSkipError means the work item disappeared or was already handled; there is
// nothing to execute and nothing to terminalize.
type workSkipError struct {
	reason string
}

func (e *workSkipError) Error() string { return "agent-node: work skipped: " + e.reason }

type daemonWorkerConfig struct {
	Config   *Config
	Logger   *slog.Logger
	Status   *daemonStatusStore
	Clients  *hubClientFactory
	Security sandbox.HostSecurity
	MCP      MCPConfig
	Metrics  lease.Metrics
	// RugPull pins MCP tool schema hashes for this worker's lifetime. Injectable
	// for tests; nil creates a fresh guard shared across this worker's builds.
	RugPull *mcp.RugPullGuard

	// Injectable seams for tests.
	AcquireLocal  func(path string) (lockHandle, error)
	NewGuard      func(lease.Config) (workLease, error)
	BuildEngine   func(ctx context.Context, work sessionWork, guard workLease) (turnEngine, func(), error)
	Control       func(workspaceID, sessionID string) daemonSessionControl
	Sleep         func(ctx context.Context, d time.Duration) error
	Worktrees     *daemonWorktreeRegistry
	LeaseStates   *leaseStateTracker
	BusyWorktrees *localWorktreeBlocklist
	// Quarantine fails closed when local restore-state blocks this worktree.
	Quarantine func(worktreeID string) error
	// LocalLockCooldown is how long a worktree is excluded from discovery after
	// a local flock conflict so other worktrees can proceed without busy-looping.
	LocalLockCooldown time.Duration

	ClaimAttempts int
	LeaseAttempts int
	RetryInitial  time.Duration
	RetryMax      time.Duration
	FinishTimeout time.Duration
}

// daemonWorker executes exactly one turn for one work item and parks the
// session back in waiting_input on success.
type daemonWorker struct {
	cfg      *Config
	logger   *slog.Logger
	status   *daemonStatusStore
	clients  *hubClientFactory
	security sandbox.HostSecurity
	mcp      MCPConfig
	metrics  lease.Metrics
	rugPull  *mcp.RugPullGuard

	acquireLocal      func(path string) (lockHandle, error)
	newGuard          func(lease.Config) (workLease, error)
	buildEngine       func(ctx context.Context, work sessionWork, guard workLease) (turnEngine, func(), error)
	control           func(workspaceID, sessionID string) daemonSessionControl
	sleep             func(context.Context, time.Duration) error
	worktrees         *daemonWorktreeRegistry
	leaseStates       *leaseStateTracker
	busyWorktrees     *localWorktreeBlocklist
	quarantine        func(worktreeID string) error
	localLockCooldown time.Duration

	claimAttempts int
	leaseAttempts int
	retryInitial  time.Duration
	retryMax      time.Duration
	finishTimeout time.Duration
}

func newDaemonWorker(cfg daemonWorkerConfig) *daemonWorker {
	w := &daemonWorker{
		cfg:               cfg.Config,
		logger:            cfg.Logger,
		status:            cfg.Status,
		clients:           cfg.Clients,
		security:          cfg.Security,
		mcp:               cfg.MCP,
		metrics:           cfg.Metrics,
		rugPull:           cfg.RugPull,
		acquireLocal:      cfg.AcquireLocal,
		newGuard:          cfg.NewGuard,
		buildEngine:       cfg.BuildEngine,
		control:           cfg.Control,
		sleep:             cfg.Sleep,
		worktrees:         cfg.Worktrees,
		leaseStates:       cfg.LeaseStates,
		busyWorktrees:     cfg.BusyWorktrees,
		quarantine:        cfg.Quarantine,
		localLockCooldown: cfg.LocalLockCooldown,
		claimAttempts:     cfg.ClaimAttempts,
		leaseAttempts:     cfg.LeaseAttempts,
		retryInitial:      cfg.RetryInitial,
		retryMax:          cfg.RetryMax,
		finishTimeout:     cfg.FinishTimeout,
	}
	if w.logger == nil {
		w.logger = slog.Default()
	}
	if w.rugPull == nil {
		w.rugPull = mcp.NewRugPullGuard()
	}
	if w.acquireLocal == nil {
		w.acquireLocal = func(path string) (lockHandle, error) { return lease.AcquireLocal(path) }
	}
	if w.newGuard == nil {
		w.newGuard = func(c lease.Config) (workLease, error) { return lease.NewGuard(c) }
	}
	if w.buildEngine == nil {
		w.buildEngine = w.buildHubEngine
	}
	if w.control == nil {
		w.control = func(workspaceID, sessionID string) daemonSessionControl {
			return &hubDaemonControl{client: w.clients.For(workspaceID).hub, sessionID: sessionID}
		}
	}
	if w.sleep == nil {
		w.sleep = sleepContext
	}
	if w.claimAttempts <= 0 {
		w.claimAttempts = defaultDaemonClaimAttempts
	}
	if w.leaseAttempts <= 0 {
		w.leaseAttempts = defaultDaemonLeaseAttempts
	}
	if w.retryInitial <= 0 {
		w.retryInitial = defaultDaemonRetryInitial
	}
	if w.retryMax < w.retryInitial {
		w.retryMax = defaultDaemonRetryMax
	}
	if w.finishTimeout <= 0 {
		w.finishTimeout = defaultDaemonFinishTimeout
	}
	if w.busyWorktrees == nil {
		w.busyWorktrees = newLocalWorktreeBlocklist(time.Now)
	}
	if w.localLockCooldown <= 0 {
		w.localLockCooldown = time.Second
	}
	return w
}

// Run executes one work item. It never panics or returns errors to the caller:
// transient conditions are left for the next discovery poll, terminal
// conditions are reported to the Hub and the status store.
func (w *daemonWorker) Run(ctx context.Context, work sessionWork) {
	if err := validateSessionWork(work); err != nil {
		w.logger.Error("daemon work item is invalid", "session_id", work.SessionID, "err", err)
		w.status.Finish(work.SessionID, "failed", err)
		w.finishWithoutEngine(ctx, work, "failed", err)
		return
	}

	// Fail closed before claiming work or touching the Hub when local
	// restore-state quarantines this worktree. Never terminalize the session
	// or delete restore artifacts; leave the work queued for a safe operator.
	if w.quarantine != nil {
		if err := w.quarantine(work.WorktreeID); err != nil {
			w.logger.Error("daemon work blocked by restore state quarantine",
				"session_id", work.SessionID, "worktree_id", work.WorktreeID, "err", err)
			w.status.SetError(err)
			w.status.Finish(work.SessionID, "quarantined", err)
			return
		}
	}

	lock, err := w.acquireLocal(w.cfg.LocalLockPath(work.WorktreeID))
	if err != nil {
		if errors.Is(err, lease.ErrLocalLockHeld) {
			// Exclude the busy worktree from discovery for a short cooldown
			// instead of sleeping in the worker slot and re-polling the same
			// worktree: another worktree's work must keep flowing.
			w.busyWorktrees.Block(work.WorktreeID, w.localLockCooldown)
			w.logger.Info("worktree is locally busy; excluding it from discovery briefly", "session_id", work.SessionID, "worktree_id", work.WorktreeID)
			w.status.Finish(work.SessionID, "retry", err)
			return
		}
		w.logger.Error("acquire local worktree lock failed", "session_id", work.SessionID, "err", err)
		w.status.Finish(work.SessionID, "failed", err)
		w.finishWithoutEngine(ctx, work, "failed", err)
		return
	}
	defer func() { _ = lock.Release() }()

	control := w.control(work.WorkspaceID, work.SessionID)

	if work.Kind == workKindQueued {
		if strings.TrimSpace(work.TaskID) != "" {
			w.status.Update(work.SessionID, "claiming", nil)
			if err := w.claim(ctx, control, work); err != nil {
				w.deferOrSkip(ctx, work, err)
				return
			}
			w.logger.Info("daemon claimed queued session",
				"session_id", work.SessionID, "task_id", work.TaskID, "worktree_id", work.WorktreeID)
		} else {
			// Task-less child sessions have no task to claim; lease acquisition
			// performs the capacity gate and promotes a queued row to active.
			w.logger.Info("daemon picked up task-less queued session",
				"session_id", work.SessionID, "worktree_id", work.WorktreeID)
		}
	} else if work.Kind == workKindApprovalResume {
		w.logger.Info("daemon picked up approval resume",
			"session_id", work.SessionID,
			"worktree_id", work.WorktreeID,
			"approval_batch_id", work.ApprovalBatchID,
			"fencing_token", work.ApprovalExpectedFencingToken,
		)
	} else {
		w.logger.Info("daemon picked up pending turn",
			"session_id", work.SessionID, "worktree_id", work.WorktreeID, "head_message_id", work.HeadMessageID)
	}

	// The lease-loss callback must cancel only this turn, never the daemon.
	turnCtx, cancelTurn := context.WithCancel(ctx)
	defer cancelTurn()

	ownerID, err := lease.NewOwnerID()
	if err != nil {
		w.status.Finish(work.SessionID, "failed", err)
		w.finishWithoutEngine(ctx, work, "failed", err)
		return
	}
	ownerID = workerOwnerID(ownerID, work.SessionID)

	guard, err := w.newGuard(lease.Config{
		Client:                  &leaseAdapter{client: w.clients.For(work.WorkspaceID).hub},
		WorktreeID:              work.WorktreeID,
		SessionID:               work.SessionID,
		OwnerID:                 ownerID,
		LeaseSeconds:            w.cfg.LeaseSeconds,
		ExecutionTimeoutSeconds: w.effectiveTimeout(work),
		OnError: func(err error) {
			w.logger.Warn("daemon lease heartbeat failed", "session_id", work.SessionID, "err", err)
		},
		OnLeaseLost: func(err error) {
			w.logger.Error("daemon worktree lease lost; cancelling turn", "session_id", work.SessionID, "err", err)
			cancelTurn()
		},
		OnLeaseChange: func(snapshot lease.Snapshot) {
			if w.leaseStates != nil {
				w.leaseStates.Update(snapshot)
			}
			if w.worktrees != nil && snapshot.Held {
				if err := w.worktrees.AcquireLease(context.Background(), work.WorktreeID, work.SessionID, work.WorktreePath, snapshot.FencingToken, snapshot.LeaseExpiresAt); err != nil {
					w.logger.Warn("record daemon worktree lease failed", "worktree_id", work.WorktreeID, "err", err)
				}
			}
		},
		Metrics: w.metrics,
	})
	if err != nil {
		w.status.Finish(work.SessionID, "failed", err)
		w.finishWithoutEngine(ctx, work, "failed", err)
		return
	}

	if work.Kind == workKindApprovalResume && work.ApprovalExpectedFencingToken > 0 {
		primer, ok := guard.(interface{ ExpectFencingToken(int64) error })
		if !ok {
			err := errors.New("daemon worker lease guard cannot resume an approval epoch")
			w.logger.Error("approval resume guard unsupported", "session_id", work.SessionID, "err", err)
			w.status.Finish(work.SessionID, "failed", err)
			w.finishWithoutEngine(ctx, work, "failed", err)
			return
		}
		if err := primer.ExpectFencingToken(work.ApprovalExpectedFencingToken); err != nil {
			w.logger.Warn("approval resume epoch could not be primed", "session_id", work.SessionID, "err", err)
			w.deferOrSkip(ctx, work, err)
			return
		}
	}

	w.status.Update(work.SessionID, "leasing", nil)
	if err := w.acquireLease(turnCtx, guard, work); err != nil {
		// Lease loss is already handled by the callback; a rejection means the
		// worktree is busy or capacity moved. Never terminalize it here.
		w.deferOrSkip(ctx, work, err)
		return
	}
	if w.worktrees != nil {
		token := guard.FencingToken()
		var expires time.Time
		if provider, ok := guard.(interface{ Snapshot() lease.Snapshot }); ok {
			snap := provider.Snapshot()
			if snap.FencingToken > 0 {
				token = snap.FencingToken
			}
			expires = snap.LeaseExpiresAt
		}
		if err := w.worktrees.AcquireLease(turnCtx, work.WorktreeID, work.SessionID, work.WorktreePath, token, expires); err != nil {
			w.logger.Warn("register trusted daemon worktree failed", "worktree_id", work.WorktreeID, "err", err)
		}
	}
	if w.leaseStates != nil {
		snapshot := lease.Snapshot{
			WorktreeID:   work.WorktreeID,
			SessionID:    work.SessionID,
			OwnerID:      ownerID,
			Held:         guard.FencingToken() > 0,
			FencingToken: guard.FencingToken(),
		}
		if provider, ok := guard.(interface{ Snapshot() lease.Snapshot }); ok {
			live := provider.Snapshot()
			// Snapshot is authoritative: a lease lost between Acquire and here
			// must stay Held=false and never be overwritten back to true.
			snapshot.Held = live.Held
			if live.FencingToken > 0 {
				snapshot.FencingToken = live.FencingToken
			}
			if !live.LeaseExpiresAt.IsZero() {
				snapshot.LeaseExpiresAt = live.LeaseExpiresAt
			}
			if !live.ExecutionDeadline.IsZero() {
				snapshot.ExecutionDeadline = live.ExecutionDeadline
			}
		}
		w.leaseStates.Update(snapshot)
	}
	defer func() {
		guard.StopHeartbeat()
		releaseCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := guard.Release(releaseCtx); err != nil {
			w.logger.Warn("release daemon worktree lease", "session_id", work.SessionID, "err", err)
		}
	}()
	w.logger.Info("daemon acquired worktree lease",
		"session_id", work.SessionID,
		"worktree_id", work.WorktreeID,
		"fencing_token", guard.FencingToken(),
		"lease_owner_id", ownerID,
	)

	heartbeat := newSessionHeartbeat(w.clients.For(work.WorkspaceID).hub, work.SessionID, ownerID, w.logger)
	heartbeat.configure(w.effectiveTimeout(work), guard.FencingToken)
	heartbeat.Start(turnCtx)
	defer heartbeat.Stop()

	w.status.Update(work.SessionID, "starting_engine", nil)
	engine, cleanup, err := w.buildEngine(turnCtx, work, guard)
	if err != nil {
		w.logger.Error("build runtime engine failed", "session_id", work.SessionID, "err", err)
		w.status.Finish(work.SessionID, "failed", err)
		w.finishWithEngine(context.Background(), control, nil, guard, "failed", err)
		return
	}
	defer func() {
		if cleanup != nil {
			cleanup()
		}
	}()

	w.status.Update(work.SessionID, "running", nil)
	result, err := engine.RunTurn(turnCtx, runtime.TurnInput{})
	if err != nil {
		status := "failed"
		if turnCtx.Err() != nil {
			status = "aborted"
		}
		w.logger.Error("daemon turn failed", "session_id", work.SessionID, "status", status, "err", err)
		w.status.Finish(work.SessionID, status, err)
		w.finishWithEngine(ctx, control, engine, guard, status, err)
		return
	}

	token := guard.FencingToken()
	if token <= 0 {
		err := errors.New("daemon turn finished without a held fencing token")
		w.status.Finish(work.SessionID, "failed", err)
		w.finishWithEngine(ctx, control, engine, guard, "failed", err)
		return
	}
	w.status.Update(work.SessionID, "turn_end", nil)
	w.logger.Info("daemon turn complete",
		"session_id", work.SessionID,
		"message_id", result.MessageID.String(),
		"rounds", result.Rounds,
		"fencing_token", token,
	)
	if err := w.endTurn(ctx, control, token, result.MessageID.String()); err != nil {
		w.logger.Error("daemon session turn end failed", "session_id", work.SessionID, "err", err)
		w.status.Finish(work.SessionID, "failed", err)
		w.finishWithEngine(ctx, control, engine, guard, "failed", err)
		return
	}
	w.status.Finish(work.SessionID, "parked", nil)
	w.logger.Info("daemon parked session in waiting_input",
		"session_id", work.SessionID,
		"message_id", result.MessageID.String(),
	)
}

// deferOrSkip classifies a pre-turn failure: an explicit skip disappears, and
// everything else is retried by discovery without terminalizing the session.
func (w *daemonWorker) deferOrSkip(ctx context.Context, work sessionWork, err error) {
	var skip *workSkipError
	switch {
	case errors.As(err, &skip):
		w.logger.Info("daemon work item skipped", "session_id", work.SessionID, "reason", skip.reason)
		w.status.Finish(work.SessionID, "skipped", nil)
	case errors.Is(err, errWorkDeferred):
		w.logger.Info("daemon work deferred; retrying later", "session_id", work.SessionID, "err", err)
		w.status.Finish(work.SessionID, "retry", err)
		_ = w.sleep(ctx, w.retryInitial)
	case err != nil && errors.Is(err, context.Canceled):
		w.status.Finish(work.SessionID, "aborted", err)
	default:
		w.logger.Warn("daemon work could not start; deferring", "session_id", work.SessionID, "err", err)
		w.status.Finish(work.SessionID, "retry", err)
		_ = w.sleep(ctx, w.retryInitial)
	}
}

func (w *daemonWorker) effectiveTimeout(work sessionWork) int32 {
	timeout := work.ExecutionTimeoutSeconds
	if timeout < 30 || timeout > 86400 {
		timeout = w.cfg.ExecutionTimeoutSeconds
	}
	return timeout
}

// claim retries a queued-session claim with bounded backoff. A non-claimable
// session is deferred, never terminalized.
func (w *daemonWorker) claim(ctx context.Context, control daemonSessionControl, work sessionWork) error {
	backoff := w.retryInitial
	var lastErr error
	// One key for every attempt: if the Hub committed the claim but the response
	// was lost, the replay returns the original claimed result instead of racing
	// the now-active row against the capacity gate.
	idempotencyKey := fmt.Sprintf("daemon-claim-%s-%s", work.SessionID, uuid.NewString())
	for attempt := 0; attempt < w.claimAttempts; attempt++ {
		res, err := control.Claim(ctx, work.TaskID, work.SessionID, w.effectiveTimeout(work), idempotencyKey)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !isRetryableWaitError(err) {
				return fmt.Errorf("session claim: %w", err)
			}
			lastErr = err
		} else if res.Claimed {
			return nil
		} else {
			switch res.Reason {
			case "session_terminal", "session_not_found", "task_not_found":
				return &workSkipError{reason: res.Reason}
			case "actor_device_mismatch", "session_task_mismatch", "workspace_mismatch":
				return fmt.Errorf("session claim rejected: %s", res.Reason)
			default:
				lastErr = fmt.Errorf("session claim not available: %s", res.Reason)
			}
		}
		if attempt == w.claimAttempts-1 {
			break
		}
		if err := w.sleep(ctx, backoff); err != nil {
			return err
		}
		backoff *= 2
		if backoff > w.retryMax {
			backoff = w.retryMax
		}
	}
	return fmt.Errorf("%w: %v", errWorkDeferred, lastErr)
}

// acquireLease retries transient acquisitions. A definitive rejection (busy
// worktree, capacity, already-idle) is deferred; the work item stays queued.
func (w *daemonWorker) acquireLease(ctx context.Context, guard workLease, work sessionWork) error {
	backoff := w.retryInitial
	var lastErr error
	for attempt := 0; attempt < w.leaseAttempts; attempt++ {
		_, err := guard.Acquire(ctx)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		lastErr = err
		reason := err.Error()
		if strings.Contains(reason, "session_terminal") || strings.Contains(reason, "awaiting_input") {
			return &workSkipError{reason: reason}
		}
		if !isRetryableLeaseError(err) {
			return fmt.Errorf("%w: %v", errWorkDeferred, err)
		}
		if attempt == w.leaseAttempts-1 {
			break
		}
		if err := w.sleep(ctx, backoff); err != nil {
			return err
		}
		backoff *= 2
		if backoff > w.retryMax {
			backoff = w.retryMax
		}
	}
	return fmt.Errorf("%w: %v", errWorkDeferred, lastErr)
}

// endTurn retries the idempotent turn-end so a lost response does not force a
// spurious terminal failure.
func (w *daemonWorker) endTurn(ctx context.Context, control daemonSessionControl, token int64, messageID string) error {
	backoff := w.retryInitial
	var lastErr error
	for attempt := 0; attempt < w.claimAttempts; attempt++ {
		err := control.EndTurn(ctx, token, messageID)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !isRetryableWaitError(err) {
			return err
		}
		lastErr = err
		if attempt == w.claimAttempts-1 {
			break
		}
		if err := w.sleep(ctx, backoff); err != nil {
			return err
		}
		backoff *= 2
		if backoff > w.retryMax {
			backoff = w.retryMax
		}
	}
	return lastErr
}

// finishWithEngine terminalizes a session after a failed turn. It reuses the
// runtime Finish path so unacked blocks are replayed and the current fencing
// token (which may have changed across an approval pause) is supplied.
func (w *daemonWorker) finishWithEngine(ctx context.Context, control daemonSessionControl, engine turnEngine, guard workLease, status string, cause error) {
	finishCtx, cancel := context.WithTimeout(context.Background(), w.finishTimeout)
	defer cancel()
	reason := cause.Error()
	if engine != nil {
		if _, err := engine.Finish(finishCtx, status, reason); err != nil {
			w.logger.Error("daemon session finish failed", "err", err)
		}
		return
	}
	w.finishWithControl(finishCtx, control, guard, status, reason)
}

func (w *daemonWorker) finishWithoutEngine(ctx context.Context, work sessionWork, status string, cause error) {
	finishCtx, cancel := context.WithTimeout(context.Background(), w.finishTimeout)
	defer cancel()
	control := w.control(work.WorkspaceID, work.SessionID)
	w.finishWithControl(finishCtx, control, nil, status, cause.Error())
}

func (w *daemonWorker) finishWithControl(ctx context.Context, control daemonSessionControl, guard workLease, status, reason string) {
	if control == nil {
		return
	}
	var token int64
	if guard != nil {
		token = guard.FencingToken()
	}
	if err := control.Finish(ctx, status, reason, token); err != nil {
		w.logger.Error("daemon session finish failed", "err", err)
	}
}

// buildHubEngine creates the per-worker tooling and runtime engine.
func (w *daemonWorker) buildHubEngine(ctx context.Context, work sessionWork, guard workLease) (turnEngine, func(), error) {
	leaseGuard, ok := guard.(*lease.Guard)
	if !ok {
		return nil, nil, errors.New("agent-node: daemon engine requires a lease.Guard")
	}
	tooling, err := buildNodeTooling(ctx, work.WorktreePath, w.mcpForWorktree(work.WorktreePath), w.security, w.rugPull)
	if err != nil {
		return nil, nil, err
	}
	clients := w.clients.For(work.WorkspaceID)
	sessionID, err := uuid.Parse(work.SessionID)
	if err != nil {
		_ = tooling.CloseWorktree()
		return nil, nil, fmt.Errorf("invalid session id: %w", err)
	}
	workspaceID, err := uuid.Parse(work.WorkspaceID)
	if err != nil {
		_ = tooling.CloseWorktree()
		return nil, nil, fmt.Errorf("invalid workspace id: %w", err)
	}
	worktreeID, err := uuid.Parse(work.WorktreeID)
	if err != nil {
		_ = tooling.CloseWorktree()
		return nil, nil, fmt.Errorf("invalid worktree id: %w", err)
	}
	engine, err := newHubEngine(ctx, hubEngineConfig{
		SessionID:        sessionID,
		WorkspaceID:      workspaceID,
		WorktreeID:       worktreeID,
		ModelID:          work.ModelID,
		SystemPrompt:     work.SystemPrompt,
		StateDir:         w.cfg.StateDir,
		HubClient:        clients.hub,
		StreamHubClient:  clients.stream,
		ApprovalClient:   clients.approval,
		CheckpointClient: clients.checkpoint,
		BuiltinClient:    clients.builtin,
		Guard:            leaseGuard,
		Security:         w.security,
		Tooling:          tooling,
	})
	if err != nil {
		_ = tooling.CloseWorktree()
		return nil, nil, err
	}
	return engine, func() { _ = tooling.CloseWorktree() }, nil
}

// mcpForWorktree pins MCP servers without an explicit WorktreeDir to the
// worker's worktree so one session cannot read another's files.
func (w *daemonWorker) mcpForWorktree(worktreePath string) MCPConfig {
	out := MCPConfig{Servers: make([]mcp.ServerConfig, 0, len(w.mcp.Servers))}
	for _, server := range w.mcp.Servers {
		if strings.TrimSpace(server.WorktreeDir) == "" {
			server.WorktreeDir = worktreePath
		}
		out.Servers = append(out.Servers, server)
	}
	return out
}

// validateSessionWork rejects work the daemon cannot execute. An empty model id
// or worktree path is explicitly fatal instead of being guessed.
func validateSessionWork(work sessionWork) error {
	switch work.Kind {
	case workKindQueued:
		// A task-less child session has no task_id; its lease acquisition owns
		// starting the queued row, so an empty task_id is valid here.
	case workKindPendingTurn, workKindApprovalResume:
	default:
		return fmt.Errorf("unknown work kind %q", work.Kind)
	}
	if _, err := uuid.Parse(work.SessionID); err != nil {
		return fmt.Errorf("invalid session_id %q: %w", work.SessionID, err)
	}
	if _, err := uuid.Parse(work.WorkspaceID); err != nil {
		return fmt.Errorf("invalid workspace_id %q: %w", work.WorkspaceID, err)
	}
	if _, err := uuid.Parse(work.WorktreeID); err != nil {
		return fmt.Errorf("invalid worktree_id %q: %w", work.WorktreeID, err)
	}
	if strings.TrimSpace(work.ModelID) == "" {
		return errors.New("work item has no model_id; the session agent/model row is missing")
	}
	path := strings.TrimSpace(work.WorktreePath)
	if path == "" {
		return errors.New("work item has no worktree_path; the worktree is not hosted by this device")
	}
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("worktree path %s: %w", path, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("worktree path %s is not a directory", path)
	}
	return nil
}

func workerOwnerID(base, sessionID string) string {
	const maxOwner = 128
	short := strings.ReplaceAll(sessionID, "-", "")
	if len(short) > 8 {
		short = short[:8]
	}
	id := base + "-" + short
	if len(id) > maxOwner {
		id = id[:maxOwner]
	}
	return id
}

func isRetryableLeaseError(err error) bool {
	if errors.Is(err, lease.ErrAcquireRejected) || errors.Is(err, lease.ErrStaleFencingToken) ||
		errors.Is(err, lease.ErrLeaseHeld) || errors.Is(err, lease.ErrLeaseNotHeld) {
		return true
	}
	return isRetryableWaitError(err)
}

// hubDaemonControl adapts HubControlService for one session.
type hubDaemonControl struct {
	client    hubv1connect.HubControlServiceClient
	sessionID string
}

func (c *hubDaemonControl) Claim(ctx context.Context, taskID, sessionID string, timeoutSeconds int32, idempotencyKey string) (claimResult, error) {
	resp, err := c.client.SessionClaim(ctx, connect.NewRequest(&hubv1.SessionClaimRequest{
		TaskId:                  taskID,
		SessionId:               sessionID,
		ExecutionTimeoutSeconds: timeoutSeconds,
		IdempotencyKey:          idempotencyKey,
	}))
	if err != nil {
		return claimResult{}, err
	}
	return claimResult{Claimed: resp.Msg.GetClaimed(), Reason: resp.Msg.GetReason()}, nil
}

func (c *hubDaemonControl) EndTurn(ctx context.Context, fencingToken int64, turnMessageID string) error {
	return (&hubTurnControl{client: c.client, sessionID: c.sessionID}).EndTurn(ctx, fencingToken, turnMessageID)
}

func (c *hubDaemonControl) Finish(ctx context.Context, status, reason string, fencingToken int64) error {
	terminal, err := terminalStatusToProto(status)
	if err != nil {
		return err
	}
	req := &hubv1.SessionFinishRequest{
		SessionId:      c.sessionID,
		TerminalStatus: terminal,
		TerminalReason: reason,
		IdempotencyKey: fmt.Sprintf("daemon-finish-%s-%s", c.sessionID, uuid.NewString()),
	}
	if fencingToken > 0 {
		req.ExpectedFencingToken = &fencingToken
	}
	resp, err := c.client.SessionFinish(ctx, connect.NewRequest(req))
	if err != nil {
		return err
	}
	if resp.Msg.GetTransitioned() || resp.Msg.GetAlreadyTerminal() || resp.Msg.GetReason() == "already_terminal" {
		return nil
	}
	return fmt.Errorf("session finish rejected: status=%s reason=%s", resp.Msg.GetStatus(), resp.Msg.GetReason())
}
