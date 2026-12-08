//go:build windows

package sandbox

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// ProcController manages Windows process-group isolation and tree termination fallback.
type ProcController struct{}

// Configure isolates the child into a new Windows process group.
func (ProcController) Configure(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= syscall.CREATE_NEW_PROCESS_GROUP
}

// KillTree terminates the process tree on Windows using taskkill /T /F with fallback to Process.Kill.
func (ProcController) KillTree(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 0 {
		return nil
	}
	_ = exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid)).Run()
	return cmd.Process.Kill()
}

type windowsRestrictedRunner struct{}

func newPlatformRunner() Runner {
	return &windowsRestrictedRunner{}
}

func (r *windowsRestrictedRunner) Run(ctx context.Context, cfg Config, spec CommandSpec) (*Result, error) {
	if strings.TrimSpace(spec.Command) == "" {
		return nil, errors.New("Command is required")
	}

	workDir := cfg.WorktreeDir
	if strings.TrimSpace(spec.Dir) != "" {
		if filepath.IsAbs(spec.Dir) {
			workDir = spec.Dir
		} else if workDir != "" {
			workDir = filepath.Join(workDir, spec.Dir)
		} else {
			workDir = spec.Dir
		}
	}

	runCtx := ctx
	var cancel context.CancelFunc
	if cfg.Timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, cfg.Timeout)
		defer cancel()
	}

	cmd := exec.Command(spec.Command, spec.Args...)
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
		return nil, err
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
