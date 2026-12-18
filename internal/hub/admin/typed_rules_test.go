package admin

import (
	"testing"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
)

func TestTypedToolPolicyRulesRoundTrip(t *testing.T) {
	reqConfirm := true
	maxTimeout := int32(45)
	in := &adminv1.ToolPolicyRules{
		AllowCmdPrefixes:    []string{"git status", "go test"},
		DenyPatterns:        []string{"rm -rf"},
		RequireConfirmation: &reqConfirm,
		MaxTimeoutSeconds:   &maxTimeout,
	}
	raw := policyRulesJSONFromInput(in)
	if len(raw) == 0 {
		t.Fatal("expected non-empty policy JSON")
	}
	got := policyRulesFromJSON(raw)
	if got == nil {
		t.Fatal("expected decoded ToolPolicyRules")
	}
	if len(got.GetAllowCmdPrefixes()) != 2 || got.GetAllowCmdPrefixes()[0] != "git status" {
		t.Fatalf("allow_cmd_prefixes = %+v", got.GetAllowCmdPrefixes())
	}
	if !got.GetRequireConfirmation() || got.GetMaxTimeoutSeconds() != 45 {
		t.Fatalf("flags = %+v", got)
	}
}
