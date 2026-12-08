package sandbox

import (
	"bytes"
	"context"
	"io"
	"sort"
	"sync"
	"time"
)

const DefaultMaxOutputBytes = 1024 * 1024 // 1 MiB raw capture limit

// Config defines OS-level zero-egress sandbox isolation parameters.
type Config struct {
	WorktreeDir    string
	TempDir        string
	Env            map[string]string
	ProxyURL       string
	AllowedDomains []string
	Timeout        time.Duration
	MaxOutputBytes int
}

// CommandSpec describes a command to run inside the sandbox.
type CommandSpec struct {
	Command string
	Args    []string
	Dir     string
	Env     map[string]string
	Stdin   io.Reader
}

// Result captures the sandboxed process execution output and termination state.
type Result struct {
	ExitCode int
	Stdout   []byte
	Stderr   []byte
	TimedOut bool
	Killed   bool
}

// Runner executes a CommandSpec under OS sandbox constraints.
type Runner interface {
	Run(ctx context.Context, cfg Config, spec CommandSpec) (*Result, error)
}

// DefaultRunner returns the platform-appropriate sandbox Runner. Platform runners
// also implement Launcher (see launch.go): Windows enforces the AppContainer /
// fail-closed policy there, while Linux/macOS keep bubblewrap / Seatbelt.
func DefaultRunner() Runner {
	return newPlatformRunner()
}

// BuildSanitizedEnv returns an explicit, minimal environment slice with host
// os.Environ() completely stripped. Only safe baseline variables, optional proxy
// coordinates, and explicit cfg.Env / spec.Env entries are included.
func BuildSanitizedEnv(cfg Config, spec CommandSpec) []string {
	merged := map[string]string{
		"PATH":   "/usr/local/bin:/usr/bin:/bin",
		"HOME":   "/tmp",
		"TMPDIR": "/tmp",
		"LANG":   "C.UTF-8",
		"LC_ALL": "C.UTF-8",
	}

	if cfg.ProxyURL != "" {
		merged["HTTP_PROXY"] = cfg.ProxyURL
		merged["HTTPS_PROXY"] = cfg.ProxyURL
		merged["http_proxy"] = cfg.ProxyURL
		merged["https_proxy"] = cfg.ProxyURL
	}

	for k, v := range cfg.Env {
		if k != "" {
			merged[k] = v
		}
	}
	for k, v := range spec.Env {
		if k != "" {
			merged[k] = v
		}
	}

	keys := make([]string, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+merged[k])
	}
	return out
}

type limitedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func newLimitedBuffer(maxBytes int) *limitedBuffer {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxOutputBytes
	}
	return &limitedBuffer{max: maxBytes}
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	rem := l.max - l.buf.Len()
	if rem > 0 {
		if len(p) <= rem {
			_, _ = l.buf.Write(p)
		} else {
			_, _ = l.buf.Write(p[:rem])
		}
	}
	return len(p), nil
}

func (l *limitedBuffer) Bytes() []byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]byte, l.buf.Len())
	copy(out, l.buf.Bytes())
	return out
}
