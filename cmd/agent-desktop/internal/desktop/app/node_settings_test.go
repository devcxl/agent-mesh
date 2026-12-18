package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/nodeclient"
)

func TestNodeSettingsFileRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "node-settings.json")
	if _, found, err := ReadNodeSettingsFile(path); err != nil || found {
		t.Fatalf("missing file read = found %v err %v", found, err)
	}
	want := NodeSettings{Autostart: true, Mode: NodeModeDaemon, MaxSessions: 7}
	if err := WriteNodeSettingsFile(path, want); err != nil {
		t.Fatalf("WriteNodeSettingsFile: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("node settings mode = %o, want 0600", mode)
	}
	got, found, err := ReadNodeSettingsFile(path)
	if err != nil || !found {
		t.Fatalf("read = found %v err %v", found, err)
	}
	if got != want {
		t.Fatalf("settings = %+v, want %+v", got, want)
	}
	if err := WriteNodeSettingsFile(path, NodeSettings{Mode: "bogus", MaxSessions: 4}); err == nil {
		t.Fatal("invalid mode must be rejected")
	}
	if err := WriteNodeSettingsFile(path, NodeSettings{Mode: NodeModeSingle, MaxSessions: 0}); err == nil {
		t.Fatal("invalid max sessions must be rejected")
	}
}

type endpointNode struct {
	*fakeNode
	mu    sync.Mutex
	calls [][2]string
}

func (n *endpointNode) SetEndpoint(socketPath, tokenFile string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.calls = append(n.calls, [2]string{socketPath, tokenFile})
	return nil
}

func (n *endpointNode) snapshotCalls() [][2]string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([][2]string(nil), n.calls...)
}

func TestSetNodeSettingsPersistsAndValidates(t *testing.T) {
	node := &fakeNode{err: errors.New("connection refused")}
	runner := &fakeRunner{}
	clock := newFakeClock()
	launch := autostartConfig()
	var saved []NodeSettings
	a := New(Options{
		Node:         node,
		NodeRunner:   runner,
		NodeLaunch:   launch,
		Now:          clock.Now,
		PollInterval: time.Hour,
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		SaveNodeSettings: func(s NodeSettings) error {
			saved = append(saved, s)
			return nil
		},
	})

	if err := a.SetNodeSettings(NodeSettings{Autostart: true, Mode: "invalid", MaxSessions: 2}); err == nil {
		t.Fatal("invalid mode must fail")
	}
	if err := a.SetNodeSettings(NodeSettings{Autostart: true, Mode: NodeModeDaemon, MaxSessions: 0}); err == nil {
		t.Fatal("invalid max sessions must fail")
	}
	if len(saved) != 0 {
		t.Fatalf("invalid settings must not be persisted: %v", saved)
	}
	want := NodeSettings{Autostart: true, Mode: NodeModeDaemon, MaxSessions: 3}
	if err := a.SetNodeSettings(want); err != nil {
		t.Fatalf("SetNodeSettings: %v", err)
	}
	if len(saved) != 1 || saved[0] != want {
		t.Fatalf("saved = %v, want [%v]", saved, want)
	}
	st := a.State()
	if st.Node.DesiredMode != NodeModeDaemon || st.Node.DesiredMaxSessions != 3 || st.Node.ConfiguredMode != NodeModeDaemon {
		t.Fatalf("node state = %+v", st.Node)
	}
	if runner.started() != 0 {
		t.Fatalf("settings change without a child must not spawn: started=%d", runner.started())
	}
}

func TestSetNodeSettingsPersistenceFailureLeavesIntentUnchanged(t *testing.T) {
	node := &fakeNode{err: errors.New("connection refused")}
	runner := &fakeRunner{}
	clock := newFakeClock()
	a := New(Options{
		Node:         node,
		NodeRunner:   runner,
		NodeLaunch:   autostartConfig(),
		Now:          clock.Now,
		PollInterval: time.Hour,
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		SaveNodeSettings: func(NodeSettings) error {
			return errors.New("disk full")
		},
	})
	err := a.SetNodeSettings(NodeSettings{Autostart: true, Mode: NodeModeDaemon, MaxSessions: 5})
	if err == nil {
		t.Fatal("persistence failure must be returned")
	}
	st := a.State()
	if st.Node.DesiredMode != NodeModeSingle || st.Node.ConfiguredMode != NodeModeSingle {
		t.Fatalf("failed save changed settings: %+v", st.Node)
	}
}

