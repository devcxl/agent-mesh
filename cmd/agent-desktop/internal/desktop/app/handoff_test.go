package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/nodeclient"
)

type handoffProc struct {
	mu    sync.Mutex
	pid   int
	exit  chan error
	stops int
	tail  string
}

func (p *handoffProc) Pid() int { return p.pid }
func (p *handoffProc) Wait() error {
	return <-p.exit
}
func (p *handoffProc) Stop() error {
	p.mu.Lock()
	p.stops++
	p.mu.Unlock()
	return nil
}
func (p *handoffProc) StderrTail() string { return p.tail }

type handoffRunner struct {
	mu     sync.Mutex
	errs   []error
	procs  []*handoffProc
	paths  []string
	args   [][]string
	envs   [][]string
	starts int
}

func (r *handoffRunner) Start(_ context.Context, path string, args, env []string) (NodeProcess, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.starts++
	if len(r.errs) > 0 {
		err := r.errs[0]
		r.errs = r.errs[1:]
		if err != nil {
			return nil, err
		}
	}
	p := &handoffProc{pid: 500 + len(r.procs), exit: make(chan error, 1)}
	r.procs = append(r.procs, p)
	r.paths = append(r.paths, path)
	r.args = append(r.args, append([]string(nil), args...))
	r.envs = append(r.envs, append([]string(nil), env...))
	return p, nil
}

func (r *handoffRunner) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.starts
}

func (r *handoffRunner) lastProc() *handoffProc {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.procs) == 0 {
		return nil
	}
	return r.procs[len(r.procs)-1]
}

func (r *handoffRunner) lastArgs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.args) == 0 {
		return nil
	}
	return append([]string(nil), r.args[len(r.args)-1]...)
}

func (r *handoffRunner) lastEnv() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.envs) == 0 {
		return nil
	}
	return append([]string(nil), r.envs[len(r.envs)-1]...)
}

type fakeWorktreeLister struct {
	mu        sync.Mutex
	deviceID  string
	worktrees []hubclient.Worktree
	err       error
	calls     int
}

func (f *fakeWorktreeLister) DeviceID() string { return f.deviceID }
func (f *fakeWorktreeLister) ListWorktrees(_ context.Context, _, _ string) ([]hubclient.Worktree, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return append([]hubclient.Worktree(nil), f.worktrees...), nil
}
func (f *fakeWorktreeLister) set(wts []hubclient.Worktree) {
	f.mu.Lock()
	f.worktrees = wts
	f.mu.Unlock()
}

type handoffNode struct {
	fakeNode
	mu      sync.Mutex
	socket  string
	token   string
	setErr  error
	setCall int
}

func (n *handoffNode) SetEndpoint(socketPath, tokenFile string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.setCall++
	if n.setErr != nil {
		return n.setErr
	}
	n.socket, n.token = socketPath, tokenFile
	return nil
}

type handoffAppFixture struct {
	app     *App
	actions *fakeBoardActions
	node    *handoffNode
	runner  *handoffRunner
	lister  *fakeWorktreeLister
}

