//go:build linux

package nodeclient

import (
	"fmt"
	"os"
	"path/filepath"
)

// DefaultSocketPath mirrors cmd/agent-node's Linux default so the desktop app
// finds the same service without configuration.
func DefaultSocketPath() string {
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		return filepath.Join(dir, "agent-node.sock")
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("agent-node-%d.sock", os.Getuid()))
}
