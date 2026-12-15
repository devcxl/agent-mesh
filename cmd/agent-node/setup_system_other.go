//go:build !linux

package main

import (
	"errors"
	"path/filepath"
)

func prepareSystemContext(*setupOptions) (*systemContext, error) {
	return nil, errors.New("--system is only supported on Linux with systemd; on macOS/Windows use the platform installer or run `agent-node --config <path>` under your service manager")
}

func (sc *systemContext) physical(logical string) string {
	if sc != nil && sc.Root != "" {
		return filepath.Join(sc.Root, logical)
	}
	return logical
}

func (sc *systemContext) chown(string) error { return nil }

func (sc *systemContext) ensureSystemDirs(string, string, string) error {
	return errors.New("--system is only supported on Linux with systemd")
}

func (sc *systemContext) installService(systemFinalizeRequest) ([]string, error) {
	return nil, errors.New("--system is only supported on Linux with systemd")
}
