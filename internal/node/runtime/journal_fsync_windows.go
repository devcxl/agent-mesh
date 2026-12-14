//go:build windows

package runtime

// syncDir is a no-op on Windows: directories cannot be opened for fsync via
// os.File.Sync, and MoveFileEx/rename durability is provided by the OS. Files
// themselves are still fsynced before rename.
func syncDir(string) error { return nil }
