package real_e2e

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ---- binaries and child processes ----------------------------------------

func (h *harness) bin(name string) string {
	return filepath.Join(h.tempDir, "bin", name)
}

func (h *harness) buildBinaries() {
	h.t.Helper()

	binDir := filepath.Join(h.tempDir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		h.t.Fatalf("create bin dir: %v", err)
	}
	for _, name := range []string{"agent-hub", "agent-node", "agent-cli"} {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		args := []string{"build"}
		args = append(args, binaryBuildFlags...)
		args = append(args, "-trimpath", "-o", h.bin(name), "./cmd/"+name)
		cmd := exec.CommandContext(ctx, "go", args...)
		cmd.Dir = h.repoRoot
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		out, err := cmd.CombinedOutput()
		cancel()
		if err != nil {
			h.t.Fatalf("go build %s: %v\n%s", name, err, redact(string(out), h.secretTaint))
		}
	}
}

type managedProcess struct {
	name   string
	cmd    *exec.Cmd
	done   chan error
	err    error
	waited bool
}

func (h *harness) startProcess(name string, env []string, args ...string) *managedProcess {
	return h.startProcessWithBinary(name, name, env, args...)
}

func (h *harness) startProcessWithBinary(name, binary string, env []string, args ...string) *managedProcess {
	h.t.Helper()

	logPath := filepath.Join(h.tempDir, name+".log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		h.t.Fatalf("open %s log: %v", name, err)
	}
	h.logs[name] = logPath

	cmd := exec.Command(h.bin(binary), args...)
	cmd.Dir = h.repoRoot
	cmd.Env = env
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		h.t.Fatalf("start %s: %v", name, err)
	}
	p := &managedProcess{name: name, cmd: cmd, done: make(chan error, 1)}
	go func() {
		err := cmd.Wait()
		_ = logFile.Close()
		p.done <- err
	}()
	h.procs = append(h.procs, p)
	return p
}

func (p *managedProcess) wait(timeout time.Duration) error {
	if p.waited {
		return p.err
	}
	select {
	case p.err = <-p.done:
		p.waited = true
		return p.err
	case <-time.After(timeout):
		_ = p.cmd.Process.Kill()
		p.err = <-p.done
		p.waited = true
		return fmt.Errorf("%s did not exit within %s (killed): %w", p.name, timeout, p.err)
	}
}

// exited reports whether the process has already exited without blocking. The
// exit status is recorded so a later wait returns it instead of hanging.
func (p *managedProcess) exited() bool {
	if p.waited {
		return true
	}
	select {
	case p.err = <-p.done:
		p.waited = true
		return true
	default:
		return false
	}
}

func (p *managedProcess) stop(sig os.Signal, timeout time.Duration) error {
	if p.waited {
		return p.err
	}
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Signal(sig)
	}
	return p.wait(timeout)
}

func (h *harness) stopAll() {
	for i := len(h.procs) - 1; i >= 0; i-- {
		p := h.procs[i]
		if p.waited {
			continue
		}
		if err := p.stop(os.Interrupt, 10*time.Second); err != nil {
			h.t.Logf("stop %s: %v", p.name, err)
		}
	}
}

// ---- CLI and network helpers ---------------------------------------------

type cliResult struct {
	stdout []byte
	stderr []byte
}

func (h *harness) runCLI(cfgPath, hubURL string, timeout time.Duration, args ...string) (cliResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, h.bin("agent-cli"), args...)
	cmd.Dir = h.repoRoot
	cmd.Env = cleanEnv(map[string]string{
		"HOME":                    h.tempDir,
		"TMPDIR":                  h.tempDir,
		"AGENT_MESH_CONFIG":       cfgPath,
		"AGENT_MESH_HUB_URL":      hubURL,
		"AGENT_MESH_TOKEN":        "",
		"AGENT_MESH_WORKSPACE_ID": "",
	})
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return cliResult{stdout: []byte(stdout.String()), stderr: []byte(stderr.String())}, err
}

