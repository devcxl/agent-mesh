package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/nodeclient"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Unix(1_700_000_000, 0).UTC()}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type fakeProc struct {
	pid   int
	exit  chan error
	mu    sync.Mutex
	stops int
	waits int
}

func (p *fakeProc) Pid() int { return p.pid }

func (p *fakeProc) Wait() error {
	p.mu.Lock()
	p.waits++
	p.mu.Unlock()
	return <-p.exit
}

func (p *fakeProc) Stop() error {
	p.mu.Lock()
	p.stops++
	p.mu.Unlock()
	return nil
}

type fakeRunner struct {
	mu    sync.Mutex
	procs []*fakeProc
	err   error
	paths []string
	args  [][]string
	envs  [][]string
}

func (r *fakeRunner) Start(_ context.Context, path string, args, env []string) (NodeProcess, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return nil, r.err
	}
	p := &fakeProc{pid: 100 + len(r.procs), exit: make(chan error, 1)}
	r.procs = append(r.procs, p)
	r.paths = append(r.paths, path)
	r.args = append(r.args, append([]string(nil), args...))
	r.envs = append(r.envs, append([]string(nil), env...))
	return p, nil
}

func (r *fakeRunner) started() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.procs)
}

func (r *fakeRunner) last() *fakeProc {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.procs) == 0 {
		return nil
	}
	return r.procs[len(r.procs)-1]
}

