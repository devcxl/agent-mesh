//go:build !windows

package runtime

import "os"

// syncDir fsyncs a directory so newly created/renamed entries survive a crash.
func syncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
}
