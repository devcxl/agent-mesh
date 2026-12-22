package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/nodeclient"
)

// Supervisor phases reported through NodeState.SupervisorPhase. They describe
// what the desktop did, independent of what /v1/status says.
const (
	supervisorStarting   = "starting"
	supervisorRunning    = "running"
	supervisorRestarting = "restarting"
	supervisorBackoff    = "backoff"
	supervisorGaveUp     = "gave-up"
	supervisorExited     = "exited"
	supervisorAuthFailed = "auth-failed"
)

// superviseNode polls the local agent-node until ctx ends and, when autostart is
// explicitly enabled, starts/restarts the node it owns.
//
// Ownership rules:
//   - an already healthy node is observed, never started a second time;
//   - a clean exit is never restarted;
//   - an auth/token failure is never restarted (a restart cannot fix it);
//   - crashes retry with exponential backoff up to MaxAttempts, then give up.
func (a *App) superviseNode(ctx context.Context) {
	a.pollNode(ctx)
	ticker := time.NewTicker(a.pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			a.stopManagedNode()
			return
		case exit := <-a.nodeExitCh:
			a.handleNodeExit(exit)
			a.pollNode(ctx)
		case <-a.nodeWakeCh:
			a.reconcileNodeSettings(ctx)
			a.pollNode(ctx)
		case <-ticker.C:
			a.reconcileNodeSettings(ctx)
			a.pollNode(ctx)
		}
	}
}

func (a *App) nodeTransitionInProgress() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.nodeRun.restarting || a.nodeRun.stopping
}

func (a *App) pollNode(ctx context.Context) {
	if a.nodeTransitionInProgress() {
		return
	}
	callCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()

	health, err := a.node.Health(callCtx)
	if err != nil {
		a.nodeDown(err)
		a.maybeStartNode(ctx)
		return
	}
	if health.Status != "ok" {
		a.nodeDown(nil)
		a.maybeStartNode(ctx)
		return
	}
	status, err := a.node.Status(callCtx)
	if err != nil {
		if errors.Is(err, nodeclient.ErrNoToken) && !a.authFailureIsTransient() {
			a.nodeAuthFailed(err)
			return
		}
		a.nodeDown(err)
		a.maybeStartNode(ctx)
		return
	}
	a.nodeHealthy(status)
	a.advanceHandoffsFromNodeStatus(status)
}

// nodeHealthy maps /v1/status into NodeState and resets supervisor failure
// counters: a healthy node (ours or external) means the supervisor is idle.
func (a *App) nodeHealthy(status nodeclient.Status) {
	next := nodeStateFromStatus(status)
	next.DaemonConfigured = a.nodeLaunch.Mode == NodeModeDaemon

	a.mu.Lock()
	if a.nodeRun.proc != nil {
		// Only a child that stays healthy for the stable-health window may
		// reset the crash-loop counter. A briefly healthy child that crashes
		// again keeps its accumulated attempts and escalating backoff.
		now := a.now()
		if a.nodeRun.healthySince.IsZero() {
			a.nodeRun.healthySince = now
		}
		if now.Sub(a.nodeRun.healthySince) >= a.nodeLaunch.StableHealth {
			a.nodeRun.attempts = 0
			a.nodeRun.gaveUp = false
		}
		a.nodeRun.authFailed = false
	} else {
		a.nodeRun.attempts = 0
		a.nodeRun.authFailed = false
		a.nodeRun.gaveUp = false
	}
	next.Supervised = a.nodeRun.proc != nil
	next.AutostartEnabled = a.nodeLaunch.Enabled
	next.Attempts = a.nodeRun.attempts
	if next.Supervised {
		next.SupervisorPhase = supervisorRunning
		a.nodeRun.phase = supervisorRunning
		a.nodeRun.lastError = ""
	}
	prev := a.state.Node
	a.mu.Unlock()

	changed := a.applyNode(next)
	if changed && (!prev.Reachable || prev.LastError != "" || prev.SupervisorPhase != next.SupervisorPhase) {
		a.logger.Info("node healthy",
			"state", next.State,
			"protocol", next.Protocol,
			"version", next.Version,
			"supervised", next.Supervised,
		)
	}
}

