//go:build !windows

package sandbox

// platformWindowsCapabilities reports no Windows isolation on non-Windows hosts.
func platformWindowsCapabilities() WindowsCapabilities {
	return WindowsCapabilities{}
}
