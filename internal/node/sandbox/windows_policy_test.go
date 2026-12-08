package sandbox

import (
	"reflect"
	"strings"
	"testing"
)

func TestEvaluateWindowsSecurityPolicyAppContainerAvailable(t *testing.T) {
	caps := WindowsCapabilities{JobObjects: true, AppContainer: true, WintunLoaded: true, Elevated: true}
	for _, risk := range []ToolRisk{ToolRiskLow, ToolRiskMedium, ToolRiskHigh} {
		decision := EvaluateWindowsSecurityPolicy(caps, risk)
		if decision.Mode != WindowsSandboxAppContainer {
			t.Fatalf("risk %s: expected appcontainer mode, got %s", risk, decision.Mode)
		}
		if !decision.Allowed || decision.RequireApproval {
			t.Fatalf("risk %s: expected allowed without approval, got %+v", risk, decision)
		}
		if len(decision.Warnings) != 0 {
			t.Fatalf("risk %s: unexpected warnings %v", risk, decision.Warnings)
		}
	}
	critical := EvaluateWindowsSecurityPolicy(caps, ToolRiskCritical)
	if !critical.Allowed || !critical.RequireApproval {
		t.Fatalf("critical risk must always require approval: %+v", critical)
	}
}

func TestEvaluateWindowsSecurityPolicyNoAppContainerForcesApproval(t *testing.T) {
	caps := WindowsCapabilities{JobObjects: true, WintunLoaded: true, Elevated: true}
	for _, risk := range []ToolRisk{ToolRiskHigh, ToolRiskCritical} {
		decision := EvaluateWindowsSecurityPolicy(caps, risk)
		if decision.Mode != WindowsSandboxJobObject {
			t.Fatalf("expected job_object mode, got %s", decision.Mode)
		}
		if !decision.Allowed {
			t.Fatalf("high risk should remain allowed with Job Objects, got %+v", decision)
		}
		if !decision.RequireApproval {
			t.Fatalf("risk %s: AppContainer absence must force approval, got %+v", risk, decision)
		}
		if len(decision.Warnings) == 0 {
			t.Fatal("missing AppContainer must surface a warning")
		}
	}
	low := EvaluateWindowsSecurityPolicy(caps, ToolRiskLow)
	if low.RequireApproval {
		t.Fatalf("low risk should not require approval: %+v", low)
	}
}

func TestEvaluateWindowsSecurityPolicyNoJobObjectsDeniesHighRisk(t *testing.T) {
	caps := WindowsCapabilities{WintunLoaded: false, Elevated: false}
	decision := EvaluateWindowsSecurityPolicy(caps, ToolRiskHigh)
	if decision.Mode != WindowsSandboxNone {
		t.Fatalf("expected none mode, got %s", decision.Mode)
	}
	if decision.Allowed {
		t.Fatalf("high-risk tool must be denied without Job Objects: %+v", decision)
	}
	if !decision.RequireApproval {
		t.Fatalf("denied high-risk tool must still surface approval requirement: %+v", decision)
	}
	if len(decision.Reasons) == 0 || len(decision.Warnings) == 0 {
		t.Fatalf("expected reasons and warnings, got %+v", decision)
	}

	low := EvaluateWindowsSecurityPolicy(caps, ToolRiskLow)
	if !low.Allowed {
		t.Fatalf("low-risk tool should remain allowed, got %+v", low)
	}
}

func TestEvaluateWindowsSecurityPolicyWintunWarning(t *testing.T) {
	caps := WindowsCapabilities{JobObjects: true, AppContainer: true, WintunLoaded: false, Elevated: true}
	decision := EvaluateWindowsSecurityPolicy(caps, ToolRiskLow)
	found := false
	for _, warning := range decision.Warnings {
		if warning == "" {
			continue
		}
		if strings.Contains(strings.ToLower(warning), "wintun") && strings.Contains(warning, "443/TCP") {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing Wintun must hint at the 443/TCP fallback, got %v", decision.Warnings)
	}
}

func TestClassifyWindowsToolRisk(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want ToolRisk
	}{
		{"bash", []string{"-lc", "whoami"}, ToolRiskHigh},
		{"powershell", nil, ToolRiskHigh},
		{"write_file", []string{"notes.txt"}, ToolRiskMedium},
		{"write_file", []string{`C:\Windows\System32\drivers\etc\hosts`}, ToolRiskCritical},
		{"read_file", []string{"README.md"}, ToolRiskLow},
		{"glob", nil, ToolRiskLow},
		{"mcp__github__create_issue", nil, ToolRiskMedium},
		{"unknown_tool", nil, ToolRiskMedium},
	}
	for _, tc := range tests {
		if got := ClassifyWindowsToolRisk(tc.name, tc.args); got != tc.want {
			t.Fatalf("ClassifyWindowsToolRisk(%q, %v) = %s, want %s", tc.name, tc.args, got, tc.want)
		}
	}
}

func TestEvaluateWindowsToolPolicyComposesClassification(t *testing.T) {
	caps := WindowsCapabilities{JobObjects: true, AppContainer: false, Elevated: true}
	decision := EvaluateWindowsToolPolicy(caps, "bash", []string{"-lc", "echo hi"})
	if decision.Risk != ToolRiskHigh || !decision.RequireApproval {
		t.Fatalf("expected high-risk approval gate, got %+v", decision)
	}
	read := EvaluateWindowsToolPolicy(caps, "read_file", nil)
	if read.Risk != ToolRiskLow || read.RequireApproval {
		t.Fatalf("expected low-risk read to pass, got %+v", read)
	}
}

func TestPlatformWindowsCapabilitiesOnHost(t *testing.T) {
	// On non-Windows hosts this must be the zero value; on Windows it is a real probe.
	caps := PlatformWindowsCapabilities()
	if reflect.ValueOf(caps).IsZero() {
		return
	}
	if !caps.JobObjects && len(caps.Warnings) == 0 {
		t.Fatalf("probe must explain missing Job Objects: %+v", caps)
	}
}
