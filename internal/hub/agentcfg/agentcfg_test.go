package agentcfg

import (
	"encoding/json"
	"testing"
)

func TestNormalizeFields(t *testing.T) {
	if got, err := NormalizeName("  reviewer  "); err != nil || got != "reviewer" {
		t.Fatalf("NormalizeName = %q, %v", got, err)
	}
	if _, err := NormalizeName("   "); err == nil {
		t.Fatal("empty name accepted")
	}
	if got, err := NormalizeRoleType("", "primary"); err != nil || got != "primary" {
		t.Fatalf("NormalizeRoleType default = %q, %v", got, err)
	}
	if _, err := NormalizeRoleType("root", "primary"); err == nil {
		t.Fatal("invalid role accepted")
	}
	if err := ValidateMaxSteps(0); err == nil {
		t.Fatal("max_steps=0 accepted")
	}
	if err := ValidateMaxSteps(200); err != nil {
		t.Fatalf("max_steps=200: %v", err)
	}
	if amt, err := ParseBudget("3.500000"); err != nil || amt.String() != "3.500000" {
		t.Fatalf("ParseBudget = %v, %v", amt, err)
	}
	if _, err := ParseBudget("-1"); err == nil {
		t.Fatal("negative budget accepted")
	}
}

func TestNormalizeRedactedJSON(t *testing.T) {
	if got, err := NormalizeRedactedJSON(nil, "model_params"); err != nil || string(got) != "{}" {
		t.Fatalf("empty JSON = %q, %v", got, err)
	}
	if _, err := NormalizeRedactedJSON(json.RawMessage("{bad"), "model_params"); err == nil {
		t.Fatal("invalid JSON accepted")
	}
	if got, err := NormalizeRedactedJSON(json.RawMessage(`{"temperature":0.2}`), "model_params"); err != nil || !json.Valid(got) {
		t.Fatalf("valid JSON = %q, %v", got, err)
	}
}

func TestApprovalPolicyRank(t *testing.T) {
	for policy, want := range map[string]int{"deny": 0, "require_approval": 1, "rule_based": 2, "auto": 3} {
		got, ok := ApprovalPolicyRank(policy)
		if !ok || got != want {
			t.Fatalf("ApprovalPolicyRank(%q) = %d, %v; want %d", policy, got, ok, want)
		}
	}
	if _, ok := ApprovalPolicyRank("unknown"); ok {
		t.Fatal("unknown policy accepted")
	}
}
