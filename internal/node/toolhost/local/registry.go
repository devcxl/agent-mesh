package local

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/devcxl/agent-mesh/internal/node/policy"
	"github.com/devcxl/agent-mesh/internal/node/sandbox"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

const (
	// DefaultMaxOutputBytes is the 32 KiB inline output cap before truncation.
	DefaultMaxOutputBytes = 32 * 1024
)

var (
	ErrUnknownTool      = errors.New("unknown local tool")
	ErrPolicyDenied     = errors.New("tool execution denied by policy")
	ErrApprovalRequired = errors.New("tool execution requires human approval")
)

type approvedCtxKey struct{}
type idempotencyKeyCtxKey struct{}

// WithIdempotencyKey attaches a stable approved-execution idempotency key to
// the context for local tools that choose to honor it.
func WithIdempotencyKey(ctx context.Context, key string) context.Context {
	if strings.TrimSpace(key) == "" {
		return ctx
	}
	return context.WithValue(ctx, idempotencyKeyCtxKey{}, key)
}

// IdempotencyKeyFromContext returns the stable idempotency key, if any.
func IdempotencyKeyFromContext(ctx context.Context) string {
	key, _ := ctx.Value(idempotencyKeyCtxKey{}).(string)
	return key
}

// WithApproved marks ctx as explicitly approved for a RequireApproval tool call.
// Note that Deny decisions (e.g., os.Root symlink escape or deny_patterns) are never bypassed.
func WithApproved(ctx context.Context) context.Context {
	return context.WithValue(ctx, approvedCtxKey{}, true)
}

// IsApproved reports whether ctx carries explicit human approval.
func IsApproved(ctx context.Context) bool {
	v, _ := ctx.Value(approvedCtxKey{}).(bool)
	return v
}

// AttachmentFetcher resolves attachment payloads by ID from Hub/object storage.
type AttachmentFetcher interface {
	FetchAttachment(ctx context.Context, attachmentID string) (data []byte, contentType string, err error)
}

// ExecEnv provides sandbox, path confinement, policy, and redaction dependencies to local tools.
type ExecEnv struct {
	WorktreeDir       string
	Root              *policy.RootConfiner
	Policy            *policy.Engine
	Sandbox           sandbox.Runner
	SandboxConfig     sandbox.Config
	Redactor          *protocol.Redactor
	AttachmentFetcher AttachmentFetcher
	MaxOutputBytes    int
	// WindowsSecurity is the startup-probed Windows isolation posture. On
	// non-Windows hosts Capabilities.Platform is false and it is inert.
	WindowsSecurity sandbox.HostSecurity
}

// ToolResult holds the redacted, bounded output returned to the runtime/LLM context.
type ToolResult struct {
	Content    string                      `json:"content"`
	FullOutput string                      `json:"-"`
	Truncated  bool                        `json:"truncated"`
	Redactions []protocol.RedactionFinding `json:"redactions,omitempty"`
	Metadata   map[string]any              `json:"metadata,omitempty"`
}

// Tool defines a local coding tool executable on agent-node.
type Tool interface {
	Name() string
	Description() string
	InputSchema() json.RawMessage
	Execute(ctx context.Context, env ExecEnv, rawArgs json.RawMessage) (*ToolResult, error)
}

// Registry manages the 7 built-in local coding tools behind policy + sandbox + redaction.
type Registry struct {
	env       ExecEnv
	ownedRoot *policy.RootConfiner
	tools     map[string]Tool
}

// NewRegistry constructs a Registry containing all 7 local tools.
func NewRegistry(env ExecEnv) (*Registry, error) {
	var ownedRoot *policy.RootConfiner
	if env.Root == nil && env.WorktreeDir != "" {
		r, err := policy.OpenRoot(env.WorktreeDir)
		if err != nil {
			return nil, fmt.Errorf("open root confiner: %w", err)
		}
		env.Root = r
		ownedRoot = r
	}
	if env.WorktreeDir == "" && env.Root != nil {
		env.WorktreeDir = env.Root.RootDir()
	}
	if env.Policy == nil {
		env.Policy = policy.NewEngine(env.Root, policy.PolicyRuleBased, nil)
	}
	if env.Sandbox == nil {
		env.Sandbox = sandbox.DefaultRunner()
	}
	if env.SandboxConfig.WorktreeDir == "" {
		env.SandboxConfig.WorktreeDir = env.WorktreeDir
	}
	if env.Redactor == nil {
		env.Redactor = protocol.DefaultRedactor
	}
	if env.MaxOutputBytes <= 0 {
		env.MaxOutputBytes = DefaultMaxOutputBytes
	}

	reg := &Registry{
		env:       env,
		ownedRoot: ownedRoot,
		tools:     make(map[string]Tool, 7),
	}
	for _, t := range builtinTools() {
		reg.tools[t.Name()] = t
	}
	return reg, nil
}

