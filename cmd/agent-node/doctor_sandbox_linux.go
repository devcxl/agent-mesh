//go:build linux

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

func doctorSandboxChecks(*Config) []doctorCheck {
	var checks []doctorCheck
	bwrapPath, bwrapErr := exec.LookPath("bwrap")
	if bwrapErr != nil {
		checks = append(checks, doctorCheck{Name: "sandbox_bwrap", Status: "warn", Detail: "bwrap not found; sandboxed shell execution will be unavailable (install bubblewrap)"})
	} else {
		checks = append(checks, doctorCheck{Name: "sandbox_bwrap", Status: "ok", Detail: "bwrap available at " + bwrapPath})
	}
	usernsOK := true
	detail := "unprivileged user namespaces enabled"
	if data, err := os.ReadFile("/proc/sys/kernel/unprivileged_userns_clone"); err == nil {
		if strings.TrimSpace(string(data)) == "0" {
			usernsOK = false
			detail = "kernel.unprivileged_userns_clone=0; bwrap sandbox may be unavailable"
		}
	} else if data, err := os.ReadFile("/proc/sys/user/max_user_namespaces"); err == nil {
		if n, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && n <= 0 {
			usernsOK = false
			detail = "user.max_user_namespaces=0; bwrap sandbox may be unavailable"
		}
	}
	if usernsOK {
		checks = append(checks, doctorCheck{Name: "sandbox_userns", Status: "ok", Detail: detail})
	} else {
		checks = append(checks, doctorCheck{Name: "sandbox_userns", Status: "warn", Detail: detail})
	}
	return checks
}

func doctorSystemdChecks(configPath string) []doctorCheck {
	clean := filepath.Clean(configPath)
	if clean != "/etc/agent-node/node.json" && !strings.HasPrefix(clean, "/etc/agent-node/") {
		return nil
	}
	systemctl, err := exec.LookPath("systemctl")
	if err != nil {
		return []doctorCheck{{Name: "systemd_service", Status: "warn", Detail: "systemctl not found; cannot verify agent-node.service"}}
	}
	var checks []doctorCheck
	if err := exec.Command(systemctl, "is-active", "--quiet", "agent-node.service").Run(); err != nil {
		checks = append(checks, doctorCheck{Name: "systemd_service", Status: "fail", Detail: "agent-node.service is not active; start it with: sudo systemctl start agent-node"})
	} else {
		checks = append(checks, doctorCheck{Name: "systemd_service", Status: "ok", Detail: "agent-node.service is active"})
	}
	if err := exec.Command(systemctl, "is-enabled", "--quiet", "agent-node.service").Run(); err != nil {
		checks = append(checks, doctorCheck{Name: "systemd_enabled", Status: "warn", Detail: fmt.Sprintf("agent-node.service is not enabled (sudo systemctl enable agent-node)")})
	} else {
		checks = append(checks, doctorCheck{Name: "systemd_enabled", Status: "ok", Detail: "agent-node.service is enabled"})
	}
	return checks
}
