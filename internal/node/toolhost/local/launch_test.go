package local

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/devcxl/agent-mesh/internal/node/policy"
	"github.com/devcxl/agent-mesh/internal/node/sandbox"
)

// stubLauncher implements both Runner and Launcher so tests can assert that the
// bash tool prefers the policy-aware seam.
type stubLauncher struct {
	req sandbox.LaunchRequest
	res *sandbox.Result
	err error
}

func (s *stubLauncher) Run(_ context.Context, cfg sandbox.Config, spec sandbox.CommandSpec) (*sandbox.Result, error) {
	s.req = sandbox.LaunchRequest{Config: cfg, Spec: spec}
	return s.res, s.err
}

func (s *stubLauncher) Launch(_ context.Context, req sandbox.LaunchRequest) (*sandbox.Result, error) {
	s.req = req
	return s.res, s.err
}

func TestBashToolUsesPolicyAwareLauncher(t *testing.T) {
	launcher := &stubLauncher{res: &sandbox.Result{Stdout: []byte("ok")}}
	env := ExecEnv{
		WorktreeDir: "/tmp/wt",
		Sandbox:     launcher,
		WindowsSecurity: sandbox.HostSecurity{
			Capabilities:     sandbox.WindowsCapabilities{Platform: true, JobObjects: true, AppContainer: true},
			AppContainerMode: sandbox.AppContainerRequire,
		},
	}
	tool := &bashTool{}
	res, err := tool.Execute(WithApproved(context.Background()), env, mustJSON(t, map[string]string{"command": "echo hi"}))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.Content != "ok" {
		t.Fatalf("content = %q", res.Content)
	}
	if launcher.req.Spec.Command != "sh" || len(launcher.req.Spec.Args) != 2 || launcher.req.Spec.Args[0] != "-c" {
		t.Fatalf("unexpected command spec: %+v", launcher.req.Spec)
	}
	pol := launcher.req.Policy
	if pol.ToolName != "bash" || !pol.RiskSet || pol.Risk != sandbox.ToolRiskHigh {
		t.Fatalf("unexpected launch policy: %+v", pol)
	}
	if !pol.Approved {
		t.Fatal("approval must be propagated to the launcher")
	}
	if pol.AppContainerMode != sandbox.AppContainerRequire {
		t.Fatalf("mode = %q", pol.AppContainerMode)
	}
	if !pol.Capabilities.Platform || !pol.Capabilities.AppContainer {
		t.Fatalf("capabilities not propagated: %+v", pol.Capabilities)
	}
}

func TestBashToolFallsBackToRunnerWhenLauncherUnavailable(t *testing.T) {
	stub := &stubSandbox{res: &sandbox.Result{Stdout: []byte("legacy")}}
	tool := &bashTool{}
	res, err := tool.Execute(context.Background(), ExecEnv{WorktreeDir: "/tmp/wt", Sandbox: stub}, mustJSON(t, map[string]string{"command": "echo hi"}))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.Content != "legacy" {
		t.Fatalf("content = %q", res.Content)
	}
	if stub.lastSpec.Command != "sh" {
		t.Fatalf("legacy runner spec = %+v", stub.lastSpec)
	}
}

func TestRegistryFailsClosedWhenAppContainerUnavailable(t *testing.T) {
	wt := t.TempDir()
	root, err := policy.OpenRoot(wt)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	engine := policy.NewEngine(root, policy.PolicyRuleBased, map[string]policy.ToolPolicyConfig{
		"bash": {
			ApprovalPolicy: policy.PolicyRuleBased,
			Rules:          policy.PolicyRules{AllowCmdPrefixes: []string{"echo"}},
		},
	})
	reg, err := NewRegistry(ExecEnv{
		WorktreeDir: wt,
		Root:        root,
		Policy:      engine,
		Sandbox:     &stubSandbox{res: &sandbox.Result{}},
		WindowsSecurity: sandbox.HostSecurity{
			Capabilities:     sandbox.WindowsCapabilities{Platform: true, JobObjects: true, AppContainer: false},
			AppContainerMode: sandbox.AppContainerAuto,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()

	args := json.RawMessage(`{"command":"echo hi"}`)
	if _, err := reg.Execute(context.Background(), "bash", args); !errors.Is(err, ErrPolicyDenied) {
		t.Fatalf("a blocked launch must be denied without an approval prompt, got %v", err)
	}
	if _, err := reg.Execute(WithApproved(context.Background()), "bash", args); !errors.Is(err, ErrPolicyDenied) {
		t.Fatalf("approved but unisolatable high-risk tool must be denied, got %v", err)
	}
}

func TestRegistryIgnoresWindowsPostureOffPlatform(t *testing.T) {
	wt := t.TempDir()
	root, err := policy.OpenRoot(wt)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	engine := policy.NewEngine(root, policy.PolicyRuleBased, map[string]policy.ToolPolicyConfig{
		"bash": {
			ApprovalPolicy: policy.PolicyRuleBased,
			Rules:          policy.PolicyRules{AllowCmdPrefixes: []string{"echo"}},
		},
	})
	stub := &stubSandbox{res: &sandbox.Result{Stdout: []byte("ok")}}
	reg, err := NewRegistry(ExecEnv{
		WorktreeDir: wt,
		Root:        root,
		Policy:      engine,
		Sandbox:     stub,
		WindowsSecurity: sandbox.HostSecurity{
			// Platform false: the Linux/macOS posture must be inert.
			Capabilities:     sandbox.WindowsCapabilities{},
			AppContainerMode: sandbox.AppContainerAuto,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	if _, err := reg.Execute(context.Background(), "bash", json.RawMessage(`{"command":"echo hi"}`)); err != nil {
		t.Fatalf("off-platform execution should be unaffected: %v", err)
	}
}
