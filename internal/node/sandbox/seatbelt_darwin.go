//go:build darwin

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
)

type seatbeltRunner struct{}

func newPlatformRunner() Runner {
	return &seatbeltRunner{}
}

// Launch is the policy-aware seam used by toolhost/local. macOS keeps the
// existing Seatbelt isolation; the Windows launch policy is inert here.
func (r *seatbeltRunner) Launch(ctx context.Context, req LaunchRequest) (*Result, error) {
	return r.Run(ctx, req.Config, req.Spec)
}

// GenerateSeatbeltProfile produces a macOS Seatbelt (sandbox-exec) SBPL profile
// enforcing (deny network*) and confining writes strictly to WorktreeDir and TempDir.
func GenerateSeatbeltProfile(cfg Config) (string, error) {
	if strings.TrimSpace(cfg.WorktreeDir) == "" {
		return "", errors.New("WorktreeDir is required for seatbelt sandbox")
	}

	absWorktree, err := filepath.Abs(cfg.WorktreeDir)
	if err != nil {
		return "", fmt.Errorf("resolve worktree abs path: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(absWorktree); err == nil {
		absWorktree = resolved
	}
	if err := validateSBPLPath(absWorktree); err != nil {
		return "", err
	}

	tempSubpaths := `(subpath "/tmp") (subpath "/private/tmp")`
	if strings.TrimSpace(cfg.TempDir) != "" {
		absTemp, err := filepath.Abs(cfg.TempDir)
		if err != nil {
			return "", fmt.Errorf("resolve temp dir: %w", err)
		}
		if resolved, err := filepath.EvalSymlinks(absTemp); err == nil {
			absTemp = resolved
		}
		if err := validateSBPLPath(absTemp); err != nil {
			return "", err
		}
		tempSubpaths = fmt.Sprintf(`(subpath "%s") %s`, absTemp, tempSubpaths)
	}

	profile := fmt.Sprintf(`(version 1)
(deny default)
(deny network*)
(allow process-exec*)
(allow process-fork)
(allow sysctl-read)
(allow file-read*
    (subpath "/usr")
    (subpath "/bin")
    (subpath "/sbin")
    (subpath "/System")
    (subpath "/Library")
    (subpath "/private/var/db")
    (subpath "/dev")
    (subpath "%s")
    %s)
(allow file-write*
    (literal "/dev/null")
    (subpath "%s")
    %s)
`, absWorktree, tempSubpaths, absWorktree, tempSubpaths)

	return profile, nil
}

func validateSBPLPath(p string) error {
	if strings.ContainsAny(p, "\"\\\n\r\x00") {
		return fmt.Errorf("unsafe character in sandbox path %q", p)
	}
	return nil
}

func (r *seatbeltRunner) Run(ctx context.Context, cfg Config, spec CommandSpec) (*Result, error) {
	if strings.TrimSpace(spec.Command) == "" {
		return nil, errors.New("Command is required")
	}
	sandboxExec, err := exec.LookPath("sandbox-exec")
	if err != nil {
		return nil, fmt.Errorf("zero-egress sandbox requires sandbox-exec: %w", err)
	}

	profile, err := GenerateSeatbeltProfile(cfg)
	if err != nil {
		return nil, err
	}

	workDir := cfg.WorktreeDir
	if strings.TrimSpace(spec.Dir) != "" {
		if filepath.IsAbs(spec.Dir) {
			workDir = spec.Dir
		} else {
			workDir = filepath.Join(cfg.WorktreeDir, spec.Dir)
		}
	}

	runCtx := ctx
	var cancel context.CancelFunc
	if cfg.Timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, cfg.Timeout)
		defer cancel()
	}

	args := append([]string{"-p", profile, spec.Command}, spec.Args...)
	cmd := exec.Command(sandboxExec, args...)
	cmd.Dir = workDir
	cmd.Env = BuildSanitizedEnv(cfg, spec)
	cmd.Stdin = spec.Stdin

	stdout := newLimitedBuffer(cfg.MaxOutputBytes)
	stderr := newLimitedBuffer(cfg.MaxOutputBytes)
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	var pc ProcController
	pc.Configure(cmd)

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start sandbox-exec: %w", err)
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
