//go:build windows

package a2a

import (
	"os/exec"
	"strconv"
)

// configureProcessGroup is a no-op on Windows; taskkill /T handles the tree.
func configureProcessGroup(_ *exec.Cmd) {}

// killProcessTree terminates the child and all descendants on Windows.
func killProcessTree(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	kill := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid))
	_ = kill.Run()
	return cmd.Process.Kill()
}
