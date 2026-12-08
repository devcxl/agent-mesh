package main

import (
	"log/slog"

	"github.com/devcxl/agent-mesh/internal/node/sandbox"
)

// logWindowsSecurityPosture surfaces the Windows isolation posture at startup. It
// is a no-op on hosts where Windows capabilities are not detectable (non-Windows
// platforms report Platform=false). AppContainer availability, the configured
// launch mode and downgrade reasons are logged so operators can see when a
// high-risk tool will require approval or fail closed (#42).
func logWindowsSecurityPosture(logger *slog.Logger, security sandbox.HostSecurity) {
	caps := security.Capabilities
	if !caps.Platform {
		return
	}
	logger.Info("windows sandbox posture",
		"appcontainer", caps.AppContainer,
		"job_objects", caps.JobObjects,
		"wintun", caps.WintunLoaded,
		"elevated", caps.Elevated,
		"mode", string(security.AppContainerMode),
		"low_risk_fallback", security.AllowLowRiskFallback,
	)
	for _, warning := range caps.Warnings {
		logger.Warn("windows sandbox posture", "warning", warning)
	}
	plan := sandbox.DecideWindowsLaunch(caps, security.AppContainerMode, sandbox.ToolRiskHigh, security.AllowLowRiskFallback)
	decision := plan.Decision
	for _, reason := range decision.Reasons {
		logger.Warn("windows high-risk tool policy", "reason", reason)
	}
	if plan.Action == sandbox.LaunchBlocked {
		logger.Warn("windows high-risk sandboxed tools will fail closed",
			"mode", string(security.AppContainerMode),
			"reason", plan.Reason,
		)
		return
	}
	if decision.RequireApproval {
		logger.Warn("windows high-risk tools require approval",
			"mode", string(decision.Mode),
			"reasons", decision.Reasons,
		)
	}
}
