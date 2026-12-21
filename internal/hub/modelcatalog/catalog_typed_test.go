package modelcatalog

import (
	"testing"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
)

func TestTypedHeadersAndCapabilitiesRoundTrip(t *testing.T) {
	headersJSON, err := extraHeadersJSONFromRequest(map[string]string{"X-Test": "value"}, "{}")
	if err != nil {
		t.Fatalf("extraHeadersJSONFromRequest: %v", err)
	}
	headersMap := extraHeadersFromJSON([]byte(headersJSON))
	if headersMap["X-Test"] != "value" {
		t.Fatalf("headersMap = %+v", headersMap)
	}

	bTrue := true
	bFalse := false
	caps := &hubv1.ModelCapabilities{
		Tools:      &bTrue,
		Reasoning:  &bFalse,
		ExtraFlags: map[string]bool{"custom_flag": true},
	}
	capsJSON, err := capabilitiesJSONFromRequest(caps, "{}")
	if err != nil {
		t.Fatalf("capabilitiesJSONFromRequest: %v", err)
	}
	roundTrip := capabilitiesFromJSON([]byte(capsJSON))
	if roundTrip == nil || roundTrip.Tools == nil || !roundTrip.GetTools() {
		t.Fatalf("expected tools=true, got %+v", roundTrip)
	}
	if roundTrip.Reasoning == nil || roundTrip.GetReasoning() {
		t.Fatalf("expected reasoning=false, got %+v", roundTrip)
	}
	if !roundTrip.GetExtraFlags()["custom_flag"] {
		t.Fatalf("expected custom_flag=true, got %+v", roundTrip.GetExtraFlags())
	}
}
