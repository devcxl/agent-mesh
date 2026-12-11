package tagging

import (
	"testing"

	"github.com/devcxl/agent-mesh/internal/llm/classify"
)

func TestPolicyTriggerEvents(t *testing.T) {
	if got := policyTriggerEvents(false, false); len(got) != 0 {
		t.Fatalf("no triggers = %v", got)
	}
	got := policyTriggerEvents(true, true)
	if len(got) != 2 || got[0] != string(TriggerTaskCreated) || got[1] != string(TriggerTaskUpdated) {
		t.Fatalf("triggers = %v", got)
	}
}

func TestParsePolicyConfidence(t *testing.T) {
	value, err := parsePolicyConfidence("0.750")
	if err != nil || value == nil || *value != 0.75 {
		t.Fatalf("parse: %v %v", value, err)
	}
	if value, err := parsePolicyConfidence(""); err != nil || value != nil {
		t.Fatalf("empty: %v %v", value, err)
	}
	for _, raw := range []string{"-0.1", "1.1", "abc"} {
		if _, err := parsePolicyConfidence(raw); err == nil {
			t.Fatalf("accepted %q", raw)
		}
	}
}

func TestResolveClassifierConfig(t *testing.T) {
	kind, strategy, err := resolveClassifierConfig("", "", "", "")
	if err != nil || kind != "llm_structured" || strategy != string(classify.StrategyJSONMultiLabel) {
		t.Fatalf("defaults: %q %q %v", kind, strategy, err)
	}
	kind, strategy, err = resolveClassifierConfig("typesafe_systemone", "per_tag_noul", "", "")
	if err != nil || kind != "typesafe_systemone" || strategy != "per_tag_noul" {
		t.Fatalf("typesafe: %q %q %v", kind, strategy, err)
	}
	// Empty fields preserve the current row values.
	kind, strategy, err = resolveClassifierConfig("", "", "typesafe_systemone", "single_choice")
	if err != nil || kind != "typesafe_systemone" || strategy != "single_choice" {
		t.Fatalf("preserve: %q %q %v", kind, strategy, err)
	}
	if _, _, err := resolveClassifierConfig("llm_structured", "per_tag_noul", "", ""); err == nil {
		t.Fatal("mismatched strategy accepted")
	}
	if _, _, err := resolveClassifierConfig("unknown", "", "", ""); err == nil {
		t.Fatal("unknown kind accepted")
	}
}

func TestPolicyMaxTagsValue(t *testing.T) {
	if got := policyMaxTagsValue(0, 0); got != defaultPolicyMaxTags {
		t.Fatalf("default = %d", got)
	}
	if got := policyMaxTagsValue(0, 3); got != 3 {
		t.Fatalf("preserve = %d", got)
	}
	if got := policyMaxTagsValue(7, 3); got != 7 {
		t.Fatalf("requested = %d", got)
	}
}
