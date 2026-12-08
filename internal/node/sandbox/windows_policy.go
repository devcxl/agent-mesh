package sandbox

import "strings"

// WindowsSandboxMode describes the isolation primitive selected for a Windows node.
type WindowsSandboxMode string

const (
	// WindowsSandboxNone means neither Job Objects nor AppContainer are available.
	WindowsSandboxNone WindowsSandboxMode = "none"
	// WindowsSandboxJobObject is process-tree containment via a kill-on-close Job Object.
	WindowsSandboxJobObject WindowsSandboxMode = "job_object"
	// WindowsSandboxAppContainer adds a low-integrity AppContainer profile with a restricted token.
	WindowsSandboxAppContainer WindowsSandboxMode = "appcontainer"
)

// ToolRisk classifies how much damage a tool can do outside the sandbox boundary.
type ToolRisk int

const (
	ToolRiskLow ToolRisk = iota
	ToolRiskMedium
	ToolRiskHigh
	ToolRiskCritical
)

// String renders the risk level for logs and policy reasons.
func (r ToolRisk) String() string {
	switch r {
	case ToolRiskLow:
		return "low"
	case ToolRiskMedium:
		return "medium"
	case ToolRiskHigh:
		return "high"
	case ToolRiskCritical:
		return "critical"
	default:
		return "unknown"
	}
}

// WindowsCapabilities is the probed Windows security posture of the node host.
type WindowsCapabilities struct {
	// Platform reports that the node is running on a Windows host. It is false on
	// Linux/macOS so cross-platform policy callers can stay inert.
	Platform bool
	// JobObjects reports that CreateJobObject/AssignProcessToJobObject work.
	JobObjects bool
	// AppContainer reports that CreateAppContainerProfile + ACL grants are usable.
	AppContainer bool
	// WintunLoaded reports that the Wintun driver is present for the WireGuard dataplane.
	WintunLoaded bool
	// Elevated reports that the node runs with Administrator privileges.
	Elevated bool
	// Warnings are human-readable posture problems discovered while probing.
	Warnings []string
}

// WindowsSecurityDecision is the fail-closed verdict for a single tool invocation.
type WindowsSecurityDecision struct {
	Mode            WindowsSandboxMode
	Allowed         bool
	RequireApproval bool
	Risk            ToolRisk
	Warnings        []string
	Reasons         []string
}

// EvaluateWindowsSecurityPolicy maps probed capabilities and a tool risk level onto an
// enforceable decision:
//   - AppContainer unavailable + high/critical risk  => require human approval.
//   - Job Objects unavailable + high/critical risk    => deny (no reliable tree kill).
//   - Unelevated execution or missing Wintun          => warning only (the 443/TCP WSS
//     fallback keeps the control plane reachable without Wintun).
func EvaluateWindowsSecurityPolicy(caps WindowsCapabilities, risk ToolRisk) WindowsSecurityDecision {
	decision := WindowsSecurityDecision{
		Risk:     risk,
		Allowed:  true,
		Warnings: append([]string(nil), caps.Warnings...),
	}
	switch {
	case caps.AppContainer:
		decision.Mode = WindowsSandboxAppContainer
	case caps.JobObjects:
		decision.Mode = WindowsSandboxJobObject
	default:
		decision.Mode = WindowsSandboxNone
	}

	if !caps.JobObjects {
		decision.Warnings = append(decision.Warnings, "Windows Job Objects unavailable: process-tree termination falls back to taskkill /T /F")
		if risk >= ToolRiskHigh {
			decision.Allowed = false
			decision.RequireApproval = true
			decision.Reasons = append(decision.Reasons, "high-risk tool denied without Job Object containment")
		}
	}
	if !caps.AppContainer {
		decision.Warnings = append(decision.Warnings, "AppContainer unavailable: running with Job Object containment only")
		if risk >= ToolRiskHigh {
			decision.RequireApproval = true
			decision.Reasons = append(decision.Reasons, "AppContainer unavailable for high-risk tool")
		}
	}
	if risk >= ToolRiskCritical {
		decision.RequireApproval = true
		decision.Reasons = append(decision.Reasons, "critical-risk tool always requires approval")
	}
	if !caps.Elevated {
		decision.Warnings = append(decision.Warnings, "agent-node is not elevated: AppContainer profile creation may fail")
	}
	if !caps.WintunLoaded {
		decision.Warnings = append(decision.Warnings, "Wintun driver not detected: WireGuard dataplane unavailable, use the 443/TCP WSS control-plane fallback")
	}
	return decision
}

// ClassifyWindowsToolRisk assigns a conservative risk level from the tool name and arguments.
// Unknown tools are treated as medium risk so they cannot silently bypass approval.
func ClassifyWindowsToolRisk(toolName string, args []string) ToolRisk {
	name := strings.ToLower(strings.TrimSpace(toolName))
	switch {
	case name == "bash" || name == "shell" || name == "pwsh" || name == "powershell" || name == "cmd" || name == "exec":
		return ToolRiskHigh
	case name == "write_file" || name == "edit_file" || name == "delete_file" || name == "rm" || name == "mv":
		for _, arg := range args {
			lower := strings.ToLower(arg)
			if strings.Contains(lower, "system32") || strings.Contains(lower, "windows\\") || strings.Contains(lower, "..\\") {
				return ToolRiskCritical
			}
		}
		return ToolRiskMedium
	case name == "fetch_attachment" || name == "fetch" || strings.HasPrefix(name, "mcp__"):
		return ToolRiskMedium
	case name == "read_file" || name == "glob" || name == "grep" || name == "list_dir":
		return ToolRiskLow
	default:
		return ToolRiskMedium
	}
}

// EvaluateWindowsToolPolicy is the convenience composition used by the node runtime: classify
// the tool, then evaluate the probed posture.
func EvaluateWindowsToolPolicy(caps WindowsCapabilities, toolName string, args []string) WindowsSecurityDecision {
	return EvaluateWindowsSecurityPolicy(caps, ClassifyWindowsToolRisk(toolName, args))
}

// EvaluateWindowsLaunchPolicy is the configuration-aware variant used by the launch
// path. AppContainerOff treats AppContainer as unavailable (explicit opt-out), and
// AppContainerRequire marks the decision as approval-required when the primitive is
// missing so the caller fails closed instead of silently downgrading.
func EvaluateWindowsLaunchPolicy(caps WindowsCapabilities, mode AppContainerMode, risk ToolRisk) WindowsSecurityDecision {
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
		return decision
	}
	decision := EvaluateWindowsSecurityPolicy(caps, risk)
	if mode == AppContainerRequire && !caps.AppContainer {
		decision.RequireApproval = true
		decision.Reasons = append(decision.Reasons, "AppContainer required by configuration but unavailable")
	}
	return decision
}

// PlatformWindowsCapabilities probes the host. On non-Windows builds it reports zero
// capabilities so callers can stay platform-agnostic.
func PlatformWindowsCapabilities() WindowsCapabilities {
	return platformWindowsCapabilities()
}
