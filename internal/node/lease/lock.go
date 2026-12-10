package lease

import (
	"errors"
	"fmt"
	"strings"
)

// ErrLocalLockHeld is returned when another live process already holds the local
// worktree lock. The owning PID is included in the error where available.
var ErrLocalLockHeld = errors.New("lease: local worktree lock is held by another process")

// platformLock is implemented by flock_unix.go and flock_windows.go.
type platformLock interface {
	release() error
}

// LocalLock is a process-level, cross-platform worktree lock backed by a PID file.
// On Unix the PID file is protected by an exclusive flock; on Windows the PID file
// is protected by a LockFileEx byte-range lock, which the kernel releases when the
// process exits (no stale-TTL deadlock after a crash).
type LocalLock struct {
	path string
	impl platformLock
}

// AcquireLocal creates (or opens) the PID lock file at path and takes an exclusive
// non-blocking lock. It returns ErrLocalLockHeld if another process owns the lock.
func AcquireLocal(path string) (*LocalLock, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, errors.New("lease: local lock path is required")
	}
	impl, err := acquirePlatformLock(path)
	if err != nil {
		return nil, err
	}
	return &LocalLock{path: path, impl: impl}, nil
}

// Path returns the PID lock file path.
func (l *LocalLock) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

// Release drops the local lock. The PID file is retained (unlinking a locked
// file introduces an inode race on both platforms).
func (l *LocalLock) Release() error {
	if l == nil || l.impl == nil {
		return nil
	}
	if err := l.impl.release(); err != nil {
		return fmt.Errorf("lease: release local lock %s: %w", l.path, err)
	}
	l.impl = nil
	return nil
}
