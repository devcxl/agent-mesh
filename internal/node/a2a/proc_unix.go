//go:build !windows

package a2a

import (
	"os/exec"
	"syscall"
)

// configureProcessGroup places the child in its own process group so the whole
// tree can be terminated on cancellation.
func configureProcessGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// killProcessTree terminates the child's entire process group.
func killProcessTree(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	pgid := cmd.Process.Pid
	if err := syscall.Kill(-pgid, syscall.SIGKILL); err == nil {
		return nil
	}
	return cmd.Process.Kill()
}
