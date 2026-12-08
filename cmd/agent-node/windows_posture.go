package main

import (
	"log/slog"

	"github.com/devcxl/agent-mesh/internal/node/sandbox"
)

// logWindowsSecurityPosture surfaces Windows isolation degradation at startup. It is a no-op on
// hosts where no Windows capabilities are detectable (non-Windows platforms report zero caps).
// sandbox.EvaluateWindowsSecurityPolicy returns RequireApproval=true for high-risk tools when
// AppContainer is unavailable; the toolhost/runtime approval gate consumes that decision, and
// this startup log makes the degraded posture explicit to operators.
func logWindowsSecurityPosture(logger *slog.Logger) {
	caps := sandbox.PlatformWindowsCapabilities()
	if !caps.JobObjects && !caps.AppContainer && len(caps.Warnings) == 0 {
		return
	}
	decision := sandbox.EvaluateWindowsSecurityPolicy(caps, sandbox.ToolRiskHigh)
	for _, warning := range decision.Warnings {
		logger.Warn("windows sandbox posture", "warning", warning)
	}
	if decision.RequireApproval {
		logger.Warn("windows high-risk tools require approval",
			"mode", string(decision.Mode),
			"reasons", decision.Reasons,
		)
	}
}
