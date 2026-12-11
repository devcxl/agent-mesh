//go:build windows

package local

// shellInvocation returns the Windows shell used to execute the bash tool. The
// tool name is kept for protocol compatibility, but Windows hosts have no
// portable `sh`; cmd.exe /c is always present and needs no extra install.
func shellInvocation(command string) (string, []string) {
	return "cmd.exe", []string{"/c", command}
}