// builtinTools is the single definition of the local tool set.
func builtinTools() []Tool {
	return []Tool{
		&readFileTool{},
		&editFileTool{},
		&writeFileTool{},
		&globTool{},
		&grepTool{},
		&bashTool{},
		&fetchAttachmentTool{},
	}
}

// BuiltinToolNames returns the advertised builtin tool names. A resident daemon
// reports them to the Hub at startup before it knows which worktree it will
// execute in, so it must not open a worktree just to enumerate local tools.
func BuiltinToolNames() []string {
	tools := builtinTools()
	names := make([]string, 0, len(tools))
	for _, t := range tools {
		names = append(names, t.Name())
	}
	return names
}

// Close releases resources owned by the Registry (such as an internally opened
// os.Root) and disposes platform sandbox state. On Windows this revokes the
// AppContainer NTFS grants and deletes the per-worktree profiles.
func (r *Registry) Close() error {
	var errs []error
	if r != nil && r.ownedRoot != nil {
		errs = append(errs, r.ownedRoot.Close())
	}
	errs = append(errs, sandbox.CleanupPlatformSandbox())
	return errors.Join(errs...)
}

// Get returns a registered Tool by name.
func (r *Registry) Get(name string) (Tool, bool) {
	t, ok := r.tools[name]
	return t, ok
}

// List returns all registered local tools sorted by name.
func (r *Registry) List() []Tool {
	names := make([]string, 0, len(r.tools))
	for n := range r.tools {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]Tool, 0, len(names))
	for _, n := range names {
		out = append(out, r.tools[n])
	}
	return out
}

// Execute enforces policy evaluation (AST + os.Root confinement) before invoking the tool.
func (r *Registry) Execute(ctx context.Context, name string, rawArgs json.RawMessage) (*ToolResult, error) {
	tool, ok := r.tools[name]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrUnknownTool, name)
	}

	dec := r.env.Policy.Evaluate(name, rawArgs)
	switch dec.Kind {
	case policy.DecisionDeny:
		return nil, fmt.Errorf("%w (%s): %s", ErrPolicyDenied, dec.Rule, dec.Reason)
	case policy.DecisionRequireApproval:
		if !IsApproved(ctx) {
			return nil, fmt.Errorf("%w (%s): %s", ErrApprovalRequired, dec.Rule, dec.Reason)
		}
	case policy.DecisionAllow:
	default:
		return nil, fmt.Errorf("%w: unexpected decision %q", ErrPolicyDenied, dec.Kind)
	}

	if err := r.checkWindowsLaunchPolicy(ctx, name, rawArgs); err != nil {
		return nil, err
	}
	return tool.Execute(ctx, r.env, rawArgs)
}

// checkWindowsLaunchPolicy enforces the fail-closed Windows posture for tools that
// run through the sandbox launcher. On non-Windows hosts the probe platform flag is
// false and this is a no-op. High-risk tools must not silently downgrade when
// AppContainer cannot be applied (#42). A blocked launch is denied immediately:
// no approval prompt is surfaced for an operation that can never run.
func (r *Registry) checkWindowsLaunchPolicy(ctx context.Context, name string, rawArgs json.RawMessage) error {
	security := r.env.WindowsSecurity
	if !security.Capabilities.Platform || !usesSandboxLauncher(name) {
		return nil
	}
	risk := sandbox.ClassifyWindowsToolRisk(name, sandbox.ToolArgumentStrings(rawArgs))
	plan := sandbox.DecideWindowsLaunch(security.Capabilities, security.AppContainerMode, risk, security.AllowLowRiskFallback)
	if plan.Action != sandbox.LaunchBlocked {
		return nil
	}
	return fmt.Errorf("%w (windows-appcontainer): %s", ErrPolicyDenied, plan.Reason)
}

// usesSandboxLauncher reports whether a tool executes through sandbox.Launcher.
func usesSandboxLauncher(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "bash", "shell", "pwsh", "powershell", "cmd", "exec":
		return true
	default:
		return false
	}
}

// FinalizeOutput redacts secrets with protocol.Redactor and truncates Content to maxBytes (default 32KB).
func FinalizeOutput(raw string, redactor *protocol.Redactor, maxBytes int) *ToolResult {
	if redactor == nil {
		redactor = protocol.DefaultRedactor
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxOutputBytes
	}

	redacted, findings := redactor.RedactText(raw)
	res := &ToolResult{
		FullOutput: redacted,
		Redactions: findings,
	}

	if len(redacted) <= maxBytes {
		res.Content = redacted
		res.Truncated = false
		return res
	}

	const suffix = "\n...[truncated: output exceeded 32KB]"
	res.Truncated = true
	if maxBytes <= len(suffix) {
		res.Content = truncateUTF8(redacted, maxBytes)
		return res
	}

	cut := truncateUTF8(redacted, maxBytes-len(suffix))
	res.Content = cut + suffix
	return res
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 0 {
		return ""
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
