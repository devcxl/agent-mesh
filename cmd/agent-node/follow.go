package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"connectrpc.com/connect"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	"github.com/devcxl/agent-mesh/internal/node/runtime"
)

const (
	// statusWaitingInput mirrors the Hub's non-terminal idle session status.
	statusWaitingInput = "waiting_input"

	defaultFollowWaitSeconds   int32 = 30
	defaultFollowRetryInitial        = time.Second
	defaultFollowRetryMax            = 15 * time.Second
	defaultFollowFinishTimeout       = 15 * time.Second
)

// turnEngine is the subset of runtime.Engine the session runner drives.
type turnEngine interface {
	RunTurn(ctx context.Context, in runtime.TurnInput) (*runtime.TurnResult, error)
	Finish(ctx context.Context, status, reason string) (runtime.FinishResult, error)
}

// turnControl is the Hub multi-turn surface used by follow mode.
type turnControl interface {
	// EndTurn retires the current execution epoch and parks the session in
	// waiting_input. It replaces SessionFinish for a non-terminal turn boundary.
	EndTurn(ctx context.Context, fencingToken int64, turnMessageID string) error
	// WaitForTurn long-polls for a queued follow-up or a terminal close.
	WaitForTurn(ctx context.Context, afterMessageID string, timeoutSeconds int32) (turnWait, error)
}

// turnWait is the node-side view of WaitForTurnResponse.
type turnWait struct {
	Ready         bool
	Closed        bool
	Status        string
	HeadMessageID string
}

// leaseController is the lease.Guard subset follow mode needs. ResetForNextTurn
// clears only the local epoch, keeping the process identity and worktree flock.
type leaseController interface {
	Acquire(ctx context.Context) (int64, error)
	Release(ctx context.Context) error
	FencingToken() int64
	ResetForNextTurn()
}

// heartbeatController starts and stops the Hub session heartbeat around active
// turns; it must be stopped while the session is idle in waiting_input.
type heartbeatController interface {
	Start(ctx context.Context)
	Stop()
}

type sessionRunnerConfig struct {
	Engine    turnEngine
	Control   turnControl
	Lease     leaseController
	Heartbeat heartbeatController
	Store     *statusStore
	Logger    *slog.Logger
	Follow    bool
	MaxTurns  int
	// Gate excludes local worktree restores while this session executes and
	// makes turn/lease (re)acquisition wait for an in-flight restore.
	Gate *worktreeGate
	// InitialExecutionRelease is the gate slot acquired by main before the
	// initial worktree lease; the runner owns and releases it with the turn.
	InitialExecutionRelease func()

	// WaitSeconds is the per-request WaitForTurn long-poll bound. RetryInitial
	// and RetryMax bound the backoff for transient WaitForTurn errors.
	WaitSeconds   int32
	RetryInitial  time.Duration
	RetryMax      time.Duration
	FinishTimeout time.Duration

	// Sleep is injectable for tests; it must return ctx.Err() when cancelled.
	Sleep func(ctx context.Context, d time.Duration) error
}

// sessionRunner executes one turn (default) or a follow-mode turn loop.
type sessionRunner struct {
	engine        turnEngine
	control       turnControl
	lease         leaseController
	heartbeat     heartbeatController
	store         *statusStore
	logger        *slog.Logger
	follow        bool
	maxTurns      int
	waitSeconds   int32
	retryInitial  time.Duration
	retryMax      time.Duration
	finishTimeout time.Duration
	sleep         func(context.Context, time.Duration) error
	gate          *worktreeGate
	initialGate   func()
}

