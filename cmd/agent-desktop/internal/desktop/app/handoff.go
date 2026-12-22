package app

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/nodeclient"
)

// Handoff phases for the same-machine single-session dispatch. The order is
// queued -> claimed -> node_started -> running; failed/completed are terminal.
const (
	HandoffPhaseQueued      = "queued"
	HandoffPhaseClaimed     = "claimed"
	HandoffPhaseNodeStarted = "node_started"
	HandoffPhaseRunning     = "running"
	HandoffPhaseCompleted   = "completed"
	HandoffPhaseFailed      = "failed"
)

const maxVisibleHandoffs = 8

// HandoffState is the observable state of one session handoff.
type HandoffState struct {
	SessionID   string
	TaskID      string
	WorkspaceID string
	WorktreeID  string
	LocalPath   string
	Phase       string
	Reason      string
	Message     string
	Retryable   bool
	UpdatedAt   time.Time
}

type handoffRequest struct {
	WorkspaceID string
	TaskID      string
	SessionID   string
	WorktreeID  string
	DeviceID    string
}

type handoffRecord struct {
	req       handoffRequest
	phase     string
	inFlight  bool
	proc      NodeProcess
	reason    string
	message   string
	localPath string
	retryable bool
}

func (a *App) handoffStateFromRecordLocked(rec *handoffRecord) HandoffState {
	return HandoffState{
		SessionID:   rec.req.SessionID,
		TaskID:      rec.req.TaskID,
		WorkspaceID: rec.req.WorkspaceID,
		WorktreeID:  rec.req.WorktreeID,
		LocalPath:   rec.localPath,
		Phase:       rec.phase,
		Reason:      rec.reason,
		Message:     rec.message,
		Retryable:   rec.retryable,
		UpdatedAt:   a.now(),
	}
}

func (a *App) upsertHandoffState(h HandoffState) {
	a.update(func(s *State) {
		for i := range s.Handoffs {
			if s.Handoffs[i].SessionID == h.SessionID {
				s.Handoffs[i] = h
				return
			}
		}
		s.Handoffs = append(s.Handoffs, h)
		if len(s.Handoffs) > maxVisibleHandoffs {
			s.Handoffs = append([]HandoffState(nil), s.Handoffs[len(s.Handoffs)-maxVisibleHandoffs:]...)
		}
	})
}

// recordQueuedHandoff marks a Hub-queued session (offline device or capacity)
// without spawning a process. The reason is surfaced in the handoff panel.
func (a *App) recordQueuedHandoff(req handoffRequest, reason string) {
	if strings.TrimSpace(req.SessionID) == "" {
		return
	}
	a.handoffMu.Lock()
	if a.handoffs == nil {
		a.handoffs = make(map[string]*handoffRecord)
	}
	rec := a.handoffs[req.SessionID]
	if rec == nil {
		rec = &handoffRecord{req: req}
		a.handoffs[req.SessionID] = rec
	} else {
		// Keep the latest non-empty binding; never downgrade a live handoff.
		if rec.inFlight || rec.phase == HandoffPhaseNodeStarted || rec.phase == HandoffPhaseRunning || rec.phase == HandoffPhaseCompleted {
			a.handoffMu.Unlock()
			return
		}
		if req.WorktreeID != "" {
			rec.req.WorktreeID = req.WorktreeID
		}
		if req.DeviceID != "" {
			rec.req.DeviceID = req.DeviceID
		}
		if req.TaskID != "" {
			rec.req.TaskID = req.TaskID
		}
	}
	rec.phase = HandoffPhaseQueued
	rec.inFlight = false
	rec.proc = nil
	rec.reason = strings.TrimSpace(reason)
	rec.message = ""
	rec.localPath = ""
	rec.retryable = false
	snapshot := a.handoffStateFromRecordLocked(rec)
	a.handoffMu.Unlock()
	a.upsertHandoffState(snapshot)
}

