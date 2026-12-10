//go:build linux

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

type bwrapRunner struct {
	bwrapBinary string
}

func newPlatformRunner() Runner {
	return &bwrapRunner{}
}

// Launch is the policy-aware seam used by toolhost/local. Unix keeps the
// existing bubblewrap isolation; the Windows launch policy is inert here.
func (r *bwrapRunner) Launch(ctx context.Context, req LaunchRequest) (*Result, error) {
	return r.Run(ctx, req.Config, req.Spec)
}

// BuildBwrapArgs constructs bubblewrap CLI arguments enforcing:
//   - --unshare-pid (private PID namespace: /proc can never expose host processes,
//     so /proc/<pid>/environ of agent-node is unreachable even with a shared UID)
//   - --unshare-ipc / --unshare-uts (no SysV IPC or hostname sharing)
//   - --unshare-net (strict zero-egress network isolation)
//   - --die-with-parent (PDEATHSIG: killing the bwrap leader tears down the tree;
//     with --unshare-pid the namespace init exit reaps every descendant)
//   - read-only system directories
//   - read-write bind mount strictly for WorktreeDir
//   - --clearenv + explicit minimal environment (no host os.Environ() leakage)
func BuildBwrapArgs(cfg Config, spec CommandSpec) ([]string, error) {
	if strings.TrimSpace(cfg.WorktreeDir) == "" {
		return nil, errors.New("WorktreeDir is required for bwrap sandbox")
	}
	if strings.TrimSpace(spec.Command) == "" {
		return nil, errors.New("Command is required")
	}

	absWorktree, err := filepath.Abs(cfg.WorktreeDir)
	if err != nil {
		return nil, fmt.Errorf("resolve worktree abs path: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(absWorktree); err == nil {
		absWorktree = resolved
	}

	workDir := absWorktree
	if strings.TrimSpace(spec.Dir) != "" {
		candidate := spec.Dir
		if !filepath.IsAbs(candidate) {
			candidate = filepath.Join(absWorktree, candidate)
		}
		candidate = filepath.Clean(candidate)
		if resolved, err := filepath.EvalSymlinks(candidate); err == nil {
			candidate = resolved
		}
		rel, err := filepath.Rel(absWorktree, candidate)
		if err != nil || (rel != "." && !filepath.IsLocal(rel)) {
			return nil, fmt.Errorf("spec.Dir %q escapes WorktreeDir %q", spec.Dir, absWorktree)
		}
		workDir = candidate
	}

	args := []string{
		"--unshare-pid",
		"--unshare-ipc",
		"--unshare-uts",
		"--unshare-net",
		"--die-with-parent",
		"--new-session",
		"--clearenv",
		"--proc", "/proc",
		"--dev", "/dev",
		"--tmpfs", "/tmp",
	}

	roDirs := []string{"/usr", "/bin", "/sbin", "/lib", "/lib64", "/etc/alternatives", "/etc/ssl"}
	for _, d := range roDirs {
		if _, statErr := os.Stat(d); statErr == nil {
			args = append(args, "--ro-bind", d, d)
		}
	}

	if strings.TrimSpace(cfg.TempDir) != "" {
		absTemp, err := filepath.Abs(cfg.TempDir)
		if err != nil {
			return nil, fmt.Errorf("resolve temp dir: %w", err)
		}
		if resolved, err := filepath.EvalSymlinks(absTemp); err == nil {
			absTemp = resolved
		}
		args = append(args, "--bind", absTemp, "/tmp")
	}

	args = append(args,
		"--bind", absWorktree, absWorktree,
		"--chdir", workDir,
	)

	for _, kv := range BuildSanitizedEnv(cfg, spec) {
		k, v, ok := strings.Cut(kv, "=")
		if ok {
			args = append(args, "--setenv", k, v)
		}
	}

	args = append(args, "--", spec.Command)
	args = append(args, spec.Args...)
	return args, nil
}

func (r *bwrapRunner) Run(ctx context.Context, cfg Config, spec CommandSpec) (*Result, error) {
	bwrapPath := r.bwrapBinary
	if bwrapPath == "" {
		var err error
		bwrapPath, err = exec.LookPath("bwrap")
		if err != nil {
			return nil, fmt.Errorf("zero-egress sandbox requires bwrap: %w", err)
		}
	}

	args, err := BuildBwrapArgs(cfg, spec)
	if err != nil {
		return nil, err
	}

	runCtx := ctx
	var cancel context.CancelFunc
	if cfg.Timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, cfg.Timeout)
		defer cancel()
	}

	cmd := exec.Command(bwrapPath, args...)
	cmd.Env = []string{}
	cmd.Stdin = spec.Stdin

	stdout := newLimitedBuffer(cfg.MaxOutputBytes)
	stderr := newLimitedBuffer(cfg.MaxOutputBytes)
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	var pc ProcController
	pc.Configure(cmd)

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start bwrap: %w", err)
	}

	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()

	var waitErr error
	var timedOut, killed bool

	select {
	case waitErr = <-done:
	case <-runCtx.Done():
		timedOut = errors.Is(runCtx.Err(), context.DeadlineExceeded)
		killed = true
		_ = pc.KillTree(cmd)
		waitErr = <-done
	}

	res := &Result{
		Stdout:   stdout.Bytes(),
		Stderr:   stderr.Bytes(),
		TimedOut: timedOut,
		Killed:   killed,
	}

	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
			return res, nil
		}
		if killed {
			res.ExitCode = -1
			return res, runCtx.Err()
		}
		return res, waitErr
	}

	return res, nil
}
