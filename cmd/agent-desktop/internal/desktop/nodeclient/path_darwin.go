//go:build darwin

package nodeclient

import (
	"fmt"
	"os"
	"path/filepath"
)

// DefaultSocketPath mirrors cmd/agent-node's macOS default.
func DefaultSocketPath() string {
	if dir, err := os.UserCacheDir(); err == nil && dir != "" {
		return filepath.Join(dir, "agent-node", "agent-node.sock")
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("agent-node-%d.sock", os.Getuid()))
}