func newHandoffFixture(t *testing.T, start *hubclient.StartTaskSessionResult) *handoffAppFixture {
	t.Helper()
	dir := t.TempDir()
	actions := &fakeBoardActions{startResult: start}
	lister := &fakeWorktreeLister{
		deviceID:  "dev-local",
		worktrees: []hubclient.Worktree{{ID: "wt-1", WorkspaceID: "ws-1", DeviceID: "dev-local", LocalPath: dir}},
	}
	node := &handoffNode{fakeNode: fakeNode{health: nodeclient.Health{Status: "ok"}}}
	runner := &handoffRunner{}
	a := New(Options{
		Auth:         &fakeAuth{workspaces: []hubclient.Workspace{{ID: "ws-1", Name: "One"}}},
		Board:        &fakeBoard{snap: boardStateSnapshot()},
		BoardActions: actions,
		Approvals:    &fakeApprovals{},
		Node:         node,
		NodeRunner:   runner,
		NodeLaunch: NodeLaunchConfig{
			Enabled:    false,
			Path:       "/opt/agent-mesh/agent-node",
			ConfigPath: "/tmp/node.json",
			Args:       []string{"--daemon", "--hub-url", "http://hub", "--workspace-id", "manual-ws", "--follow"},
		},
		NodeEndpointForWorktree: func(worktreeID string) (string, string) {
			return "/tmp/agent-node-" + worktreeID + ".sock", "/tmp/local-service-" + worktreeID + ".token"
		},
		Worktrees: lister,
		Cache:     newFakeCache(),
		Now:       time.Now,
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatalf("login: %v", err)
	}
	a.state.Node.SupervisorPhase = ""
	return &handoffAppFixture{app: a, actions: actions, node: node, runner: runner, lister: lister}
}

func (f *handoffAppFixture) start(t *testing.T, result hubclient.StartTaskSessionResult) {
	t.Helper()
	f.actions.mu.Lock()
	f.actions.startResult = &result
	f.actions.mu.Unlock()
	f.app.RequestRunTask("t1")
	if f.app.State().Board.Dialog == nil {
		t.Fatal("run dialog missing")
	}
	f.app.ConfirmBoardDialog()
}

func handoffFor(t *testing.T, a *App, sessionID string) HandoffState {
	t.Helper()
	for _, h := range a.State().Handoffs {
		if h.SessionID == sessionID {
			return h
		}
	}
	t.Fatalf("no handoff state for session %s: %+v", sessionID, a.State().Handoffs)
	return HandoffState{}
}

func waitHandoff(t *testing.T, a *App, sessionID, phase string) HandoffState {
	t.Helper()
	waitFor(t, "handoff "+sessionID+" "+phase, func() bool {
		for _, h := range a.State().Handoffs {
			if h.SessionID == sessionID && h.Phase == phase {
				return true
			}
		}
		return false
	})
	return handoffFor(t, a, sessionID)
}

func TestHandoffStartsSingleSessionNodeAndTracksPhases(t *testing.T) {
	f := newHandoffFixture(t, &hubclient.StartTaskSessionResult{SessionID: "s-1"})
	f.start(t, hubclient.StartTaskSessionResult{
		SessionID:     "s-1",
		SessionStatus: "active",
		WorktreeID:    "wt-1",
		DeviceID:      "dev-local",
		Task:          hubclient.BoardTask{ID: "t1", ColumnID: "c1", ActiveSessionID: "s-1"},
	})
	h := waitHandoff(t, f.app, "s-1", HandoffPhaseNodeStarted)
	if f.runner.count() != 1 {
		t.Fatalf("runner starts = %d, want 1", f.runner.count())
	}
	if h.WorktreeID != "wt-1" || h.LocalPath == "" {
		t.Fatalf("handoff = %+v", h)
	}
	args := strings.Join(f.runner.lastArgs(), " ")
	for _, want := range []string{
		"--config=/tmp/node.json",
		"--hub-url http://hub",
		"--daemon=false",
		"--follow=false",
		"--workspace-id ws-1",
		"--session-id s-1",
		"--worktree-id wt-1",
		"--worktree-dir " + h.LocalPath,
	} {
		if !strings.Contains(args, want) {
			t.Fatalf("args missing %q: %s", want, args)
		}
	}
	for _, unwanted := range []string{"manual-ws", "--daemon ", "--follow "} {
		if strings.Contains(args+" ", unwanted+" ") || strings.Contains(args, "--workspace-id manual-ws") {
			t.Fatalf("args retained manual/daemon flag %q: %s", unwanted, args)
		}
	}
	env := strings.Join(f.runner.lastEnv(), " ")
	for _, want := range []string{"AGENT_MESH_DAEMON=0", "AGENT_MESH_FOLLOW=0", "AGENT_MESH_SESSION_ID="} {
		if !strings.Contains(env, want) {
			t.Fatalf("env missing %q: %s", want, env)
		}
	}
	if f.node.setCall != 1 || f.node.socket == "" || f.node.token == "" {
		t.Fatalf("node endpoint not switched: %+v", f.node)
	}

	f.node.status = nodeclient.Status{
		SessionID:      "s-1",
		LeaseSessionID: "s-1",
		FencingToken:   7,
		State:          "call_llm",
	}
	f.app.pollNode(context.Background())
	if got := waitHandoff(t, f.app, "s-1", HandoffPhaseRunning); got.Phase != HandoffPhaseRunning {
		t.Fatalf("phase = %+v, want running", got)
	}

	// Repeated handoff for the same session id must not spawn a second child.
	f.actions.mu.Lock()
	f.actions.startResult = &hubclient.StartTaskSessionResult{
		SessionID:         "s-1",
		SessionStatus:     "active",
		WorktreeID:        "wt-1",
		DeviceID:          "dev-local",
		Reused:            true,
		ExistingSessionID: "s-1",
		Task:              hubclient.BoardTask{ID: "t1", ColumnID: "c1", ActiveSessionID: "s-1"},
	}
	f.actions.mu.Unlock()
	f.app.RequestRunTask("t1")
	f.app.ConfirmBoardDialog()
	waitFor(t, "second start rpc", func() bool {
		f.actions.mu.Lock()
		defer f.actions.mu.Unlock()
		return f.actions.startCalls >= 2
	})
	time.Sleep(30 * time.Millisecond)
	if f.runner.count() != 1 {
		t.Fatalf("repeat handoff started %d processes, want 1", f.runner.count())
	}

	// A clean single-session exit completes the handoff.
	f.runner.lastProc().exit <- nil
	waitHandoff(t, f.app, "s-1", HandoffPhaseCompleted)
}

func TestHandoffQueuedOfflineAndPromotion(t *testing.T) {
	f := newHandoffFixture(t, nil)
	f.actions.mu.Lock()
	f.actions.startResult = &hubclient.StartTaskSessionResult{
		SessionID:       "s-q",
		SessionStatus:   "queued",
		Queued:          true,
		QueuedSessionID: "s-q",
		QueueReason:     "device_offline",
		WorktreeID:      "wt-1",
		DeviceID:        "dev-local",
		Task:            hubclient.BoardTask{ID: "t1", ColumnID: "c1"},
	}
	f.actions.mu.Unlock()
	f.app.RequestRunTask("t1")
	f.app.ConfirmBoardDialog()
	h := waitHandoff(t, f.app, "s-q", HandoffPhaseQueued)
	if h.Reason != "device_offline" || h.Retryable {
		t.Fatalf("queued handoff = %+v", h)
	}
	if f.runner.count() != 0 {
		t.Fatalf("queued handoff started %d processes", f.runner.count())
	}
	// Repeated queued event stays one record, still no process.
	f.app.RequestRunTask("t1")
	f.app.ConfirmBoardDialog()
	waitFor(t, "second queued start", func() bool {
		f.actions.mu.Lock()
		defer f.actions.mu.Unlock()
		return f.actions.startCalls >= 2
	})
	if len(f.app.State().Handoffs) != 1 || f.runner.count() != 0 {
		t.Fatalf("handoffs=%+v starts=%d", f.app.State().Handoffs, f.runner.count())
	}
	// When the device comes online the same session promotes in place.
	f.actions.mu.Lock()
	f.actions.startResult = &hubclient.StartTaskSessionResult{
		SessionID:         "s-q",
		SessionStatus:     "active",
		WorktreeID:        "wt-1",
		DeviceID:          "dev-local",
		Reused:            true,
		ExistingSessionID: "s-q",
		Task:              hubclient.BoardTask{ID: "t1", ColumnID: "c1", ActiveSessionID: "s-q"},
	}
	f.actions.mu.Unlock()
	f.app.RequestRunTask("t1")
	f.app.ConfirmBoardDialog()
	waitHandoff(t, f.app, "s-q", HandoffPhaseNodeStarted)
	if f.runner.count() != 1 {
		t.Fatalf("promoted handoff starts = %d, want 1", f.runner.count())
	}
}

func TestHandoffFailureReasons(t *testing.T) {
	t.Run("worktree not local", func(t *testing.T) {
		f := newHandoffFixture(t, nil)
		f.start(t, hubclient.StartTaskSessionResult{
			SessionID: "s-remote", WorktreeID: "wt-1", DeviceID: "dev-other",
			Task: hubclient.BoardTask{ID: "t1", ColumnID: "c1"},
		})
		h := waitHandoff(t, f.app, "s-remote", HandoffPhaseFailed)
		if h.Reason != "worktree_not_local" || !h.Retryable {
			t.Fatalf("handoff = %+v", h)
		}
		if f.runner.count() != 0 || f.lister.calls != 0 {
			t.Fatalf("remote worktree should fail before lookup/start: starts=%d lookup=%d", f.runner.count(), f.lister.calls)
		}
	})
	t.Run("worktree not registered", func(t *testing.T) {
		f := newHandoffFixture(t, nil)
		f.lister.set(nil)
		f.start(t, hubclient.StartTaskSessionResult{
			SessionID: "s-missing", WorktreeID: "wt-1", DeviceID: "dev-local",
			Task: hubclient.BoardTask{ID: "t1", ColumnID: "c1"},
		})
		h := waitHandoff(t, f.app, "s-missing", HandoffPhaseFailed)
		if h.Reason != "worktree_not_local" {
			t.Fatalf("handoff = %+v", h)
		}
	})
	t.Run("path missing", func(t *testing.T) {
		f := newHandoffFixture(t, nil)
		f.lister.set([]hubclient.Worktree{{ID: "wt-1", LocalPath: filepath.Join(t.TempDir(), "gone")}})
		f.start(t, hubclient.StartTaskSessionResult{
			SessionID: "s-path", WorktreeID: "wt-1", DeviceID: "dev-local",
			Task: hubclient.BoardTask{ID: "t1", ColumnID: "c1"},
		})
		h := waitHandoff(t, f.app, "s-path", HandoffPhaseFailed)
		if h.Reason != "worktree_path_missing" {
			t.Fatalf("handoff = %+v", h)
		}
	})
	t.Run("binary missing", func(t *testing.T) {
		f := newHandoffFixture(t, nil)
		f.app.nodeLaunch.Path = ""
		f.start(t, hubclient.StartTaskSessionResult{
			SessionID: "s-bin", WorktreeID: "wt-1", DeviceID: "dev-local",
			Task: hubclient.BoardTask{ID: "t1", ColumnID: "c1"},
		})
		h := waitHandoff(t, f.app, "s-bin", HandoffPhaseFailed)
		if h.Reason != "node_binary_missing" {
			t.Fatalf("handoff = %+v", h)
		}
	})
}

func TestHandoffProcessStartFailureRetry(t *testing.T) {
	f := newHandoffFixture(t, nil)
	f.runner.errs = []error{errors.New("permission denied"), nil}
	f.start(t, hubclient.StartTaskSessionResult{
		SessionID: "s-retry", WorktreeID: "wt-1", DeviceID: "dev-local",
		Task: hubclient.BoardTask{ID: "t1", ColumnID: "c1"},
	})
	h := waitHandoff(t, f.app, "s-retry", HandoffPhaseFailed)
	if h.Reason != "process_start_failed" || !h.Retryable || !strings.Contains(h.Message, "permission denied") {
		t.Fatalf("handoff = %+v", h)
	}
	if f.runner.count() != 1 {
		t.Fatalf("starts = %d, want 1", f.runner.count())
	}
	// Automatic repeated handoff must not retry a failed start on its own.
	f.app.startHandoff(handoffRequest{WorkspaceID: "ws-1", TaskID: "t1", SessionID: "s-retry", WorktreeID: "wt-1", DeviceID: "dev-local"}, false)
	time.Sleep(20 * time.Millisecond)
	if f.runner.count() != 1 {
		t.Fatalf("automatic repeat retried failed handoff: starts=%d", f.runner.count())
	}
	// Explicit retry starts once; repeated retry presses while active are no-ops.
	f.app.RetryHandoff("s-retry")
	waitHandoff(t, f.app, "s-retry", HandoffPhaseNodeStarted)
	f.app.RetryHandoff("s-retry")
	f.app.RetryHandoff("s-retry")
	time.Sleep(20 * time.Millisecond)
	if f.runner.count() != 2 {
		t.Fatalf("retry starts = %d, want 2", f.runner.count())
	}
	// Process exit failure surfaces a retryable failure with stderr tail.
	proc := f.runner.lastProc()
	proc.tail = "lease refused"
	proc.exit <- errors.New("exit status 1")
	h = waitHandoff(t, f.app, "s-retry", HandoffPhaseFailed)
	if h.Reason != "process_exited" || !h.Retryable || !strings.Contains(h.Message, "lease refused") {
		t.Fatalf("exit handoff = %+v", h)
	}
}

func TestHandoffPathMissingDoesNotStart(t *testing.T) {
	// Keep os.Stat exercised against a real missing path separate from the
	// table above; this guarantees no process is spawned on validation errors.
	f := newHandoffFixture(t, nil)
	missing := filepath.Join(t.TempDir(), "missing")
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatal("fixture path unexpectedly exists")
	}
	f.lister.set([]hubclient.Worktree{{ID: "wt-1", LocalPath: missing}})
	f.start(t, hubclient.StartTaskSessionResult{
		SessionID: "s-nopath", WorktreeID: "wt-1", DeviceID: "dev-local",
		Task: hubclient.BoardTask{ID: "t1", ColumnID: "c1"},
	})
	waitHandoff(t, f.app, "s-nopath", HandoffPhaseFailed)
	if f.runner.count() != 0 {
		t.Fatalf("starts = %d, want 0", f.runner.count())
	}
}
