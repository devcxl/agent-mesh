//go:build !windows

package main

// maybeRunWindowsService is inert on non-Windows hosts; console runs are never
// routed through the Service Control Manager.
func maybeRunWindowsService([]string) (handled bool, exitCode int) {
	return false, 0
}