func (a *App) nodeDown(err error) {
	msg := "node unreachable"
	if err != nil {
		msg = err.Error()
	}
	a.mu.Lock()
	next := NodeState{
		Reachable:        false,
		State:            "offline",
		LastError:        msg,
		Supervised:       a.nodeRun.proc != nil,
		SupervisorPhase:  a.nodeRun.phase,
		AutostartEnabled: a.nodeLaunch.Enabled,
		DaemonConfigured: a.nodeLaunch.Mode == NodeModeDaemon,
		MaxSessions:      daemonMaxFor(a.nodeLaunch),
		Attempts:         a.nodeRun.attempts,
	}
	if a.nodeRun.lastError != "" {
		next.LastError = a.nodeRun.lastError
	}
	a.mu.Unlock()

	if a.applyNode(next) {
		a.logger.Warn("node offline", "err", err, "phase", next.SupervisorPhase)
	}
}

// nodeAuthFailed surfaces a token failure. It never restarts the node: the
// token file is missing/unreadable or the node rejected it, and both survive a
// process restart.
func (a *App) nodeAuthFailed(err error) {
	msg := "agent-node local token unavailable: " + err.Error()
	a.mu.Lock()
	a.nodeRun.authFailed = true
	a.nodeRun.gaveUp = false
	a.nodeRun.phase = supervisorAuthFailed
	a.nodeRun.lastError = msg
	next := a.state.Node
	a.mu.Unlock()

	next.Reachable = true
	next.State = "unauthorized"
	next.LastError = msg
	next.SupervisorPhase = supervisorAuthFailed
	next.AutostartEnabled = a.nodeLaunch.Enabled
	next.DaemonConfigured = a.nodeLaunch.Mode == NodeModeDaemon
	next.MaxSessions = daemonMaxFor(a.nodeLaunch)
	if a.applyNode(next) {
		a.logger.Error("node token rejected", "err", err)
	}
}

// authFailureIsTransient reports whether a freshly started child is still in
// its startup grace window: agent-node writes its 0600 token file after the
// local listener is created, so a brief ErrNoToken is expected.
func (a *App) authFailureIsTransient() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.nodeRun.proc == nil || a.nodeRun.startedAt.IsZero() {
		return false
	}
	return a.now().Sub(a.nodeRun.startedAt) < a.nodeLaunch.StartupGrace
}

// maybeStartNode spawns agent-node when autostart is enabled and the node is
// not already healthy. It is only called after a failed health probe, so it
// never starts a second node next to a running one.
func (a *App) maybeStartNode(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}

	a.mu.Lock()
	launch := a.nodeLaunch
	runner := a.nodeRunner
	if !launch.Enabled || runner == nil || a.nodeRun.proc != nil || a.nodeRun.starting ||
		a.nodeRun.gaveUp || a.nodeRun.authFailed || handoffBlocksSupervisor(a.state) {
		a.mu.Unlock()
		return
	}
	if !a.nodeRun.nextRetry.IsZero() && a.now().Before(a.nodeRun.nextRetry) {
		a.mu.Unlock()
		return
	}
	// Reserve the start slot under the lock so an overlapping poll or a manual
	// restart cannot spawn a second child before proc is set.
	a.nodeRun.starting = true
	a.nodeRun.attempts++
	attempt := a.nodeRun.attempts
	a.nodeRun.nextRetry = time.Time{}
	a.mu.Unlock()

	// The child's mode-scoped default socket/token must match the client
	// endpoint before we start it. Switching only here means an externally
	// started node that disagrees with the saved settings keeps being observed
	// on its own endpoint instead of being shadowed by a new child.
	if err := a.ensureNodeEndpoint(launch.Mode); err != nil {
		a.mu.Lock()
		a.nodeRun.starting = false
		a.mu.Unlock()
		a.scheduleRestart(attempt, fmt.Errorf("node endpoint: %w", err), "")
		return
	}

	a.logger.Info("starting agent-node", "path", launch.Path, "mode", launch.Mode, "attempt", attempt, "max_attempts", launch.MaxAttempts)
	child, err := runner.Start(ctx, launch.Path, launch.startArgs(), launch.startEnv())
	if err != nil {
		a.mu.Lock()
		a.nodeRun.starting = false
		a.mu.Unlock()
		a.scheduleRestart(attempt, fmt.Errorf("start agent-node: %w", err), "")
		return
	}

	pid := child.Pid()
	a.mu.Lock()
	a.nodeRun.proc = child
	a.nodeRun.starting = false
	a.nodeRun.startedAt = a.now()
	a.nodeRun.healthySince = time.Time{}
	a.nodeRun.phase = supervisorStarting
	a.nodeRun.lastError = ""
	a.nodeRun.restarting = false
	a.nodeRun.stopping = false
	a.nodeRun.restartPending = false
	a.nodeRun.restartFailed = false
	a.nodeRun.launch = launch
	exitWait := make(chan struct{})
	a.nodeExitWait = exitWait
	a.mu.Unlock()
	a.logger.Info("agent-node started", "pid", pid, "attempt", attempt)

	a.mu.Lock()
	next := a.state.Node
	a.mu.Unlock()
	next.Supervised = true
	next.SupervisorPhase = supervisorStarting
	next.AutostartEnabled = launch.Enabled
	next.DaemonConfigured = launch.Mode == NodeModeDaemon
	next.MaxSessions = daemonMaxFor(launch)
	next.Attempts = attempt
	a.applyNode(next)

	go a.waitNode(ctx, child, pid, exitWait)
}

