package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf16"
)

// AppContainerMode controls how a Windows node uses AppContainer isolation for
// sandboxed tool execution. The value is sourced from
// AGENT_MESH_WINDOWS_APPCONTAINER (auto|require|off).
type AppContainerMode string

const (
	// AppContainerAuto uses AppContainer when the host supports it. If profile or
	// token creation fails, high-risk tools fail closed; low-risk tools may use the
	// legacy Job Object runner only when AllowLowRiskFallback is explicitly set.
	AppContainerAuto AppContainerMode = "auto"
	// AppContainerRequire refuses to launch a tool without AppContainer isolation.
	AppContainerRequire AppContainerMode = "require"
	// AppContainerOff keeps the pre-#42 behavior: Job Object containment plus the
	// existing approval policy, with no AppContainer attempt.
	AppContainerOff AppContainerMode = "off"
)

// ParseAppContainerMode normalizes an operator-supplied mode. Empty input is
// "auto" so the zero value and a missing environment variable agree.
func ParseAppContainerMode(raw string) (AppContainerMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(AppContainerAuto):
		return AppContainerAuto, nil
	case string(AppContainerRequire):
		return AppContainerRequire, nil
	case string(AppContainerOff), "none", "disabled", "disable":
		return AppContainerOff, nil
	default:
		return "", fmt.Errorf("sandbox: invalid AppContainer mode %q (want auto, require or off)", raw)
	}
}

// LaunchPolicy is the per-invocation policy verdict handed to a platform Launcher.
// The zero value preserves legacy behavior on non-Windows hosts.
type LaunchPolicy struct {
	ToolName string
	Risk     ToolRisk
	// RiskSet distinguishes "low risk" from an unset zero value.
	RiskSet bool
	// Approved reports that a human explicitly approved this invocation.
	Approved bool
	// AppContainerMode is the configured Windows posture (auto|require|off).
	AppContainerMode AppContainerMode
	// AllowLowRiskFallback permits falling back to the legacy Job Object runner for
	// non-high-risk tools when AppContainer cannot be applied. Default false.
	AllowLowRiskFallback bool
	// Capabilities is the probed Windows security posture. On non-Windows hosts
	// Platform is false and the launcher ignores it.
	Capabilities WindowsCapabilities
}

// LaunchRequest bundles the sandbox config, command spec and policy verdict.
type LaunchRequest struct {
	Config Config
	Spec   CommandSpec
	Policy LaunchPolicy
}

// Launcher is the policy-aware process launch seam used by toolhost/local. Platform
// runners implement it in addition to Runner; Runner.Run remains the legacy entry
// point used by tests and by callers that do not need a policy verdict.
type Launcher interface {
	Launch(ctx context.Context, req LaunchRequest) (*Result, error)
}

// HostSecurity is the immutable, startup-probed platform posture shared by the
// runtime policy adapter and the local tool registry.
type HostSecurity struct {
	Capabilities         WindowsCapabilities
	AppContainerMode     AppContainerMode
	AllowLowRiskFallback bool
}

// ProbeHostSecurity snapshots the Windows isolation capabilities once at startup.
// On non-Windows hosts Capabilities.Platform is false.
func ProbeHostSecurity(mode AppContainerMode, allowLowRiskFallback bool) HostSecurity {
	if mode == "" {
		mode = AppContainerAuto
	}
	return HostSecurity{
		Capabilities:         PlatformWindowsCapabilities(),
		AppContainerMode:     mode,
		AllowLowRiskFallback: allowLowRiskFallback,
	}
}

// LaunchAction is the concrete launch path selected for a Windows invocation.
type LaunchAction string

const (
	// LaunchViaAppContainer starts the child under an AppContainer profile.
	LaunchViaAppContainer LaunchAction = "appcontainer"
	// LaunchViaLegacy starts the child with the legacy Job Object runner.
	LaunchViaLegacy LaunchAction = "legacy"
	// LaunchBlocked refuses to start the child (fail closed).
	LaunchBlocked LaunchAction = "blocked"
)

// WindowsLaunchPlan is the fail-closed launch verdict for one invocation.
type WindowsLaunchPlan struct {
	Action   LaunchAction
	Decision WindowsSecurityDecision
	Reason   string
}