func newSessionRunner(cfg sessionRunnerConfig) *sessionRunner {
	r := &sessionRunner{
		engine:        cfg.Engine,
		control:       cfg.Control,
		lease:         cfg.Lease,
		heartbeat:     cfg.Heartbeat,
		store:         cfg.Store,
		logger:        cfg.Logger,
		follow:        cfg.Follow,
		maxTurns:      cfg.MaxTurns,
		waitSeconds:   cfg.WaitSeconds,
		retryInitial:  cfg.RetryInitial,
		retryMax:      cfg.RetryMax,
		finishTimeout: cfg.FinishTimeout,
		sleep:         cfg.Sleep,
		gate:          cfg.Gate,
		initialGate:   cfg.InitialExecutionRelease,
	}
	if r.logger == nil {
		r.logger = slog.Default()
	}
	if r.waitSeconds <= 0 {
		r.waitSeconds = defaultFollowWaitSeconds
	}
	if r.retryInitial <= 0 {
		r.retryInitial = defaultFollowRetryInitial
	}
	if r.retryMax < r.retryInitial {
		r.retryMax = defaultFollowRetryMax
		if r.retryMax < r.retryInitial {
			r.retryMax = r.retryInitial
		}
	}
	if r.finishTimeout <= 0 {
		r.finishTimeout = defaultFollowFinishTimeout
	}
	if r.sleep == nil {
		r.sleep = sleepContext
	}
	return r
}

// Run executes the session and returns nil only on a clean exit.
func (r *sessionRunner) Run(ctx context.Context) error {
	if !r.follow {
		return r.runOneShot(ctx)
	}
	return r.runFollow(ctx)
}

// runOneShot preserves the original behaviour: one turn, then SessionFinish
// (completed), so the process exits and the session becomes terminal.
func (r *sessionRunner) runOneShot(ctx context.Context) error {
	release := r.initialGate
	if release == nil && r.gate != nil {
		var err error
		release, err = r.gate.BeginExecution(ctx)
		if err != nil {
			return err
		}
	}
	if release != nil {
		defer release()
	}
	result, err := r.engine.RunTurn(ctx, runtime.TurnInput{})
	if err != nil {
		r.store.SetState(string(runtime.StateFailed), err)
		status := "failed"
		if ctx.Err() != nil {
			status = "aborted"
		}
		finishCtx, cancel := context.WithTimeout(context.Background(), r.finishTimeout)
		defer cancel()
		_, _ = r.engine.Finish(finishCtx, status, err.Error())
		return fmt.Errorf("run turn: %w", err)
	}
	r.store.SetFencing(r.lease.FencingToken())
	r.store.SetState(string(result.State), nil)
	if _, err := r.engine.Finish(ctx, "completed", "turn complete"); err != nil {
		return fmt.Errorf("session finish: %w", err)
	}
	r.logger.Info("turn complete", "message_id", result.MessageID.String(), "rounds", result.Rounds)
	return nil
}

