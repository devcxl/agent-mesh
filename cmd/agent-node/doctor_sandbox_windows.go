//go:build windows

package main

import (
	"github.com/devcxl/agent-mesh/internal/node/sandbox"
)

func doctorSandboxChecks(cfg *Config) []doctorCheck {
	security := sandbox.ProbeHostSecurity(cfg.WindowsAppContainer, cfg.WindowsAppContainerFallback)
	caps := security.Capabilities
	checks := make([]doctorCheck, 0, 3)
	if !caps.JobObjects {
		if caps.AppContainer {
			checks = append(checks, doctorCheck{Name: "windows_job_objects", Status: "warn", Detail: "Windows Job Object probe unavailable; AppContainer remains available but process-tree containment may be degraded"})
		} else {
			checks = append(checks, doctorCheck{Name: "windows_job_objects", Status: "fail", Detail: "Windows Job Objects and AppContainer are both unavailable"})
		}
	} else {
		checks = append(checks, doctorCheck{Name: "windows_job_objects", Status: "ok", Detail: "Job Object containment available"})
	}
	if caps.AppContainer {
		checks = append(checks, doctorCheck{Name: "windows_appcontainer", Status: "ok", Detail: "AppContainer sandbox available"})
	} else if security.AppContainerMode == sandbox.AppContainerRequire {
		checks = append(checks, doctorCheck{Name: "windows_appcontainer", Status: "fail", Detail: "AppContainer required by configuration but unavailable"})
	} else {
		checks = append(checks, doctorCheck{Name: "windows_appcontainer", Status: "warn", Detail: "AppContainer unavailable; high-risk tools fail closed / require approval"})
	}
	if !caps.WintunLoaded {
		checks = append(checks, doctorCheck{Name: "windows_wintun", Status: "warn", Detail: "Wintun driver not detected; use 443/TCP WSS fallback or install Wintun"})
	}
	return checks
}

func doctorSystemdChecks(string) []doctorCheck { return nil }
