//go:build !linux

package mcp

import (
	"fmt"

	"github.com/devcxl/agent-mesh/internal/node/sandbox"
)

// buildSandboxCommand on non-Linux hosts runs the server with a stripped
// environment. Long-lived MCP subprocesses cannot use the one-shot Seatbelt /
// restricted-token runners in internal/node/sandbox, so only the environment
// allowlist is enforced here.
func buildSandboxCommand(cfg ServerConfig, _ sandbox.Config, spec sandbox.CommandSpec, _ bool) (string, []string, error) {
	if spec.Command == "" {
		return "", nil, fmt.Errorf("mcp: server %q has no command", cfg.Name)
	}
	return spec.Command, spec.Args, nil
}
