package sandbox

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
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

type fakeResolver struct {
	records map[string][]net.IPAddr
	err     error
}

func (f *fakeResolver) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	if f.err != nil {
		return nil, f.err
	}
	if ips, ok := f.records[host]; ok {
		return ips, nil
	}
	return nil, errors.New("not found")
}

func TestBuildSanitizedEnv_StripsHostSecrets(t *testing.T) {
	t.Setenv("SUPER_SECRET_HOST_TOKEN", "ghp_host_secret_1234567890abcdef")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "host_aws_secret")

	env := BuildSanitizedEnv(Config{
		WorktreeDir: "/tmp/wt",
		Env:         map[string]string{"EXPLICIT_VAR": "ok"},
	}, CommandSpec{
		Command: "echo",
		Env:     map[string]string{"SPEC_VAR": "1"},
	})

	for _, kv := range env {
		if strings.HasPrefix(kv, "SUPER_SECRET_HOST_TOKEN=") || strings.HasPrefix(kv, "AWS_SECRET_ACCESS_KEY=") {
			t.Fatalf("host environment variable leaked into sandbox env: %s", kv)
		}
	}
	if !slices.Contains(env, "EXPLICIT_VAR=ok") || !slices.Contains(env, "SPEC_VAR=1") {
		t.Fatalf("expected explicit vars in sanitized env, got %v", env)
	}
}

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

func TestAllowlistProxy_SSRFAndWireGuardRejection(t *testing.T) {
	proxy := NewAllowlistProxy([]string{
		"proxy.golang.org",
		"*.npmjs.org",
		"rebind.example.com",
		"localhost", // even if mistakenly listed, blocked hostnames must still be denied
	})
	proxy.Resolver = &fakeResolver{
		records: map[string][]net.IPAddr{
			"proxy.golang.org":   {{IP: net.ParseIP("142.250.1.1")}},
			"registry.npmjs.org": {{IP: net.ParseIP("104.16.1.1")}},
			"rebind.example.com": {{IP: net.ParseIP("10.66.0.1")}},
			"localhost":          {{IP: net.ParseIP("127.0.0.1")}},
		},
	}

	blockedTargets := []string{
		"10.66.0.1:7443",
		"10.66.12.34:443",
		"127.0.0.1:8080",
		"[::1]:443",
		"10.0.0.1:80",
		"172.16.5.4:80",
		"192.168.1.10:80",
		"169.254.169.254:80",
		"100.64.0.1:443",
		"[fe80::1]:80",
		"[fc00::1]:80",
		"localhost:7443",
		"metadata.google.internal:80",
		"hub.internal:7443",
		"rebind.example.com:7443",
		"unlisted.example.com:443",
	}

	for _, target := range blockedTargets {
		t.Run("CONNECT_"+target, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodConnect, "http://"+target, nil)
			req.Host = target
			rec := httptest.NewRecorder()
			proxy.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("expected 403 Forbidden for CONNECT %s, got %d (%s)", target, rec.Code, rec.Body.String())
			}
		})
	}

	// Verify HTTP forward proxy path also rejects 10.66.0.1:7443 and RFC1918
	for _, urlStr := range []string{
		"http://10.66.0.1:7443/v1/chat",
		"http://169.254.169.254/latest/meta-data/",
		"http://rebind.example.com:7443/secret",
	} {
		req := httptest.NewRequest(http.MethodGet, urlStr, nil)
		rec := httptest.NewRecorder()
		proxy.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 Forbidden for GET %s, got %d", urlStr, rec.Code)
		}
	}

	// Verify IPv4-mapped IPv6 addresses are unwrapped & blocked
	for _, rawIP := range []string{"::ffff:10.66.0.1", "::ffff:127.0.0.1", "::ffff:192.168.1.1", "::ffff:100.64.0.1", "::ffff:169.254.169.254"} {
		addr := netip.MustParseAddr(rawIP)
		if !IsBlockedIP(addr) {
			t.Fatalf("expected IsBlockedIP(%s) to be true", rawIP)
		}
	}

	// Verify explicitly allowlisted public host with public IP passes ValidateTarget
	ip, port, err := proxy.ValidateTarget(context.Background(), "registry.npmjs.org:443", "443")
	if err != nil || port != "443" || ip.String() != "104.16.1.1" {
		t.Fatalf("expected allowlisted public domain to pass ValidateTarget, got ip=%s port=%s err=%v", ip, port, err)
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