// DecideWindowsLaunch maps probed capabilities, configuration mode and tool risk
// onto a launch path:
//   - off: legacy runner (explicit operator opt-out; high-risk still needs approval
//     through the normal policy decision).
//   - AppContainer available: AppContainer runner.
//   - AppContainer missing + require: blocked.
//   - AppContainer missing + high/critical risk: blocked (never silently downgraded).
//   - AppContainer missing + lower risk: legacy only when auto+fallback is enabled.
func DecideWindowsLaunch(caps WindowsCapabilities, mode AppContainerMode, risk ToolRisk, allowLowRiskFallback bool) WindowsLaunchPlan {
	if mode == "" {
		mode = AppContainerAuto
	}
	if mode == AppContainerOff {
		decision := EvaluateWindowsSecurityPolicy(WindowsCapabilities{
			Platform:     caps.Platform,
			JobObjects:   caps.JobObjects,
			AppContainer: false,
			WintunLoaded: caps.WintunLoaded,
			Elevated:     caps.Elevated,
			Warnings:     caps.Warnings,
		}, risk)
		decision.Reasons = append(decision.Reasons, "AppContainer disabled by configuration")
		if !decision.Allowed {
			return WindowsLaunchPlan{Action: LaunchBlocked, Decision: decision, Reason: "policy denies launch without Job Object containment"}
		}
		return WindowsLaunchPlan{Action: LaunchViaLegacy, Decision: decision, Reason: "AppContainer disabled by configuration"}
	}

	decision := EvaluateWindowsSecurityPolicy(caps, risk)
	if !decision.Allowed {
		return WindowsLaunchPlan{Action: LaunchBlocked, Decision: decision, Reason: "policy denies launch: " + strings.Join(decision.Reasons, "; ")}
	}
	if caps.AppContainer {
		return WindowsLaunchPlan{Action: LaunchViaAppContainer, Decision: decision, Reason: "AppContainer available"}
	}

	reason := "AppContainer unavailable"
	if mode == AppContainerRequire {
		reason = "AppContainer required by configuration but unavailable"
	}
	if risk >= ToolRiskHigh {
		reason = "high-risk tool cannot run without AppContainer"
	}
	if mode == AppContainerRequire || risk >= ToolRiskHigh {
		return WindowsLaunchPlan{Action: LaunchBlocked, Decision: decision, Reason: reason}
	}
	if allowLowRiskFallback {
		return WindowsLaunchPlan{Action: LaunchViaLegacy, Decision: decision, Reason: "explicit low-risk fallback to Job Object runner"}
	}
	return WindowsLaunchPlan{Action: LaunchBlocked, Decision: decision, Reason: "AppContainer unavailable and low-risk fallback is disabled"}
}

// ErrAppContainerUnavailable is returned when a launcher refuses to run a tool
// because AppContainer isolation could not be applied. Callers should treat it as
// an approval/deny signal, never as a reason to retry without isolation.
var ErrAppContainerUnavailable = errors.New("sandbox: AppContainer isolation unavailable")

// AppContainerUnavailableError carries the fail-closed reason without leaking
// command contents.
type AppContainerUnavailableError struct {
	ToolName string
	Mode     AppContainerMode
	Risk     ToolRisk
	Reason   string
	Cause    error
}

func (e *AppContainerUnavailableError) Error() string {
	if e == nil {
		return ErrAppContainerUnavailable.Error()
	}
	msg := "sandbox: AppContainer isolation unavailable"
	if e.ToolName != "" {
		msg += " for tool " + e.ToolName
	}
	if e.Reason != "" {
		msg += ": " + e.Reason
	}
	if e.Cause != nil {
		msg += ": " + e.Cause.Error()
	}
	return msg
}

func (e *AppContainerUnavailableError) Unwrap() error { return ErrAppContainerUnavailable }

// PreparedCommand is a platform-resolved executable invocation.
type PreparedCommand struct {
	// Executable is the absolute path passed to CreateProcess.
	Executable string
	// Args includes argv[0] (the executable) followed by the command arguments.
	Args []string
	Dir  string
	Env  []string
}

// CommandBuilder resolves a CommandSpec into the concrete executable invocation
// for the host. Isolation wrappers (bwrap/seatbelt/AppContainer) are applied by
// the platform Launcher, not by the builder.
type CommandBuilder interface {
	BuildCommand(cfg Config, spec CommandSpec) (PreparedCommand, error)
}

// DefaultCommandBuilder returns the baseline builder used by platform launchers.
func DefaultCommandBuilder() CommandBuilder { return baseCommandBuilder{} }

type baseCommandBuilder struct{}

