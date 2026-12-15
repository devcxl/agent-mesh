//go:build darwin

package main

import "os"

func doctorSandboxChecks(*Config) []doctorCheck {
	if info, err := os.Stat("/usr/bin/sandbox-exec"); err == nil && !info.IsDir() {
		return []doctorCheck{{Name: "sandbox_seatbelt", Status: "ok", Detail: "sandbox-exec available"}}
	}
	return []doctorCheck{{Name: "sandbox_seatbelt", Status: "warn", Detail: "sandbox-exec not found; Seatbelt sandbox unavailable"}}
}

func doctorSystemdChecks(string) []doctorCheck { return nil }
