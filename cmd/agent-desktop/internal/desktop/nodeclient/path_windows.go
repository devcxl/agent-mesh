//go:build windows

package nodeclient

// DefaultSocketPath mirrors cmd/agent-node's Windows named pipe.
func DefaultSocketPath() string {
	return `\\.\pipe\agent-mesh-node`
}