func (baseCommandBuilder) BuildCommand(cfg Config, spec CommandSpec) (PreparedCommand, error) {
	if strings.TrimSpace(spec.Command) == "" {
		return PreparedCommand{}, errors.New("sandbox: Command is required")
	}
	dir, err := ResolveWorkDir(cfg, spec)
	if err != nil {
		return PreparedCommand{}, err
	}
	exe, err := exec.LookPath(spec.Command)
	if err != nil {
		return PreparedCommand{}, fmt.Errorf("sandbox: resolve executable %q: %w", spec.Command, err)
	}
	exe, err = filepath.Abs(exe)
	if err != nil {
		return PreparedCommand{}, fmt.Errorf("sandbox: absolute executable path: %w", err)
	}
	argv := make([]string, 0, len(spec.Args)+1)
	argv = append(argv, exe)
	argv = append(argv, spec.Args...)
	return PreparedCommand{
		Executable: exe,
		Args:       argv,
		Dir:        dir,
		Env:        BuildSanitizedEnv(cfg, spec),
	}, nil
}

// ResolveWorkDir mirrors the platform runners' working-directory rules.
func ResolveWorkDir(cfg Config, spec CommandSpec) (string, error) {
	if strings.TrimSpace(spec.Dir) == "" {
		return cfg.WorktreeDir, nil
	}
	if filepath.IsAbs(spec.Dir) {
		return filepath.Clean(spec.Dir), nil
	}
	if strings.TrimSpace(cfg.WorktreeDir) == "" {
		return filepath.Clean(spec.Dir), nil
	}
	return filepath.Join(cfg.WorktreeDir, spec.Dir), nil
}

// ToolArgumentStrings flattens a tool's JSON arguments into the string values used
// for conservative risk classification. Non-string scalars are ignored.
func ToolArgumentStrings(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil
	}
	var out []string
	var walk func(any)
	walk = func(v any) {
		switch value := v.(type) {
		case string:
			out = append(out, value)
		case []any:
			for _, item := range value {
				walk(item)
			}
		case map[string]any:
			keys := make([]string, 0, len(value))
			for k := range value {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				walk(value[k])
			}
		}
	}
	walk(decoded)
	return out
}

// BuildWindowsCommandLine renders an argv slice as a single Windows command line.
// The quoting mirrors syscall.EscapeArg (MS C runtime rules) so AppContainer
// children receive exactly the arguments the caller intended.
func BuildWindowsCommandLine(argv []string) string {
	parts := make([]string, 0, len(argv))
	for _, arg := range argv {
		parts = append(parts, escapeWindowsArg(arg))
	}
	return strings.Join(parts, " ")
}

func escapeWindowsArg(s string) string {
	if len(s) == 0 {
		return `""`
	}
	needsQuote := false
	needsBackslash := false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ', '\t':
			needsQuote = true
		case '"', '\\':
			needsBackslash = true
		}
	}
	if !needsQuote && !needsBackslash {
		return s
	}
	var b strings.Builder
	if needsQuote {
		b.WriteByte('"')
	}
	slashes := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '\\':
			slashes++
			b.WriteByte(c)
		case '"':
			for j := 0; j < slashes*2+1; j++ {
				b.WriteByte('\\')
			}
			b.WriteByte('"')
			slashes = 0
		default:
			slashes = 0
			b.WriteByte(c)
		}
	}
	if needsQuote {
		for j := 0; j < slashes*2; j++ {
			b.WriteByte('\\')
		}
		b.WriteByte('"')
	}
	return b.String()
}

// EncodeEnvironmentBlock renders KEY=VALUE entries as a CREATE_UNICODE_ENVIRONMENT
// block: each entry NUL-terminated and the block closed by an extra NUL.
func EncodeEnvironmentBlock(env []string) []uint16 {
	block := make([]uint16, 0, len(env)*8+1)
	for _, entry := range env {
		if entry == "" {
			continue
		}
		block = append(block, utf16.Encode([]rune(entry))...)
		block = append(block, 0)
	}
	block = append(block, 0)
	return block
}

// BuildAppContainerGrantArgs returns the full icacls argument vector granting an
// AppContainer SID access to a path tree. readOnly selects RX instead of M; /T
// makes the inheritable ACE apply to files that already exist.
func BuildAppContainerGrantArgs(path, sid string, readOnly bool) ([]string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("sandbox: resolve appcontainer path: %w", err)
	}
	if !isAppContainerSID(sid) {
		return nil, fmt.Errorf("sandbox: %q is not an AppContainer SID", sid)
	}
	permissions := "(OI)(CI)(M)"
	if readOnly {
		permissions = "(OI)(CI)(RX)"
	}
	return []string{abs, "/grant", "*" + strings.TrimSpace(sid) + ":" + permissions, "/T"}, nil
}

// isAppContainerSID reports whether sid is an AppContainer capability SID. The
// AppContainer SID namespace is S-1-15-2-<...>.
func isAppContainerSID(sid string) bool {
	return strings.HasPrefix(strings.ToUpper(strings.TrimSpace(sid)), "S-1-15-2-")
}
