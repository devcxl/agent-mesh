//go:build windows

package sandbox

func cleanupPlatformSandbox() error {
	return CleanupAppContainerProfiles()
}
