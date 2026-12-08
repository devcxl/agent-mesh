//go:build windows

package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestJobObjectKillsDescendantProcesses(t *testing.T) {
	job, err := newKillOnCloseJobObject()
	if err != nil {
		t.Skipf("Job Objects unavailable on this host: %v", err)
	}
	defer func() { _ = job.close() }()

	cmd := exec.Command("cmd.exe", "/c", "ping -n 60 127.0.0.1 >NUL")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}
	if err := job.assignPID(cmd.Process.Pid); err != nil {
		_ = cmd.Process.Kill()
		t.Skipf("AssignProcessToJobObject denied (agent-node may already be in a job): %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	time.Sleep(200 * time.Millisecond)
	if err := job.close(); err != nil {
		t.Fatalf("close job: %v", err)
	}
	select {
	case <-done:
		// Expected: KILL_ON_JOB_CLOSE terminated the child.
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("closing the job object did not terminate the child process")
	}
}

func TestAppContainerProfileLifecycle(t *testing.T) {
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		t.Fatal(err)
	}
	name := "agent-mesh-test-" + hex.EncodeToString(suffix)
	profile, err := CreateAppContainerProfile(name, "agent-mesh test", "unit test profile")
	if err != nil {
		t.Skipf("AppContainer unavailable: %v", err)
	}
	if !strings.HasPrefix(profile.SID, "S-1-15-2-") {
		t.Fatalf("unexpected AppContainer SID %q", profile.SID)
	}
	derived, err := DeriveAppContainerSID(name)
	if err != nil {
		t.Fatalf("DeriveAppContainerSID: %v", err)
	}
	if derived != profile.SID {
		t.Fatalf("derived SID %q != created SID %q", derived, profile.SID)
	}
	if err := DeleteAppContainerProfile(name); err != nil {
		t.Fatalf("DeleteAppContainerProfile: %v", err)
	}
}

func TestAppContainerPathGrantRejectsForeignSID(t *testing.T) {
	err := GrantAppContainerPathAccess(context.Background(), `C:\Windows\Temp`, "S-1-5-18", true)
	if err == nil || !strings.Contains(err.Error(), "AppContainer SID") {
		t.Fatalf("expected SID validation failure, got %v", err)
	}
}

func TestWintunPrivilegeStatusIsSelfDescribing(t *testing.T) {
	status := CheckWintunPrivileges()
	if !status.Ready && strings.TrimSpace(status.Reason) == "" {
		t.Fatalf("unready Wintun status must explain why: %+v", status)
	}
	if err := RequireWintunPrivileges(); err != nil {
		var unavailable *WintunUnavailableError
		if !errors.As(err, &unavailable) || !strings.Contains(err.Error(), "wintun") {
			t.Fatalf("unexpected error shape: %v", err)
		}
	}
}

func TestPlatformCapabilitiesFeedSecurityPolicy(t *testing.T) {
	caps := platformWindowsCapabilities()
	decision := EvaluateWindowsSecurityPolicy(caps, ToolRiskHigh)
	if decision.Mode == WindowsSandboxNone && decision.Allowed {
		t.Fatalf("high-risk tool must not be allowed with no isolation: %+v", decision)
	}
	if !caps.JobObjects && len(decision.Warnings) == 0 {
		t.Fatalf("expected warnings for a degraded posture: %+v", decision)
	}
}