// startHandoff transitions an active same-machine session to claimed and
// launches one single-session agent-node. Repeated calls for the same session
// id are idempotent; only explicit retry re-arms a failed handoff.
func (a *App) startHandoff(req handoffRequest, retry bool) {
	if strings.TrimSpace(req.SessionID) == "" || strings.TrimSpace(req.WorkspaceID) == "" {
		return
	}
	a.mu.Lock()
	launch := a.nodeLaunch
	a.mu.Unlock()
	if launch.IsDaemon() {
		// Resident daemons discover work through WaitForWork; per-session
		// handoff is only for single-session mode.
		return
	}
	a.handoffMu.Lock()
	if a.handoffs == nil {
		a.handoffs = make(map[string]*handoffRecord)
	}
	rec := a.handoffs[req.SessionID]
	if rec != nil {
		if rec.inFlight {
			a.handoffMu.Unlock()
			return
		}
		switch rec.phase {
		case HandoffPhaseClaimed, HandoffPhaseNodeStarted, HandoffPhaseRunning, HandoffPhaseCompleted:
			a.handoffMu.Unlock()
			return
		case HandoffPhaseFailed:
			if !retry {
				a.handoffMu.Unlock()
				return
			}
		}
		if req.TaskID != "" {
			rec.req.TaskID = req.TaskID
		}
		if req.WorktreeID != "" {
			rec.req.WorktreeID = req.WorktreeID
		}
		if req.DeviceID != "" {
			rec.req.DeviceID = req.DeviceID
		}
	} else {
		rec = &handoffRecord{req: req}
		a.handoffs[req.SessionID] = rec
	}
	rec.phase = HandoffPhaseClaimed
	rec.inFlight = true
	rec.proc = nil
	rec.reason = ""
	rec.message = ""
	rec.localPath = ""
	rec.retryable = false
	snapshot := a.handoffStateFromRecordLocked(rec)
	a.handoffMu.Unlock()
	a.upsertHandoffState(snapshot)
	go a.performHandoff(rec)
}

// RetryHandoff re-arms a failed handoff for one session after the user fixes
// the cause (binary path, missing worktree, transient start failure).
func (a *App) RetryHandoff(sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return
	}
	a.handoffMu.Lock()
	rec := a.handoffs[sessionID]
	if rec == nil || rec.phase != HandoffPhaseFailed || rec.inFlight {
		a.handoffMu.Unlock()
		return
	}
	req := rec.req
	a.handoffMu.Unlock()
	a.startHandoff(req, true)
}

func (a *App) failHandoff(rec *handoffRecord, reason, message string) {
	a.handoffMu.Lock()
	rec.inFlight = false
	rec.phase = HandoffPhaseFailed
	rec.reason = reason
	rec.message = message
	rec.retryable = true
	rec.proc = nil
	snapshot := a.handoffStateFromRecordLocked(rec)
	a.handoffMu.Unlock()
	a.logger.Warn("session handoff failed", "session", rec.req.SessionID, "reason", reason, "err", message)
	a.upsertHandoffState(snapshot)
}

