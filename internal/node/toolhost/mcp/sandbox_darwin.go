//go:build darwin

package mcp

import (
	"fmt"
	"os/exec"

	"github.com/devcxl/agent-mesh/internal/node/sandbox"
)

// buildSandboxCommand wraps a long-lived stdio MCP server in macOS Seatbelt.
//
// sandbox-exec applies the same deny-network / write-confinement profile used by
// the one-shot seatbelt runner; the difference is only that the MCP process stays
// alive for the session. Limits: macOS has no PID namespace, so Seatbelt cannot
// hide host processes. It does prevent network egress and writes outside the
// worktree/temp paths, which are the secrets-exfiltration vectors MCP servers
// could otherwise use. If sandbox-exec is unavailable the call fails closed unless
// the embedding process explicitly set HostConfig.AllowUnsandboxed.
func buildSandboxCommand(cfg ServerConfig, sbCfg sandbox.Config, spec sandbox.CommandSpec, allowUnsandboxed bool) (string, []string, error) {
	if spec.Command == "" {
		return "", nil, fmt.Errorf("mcp: server %q has no command", cfg.Name)
	}
	if cfg.DisableSandbox {
		if !allowUnsandboxed {
			return "", nil, fmt.Errorf("mcp: server %q requests DisableSandbox but unsandboxed stdio is not allowed", cfg.Name)
		}
		return spec.Command, spec.Args, nil
	}
	sandboxExec, err := exec.LookPath("sandbox-exec")
	if err != nil {
		if allowUnsandboxed {
			return spec.Command, spec.Args, nil
		}
		return "", nil, fmt.Errorf("mcp: server %q requires sandbox-exec for sandboxed stdio: %w", cfg.Name, err)
	}
	profile, err := sandbox.GenerateSeatbeltProfile(sbCfg)
	if err != nil {
		return "", nil, fmt.Errorf("mcp: build seatbelt profile for %q: %w", cfg.Name, err)
	}
	args := append([]string{"-p", profile, spec.Command}, spec.Args...)
	return sandboxExec, args, nil
}