// runFollow runs turns until the session closes, max-turns is reached, or an
// error/cancellation terminalizes the session. Between turns it owns no Hub
// lease and no heartbeat, but keeps the process and local worktree flock alive.
func (r *sessionRunner) runFollow(ctx context.Context) error {
	release := r.initialGate
	if release == nil && r.gate != nil {
		var err error
		release, err = r.gate.BeginExecution(ctx)
		if err != nil {
			return err
		}
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	token := r.lease.FencingToken()
	if token <= 0 {
		return r.finishWithError(ctx, errors.New("follow mode requires an acquired worktree lease"))
	}
	turns := 0
	lastMessageID := ""
	for {
		if err := ctx.Err(); err != nil {
			return r.finishWithError(ctx, fmt.Errorf("follow mode cancelled while idle: %w", err))
		}

		result, err := r.engine.RunTurn(ctx, runtime.TurnInput{})
		if err != nil {
			r.store.SetState(string(runtime.StateFailed), err)
			status := "failed"
			if ctx.Err() != nil {
				status = "aborted"
			}
			finishCtx, cancel := context.WithTimeout(context.Background(), r.finishTimeout)
			_, finishErr := r.engine.Finish(finishCtx, status, err.Error())
			cancel()
			if finishErr != nil {
				r.logger.Error("session finish after failed turn failed", "err", finishErr)
			}
			return fmt.Errorf("run turn: %w", err)
		}
		turns++
		// An approval pause releases and re-acquires the lease, advancing the
		// epoch; always report the guard's current token when ending the turn.
		token = r.lease.FencingToken()
		if token <= 0 {
			return r.finishWithError(ctx, errors.New("follow turn finished without a held fencing token"))
		}
		lastMessageID = result.MessageID.String()
		r.store.SetFencing(token)
		r.store.SetState(string(result.State), nil)
		r.logger.Info("turn complete", "message_id", lastMessageID, "rounds", result.Rounds, "turns", turns)

		// The turn is durable: retire the execution epoch before going idle, and
		// stop renewals so a waiting_input session never looks like a lost lease.
		r.heartbeat.Stop()
		if err := r.control.EndTurn(ctx, token, lastMessageID); err != nil {
			return r.finishWithError(ctx, fmt.Errorf("session turn end: %w", err))
		}
		if err := r.lease.Release(ctx); err != nil {
			r.logger.Warn("release worktree lease after turn end", "err", err)
		}
		r.lease.ResetForNextTurn()
		r.store.SetFencing(0)
		r.store.SetState(statusWaitingInput, nil)
		if release != nil {
			release()
			release = nil
		}

		if r.maxTurns > 0 && turns >= r.maxTurns {
			r.logger.Info("follow mode reached max turns; leaving session waiting_input", "turns", turns)
			return nil
		}

		wait, err := r.waitForTurn(ctx, lastMessageID)
		if err != nil {
			return r.finishWithError(ctx, err)
		}
		if wait.Closed {
			r.store.SetState(sessionStatusLabel(wait.Status), nil)
			r.logger.Info("session closed; leaving follow mode", "status", wait.Status)
			return nil
		}

		if r.gate != nil {
			next, err := r.gate.BeginExecution(ctx)
			if err != nil {
				return r.finishWithError(ctx, fmt.Errorf("acquire worktree execution gate: %w", err))
			}
			release = next
		}
		token, err = r.acquireLeaseWithRetry(ctx)
		if err != nil {
			return r.finishWithError(ctx, fmt.Errorf("re-acquire worktree lease: %w", err))
		}
		r.heartbeat.Start(ctx)
		r.store.SetFencing(token)
		r.logger.Info("follow mode saw a queued turn", "fencing_token", token, "head_message_id", wait.HeadMessageID)
	}
}

// acquireLeaseWithRetry re-acquires the worktree lease between follow turns.
// Transient transport/Hub errors retry with bounded backoff rather than
// terminalizing the session; non-retryable errors or context cancellation exit
// immediately.
func (r *sessionRunner) acquireLeaseWithRetry(ctx context.Context) (int64, error) {
	backoff := r.retryInitial
	for {
		token, err := r.lease.Acquire(ctx)
		if err == nil {
			return token, nil
		}
		if ctx.Err() != nil {
			return 0, fmt.Errorf("acquire worktree lease cancelled: %w", ctx.Err())
		}
		if !isRetryableLeaseError(err) {
			return 0, err
		}
		r.logger.Warn("re-acquire worktree lease failed; retrying", "err", err, "backoff", backoff)
		if err := r.sleep(ctx, backoff); err != nil {
			return 0, fmt.Errorf("acquire worktree lease cancelled: %w", err)
		}
		backoff *= 2
		if backoff > r.retryMax {
			backoff = r.retryMax
		}
	}
}

// waitForTurn blocks until a queued turn is ready or the session closes. Idle
// long-poll timeouts simply poll again; transient transport errors retry with
// exponential backoff instead of terminalizing the session.
func (r *sessionRunner) waitForTurn(ctx context.Context, afterMessageID string) (turnWait, error) {
	backoff := r.retryInitial
	for {
		wait, err := r.control.WaitForTurn(ctx, afterMessageID, r.waitSeconds)
		if err == nil {
			if wait.Ready || wait.Closed {
				return wait, nil
			}
			backoff = r.retryInitial
			continue
		}
		if ctx.Err() != nil {
			return turnWait{}, fmt.Errorf("wait for turn cancelled: %w", ctx.Err())
		}
		if !isRetryableWaitError(err) {
			return turnWait{}, fmt.Errorf("wait for turn: %w", err)
		}
		r.logger.Warn("wait for turn failed; retrying", "err", err, "backoff", backoff)
		if err := r.sleep(ctx, backoff); err != nil {
			return turnWait{}, fmt.Errorf("wait for turn cancelled: %w", err)
		}
		backoff *= 2
		if backoff > r.retryMax {
			backoff = r.retryMax
		}
	}
}

// finishWithError terminalizes the session with failed/aborted and returns the
// cause. It is used for idle-period errors as well as post-turn-end failures.
func (r *sessionRunner) finishWithError(ctx context.Context, cause error) error {
	status := "failed"
	if ctx.Err() != nil {
		status = "aborted"
	}
	r.store.SetState(string(runtime.StateFailed), cause)
	finishCtx, cancel := context.WithTimeout(context.Background(), r.finishTimeout)
	defer cancel()
	if _, err := r.engine.Finish(finishCtx, status, cause.Error()); err != nil {
		r.logger.Error("session finish after follow error failed", "err", err)
	}
	return cause
}

func isRetryableWaitError(err error) bool {
	switch connect.CodeOf(err) {
	case connect.CodeUnavailable, connect.CodeDeadlineExceeded, connect.CodeResourceExhausted,
		connect.CodeInternal, connect.CodeUnknown:
		return true
	default:
		return false
	}
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// sessionStatusLabel turns a Hub enum name into the local status store label.
func sessionStatusLabel(status string) string {
	return strings.ToLower(strings.TrimPrefix(status, "SESSION_STATUS_"))
}

// ---- Hub adapters ----------------------------------------------------------

// hubTurnControl adapts HubControlService to the follow-mode control surface.
type hubTurnControl struct {
	client    hubv1connect.HubControlServiceClient
	sessionID string
}

func (a *hubTurnControl) EndTurn(ctx context.Context, fencingToken int64, turnMessageID string) error {
	if fencingToken <= 0 {
		return errors.New("session turn end requires a positive fencing token")
	}
	idemKey := fmt.Sprintf("turn-end-%s-%d-%s", a.sessionID, fencingToken, turnMessageID)
	resp, err := a.client.SessionTurnEnd(ctx, connect.NewRequest(&hubv1.SessionTurnEndRequest{
		SessionId:            a.sessionID,
		ExpectedFencingToken: fencingToken,
		TurnMessageId:        turnMessageID,
		IdempotencyKey:       idemKey,
	}))
	if err != nil {
		return err
	}
	if resp.Msg.GetTransitioned() {
		return nil
	}
	// A concurrent close or a replay both leave the session safe to exit.
	switch resp.Msg.GetReason() {
	case "already_idle", "already_terminal":
		return nil
	default:
		return fmt.Errorf("status=%s reason=%s", resp.Msg.GetStatus(), resp.Msg.GetReason())
	}
}

func (a *hubTurnControl) WaitForTurn(ctx context.Context, afterMessageID string, timeoutSeconds int32) (turnWait, error) {
	resp, err := a.client.WaitForTurn(ctx, connect.NewRequest(&hubv1.WaitForTurnRequest{
		SessionId:      a.sessionID,
		AfterMessageId: afterMessageID,
		TimeoutSeconds: timeoutSeconds,
	}))
	if err != nil {
		return turnWait{}, err
	}
	return turnWait{
		Ready:         resp.Msg.GetReady(),
		Closed:        resp.Msg.GetClosed(),
		Status:        resp.Msg.GetStatus().String(),
		HeadMessageID: resp.Msg.GetHeadMessageId(),
	}, nil
}
