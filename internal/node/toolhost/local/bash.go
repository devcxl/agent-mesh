package local

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/devcxl/agent-mesh/internal/node/sandbox"
)

type bashTool struct{}

func (t *bashTool) Name() string { return "bash" }
func (t *bashTool) Description() string {
	return "Execute a shell command inside the OS zero-egress sandbox."
}
func (t *bashTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"command":{"type":"string"},"timeout_seconds":{"type":"integer","minimum":1,"maximum":600}},"required":["command"]}`)
}

func (t *bashTool) Execute(ctx context.Context, env ExecEnv, rawArgs json.RawMessage) (*ToolResult, error) {
	if env.Sandbox == nil {
		return nil, errors.New("sandbox runner is required")
	}
	var args struct {
		Command        string `json:"command"`
		TimeoutSeconds int    `json:"timeout_seconds"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, fmt.Errorf("decode bash args: %w", err)
	}
	if strings.TrimSpace(args.Command) == "" {
		return nil, errors.New("command is required")
	}

	cfg := env.SandboxConfig
	if cfg.WorktreeDir == "" {
		cfg.WorktreeDir = env.WorktreeDir
	}
	if args.TimeoutSeconds > 0 {
		cfg.Timeout = time.Duration(args.TimeoutSeconds) * time.Second
	}

	runRes, err := env.Sandbox.Run(ctx, cfg, sandbox.CommandSpec{
		Command: "sh",
		Args:    []string{"-c", args.Command},
	})
	if err != nil {
		return nil, err
	}

	var combined strings.Builder
	if len(runRes.Stdout) > 0 {
		combined.Write(runRes.Stdout)
	}
	if len(runRes.Stderr) > 0 {
		if combined.Len() > 0 && !strings.HasSuffix(combined.String(), "\n") {
			combined.WriteByte('\n')
		}
		combined.Write(runRes.Stderr)
	}
	if runRes.ExitCode != 0 {
		if combined.Len() > 0 && !strings.HasSuffix(combined.String(), "\n") {
			combined.WriteByte('\n')
		}
		fmt.Fprintf(&combined, "[exit_code=%d]", runRes.ExitCode)
	}

	res := FinalizeOutput(combined.String(), env.Redactor, env.MaxOutputBytes)
	res.Metadata = map[string]any{
		"exit_code": runRes.ExitCode,
		"timed_out": runRes.TimedOut,
		"killed":    runRes.Killed,
	}
	return res, nil
}
