//go:build windows

package lease

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

const staleLockAge = 24 * time.Hour

type windowsLock struct {
	file *os.File
	path string
}

func acquirePlatformLock(path string) (platformLock, error) {
	for attempt := 0; attempt < 2; attempt++ {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		if err == nil {
			_, _ = fmt.Fprintf(f, "%d\n", os.Getpid())
			_ = f.Sync()
			return &windowsLock{file: f, path: path}, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("lease: create lock file %s: %w", path, err)
		}
		owner := readWindowsOwnerPID(path)
		if info, statErr := os.Stat(path); statErr == nil && time.Since(info.ModTime()) > staleLockAge {
			_ = os.Remove(path)
			continue
		}
		return nil, fmt.Errorf("%w (pid=%s, path=%s)", ErrLocalLockHeld, owner, path)
	}
	return nil, fmt.Errorf("%w (path=%s)", ErrLocalLockHeld, path)
}

func (l *windowsLock) release() error {
	if l == nil {
		return nil
	}
	var errs []error
	if l.file != nil {
		if err := l.file.Close(); err != nil {
			errs = append(errs, err)
		}
		l.file = nil
	}
	if l.path != "" {
		if err := os.Remove(l.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
		l.path = ""
	}
	return errors.Join(errs...)
}

func readWindowsOwnerPID(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return "unknown"
	}
	pid := strings.TrimSpace(string(data))
	if _, err := strconv.Atoi(pid); err != nil {
		return "unknown"
	}
	return pid
}
