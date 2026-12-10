//go:build !linux && !darwin && !windows

package mcp

import (
	"fmt"

	"github.com/devcxl/agent-mesh/internal/node/sandbox"
)

// buildSandboxCommand fails closed on platforms without a supported long-lived
// sandbox. stdio MCP servers must not silently run with the node's full token.
func buildSandboxCommand(cfg ServerConfig, _ sandbox.Config, spec sandbox.CommandSpec, allowUnsandboxed bool) (string, []string, error) {
	if spec.Command == "" {
		return "", nil, fmt.Errorf("mcp: server %q has no command", cfg.Name)
	}
	if cfg.DisableSandbox && !allowUnsandboxed {
		return "", nil, fmt.Errorf("mcp: server %q requests DisableSandbox but unsandboxed stdio is not allowed", cfg.Name)
	}
	if allowUnsandboxed {
		return spec.Command, spec.Args, nil
	}
	return "", nil, fmt.Errorf("mcp: server %q: stdio MCP requires an OS sandbox that is unavailable on this platform (set HostConfig.AllowUnsandboxed to explicitly opt in)", cfg.Name)
}