func (h *harness) mustCLI(cfgPath, hubURL string, args ...string) []byte {
	h.t.Helper()
	res, err := h.runCLI(cfgPath, hubURL, 60*time.Second, args...)
	if err != nil {
		h.t.Fatalf("agent-cli %s: %v\n%s", cliCommandLabel(args), err, redact(string(res.stderr), h.secretTaint))
	}
	return res.stdout
}

func cliCommandLabel(args []string) string {
	if len(args) == 0 {
		return "(no args)"
	}
	if len(args) >= 2 && (args[0] == "node" || args[0] == "worktree" || args[0] == "workspace" || args[0] == "member") {
		return args[0] + " " + args[1]
	}
	return args[0]
}

func cleanEnv(overrides map[string]string) []string {
	out := make([]string, 0, len(os.Environ())+len(overrides))
	for _, entry := range os.Environ() {
		key := entry
		if i := strings.IndexByte(entry, '='); i >= 0 {
			key = entry[:i]
		}
		if strings.HasPrefix(key, "AGENT_MESH_") || strings.HasPrefix(key, "XDG_CONFIG_HOME") || strings.HasPrefix(key, "DATABASE_URL") ||
			strings.HasPrefix(key, "PG") || strings.HasPrefix(key, "OTEL_") {
			continue
		}
		out = append(out, entry)
	}
	for key, value := range overrides {
		out = append(out, key+"="+value)
	}
	return out
}

// freeAddr reserves an ephemeral loopback port and releases it for the child
// process to bind. The small TOCTOU window is acceptable for an opt-in test.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve ephemeral port: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("release ephemeral port: %v", err)
	}
	return addr
}

func waitForHTTP(t *testing.T, url string, proc *managedProcess, timeout time.Duration) {
	t.Helper()
	client := &http.Client{Timeout: 2 * time.Second}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case err := <-proc.done:
			proc.err = err
			proc.waited = true
			t.Fatalf("%s exited before becoming ready: %v", proc.name, err)
		default:
		}
		resp, err := client.Get(url)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", url)
}

// ---- shared DB helpers ----------------------------------------------------

// mutateDSN rewrites URL-form PostgreSQL DSNs. pgxpool.Config.ConnString()
// returns the original cached string, so assigning ConnConfig fields would
// silently connect to the wrong database/user.
func mutateDSN(t *testing.T, dsn, database, user, password string) string {
	t.Helper()
	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse database URL: %v", err)
	}
	query := parsed.Query()
	if user != "" {
		parsed.User = url.UserPassword(user, password)
		query.Del("user")
		query.Del("password")
	}
	if database != "" {
		parsed.Path = "/" + database
		query.Del("dbname")
		query.Del("database")
	}
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

func dsnWithDatabase(t *testing.T, dsn, database string) string {
	t.Helper()
	return mutateDSN(t, dsn, database, "", "")
}

func dsnWithCredentials(t *testing.T, dsn, user, password string) string {
	t.Helper()
	return mutateDSN(t, dsn, "", user, password)
}

// ---- failure diagnostics --------------------------------------------------

func (h *harness) reportArtifacts() {
	for name, path := range h.logs {
		data, err := os.ReadFile(path)
		if err != nil {
			h.t.Logf("read %s log: %v", name, err)
			continue
		}
		data = []byte(redact(string(data), h.secretTaint))
		if h.artifacts != "" {
			if err := os.MkdirAll(h.artifacts, 0o755); err != nil {
				h.t.Logf("create artifact dir: %v", err)
				continue
			}
			dest := filepath.Join(h.artifacts, filepath.Base(path))
			if err := os.WriteFile(dest, data, 0o600); err != nil {
				h.t.Logf("write artifact %s: %v", dest, err)
			}
			continue
		}
		const maxTail = 12 << 10
		if len(data) > maxTail {
			data = data[len(data)-maxTail:]
		}
		h.t.Logf("---- %s log tail ----\n%s", name, data)
	}
	if h.artifacts != "" {
		h.t.Logf("real E2E logs written to %s", h.artifacts)
	}
}

func redact(s string, secrets []string) string {
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		s = strings.ReplaceAll(s, secret, "<redacted>")
	}
	return s
}