func (a *App) performHandoff(rec *handoffRecord) {
	ctx, cancel := a.actionContext(60 * time.Second)
	defer cancel()

	a.mu.Lock()
	launch := a.nodeLaunch
	runner := a.nodeRunner
	lister := a.worktrees
	resolver := a.nodeEndpointForWorktree
	nodeAPI := a.node
	a.mu.Unlock()

	a.handoffMu.Lock()
	req := rec.req
	a.handoffMu.Unlock()

	if strings.TrimSpace(req.WorktreeID) == "" {
		a.failHandoff(rec, "worktree_missing", "the session has no worktree binding")
		return
	}
	if lister == nil {
		a.failHandoff(rec, "worktree_lookup_unavailable", "worktree lookup is not configured")
		return
	}
	localDevice := strings.TrimSpace(lister.DeviceID())
	if req.DeviceID != "" && localDevice != "" && req.DeviceID != localDevice {
		a.failHandoff(rec, "worktree_not_local", "the session is assigned to another device")
		return
	}
	worktrees, err := lister.ListWorktrees(ctx, req.WorkspaceID, localDevice)
	if err != nil {
		a.failHandoff(rec, "worktree_lookup_failed", err.Error())
		return
	}
	localPath := ""
	for _, wt := range worktrees {
		if wt.ID == req.WorktreeID {
			localPath = strings.TrimSpace(wt.LocalPath)
			break
		}
	}
	if localPath == "" {
		a.failHandoff(rec, "worktree_not_local", "the worktree is not registered on this device")
		return
	}
	info, err := os.Stat(localPath)
	if err != nil || !info.IsDir() {
		msg := "worktree path does not exist: " + localPath
		if err != nil {
			msg = err.Error()
		}
		a.failHandoff(rec, "worktree_path_missing", msg)
		return
	}
	if strings.TrimSpace(launch.Path) == "" {
		a.failHandoff(rec, "node_binary_missing", "configure the agent-node binary path in Settings")
		return
	}
	if !filepath.IsAbs(launch.Path) {
		a.failHandoff(rec, "node_binary_invalid", "agent-node binary path must be absolute: "+launch.Path)
		return
	}
	if runner == nil {
		a.failHandoff(rec, "node_runner_unavailable", "local process runner is not configured")
		return
	}
	if resolver != nil {
		if setter, ok := nodeAPI.(interface {
			SetEndpoint(socketPath, tokenFile string) error
		}); ok {
			socket, tokenFile := resolver(req.WorktreeID)
			if strings.TrimSpace(socket) != "" {
				if err := setter.SetEndpoint(socket, tokenFile); err != nil {
					a.failHandoff(rec, "node_endpoint_failed", err.Error())
					return
				}
			}
		}
	}

	args := handoffArgs(launch, req.WorkspaceID, req.SessionID, req.WorktreeID, localPath)
	env := handoffEnv(launch)
	child, err := runner.Start(ctx, launch.Path, args, env)
	if err != nil {
		a.failHandoff(rec, "process_start_failed", err.Error())
		return
	}

	a.handoffMu.Lock()
	if rec.proc != nil || !rec.inFlight {
		a.handoffMu.Unlock()
		return
	}
	rec.proc = child
	rec.inFlight = false
	rec.phase = HandoffPhaseNodeStarted
	rec.localPath = localPath
	rec.reason = ""
	rec.message = ""
	rec.retryable = false
	snapshot := a.handoffStateFromRecordLocked(rec)
	a.handoffMu.Unlock()
	a.logger.Info("session handoff started agent-node", "session", req.SessionID, "worktree", req.WorktreeID, "pid", child.Pid())
	a.upsertHandoffState(snapshot)
	a.signalNodeWake()
	go a.waitHandoff(rec, child)
}

func (a *App) waitHandoff(rec *handoffRecord, proc NodeProcess) {
	err := proc.Wait()
	tail := nodeStderrTail(proc)
	a.handoffMu.Lock()
	if rec.proc != proc {
		a.handoffMu.Unlock()
		return
	}
	rec.proc = nil
	rec.inFlight = false
	if err == nil {
		rec.phase = HandoffPhaseCompleted
		rec.reason = ""
		rec.message = ""
		rec.retryable = false
	} else {
		rec.phase = HandoffPhaseFailed
		rec.reason = "process_exited"
		rec.message = err.Error()
		if tail != "" {
			rec.message += "; last output: " + tail
		}
		rec.retryable = true
	}
	snapshot := a.handoffStateFromRecordLocked(rec)
	phase := rec.phase
	a.handoffMu.Unlock()
	a.logger.Info("session handoff process exited", "session", rec.req.SessionID, "phase", phase, "err", err)
	a.upsertHandoffState(snapshot)
}

// advanceHandoffsFromNodeStatus moves node_started handoffs to running once
// the local node reports the same session with a lease or active turn state.
func (a *App) advanceHandoffsFromNodeStatus(status nodeclient.Status) {
	if status.SessionID == "" && status.LeaseSessionID == "" {
		return
	}
	a.handoffMu.Lock()
	var changed []HandoffState
	for _, rec := range a.handoffs {
		if rec.phase != HandoffPhaseNodeStarted {
			continue
		}
		if nodeStatusRunsSession(status, rec.req.SessionID) {
			rec.phase = HandoffPhaseRunning
			changed = append(changed, a.handoffStateFromRecordLocked(rec))
		}
	}
	a.handoffMu.Unlock()
	for _, h := range changed {
		a.upsertHandoffState(h)
	}
}

