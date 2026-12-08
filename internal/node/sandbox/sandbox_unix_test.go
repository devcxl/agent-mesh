//go:build !windows

package sandbox

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestBwrapArgs_ZeroEgressAndStrippedEnv(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux-only bwrap test")
	}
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

	if !slices.Contains(args, "--unshare-net") {
		t.Fatalf("expected --unshare-net in bwrap args: %v", args)
	}
	if !slices.Contains(args, "--clearenv") {
		t.Fatalf("expected --clearenv in bwrap args: %v", args)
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

func TestProcController_KillsProcessTree(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix process group test")
	}

	pidFile := filepath.Join(t.TempDir(), "child.pid")
	cmd := exec.Command("sh", "-c", "sleep 30 & echo $! > "+pidFile+"; wait")
	var pc ProcController
	pc.Configure(cmd)

	if err := cmd.Start(); err != nil {
		t.Fatalf("start process: %v", err)
	}

	// Wait briefly for grandchild PID file to be written
	var childPID int
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(pidFile)
		if err == nil {
			s := strings.TrimSpace(string(data))
			if p, convErr := strconv.Atoi(s); convErr == nil && p > 0 {
				childPID = p
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if childPID == 0 {
		_ = pc.KillTree(cmd)
		_ = cmd.Wait()
		t.Fatal("timed out waiting for grandchild PID")
	}

	if err := pc.KillTree(cmd); err != nil {
		t.Fatalf("KillTree failed: %v", err)
	}
	_ = cmd.Wait()

	// Give kernel a moment to reap (or transition to zombie Z if container init lags)
	dead := false
	for i := 0; i < 40; i++ {
		err := syscall.Kill(childPID, 0)
		if errors.Is(err, syscall.ESRCH) {
			dead = true
			break
		}
		if stat, statErr := os.ReadFile("/proc/" + strconv.Itoa(childPID) + "/stat"); statErr == nil {
			// Format: pid (comm) state ...
			if idx := strings.LastIndex(string(stat), ")"); idx != -1 && idx+2 < len(stat) {
				state := stat[idx+2]
				if state == 'Z' || state == 'X' {
					dead = true
					break
				}
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !dead {
		_ = syscall.Kill(childPID, syscall.SIGKILL)
		t.Fatalf("grandchild PID %d survived KillTree", childPID)
	}
}
