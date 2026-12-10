//go:build windows

package mcp

import (
	"fmt"

	"github.com/devcxl/agent-mesh/internal/node/sandbox"
)

// buildSandboxCommand on Windows fails closed for stdio MCP servers.
//
// internal/node/sandbox has an AppContainer launcher, but it is built around
// one-shot command execution (runAppContainer waits for and tears down the
// process). An MCP server must stay alive for the whole session, so wiring that
// launcher here would need a long-lived AppContainer + Job Object handle that does
// not exist yet. Until it does, the host refuses to run a stdio server bare.
//
// Limit/risk: HostConfig.AllowUnsandboxed is the only way to run a stdio MCP
// server on Windows, and it runs with the node user's full token. Operators who
// enable it must treat MCP servers as trusted binaries.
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
	return "", nil, fmt.Errorf("mcp: server %q: no long-lived Windows sandbox is available for stdio MCP (set HostConfig.AllowUnsandboxed to explicitly opt in)", cfg.Name)
}
