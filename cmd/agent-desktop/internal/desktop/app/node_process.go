package app

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"time"
)

// NodeProcess is a supervised agent-node child process.
type NodeProcess interface {
	Pid() int
	// Wait blocks until the process exits. It returns nil for a clean exit and
	// a non-nil error (including a non-zero exit code) otherwise.
	Wait() error
	// Stop asks the process to shut down; implementations may kill it when a
	// graceful signal is unsupported.
	Stop() error
}

// NodeRunner starts agent-node. Production uses NewExecNodeRunner; tests inject
// a fake so no process is ever spawned.
type NodeRunner interface {
	Start(ctx context.Context, path string, args, env []string) (NodeProcess, error)
}

// NodeLaunchConfig configures optional autostart/restart of the local
// agent-node. Autostart is disabled unless Enabled is set explicitly (see
// AGENT_MESH_NODE_AUTOSTART); Path is only ever executed when Enabled is true.
type NodeLaunchConfig struct {
	Enabled bool
	// Path is the agent-node binary. main validates it is an absolute path.
	Path string
	Args []string
	// Env is appended to the desktop process environment for the child.
	Env []string
	// BackoffMin/BackoffMax bound the exponential restart delay (1s → 30s by
	// default). MaxAttempts caps consecutive failed starts before giving up.
	BackoffMin  time.Duration
	BackoffMax  time.Duration
	MaxAttempts int
	// StartupGrace is how long a freshly started child may report a missing
	// local token before it is treated as an auth failure instead of startup.
	StartupGrace time.Duration
}

func (c NodeLaunchConfig) normalized() NodeLaunchConfig {
	if c.BackoffMin <= 0 {
		c.BackoffMin = time.Second
	}
	if c.BackoffMax < c.BackoffMin {
		c.BackoffMax = 30 * time.Second
	}
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = 5
	}
	if c.StartupGrace <= 0 {
		c.StartupGrace = 30 * time.Second
	}
	return c
}

// backoff returns the delay before the given retry attempt (1-based):
// BackoffMin, 2*BackoffMin, 4*BackoffMin, … capped at BackoffMax.
func (c NodeLaunchConfig) backoff(attempt int) time.Duration {
	delay := c.BackoffMin
	if attempt < 1 {
		attempt = 1
	}
	for i := 1; i < attempt; i++ {
		if delay >= c.BackoffMax {
			break
		}
		delay *= 2
	}
	if delay > c.BackoffMax {
		delay = c.BackoffMax
	}
	return delay
}

// execNodeRunner starts agent-node with exec.Command (never a shell).
type execNodeRunner struct{}

// NewExecNodeRunner returns the production runner used by agent-desktop.
func NewExecNodeRunner() NodeRunner { return execNodeRunner{} }

func (execNodeRunner) Start(_ context.Context, path string, args, env []string) (NodeProcess, error) {
	cmd := exec.Command(path, args...)
	cmd.Env = append(os.Environ(), env...)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &execProcess{cmd: cmd}, nil
}

type execProcess struct {
	cmd *exec.Cmd
}

func (p *execProcess) Pid() int {
	if p.cmd.Process == nil {
		return 0
	}
	return p.cmd.Process.Pid
}

// Wait normalizes a zero exit status to nil so the supervisor can tell a clean
// exit (never restarted) from a crash.
func (p *execProcess) Wait() error {
	err := p.cmd.Wait()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 0 {
		return nil
	}
	return err
}

// Stop asks agent-node to exit via SIGINT, falling back to Kill where the
// platform cannot deliver an interrupt (Windows).
func (p *execProcess) Stop() error {
	if p.cmd.Process == nil {
		return nil
	}
	if err := p.cmd.Process.Signal(os.Interrupt); err != nil {
		return p.cmd.Process.Kill()
	}
	return nil
}