func nodeStatusRunsSession(status nodeclient.Status, sessionID string) bool {
	if status.SessionID != sessionID && status.LeaseSessionID != sessionID {
		return false
	}
	if status.FencingToken > 0 {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(status.State)) {
	case "", "init", "prepare_context", "failed", "done":
		return false
	default:
		return true
	}
}

func (a *App) stopHandoffProcesses() {
	a.handoffMu.Lock()
	procs := make([]NodeProcess, 0, len(a.handoffs))
	for _, rec := range a.handoffs {
		if rec.proc != nil {
			procs = append(procs, rec.proc)
		}
	}
	a.handoffMu.Unlock()
	for _, proc := range procs {
		if err := proc.Stop(); err != nil {
			if killer, ok := proc.(NodeProcessKiller); ok {
				_ = killer.Kill()
			}
		}
	}
}

// handoffBlocksSupervisor reports whether a handoff-owned single-session node
// is using the local node slot, so the settings supervisor must not spawn a
// second child concurrently.
func handoffBlocksSupervisor(state State) bool {
	for _, h := range state.Handoffs {
		switch h.Phase {
		case HandoffPhaseClaimed, HandoffPhaseNodeStarted, HandoffPhaseRunning:
			return true
		}
	}
	return false
}

var handoffSkipValueFlags = map[string]bool{
	"workspace-id": true,
	"session-id":   true,
	"worktree-id":  true,
	"worktree-dir": true,
	"max-sessions": true,
}

var handoffSkipBoolFlags = map[string]bool{
	"daemon": true,
	"follow": true,
}

// handoffArgs builds the static single-session agent-node arguments from the
// Hub response and registered worktree, dropping any manual static session
// flags already present in the managed launch configuration.
func handoffArgs(launch NodeLaunchConfig, workspaceID, sessionID, worktreeID, worktreeDir string) []string {
	args := make([]string, 0, len(launch.Args)+12)
	for i := 0; i < len(launch.Args); i++ {
		raw := launch.Args[i]
		trimmed := strings.TrimLeft(strings.TrimSpace(raw), "-")
		if trimmed == strings.TrimSpace(raw) || trimmed == "" {
			args = append(args, raw)
			continue
		}
		name, _, hasEq := strings.Cut(trimmed, "=")
		if handoffSkipBoolFlags[name] {
			continue
		}
		if handoffSkipValueFlags[name] {
			if !hasEq {
				i++
			}
			continue
		}
		args = append(args, raw)
	}
	if cfg := strings.TrimSpace(launch.ConfigPath); cfg != "" && !hasConfigArg(args) {
		args = append([]string{"--config=" + cfg}, args...)
	}
	// Force single-session mode explicitly: a setup-generated node.json sets
	// daemon=true, and the flag must override the config value.
	return append(args,
		"--daemon=false",
		"--follow=false",
		"--workspace-id", workspaceID,
		"--session-id", sessionID,
		"--worktree-id", worktreeID,
		"--worktree-dir", worktreeDir,
	)
}

// handoffEnv carries the configured child environment while forcing the
// single-session runtime flags so an inherited daemon/follow setting cannot
// conflict with the pinned session.
func handoffEnv(launch NodeLaunchConfig) []string {
	overridden := map[string]bool{
		"AGENT_MESH_DAEMON":       true,
		"AGENT_MESH_FOLLOW":       true,
		"AGENT_MESH_MAX_SESSIONS": true,
		"AGENT_MESH_SESSION_ID":   true,
		"AGENT_MESH_WORKTREE_ID":  true,
		"AGENT_MESH_WORKSPACE_ID": true,
		"AGENT_MESH_WORKTREE_DIR": true,
	}
	env := make([]string, 0, len(launch.Env)+7)
	for _, entry := range launch.Env {
		key, _, _ := strings.Cut(entry, "=")
		if overridden[strings.TrimSpace(key)] {
			continue
		}
		env = append(env, entry)
	}
	return append(env,
		"AGENT_MESH_DAEMON=0",
		"AGENT_MESH_FOLLOW=0",
		"AGENT_MESH_SESSION_ID=",
		"AGENT_MESH_WORKTREE_ID=",
		"AGENT_MESH_WORKSPACE_ID=",
		"AGENT_MESH_WORKTREE_DIR=",
	)
}
