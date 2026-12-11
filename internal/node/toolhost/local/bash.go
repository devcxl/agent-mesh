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

const (
	// defaultBashTimeout bounds a shell command when the caller omits a timeout.
	defaultBashTimeout = 120 * time.Second
	// maxBashTimeout caps caller-supplied timeouts so a child process can never
	// outlive the execution deadline indefinitely.
	maxBashTimeout = 600 * time.Second
)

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
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultBashTimeout
	}
	if args.TimeoutSeconds > 0 {
		timeout = time.Duration(args.TimeoutSeconds) * time.Second
	}
	if timeout > maxBashTimeout {
		timeout = maxBashTimeout
	}
	cfg.Timeout = timeout

	shell, shellArgs := shellInvocation(args.Command)
	spec := sandbox.CommandSpec{
		Command: shell,
		Args:    shellArgs,
	}
	policy := sandbox.LaunchPolicy{
		ToolName:             t.Name(),
		Risk:                 sandbox.ClassifyWindowsToolRisk(t.Name(), []string{args.Command}),
		RiskSet:              true,
		Approved:             IsApproved(ctx),
		AppContainerMode:     env.WindowsSecurity.AppContainerMode,
		AllowLowRiskFallback: env.WindowsSecurity.AllowLowRiskFallback,
		Capabilities:         env.WindowsSecurity.Capabilities,
	}
	var runRes *sandbox.Result
	var err error
	if launcher, ok := env.Sandbox.(sandbox.Launcher); ok {
		runRes, err = launcher.Launch(ctx, sandbox.LaunchRequest{Config: cfg, Spec: spec, Policy: policy})
	} else {
		// Test doubles and embedders that only implement sandbox.Runner keep the
		// legacy path; Unix platform runners also implement Launcher.
		runRes, err = env.Sandbox.Run(ctx, cfg, spec)
	}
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
