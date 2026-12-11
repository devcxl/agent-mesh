//go:build !windows

package local

// shellInvocation returns the POSIX shell used to execute the bash tool.
func shellInvocation(command string) (string, []string) {
	return "sh", []string{"-c", command}
}
