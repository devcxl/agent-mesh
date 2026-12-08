//go:build !windows

package sandbox

import (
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

// KillTree terminates the entire process group (-pgid) using SIGKILL.
func (ProcController) KillTree(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 0 {
		return nil
	}
	return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}
