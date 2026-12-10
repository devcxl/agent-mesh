//go:build !windows

package sandbox

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// ProcController manages Unix process-group (PGID) isolation and tree termination.
type ProcController struct{}

// Configure places the child process in its own process group (Setpgid: true).
func (ProcController) Configure(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// Attach is a no-op on Unix: the process group is established by Configure before
// Start, so there is no post-start handle to acquire. It exists so callers can use
// the same launch sequence on every platform.
func (ProcController) Attach(*exec.Cmd) {}

// Release is a no-op on Unix. It mirrors the Windows Job Object lifecycle hook.
func (ProcController) Release() {}

// KillTree terminates the entire process group (-pgid) using SIGKILL.
//
// The leader's pgid equals its pid because Configure sets Setpgid, so signalling
// the negative pid reaches every descendant that stayed in the group. If the group
// is already gone (ESRCH) we still try the leader directly and treat
// "already finished" as success, so callers can invoke KillTree on timeout and on
// Close without racing each other.
func (ProcController) KillTree(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 0 {
		return nil
	}
	pid := cmd.Process.Pid
	err := syscall.Kill(-pid, syscall.SIGKILL)
	if err == nil {
		return nil
	}
	if !errors.Is(err, syscall.ESRCH) && !errors.Is(err, syscall.EPERM) {
		return err
	}
	// The group may have exited between Wait and this call, or SIGKILL to the group
	// may have been denied while a direct signal is still permitted.
	if killErr := cmd.Process.Kill(); killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
		return killErr
	}
	return nil
}