func TestManagedChildSettingsLiveApplyRestartsWithNewArgs(t *testing.T) {
	base := &fakeNode{err: errors.New("connection refused")}
	node := &endpointNode{fakeNode: base}
	runner := &fakeRunner{}
	clock := newFakeClock()
	launch := autostartConfig()
	var persisted []NodeSettings
	a := New(Options{
		Node:         node,
		NodeRunner:   runner,
		NodeLaunch:   launch,
		Now:          clock.Now,
		PollInterval: time.Hour,
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		NodeEndpointForMode: func(mode string) (string, string) {
			if mode == NodeModeDaemon {
				return "/tmp/node-daemon.sock", "/tmp/local-service-daemon.token"
			}
			return "/tmp/node.sock", "/tmp/local-service.token"
		},
		SaveNodeSettings: func(s NodeSettings) error {
			persisted = append(persisted, s)
			return nil
		},
	})
	ctx := context.Background()
	a.pollNode(ctx)
	if runner.started() != 1 {
		t.Fatalf("started = %d, want 1", runner.started())
	}
	oldProc := runner.last()

	want := NodeSettings{Autostart: true, Mode: NodeModeDaemon, MaxSessions: 2}
	if err := a.SetNodeSettings(want); err != nil {
		t.Fatalf("SetNodeSettings: %v", err)
	}
	if len(persisted) != 1 || persisted[0] != want {
		t.Fatalf("persisted = %v", persisted)
	}
	if st := a.State(); st.Node.RestartRequired {
		t.Fatalf("managed live restart should not require a manual restart: %+v", st.Node)
	}

	a.reconcileNodeSettings(ctx)
	st := a.State()
	if st.Node.SupervisorPhase != supervisorRestarting {
		t.Fatalf("phase = %q, want restarting", st.Node.SupervisorPhase)
	}
	oldProc.mu.Lock()
	stops := oldProc.stops
	oldProc.mu.Unlock()
	if stops != 1 {
		t.Fatalf("old child stop calls = %d, want 1", stops)
	}

	// The graceful stop finishes cleanly; the supervisor must not treat it as
	// a clean-exit latch or crash.
	a.handleNodeExit(nodeExit{pid: oldProc.Pid(), err: nil})
	a.pollNode(ctx)
	if runner.started() != 2 {
		t.Fatalf("started = %d, want restarted child", runner.started())
	}
	args := runner.args[1]
	wantArgs := []string{"--daemon", "--max-sessions=2", "--workspace-id", "ws-1"}
	if !reflect.DeepEqual(args, wantArgs) {
		t.Fatalf("restart args = %v, want %v", args, wantArgs)
	}
	env := joinEnv(runner.envs[1])
	for _, needle := range []string{"AGENT_MESH_DAEMON=1", "AGENT_MESH_MAX_SESSIONS=2"} {
		if !strings.Contains(env, needle) {
			t.Fatalf("restart env missing %q: %v", needle, runner.envs[1])
		}
	}
	calls := node.snapshotCalls()
	if len(calls) < 2 || calls[len(calls)-1][0] != "/tmp/node-daemon.sock" {
		t.Fatalf("endpoint calls = %v, want daemon endpoint before restart", calls)
	}
	st = a.State()
	if st.Node.ConfiguredMode != NodeModeDaemon || st.Node.ConfiguredMaxSessions != 2 ||
		st.Node.DesiredMode != NodeModeDaemon || st.Node.DesiredMaxSessions != 2 ||
		st.Node.RestartRequired || !st.Node.Supervised || st.Node.SupervisorPhase != supervisorStarting {
		t.Fatalf("node after live restart = %+v", st.Node)
	}
}