// RestartNode is the manual recovery action for a supervisor that has stopped
// on its own (gave-up, a clean exit, or a token failure). It clears the stop
// latch and reuses the normal start path, so the single-instance, autostart and
// backoff rules still apply. It is a no-op when autostart is disabled or a
// child is already running. Autostart-disabled deployments observe an external
// node, so they cannot restart one.
func (a *App) RestartNode() {
	a.mu.Lock()
	launch := a.nodeLaunch
	root := a.rootCtx
	if !launch.Enabled || a.nodeRunner == nil {
		a.mu.Unlock()
		return
	}
	if a.nodeRun.proc != nil {
		a.nodeRun.restartFailed = false
		a.nodeRun.restartPending = true
		a.mu.Unlock()
		a.logger.Info("manual live agent-node restart requested")
		a.publishNodePolicy()
		a.signalNodeWake()
		return
	}
	phase := a.state.Node.SupervisorPhase
	stopped := phase == supervisorGaveUp || phase == supervisorExited || phase == supervisorAuthFailed
	if a.nodeRun.starting || !stopped {
		a.mu.Unlock()
		return
	}
	a.nodeRun.gaveUp = false
	a.nodeRun.authFailed = false
	a.nodeRun.attempts = 0
	a.nodeRun.nextRetry = time.Time{}
	a.nodeRun.healthySince = time.Time{}
	a.nodeRun.phase = ""
	a.nodeRun.lastError = ""
	a.mu.Unlock()

	if root == nil {
		root = context.Background()
	}
	a.logger.Info("manual agent-node restart requested")
	a.update(func(s *State) {
		s.Node.Supervised = false
		s.Node.SupervisorPhase = ""
		s.Node.AutostartEnabled = launch.Enabled
		s.Node.Attempts = 0
		s.Node.LastError = ""
	})
	a.maybeStartNode(root)
}

func (a *App) waitNode(ctx context.Context, proc NodeProcess, pid int, exitWait chan struct{}) {
	err := proc.Wait()
	if exitWait != nil {
		close(exitWait)
	}
	select {
	case a.nodeExitCh <- nodeExit{pid: pid, err: err}:
	case <-ctx.Done():
	}
}

type nodeExit struct {
	pid int
	err error
}

func (a *App) handleNodeExit(exit nodeExit) {
	a.mu.Lock()
	proc := a.nodeRun.proc
	a.nodeRun.proc = nil
	a.nodeRun.starting = false
	a.nodeExitWait = nil
	a.nodeRun.healthySince = time.Time{}
	launch := a.nodeLaunch
	authFailed := a.nodeRun.authFailed
	attempt := a.nodeRun.attempts
	restarting := a.nodeRun.restarting
	stopping := a.nodeRun.stopping
	a.nodeRun.restarting = false
	a.nodeRun.stopping = false
	a.nodeRun.restartPending = false
	if restarting || stopping {
		// Intentional stop for a settings change: never treat a clean SIGINT
		// exit as the "clean exit" latch, and never schedule a crash retry
		// from the old configuration.
		a.nodeRun.gaveUp = false
		a.nodeRun.authFailed = false
		a.nodeRun.nextRetry = time.Time{}
		a.nodeRun.phase = ""
		a.nodeRun.lastError = ""
		if restarting {
			a.nodeRun.attempts = 0
		}
		a.mu.Unlock()
		a.logger.Info("agent-node stopped for settings change", "pid", exit.pid, "restart", restarting)
		return
	}
	a.mu.Unlock()
	tail := nodeStderrTail(proc)

	if exit.err == nil {
		msg := "agent-node exited cleanly; autostart will not restart it"
		if tail != "" {
			msg += "; last output: " + tail
		}
		a.mu.Lock()
		a.nodeRun.gaveUp = true
		a.nodeRun.phase = supervisorExited
		a.nodeRun.lastError = msg
		a.mu.Unlock()
		a.logger.Info("agent-node exited cleanly", "pid", exit.pid)
		a.applySupervisorNode(supervisorExited, msg)
		return
	}
	a.logger.Warn("agent-node exited", "pid", exit.pid, "err", exit.err)

	if !launch.Enabled {
		msg := ""
		if tail != "" {
			msg = "agent-node output: " + tail
		}
		a.applySupervisorNode(supervisorExited, msg)
		return
	}
	if authFailed {
		a.mu.Lock()
		a.nodeRun.gaveUp = true
		a.nodeRun.phase = supervisorAuthFailed
		a.mu.Unlock()
		a.applySupervisorNode(supervisorAuthFailed, "")
		return
	}
	if attempt < 1 {
		// A crash after a stable-health reset starts a fresh failure chain.
		attempt = 1
		a.mu.Lock()
		a.nodeRun.attempts = attempt
		a.mu.Unlock()
	}
	a.scheduleRestart(attempt, exit.err, tail)
}

