//go:build linux

package sandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestBwrapArgs_ZeroEgressAndStrippedEnv(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-host-secret-1234567890123456")

	wt := t.TempDir()
	args, err := BuildBwrapArgs(Config{
		WorktreeDir: wt,
		Env:         map[string]string{"GOFLAGS": "-mod=readonly"},
	}, CommandSpec{
		Command: "git",
		Args:    []string{"status"},
	})
	if err != nil {
		t.Fatalf("BuildBwrapArgs failed: %v", err)
	}

	for _, flag := range []string{
		"--unshare-net",
		"--unshare-pid",
		"--unshare-ipc",
		"--unshare-uts",
		"--die-with-parent",
		"--new-session",
		"--clearenv",
	} {
		if !slices.Contains(args, flag) {
			t.Fatalf("expected %s in bwrap args: %v", flag, args)
		}
	}
	joined := strings.Join(args, " ")
	if strings.Contains(joined, "ANTHROPIC_API_KEY") || strings.Contains(joined, "sk-ant-host-secret") {
		t.Fatalf("host secret leaked into bwrap args: %s", joined)
	}
	resolvedWT, _ := filepath.EvalSymlinks(wt)
	if !slices.Contains(args, "--bind") || !slices.Contains(args, resolvedWT) {
		t.Fatalf("expected worktree bind mount in bwrap args: %v", args)
	}
}

func TestBwrapArgs_IsolatesPIDNamespaceFromHost(t *testing.T) {
	bwrapPath, err := exec.LookPath("bwrap")
	if err != nil {
		t.Skip("bwrap not installed")
	}
	hostNS, err := os.Readlink("/proc/self/ns/pid")
	if err != nil {
		t.Skipf("cannot read host pid namespace: %v", err)
	}

	wt := t.TempDir()
	args, err := BuildBwrapArgs(Config{WorktreeDir: wt}, CommandSpec{
		Command: "readlink",
		Args:    []string{"/proc/self/ns/pid"},
	})
	if err != nil {
		t.Fatalf("BuildBwrapArgs failed: %v", err)
	}

	cmd := exec.Command(bwrapPath, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		// Unprivileged user namespaces or bwrap may be unavailable in containers/CI.
		t.Skipf("bwrap cannot start in this environment: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	got := strings.TrimSpace(string(out))
	if got == "" {
		t.Skipf("bwrap produced no pid namespace output: %q", out)
	}
	if got == hostNS {
		t.Fatalf("sandboxed process shares host PID namespace %s; /proc/<pid>/environ would leak agent-node secrets", hostNS)
	}
}
