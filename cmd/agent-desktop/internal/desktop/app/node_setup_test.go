package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
)

func TestSetupLocalNodeValidationAndExecution(t *testing.T) {
	admin := &fakeAdmin{
		token: hubclient.EnrollmentToken{
			Plaintext: "enroll-secret-once",
			TokenID:   "tok-1",
		},
	}
	a := newAdminApp(t, admin, ownerProfile())
	defer a.Stop()

	a.state.HubURL = "https://hub.example.com"
	a.state.CurrentWorkspace = "ws-1"

	// Write a tiny fake `agent-node` script that verifies args and writes node.json.
	cfgRoot := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgRoot)
	t.Setenv("AGENT_MESH_NODE_CONFIG", "")
	scriptDir := t.TempDir()
	argsFile := filepath.Join(scriptDir, "args.txt")
	nodeScript := filepath.Join(scriptDir, "agent-node")
	scriptBody := "#!/bin/sh\nset -e\nprintf '%s\n' \"$@\" > \"" + argsFile + "\"\n" +
		"mkdir -p \"" + filepath.Join(cfgRoot, "agent-mesh") + "\"\n" +
		"cat > \"" + filepath.Join(cfgRoot, "agent-mesh", "node.json") + "\" <<'EOF'\n" +
		`{"hub_url":"https://hub.example.com","daemon":true,"max_sessions":4}` + "\nEOF\n"
	if err := os.WriteFile(nodeScript, []byte(scriptBody), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := a.SetupLocalNode(nodeScript); err != nil {
		t.Fatalf("SetupLocalNode: %v", err)
	}
	waitFor(t, "node setup completes", func() bool {
		st := a.State()
		return !st.Node.SetupBusy && st.Node.ConfigPath != ""
	})
	st := a.State()
	if st.Node.SetupErr != "" {
		t.Fatalf("unexpected setup err: %s", st.Node.SetupErr)
	}
	wantCfg := filepath.Join(cfgRoot, "agent-mesh", "node.json")
	if st.Node.ConfigPath != wantCfg || st.Node.ConfigSource != "user" {
		t.Fatalf("discovered config = (%q, %q), want (%q, user)", st.Node.ConfigPath, st.Node.ConfigSource, wantCfg)
	}
	rawArgs, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	gotArgs := string(rawArgs)
	for _, want := range []string{"setup", "--hub", "https://hub.example.com", "--workspace", "ws-1", "--enroll-token", "enroll-secret-once", "--no-worktree", "--no-run"} {
		if !strings.Contains(gotArgs, want) {
			t.Fatalf("setup script args missing %q:\n%s", want, gotArgs)
		}
	}
}