func nodeStderrTail(proc NodeProcess) string {
	if proc == nil {
		return ""
	}
	if reporter, ok := proc.(NodeProcessTail); ok {
		return reporter.StderrTail()
	}
	return ""
}

// scheduleRestart records a failed start/crash and either schedules a backoff
// retry or, at MaxAttempts, gives up until the app is restarted. tail is the
// child's captured output, appended so LastError explains the crash.
func (a *App) scheduleRestart(attempt int, cause error, tail string) {
	a.mu.Lock()
	a.nodeRun.proc = nil
	a.nodeRun.starting = false
	a.nodeExitWait = nil
	if attempt >= a.nodeLaunch.MaxAttempts {
		a.nodeRun.gaveUp = true
		a.nodeRun.phase = supervisorGaveUp
		a.nodeRun.lastError = fmt.Sprintf("agent-node failed after %d attempt(s): %v", attempt, cause)
	} else {
		delay := a.nodeLaunch.backoff(attempt)
		a.nodeRun.phase = supervisorBackoff
		a.nodeRun.nextRetry = a.now().Add(delay)
		a.nodeRun.lastError = fmt.Sprintf("agent-node exited (%v); retry %d/%d in %s", cause, attempt, a.nodeLaunch.MaxAttempts, delay)
	}
	if tail != "" {
		a.nodeRun.lastError += "; last output: " + tail
	}
	phase := a.nodeRun.phase
	msg := a.nodeRun.lastError
	a.mu.Unlock()

	a.logger.Error("agent-node restart scheduled", "phase", phase, "attempt", attempt, "err", cause)
	a.applySupervisorNode(phase, msg)
}

// applySupervisorNode overlays a supervisor phase onto the current node state
// without inventing reachability.
func (a *App) applySupervisorNode(phase, msg string) {
	a.mu.Lock()
	next := a.state.Node
	next.Supervised = phase == supervisorStarting || phase == supervisorRunning || phase == supervisorRestarting
	next.SupervisorPhase = phase
	next.AutostartEnabled = a.nodeLaunch.Enabled
	next.DaemonConfigured = a.nodeLaunch.Mode == NodeModeDaemon
	next.MaxSessions = daemonMaxFor(a.nodeLaunch)
	next.Attempts = a.nodeRun.attempts
	if msg != "" {
		next.LastError = msg
	}
	a.mu.Unlock()
	a.applyNode(next)
}

// applyNode publishes a node state when it actually changed and reports whether
// it did.
func (a *App) applyNode(next NodeState) bool {
	next.CheckedAt = a.now()
	a.mu.Lock()
	a.decorateNodeLocked(&next)
	prev := a.state.Node
	prev.CheckedAt = time.Time{}
	cmp := next
	cmp.CheckedAt = time.Time{}
	changed := !nodeStatesEqual(prev, cmp)
	if changed {
		a.state.Node = next
		a.state.UpdatedAt = a.now()
	}
	a.mu.Unlock()
	if changed {
		a.publish()
	}
	return changed
}