func TestExternalNodeSettingsNeverStoppedAndShowRestartRequired(t *testing.T) {
	base := &fakeNode{
		health: nodeclient.Health{Status: "ok"},
		status: nodeclient.Status{State: "running", Protocol: "v1"},
	}
	node := &endpointNode{fakeNode: base}
	runner := &fakeRunner{}
	clock := newFakeClock()
	a := New(Options{
		Node:         node,
		NodeRunner:   runner,
		NodeLaunch:   autostartConfig(),
		Now:          clock.Now,
		PollInterval: time.Hour,
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		NodeEndpointForMode: func(mode string) (string, string) {
			return "/tmp/node-" + mode + ".sock", "/tmp/token-" + mode
		},
	})
	ctx := context.Background()
	a.pollNode(ctx)
	if runner.started() != 0 {
		t.Fatalf("started = %d, external healthy node must not be spawned over", runner.started())
	}
	if st := a.State(); st.Node.Supervised || !st.Node.Reachable {
		t.Fatalf("node = %+v, want observed external node", st.Node)
	}

	want := NodeSettings{Autostart: true, Mode: NodeModeDaemon, MaxSessions: 6}
	if err := a.SetNodeSettings(want); err != nil {
		t.Fatalf("SetNodeSettings: %v", err)
	}
	st := a.State()
	if !st.Node.RestartRequired || st.Node.RestartReason != RestartReasonExternal {
		t.Fatalf("node = %+v, want restart-required/external", st.Node)
	}
	if st.Node.DesiredMode != NodeModeDaemon || st.Node.DesiredMaxSessions != 6 {
		t.Fatalf("desired = %+v", st.Node)
	}
	if st.Node.Daemon || st.Node.MaxSessions != 0 {
		t.Fatalf("running external node state must stay unchanged: %+v", st.Node)
	}
	if runner.started() != 0 {
		t.Fatalf("external node must not be replaced: started=%d", runner.started())
	}
	// Polling while external is healthy keeps the banner and never switches the
	// endpoint to the desired daemon endpoint.
	a.pollNode(ctx)
	if calls := node.snapshotCalls(); len(calls) != 0 {
		t.Fatalf("endpoint switched while observing external node: %v", calls)
	}
	if st := a.State(); !st.Node.RestartRequired || st.Node.RestartReason != RestartReasonExternal {
		t.Fatalf("banner lost after poll: %+v", st.Node)
	}

	// Saving matching single-session settings clears the pending mismatch.
	if err := a.SetNodeSettings(NodeSettings{Autostart: true, Mode: NodeModeSingle, MaxSessions: 4}); err != nil {
		t.Fatalf("SetNodeSettings back: %v", err)
	}
	if st := a.State(); st.Node.RestartRequired {
		t.Fatalf("matching external node should clear restart-required: %+v", st.Node)
	}
}

func joinEnv(env []string) string {
	return strings.Join(env, "\n")
}

func TestDaemonArgConflictRejectsLiveSwitchWithStaticArgs(t *testing.T) {
	node := &fakeNode{err: errors.New("connection refused")}
	runner := &fakeRunner{}
	clock := newFakeClock()
	launch := autostartConfig()
	launch.Args = []string{"--session-id", "s1"}
	a := newSupervisorApp(node, runner, clock, launch)
	err := a.SetNodeSettings(NodeSettings{Autostart: true, Mode: NodeModeDaemon, MaxSessions: 4})
	if err == nil {
		t.Fatal("daemon switch with static session args must be rejected")
	}
	if st := a.State(); st.Node.DesiredMode != NodeModeSingle {
		t.Fatalf("rejected settings mutated state: %+v", st.Node)
	}
}

func TestSingleSessionAutostartRequiresLaunchArgs(t *testing.T) {
	node := &fakeNode{err: errors.New("connection refused")}
	runner := &fakeRunner{}
	clock := newFakeClock()
	launch := autostartConfig()
	launch.Mode = NodeModeDaemon
	launch.Args = nil
	a := newSupervisorApp(node, runner, clock, launch)
	if err := a.SetNodeSettings(NodeSettings{Autostart: true, Mode: NodeModeSingle, MaxSessions: 4}); err == nil {
		t.Fatal("single-session autostart without launch args must be rejected")
	}
}
