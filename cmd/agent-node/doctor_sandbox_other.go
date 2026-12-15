//go:build !linux && !darwin && !windows

package main

func doctorSandboxChecks(*Config) []doctorCheck {
	return []doctorCheck{{Name: "sandbox", Status: "warn", Detail: "platform sandbox posture is not probed on this OS"}}
}

func doctorSystemdChecks(string) []doctorCheck { return nil }