// reconcileNodeSettings stops/restarts the desktop-owned child when the
// effective launch arguments changed. It never touches an externally started
// node: only a process recorded in nodeRun.proc is eligible.
func (a *App) reconcileNodeSettings(ctx context.Context) {
	a.mu.Lock()
	proc := a.nodeRun.proc
	if proc == nil || a.nodeRun.restarting || a.nodeRun.stopping {
		a.mu.Unlock()
		return
	}
	launch := a.nodeLaunch
	childLaunch := a.nodeRun.launch
	if !a.nodeRun.restartPending && !nodeLaunchArgsDiffer(childLaunch, launch) {
		a.mu.Unlock()
		return
	}
	a.nodeRun.restartPending = false
	restart := launch.Enabled && a.nodeRunner != nil
	if restart {
		a.nodeRun.restarting = true
		a.nodeRun.stopping = false
		a.nodeRun.phase = supervisorRestarting
		a.nodeRun.lastError = ""
	} else {
		a.nodeRun.stopping = true
		a.nodeRun.restarting = false
		a.nodeRun.phase = ""
		a.nodeRun.lastError = ""
	}
	waitCh := a.nodeExitWait
	a.mu.Unlock()

	if restart {
		a.logger.Info("restarting managed agent-node for updated settings",
			"pid", proc.Pid(), "mode", launch.Mode, "max_sessions", launch.MaxSessions)
		a.applySupervisorNode(supervisorRestarting, "")
	} else {
		a.logger.Info("stopping managed agent-node for updated settings",
			"pid", proc.Pid(), "autostart", launch.Enabled)
		a.applySupervisorNode("", "")
	}
	a.stopNodeForSettings(ctx, proc, waitCh)
}

// stopNodeForSettings asks a desktop-owned child to stop gracefully and
// escalates to Kill after the same 5s grace used by Stop. It does not wait
// synchronously; waitNode delivers the exit through handleNodeExit.
func (a *App) stopNodeForSettings(ctx context.Context, proc NodeProcess, waitCh chan struct{}) {
	if err := proc.Stop(); err != nil {
		a.logger.Warn("agent-node stop for settings failed", "pid", proc.Pid(), "err", err)
		if killer, ok := proc.(NodeProcessKiller); ok {
			_ = killer.Kill()
		} else {
			a.mu.Lock()
			if a.nodeRun.proc == proc {
				a.nodeRun.restarting = false
				a.nodeRun.stopping = false
				a.nodeRun.restartFailed = true
				a.nodeRun.phase = supervisorRunning
			}
			a.mu.Unlock()
			a.applySupervisorNode(supervisorRunning, "agent-node could not be stopped; restart required")
			return
		}
	}
	if waitCh == nil {
		return
	}
	go func() {
		select {
		case <-waitCh:
			return
		case <-time.After(5 * time.Second):
		}
		a.mu.Lock()
		same := a.nodeRun.proc == proc && (a.nodeRun.restarting || a.nodeRun.stopping)
		a.mu.Unlock()
		if !same {
			return
		}
		if killer, ok := proc.(NodeProcessKiller); ok {
			a.logger.Warn("agent-node did not stop for settings; killing", "pid", proc.Pid())
			_ = killer.Kill()
		}
	}()
	_ = ctx
}

// ensureNodeEndpoint switches the node client to the socket/token pair for
// mode when the client supports it. It is called only when starting a managed
// child, never while merely observing an external node.
func (a *App) ensureNodeEndpoint(mode string) error {
	a.mu.Lock()
	setter, ok := a.node.(interface {
		SetEndpoint(socketPath, tokenFile string) error
	})
	resolver := a.nodeEndpointForMode
	a.mu.Unlock()
	if !ok || resolver == nil {
		return nil
	}
	socket, tokenFile := resolver(mode)
	if socket == "" && tokenFile == "" {
		return nil
	}
	return setter.SetEndpoint(socket, tokenFile)
}

// daemonMaxFor returns the configured worker cap when daemon mode is requested,
// or 0 for a single-session node.
func daemonMaxFor(c NodeLaunchConfig) int {
	if c.Mode == NodeModeDaemon {
		return c.MaxSessions
	}
	return 0
}

// stopManagedNode shuts down the child this instance started (never an
// externally started node) when the app exits.
func (a *App) stopManagedNode() {
	a.mu.Lock()
	proc := a.nodeRun.proc
	a.nodeRun.proc = nil
	a.mu.Unlock()
	if proc == nil {
		return
	}
	a.logger.Info("stopping agent-node child", "pid", proc.Pid())
	if err := proc.Stop(); err != nil {
		a.logger.Warn("agent-node stop failed", "pid", proc.Pid(), "err", err)
	}
}