func newSupervisorApp(node *fakeNode, runner *fakeRunner, clock *fakeClock, launch NodeLaunchConfig) *App {
	if launch.Path == "" {
		launch.Path = "/opt/agent-mesh/agent-node"
	}
	return New(Options{
		Node:         node,
		NodeRunner:   runner,
		NodeLaunch:   launch,
		Now:          clock.Now,
		PollInterval: time.Hour,
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
}

func autostartConfig() NodeLaunchConfig {
	return NodeLaunchConfig{
		Enabled:     true,
		Path:        "/opt/agent-mesh/agent-node",
		Args:        []string{"--workspace-id", "ws-1"},
		BackoffMin:  time.Second,
		BackoffMax:  30 * time.Second,
		MaxAttempts: 3,
	}
}

func TestSupervisorObservesHealthyNodeWithoutStarting(t *testing.T) {
	node := &fakeNode{
		health: nodeclient.Health{Status: "ok"},
		status: nodeclient.Status{State: "running", Protocol: "v1", FencingToken: 3},
	}
	runner := &fakeRunner{}
	clock := newFakeClock()
	a := newSupervisorApp(node, runner, clock, autostartConfig())

	a.pollNode(context.Background())

	if runner.started() != 0 {
		t.Fatalf("started %d nodes, want 0 for an already healthy node", runner.started())
	}
	st := a.State()
	if !st.Node.Reachable || st.Node.Supervised || st.Node.SupervisorPhase != "" {
		t.Fatalf("node = %+v, want reachable and not supervised", st.Node)
	}
}

func TestSupervisorStartsWhenNodeOffline(t *testing.T) {
	node := &fakeNode{err: errors.New("connection refused")}
	runner := &fakeRunner{}
	clock := newFakeClock()
	a := newSupervisorApp(node, runner, clock, autostartConfig())

	a.pollNode(context.Background())

	if runner.started() != 1 {
		t.Fatalf("started = %d, want 1", runner.started())
	}
	if got := runner.paths[0]; got != "/opt/agent-mesh/agent-node" {
		t.Fatalf("path = %q", got)
	}
	if got := runner.args[0]; len(got) != 2 || got[0] != "--workspace-id" {
		t.Fatalf("args = %v", got)
	}
	st := a.State()
	if !st.Node.Supervised || st.Node.SupervisorPhase != supervisorStarting {
		t.Fatalf("node = %+v, want starting+supervised", st.Node)
	}
}

func TestSupervisorDisabledNeverStarts(t *testing.T) {
	node := &fakeNode{err: errors.New("connection refused")}
	runner := &fakeRunner{}
	clock := newFakeClock()
	launch := autostartConfig()
	launch.Enabled = false
	a := newSupervisorApp(node, runner, clock, launch)

	a.pollNode(context.Background())

	if runner.started() != 0 {
		t.Fatalf("started = %d, want 0 when autostart is disabled", runner.started())
	}
	if st := a.State(); st.Node.SupervisorPhase != "" {
		t.Fatalf("supervisor phase = %q, want empty", st.Node.SupervisorPhase)
	}
}

func TestSupervisorBacksOffAndRetries(t *testing.T) {
	node := &fakeNode{err: errors.New("connection refused")}
	runner := &fakeRunner{}
	clock := newFakeClock()
	a := newSupervisorApp(node, runner, clock, autostartConfig())

	a.pollNode(context.Background())
	if runner.started() != 1 {
		t.Fatalf("first start = %d", runner.started())
	}
	proc := runner.last()
	a.handleNodeExit(nodeExit{pid: proc.Pid(), err: errors.New("exit status 1")})

	st := a.State()
	if st.Node.SupervisorPhase != supervisorBackoff || st.Node.Attempts != 1 {
		t.Fatalf("node after crash = %+v", st.Node)
	}

	// Before the 1s backoff elapses the supervisor must not start again.
	a.pollNode(context.Background())
	if runner.started() != 1 {
		t.Fatalf("started %d during backoff, want 1", runner.started())
	}

	clock.Advance(time.Second)
	a.pollNode(context.Background())
	if runner.started() != 2 {
		t.Fatalf("started = %d after backoff, want 2", runner.started())
	}

	// Second failure waits 2s, demonstrating exponential growth.
	a.handleNodeExit(nodeExit{pid: runner.last().Pid(), err: errors.New("exit status 1")})
	clock.Advance(time.Second)
	a.pollNode(context.Background())
	if runner.started() != 2 {
		t.Fatalf("started during 2s backoff, want 2")
	}
	clock.Advance(time.Second)
	a.pollNode(context.Background())
	if runner.started() != 3 {
		t.Fatalf("started = %d after 2s backoff, want 3", runner.started())
	}
}

func TestSupervisorGivesUpAfterMaxAttempts(t *testing.T) {
	node := &fakeNode{err: errors.New("connection refused")}
	runner := &fakeRunner{}
	clock := newFakeClock()
	launch := autostartConfig()
	launch.MaxAttempts = 2
	a := newSupervisorApp(node, runner, clock, launch)

	for i := 0; i < launch.MaxAttempts; i++ {
		a.pollNode(context.Background())
		if runner.started() != i+1 {
			t.Fatalf("start %d = %d", i+1, runner.started())
		}
		a.handleNodeExit(nodeExit{pid: runner.last().Pid(), err: fmt.Errorf("crash %d", i)})
		clock.Advance(launch.BackoffMax)
	}

	st := a.State()
	if st.Node.SupervisorPhase != supervisorGaveUp {
		t.Fatalf("phase = %q, want gave-up", st.Node.SupervisorPhase)
	}
	clock.Advance(time.Hour)
	a.pollNode(context.Background())
	if runner.started() != launch.MaxAttempts {
		t.Fatalf("started = %d after give-up, want %d", runner.started(), launch.MaxAttempts)
	}
	if st := a.State(); st.Node.LastError == "" {
		t.Fatal("give-up must surface an error")
	}
}

func TestSupervisorDoesNotRestartCleanExit(t *testing.T) {
	node := &fakeNode{err: errors.New("connection refused")}
	runner := &fakeRunner{}
	clock := newFakeClock()
	a := newSupervisorApp(node, runner, clock, autostartConfig())

	a.pollNode(context.Background())
	a.handleNodeExit(nodeExit{pid: runner.last().Pid(), err: nil})

	st := a.State()
	if st.Node.SupervisorPhase != supervisorExited {
		t.Fatalf("phase = %q, want exited", st.Node.SupervisorPhase)
	}
	clock.Advance(time.Hour)
	a.pollNode(context.Background())
	if runner.started() != 1 {
		t.Fatalf("started = %d after clean exit, want 1", runner.started())
	}
}

func TestSupervisorDoesNotRestartAuthFailure(t *testing.T) {
	node := &fakeNode{
		health:    nodeclient.Health{Status: "ok"},
		statusErr: fmt.Errorf("%w: node rejected the local token", nodeclient.ErrNoToken),
	}
	runner := &fakeRunner{}
	clock := newFakeClock()
	a := newSupervisorApp(node, runner, clock, autostartConfig())

	a.pollNode(context.Background())

	if runner.started() != 0 {
		t.Fatalf("started = %d, want 0 on auth failure", runner.started())
	}
	st := a.State()
	if st.Node.SupervisorPhase != supervisorAuthFailed {
		t.Fatalf("phase = %q, want auth-failed", st.Node.SupervisorPhase)
	}
	if st.Node.LastError == "" {
		t.Fatal("auth failure must be user-visible")
	}

	clock.Advance(time.Hour)
	a.pollNode(context.Background())
	if runner.started() != 0 {
		t.Fatalf("started = %d after auth failure, want 0", runner.started())
	}
}

func TestSupervisorStartErrorBacksOff(t *testing.T) {
	node := &fakeNode{err: errors.New("connection refused")}
	runner := &fakeRunner{err: errors.New("exec: permission denied")}
	clock := newFakeClock()
	a := newSupervisorApp(node, runner, clock, autostartConfig())

	a.pollNode(context.Background())

	st := a.State()
	if st.Node.SupervisorPhase != supervisorBackoff || st.Node.Attempts != 1 {
		t.Fatalf("node = %+v", st.Node)
	}
	if st.Node.LastError == "" {
		t.Fatal("start failure must be visible")
	}
	if runner.started() != 0 {
		t.Fatalf("started = %d", runner.started())
	}
}

func TestSupervisorHealthyResetsAttempts(t *testing.T) {
	node := &fakeNode{err: errors.New("connection refused")}
	runner := &fakeRunner{}
	clock := newFakeClock()
	a := newSupervisorApp(node, runner, clock, autostartConfig())

	a.pollNode(context.Background())
	a.handleNodeExit(nodeExit{pid: runner.last().Pid(), err: errors.New("crash")})

	node.err = nil
	node.health = nodeclient.Health{Status: "ok"}
	node.status = nodeclient.Status{State: "running", Protocol: "v1"}
	a.pollNode(context.Background())

	st := a.State()
	if !st.Node.Reachable || st.Node.Attempts != 0 || st.Node.SupervisorPhase != "" {
		t.Fatalf("node = %+v, want healthy with reset supervisor", st.Node)
	}
}

func TestSupervisorBriefHealthDoesNotResetBackoff(t *testing.T) {
	node := &fakeNode{err: errors.New("connection refused")}
	runner := &fakeRunner{}
	clock := newFakeClock()
	launch := autostartConfig()
	launch.StableHealth = 5 * time.Second
	launch.MaxAttempts = 3
	launch.BackoffMin = time.Second
	launch.BackoffMax = 2 * time.Second
	a := newSupervisorApp(node, runner, clock, launch)
	ctx := context.Background()

	// Attempt 1 starts, becomes healthy briefly (< stable window), then crashes.
	a.pollNode(ctx)
	if runner.started() != 1 {
		t.Fatalf("started = %d, want 1", runner.started())
	}
	node.err = nil
	node.health = nodeclient.Health{Status: "ok"}
	node.status = nodeclient.Status{State: "running", Protocol: "v1"}
	a.pollNode(ctx)
	clock.Advance(1 * time.Second)
	node.err = errors.New("exit status 1")
	a.handleNodeExit(nodeExit{pid: runner.last().Pid(), err: errors.New("exit status 1")})
	st := a.State()
	if st.Node.SupervisorPhase != supervisorBackoff || st.Node.Attempts != 1 {
		t.Fatalf("after brief-health crash = %+v, want backoff attempt 1", st.Node)
	}

	// Retry 1 after 1s (attempt 2), briefly healthy, crash -> 2s backoff.
	clock.Advance(time.Second)
	a.pollNode(ctx)
	if runner.started() != 2 {
		t.Fatalf("started = %d, want 2", runner.started())
	}
	node.err = nil
	a.pollNode(ctx)
	clock.Advance(time.Second)
	node.err = errors.New("exit status 1")
	a.handleNodeExit(nodeExit{pid: runner.last().Pid(), err: errors.New("exit status 1")})
	clock.Advance(time.Second)
	a.pollNode(ctx)
	if runner.started() != 2 {
		t.Fatalf("started during 2s backoff = %d, want 2", runner.started())
	}
	clock.Advance(time.Second)
	a.pollNode(ctx)
	if runner.started() != 3 {
		t.Fatalf("started after bounded backoff = %d, want 3", runner.started())
	}
	// Attempt 3 crashes and the supervisor gives up instead of resetting.
	node.err = errors.New("exit status 1")
	a.handleNodeExit(nodeExit{pid: runner.last().Pid(), err: errors.New("exit status 1")})
	st = a.State()
	if st.Node.SupervisorPhase != supervisorGaveUp {
		t.Fatalf("phase = %q, want gave-up; brief health reset the backoff", st.Node.SupervisorPhase)
	}
	if st.Node.LastError == "" {
		t.Fatal("give-up must be surfaced")
	}
}

func TestSupervisorStableHealthResetsBackoff(t *testing.T) {
	node := &fakeNode{err: errors.New("connection refused")}
	runner := &fakeRunner{}
	clock := newFakeClock()
	launch := autostartConfig()
	launch.StableHealth = 5 * time.Second
	launch.MaxAttempts = 2
	a := newSupervisorApp(node, runner, clock, launch)
	ctx := context.Background()

	a.pollNode(ctx)
	node.err = nil
	node.health = nodeclient.Health{Status: "ok"}
	node.status = nodeclient.Status{State: "running", Protocol: "v1"}
	a.pollNode(ctx)
	clock.Advance(5 * time.Second)
	a.pollNode(ctx)
	if st := a.State(); st.Node.Attempts != 0 {
		t.Fatalf("attempts after stable window = %d, want 0", st.Node.Attempts)
	}
	// After a stable run the crash starts a fresh retry chain rather than
	// immediately giving up at MaxAttempts.
	node.err = errors.New("exit status 1")
	a.handleNodeExit(nodeExit{pid: runner.last().Pid(), err: errors.New("exit status 1")})
	st := a.State()
	if st.Node.SupervisorPhase != supervisorBackoff || st.Node.Attempts != 1 {
		t.Fatalf("after stable-run crash = %+v, want backoff attempt 1", st.Node)
	}
	clock.Advance(time.Second)
	a.pollNode(ctx)
	if runner.started() != 2 {
		t.Fatalf("started = %d, want retry after stable-run crash", runner.started())
	}
}

func TestSupervisorStopsOwnedChildOnShutdown(t *testing.T) {
	node := &fakeNode{err: errors.New("connection refused")}
	runner := &fakeRunner{}
	clock := newFakeClock()
	a := newSupervisorApp(node, runner, clock, autostartConfig())

	a.pollNode(context.Background())
	proc := runner.last()
	a.stopManagedNode()

	proc.mu.Lock()
	stops := proc.stops
	proc.mu.Unlock()
	if stops != 1 {
		t.Fatalf("Stop calls = %d, want 1", stops)
	}
	if a.nodeRun.proc != nil {
		t.Fatal("owned process must be cleared after stop")
	}
}

func TestRestartNodeRecoversFromGaveUp(t *testing.T) {
	node := &fakeNode{err: errors.New("connection refused")}
	runner := &fakeRunner{}
	clock := newFakeClock()
	launch := autostartConfig()
	launch.MaxAttempts = 1
	a := newSupervisorApp(node, runner, clock, launch)

	a.pollNode(context.Background())
	a.handleNodeExit(nodeExit{pid: runner.last().Pid(), err: errors.New("crash")})
	if st := a.State(); st.Node.SupervisorPhase != supervisorGaveUp {
		t.Fatalf("phase = %q, want gave-up before restart", st.Node.SupervisorPhase)
	}

	a.RestartNode()

	if runner.started() != 2 {
		t.Fatalf("started = %d, want a manual restart to launch a new child", runner.started())
	}
	st := a.State()
	if !st.Node.Supervised || st.Node.SupervisorPhase != supervisorStarting {
		t.Fatalf("node = %+v, want starting+supervised after restart", st.Node)
	}
	if st.Node.Attempts != 1 {
		t.Fatalf("attempts = %d, want the retry budget reset then a single attempt", st.Node.Attempts)
	}
	if st.Node.LastError != "" {
		t.Fatalf("last error = %q, want cleared after restart", st.Node.LastError)
	}
}

func TestRestartNodeRecoversFromCleanExit(t *testing.T) {
	node := &fakeNode{err: errors.New("connection refused")}
	runner := &fakeRunner{}
	clock := newFakeClock()
	a := newSupervisorApp(node, runner, clock, autostartConfig())

	a.pollNode(context.Background())
	a.handleNodeExit(nodeExit{pid: runner.last().Pid(), err: nil})
	if st := a.State(); st.Node.SupervisorPhase != supervisorExited {
		t.Fatalf("phase = %q, want exited", st.Node.SupervisorPhase)
	}

	a.RestartNode()

	if runner.started() != 2 {
		t.Fatalf("started = %d, want restart after clean exit", runner.started())
	}
	if st := a.State(); st.Node.SupervisorPhase != supervisorStarting {
		t.Fatalf("phase = %q, want starting", st.Node.SupervisorPhase)
	}
}

func TestRestartNodeNoOpWhileChildRunning(t *testing.T) {
	node := &fakeNode{err: errors.New("connection refused")}
	runner := &fakeRunner{}
	clock := newFakeClock()
	a := newSupervisorApp(node, runner, clock, autostartConfig())

	a.pollNode(context.Background())
	if runner.started() != 1 {
		t.Fatalf("started = %d, want 1", runner.started())
	}
	a.RestartNode()
	if runner.started() != 1 {
		t.Fatalf("started = %d, want no second child while one is running", runner.started())
	}
}

func TestRestartNodeNoOpWhenAutostartDisabled(t *testing.T) {
	node := &fakeNode{err: errors.New("connection refused")}
	runner := &fakeRunner{}
	clock := newFakeClock()
	launch := autostartConfig()
	launch.Enabled = false
	a := newSupervisorApp(node, runner, clock, launch)

	a.pollNode(context.Background())
	a.RestartNode()
	if runner.started() != 0 {
		t.Fatalf("started = %d, want 0 when autostart is disabled", runner.started())
	}
}

func TestDaemonModeStartsResidentNode(t *testing.T) {
	node := &fakeNode{err: errors.New("connection refused")}
	runner := &fakeRunner{}
	clock := newFakeClock()
	launch := autostartConfig()
	launch.Mode = NodeModeDaemon
	launch.MaxSessions = 3
	a := newSupervisorApp(node, runner, clock, launch)

	a.pollNode(context.Background())

	if runner.started() != 1 {
		t.Fatalf("started = %d, want 1", runner.started())
	}
	args := runner.args[0]
	want := []string{"--daemon", "--max-sessions=3", "--workspace-id", "ws-1"}
	if len(args) != len(want) {
		t.Fatalf("args = %v, want %v", args, want)
	}
	for i := range want {
		if args[i] != want[i] {
			t.Fatalf("args = %v, want %v", args, want)
		}
	}
	env := strings.Join(runner.envs[0], "\n")
	for _, want := range []string{"AGENT_MESH_DAEMON=1", "AGENT_MESH_MAX_SESSIONS=3", "AGENT_MESH_SESSION_ID=\n", "AGENT_MESH_WORKTREE_ID="} {
		if !strings.Contains(env+"\n", want) {
			t.Fatalf("env missing %q: %v", want, runner.envs[0])
		}
	}
	st := a.State()
	if !st.Node.Supervised || !st.Node.DaemonConfigured || st.Node.MaxSessions != 3 {
		t.Fatalf("node = %+v, want supervised daemon mode", st.Node)
	}
}

func TestSingleModeDoesNotInjectDaemonFlags(t *testing.T) {
	launch := autostartConfig()
	args := launch.normalized().startArgs()
	if len(args) != 2 || args[0] != "--workspace-id" {
		t.Fatalf("args = %v, want static single-session args unchanged", args)
	}
	if env := launch.normalized().startEnv(); len(env) != 0 {
		t.Fatalf("env = %v, want no daemon additions", env)
	}
}

func TestDaemonModeRejectsStaticSessionAndWorktree(t *testing.T) {
	cases := [][]string{
		{"--session-id", "s1"},
		{"--worktree-id=wt-1"},
		{"--follow"},
		{"--max-sessions=2"},
	}
	for _, args := range cases {
		err := DaemonArgConflict(args)
		if args[0] == "--max-sessions=2" {
			if err != nil {
				t.Fatalf("max-sessions must be allowed in daemon args: %v", err)
			}
			continue
		}
		if err == nil {
			t.Fatalf("args %v must be rejected in daemon mode", args)
		}
	}
}

func TestDaemonStatusMapsSessionsIntoNodeState(t *testing.T) {
	node := &fakeNode{
		health: nodeclient.Health{Status: "ok"},
		status: nodeclient.Status{
			State:          "running",
			MaxSessions:    4,
			ActiveSessions: 2,
			Sessions: []nodeclient.SessionStatus{
				{SessionID: "s1", WorkspaceID: "ws-1", WorktreeID: "wt-1", Kind: "task", State: "running"},
				{SessionID: "s2", State: "parked", LastError: "boom"},
			},
		},
	}
	runner := &fakeRunner{}
	clock := newFakeClock()
	launch := autostartConfig()
	launch.Mode = NodeModeDaemon
	launch.MaxSessions = 4
	a := newSupervisorApp(node, runner, clock, launch)

	a.pollNode(context.Background())

	st := a.State()
	if !st.Node.Daemon || st.Node.MaxSessions != 4 || st.Node.ActiveSessions != 2 || len(st.Node.Sessions) != 2 {
		t.Fatalf("daemon node state = %+v", st.Node)
	}
	if got := st.Node.Sessions[0]; got.SessionID != "s1" || got.Kind != "task" || got.State != "running" {
		t.Fatalf("session 0 = %+v", got)
	}
	if got := st.Node.Sessions[1]; got.SessionID != "s2" || got.LastError != "boom" {
		t.Fatalf("session 1 = %+v", got)
	}
}

func TestDaemonModeCleanExitIsNotRestarted(t *testing.T) {
	node := &fakeNode{err: errors.New("connection refused")}
	runner := &fakeRunner{}
	clock := newFakeClock()
	launch := autostartConfig()
	launch.Mode = NodeModeDaemon
	a := newSupervisorApp(node, runner, clock, launch)

	a.pollNode(context.Background())
	a.handleNodeExit(nodeExit{pid: runner.last().Pid(), err: nil})

	if st := a.State(); st.Node.SupervisorPhase != supervisorExited {
		t.Fatalf("phase = %q, want exited", st.Node.SupervisorPhase)
	}
	clock.Advance(time.Hour)
	a.pollNode(context.Background())
	if runner.started() != 1 {
		t.Fatalf("started = %d after clean daemon exit, want 1", runner.started())
	}
}
