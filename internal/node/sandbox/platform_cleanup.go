package sandbox

// CleanupPlatformSandbox releases platform-specific sandbox resources owned by
// this process. On Windows it revokes the AppContainer NTFS grants and deletes
// the per-worktree profiles created for tool execution; on other platforms it
// is a no-op. Callers should invoke it once when the sandbox is disposed.
func CleanupPlatformSandbox() error {
	return cleanupPlatformSandbox()
}
