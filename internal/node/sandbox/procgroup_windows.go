//go:build windows

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// ProcController manages Windows process-tree isolation. Children are placed in a kill-on-close
// Job Object so the entire tree dies with agent-node; `taskkill /T /F` remains the fallback when
// job assignment is denied (for example when agent-node already runs inside a non-breakaway job).
type ProcController struct {
	job       *jobObject
	attachErr error
}

// Configure isolates the child into a new Windows process group.
func (p *ProcController) Configure(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= syscall.CREATE_NEW_PROCESS_GROUP
}

// Attach places the started process and all of its descendants into a kill-on-close Job Object.
// Failure is non-fatal: KillTree falls back to `taskkill /T /F`.
func (p *ProcController) Attach(cmd *exec.Cmd) {
	if p == nil || cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 0 {
		return
	}
	job, err := newKillOnCloseJobObject()
	if err != nil {
		p.attachErr = err
		return
	}
	if err := job.assignPID(cmd.Process.Pid); err != nil {
		p.attachErr = err
		_ = job.close()
		return
	}
	p.job = job
}

// AttachError reports why Job Object containment was unavailable, if it was.
func (p *ProcController) AttachError() error {
	if p == nil {
		return nil
	}
	return p.attachErr
}

// KillTree terminates the whole process tree: TerminateJobObject when the Job Object is active,
// then `taskkill /T /F`, then a direct Process.Kill as the last resort.
func (p *ProcController) KillTree(cmd *exec.Cmd) error {
	var errs []error
	if p != nil && p.job != nil {
		if err := p.job.terminate(); err != nil {
			errs = append(errs, err)
		}
	}
	if cmd != nil && cmd.Process != nil && cmd.Process.Pid > 0 {
		_ = exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid)).Run()
		errs = append(errs, cmd.Process.Kill())
	}
	return errors.Join(errs...)
}

// Release closes the Job Object handle. With JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE this also
// terminates any descendant that outlived the direct child.
func (p *ProcController) Release() {
	if p == nil || p.job == nil {
		return
	}
	_ = p.job.close()
	p.job = nil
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

	pc := &ProcController{}
	pc.Configure(cmd)

	if err := cmd.Start(); err != nil {
		return nil, err
	}
	pc.Attach(cmd)
	defer pc.Release()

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
		if attachErr := pc.AttachError(); attachErr != nil {
			return res, fmt.Errorf("sandbox: process exited with %w (job object unavailable: %v)", waitErr, attachErr)
		}
		return res, waitErr
	}
	return res, nil
}
