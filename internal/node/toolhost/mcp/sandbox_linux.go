//go:build linux

package mcp

import (
	"errors"
	"fmt"
	"os/exec"

	"github.com/devcxl/agent-mesh/internal/node/sandbox"
)

// buildSandboxCommand wraps a stdio MCP server in a per-worktree bubblewrap
// sandbox with a stripped environment and zero egress. If bwrap is unavailable
// the call fails closed unless unsandboxed execution was explicitly allowed.
func buildSandboxCommand(cfg ServerConfig, sbCfg sandbox.Config, spec sandbox.CommandSpec, allowUnsandboxed bool) (string, []string, error) {
	if cfg.DisableSandbox {
		if !allowUnsandboxed {
			return "", nil, fmt.Errorf("mcp: server %q requests DisableSandbox but unsandboxed stdio is not allowed", cfg.Name)
		}
		return spec.Command, spec.Args, nil
	}
	bwrapPath, err := exec.LookPath("bwrap")
	if err != nil {
		if allowUnsandboxed {
			return spec.Command, spec.Args, nil
		}
		return "", nil, fmt.Errorf("mcp: server %q requires bwrap for sandboxed stdio: %w", cfg.Name, err)
	}
	args, err := sandbox.BuildBwrapArgs(sbCfg, spec)
	if err != nil {
		return "", nil, fmt.Errorf("mcp: build sandbox for %q: %w", cfg.Name, err)
	}
	if len(args) == 0 {
		return "", nil, errors.New("mcp: empty sandbox args")
	}
	return bwrapPath, args, nil
}
