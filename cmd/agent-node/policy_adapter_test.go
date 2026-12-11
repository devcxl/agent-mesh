package main

import (
	"encoding/json"
	"testing"

	"github.com/devcxl/agent-mesh/internal/node/policy"
	"github.com/devcxl/agent-mesh/internal/node/runtime"
	"github.com/devcxl/agent-mesh/internal/node/sandbox"
)

func newBashPolicyAdapter(t *testing.T, security sandbox.HostSecurity) *policyAdapter {
	t.Helper()
	root, err := policy.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	engine := policy.NewEngine(root, policy.PolicyRuleBased, map[string]policy.ToolPolicyConfig{
		"bash": {
			ApprovalPolicy: policy.PolicyRuleBased,
			Rules:          policy.PolicyRules{AllowCmdPrefixes: []string{"echo"}},
		},
	})
	return &policyAdapter{engine: engine, security: security}
}

func TestPolicyAdapterDeniesBlockedLaunchWithoutApproval(t *testing.T) {
	adapter := newBashPolicyAdapter(t, sandbox.HostSecurity{
		Capabilities:     sandbox.WindowsCapabilities{Platform: true, JobObjects: true, AppContainer: false},
		AppContainerMode: sandbox.AppContainerAuto,
	})
	dec, err := adapter.Evaluate("bash", json.RawMessage(`{"command":"echo hi"}`))
	if err != nil {
		t.Fatal(err)
	}
	if dec.Kind != runtime.PolicyDeny {
		t.Fatalf("a blocked launch must be denied before approval, got %+v", dec)
	}
	if dec.Rule != "windows-appcontainer" {
		t.Fatalf("unexpected rule %q", dec.Rule)
	}
}

func TestPolicyAdapterAllowsWhenAppContainerAvailable(t *testing.T) {
	adapter := newBashPolicyAdapter(t, sandbox.HostSecurity{
		Capabilities:     sandbox.WindowsCapabilities{Platform: true, JobObjects: true, AppContainer: true, Elevated: true},
		AppContainerMode: sandbox.AppContainerAuto,
	})
	dec, err := adapter.Evaluate("bash", json.RawMessage(`{"command":"echo hi"}`))
	if err != nil {
		t.Fatal(err)
	}
	if dec.Kind != runtime.PolicyAllow {
		t.Fatalf("expected allow, got %+v", dec)
	}
}

func TestPolicyAdapterOffModeRequiresApproval(t *testing.T) {
	adapter := newBashPolicyAdapter(t, sandbox.HostSecurity{
		Capabilities:     sandbox.WindowsCapabilities{Platform: true, JobObjects: true, AppContainer: true, Elevated: true},
		AppContainerMode: sandbox.AppContainerOff,
	})
	dec, err := adapter.Evaluate("bash", json.RawMessage(`{"command":"echo hi"}`))
	if err != nil {
		t.Fatal(err)
	}
	if dec.Kind != runtime.PolicyRequireApproval {
		t.Fatalf("explicit AppContainer opt-out must still gate high-risk tools, got %+v", dec)
	}
}

func TestPolicyAdapterIgnoresWindowsPostureOffPlatform(t *testing.T) {
	adapter := newBashPolicyAdapter(t, sandbox.HostSecurity{
		Capabilities:     sandbox.WindowsCapabilities{},
		AppContainerMode: sandbox.AppContainerAuto,
	})
	dec, err := adapter.Evaluate("bash", json.RawMessage(`{"command":"echo hi"}`))
	if err != nil {
		t.Fatal(err)
	}
	if dec.Kind != runtime.PolicyAllow {
		t.Fatalf("non-Windows hosts must be unaffected, got %+v", dec)
	}
}

func TestPolicyAdapterLeavesNonSandboxToolsAlone(t *testing.T) {
	adapter := newBashPolicyAdapter(t, sandbox.HostSecurity{
		Capabilities:     sandbox.WindowsCapabilities{Platform: true, JobObjects: true, AppContainer: false},
		AppContainerMode: sandbox.AppContainerAuto,
	})
	dec, err := adapter.Evaluate("read_file", json.RawMessage(`{"path":"README.md"}`))
	if err != nil {
		t.Fatal(err)
	}
	if dec.Kind != runtime.PolicyAllow {
		t.Fatalf("non-launcher tools must keep the rule-based decision, got %+v", dec)
	}
}
