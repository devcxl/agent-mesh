package protocol

import (
	"testing"
)

func TestCanonicalizeJSONNormalizesObjectOrderNumbersAndEqual(t *testing.T) {
	left, err := CanonicalizeJSON([]byte(`{ "b": 2, "a": { "y": 1.0, "x": [true, null] } }`))
	if err != nil {
		t.Fatalf("CanonicalizeJSON: %v", err)
	}
	right, err := CanonicalizeJSON([]byte(`{"a":{"x":[true,null],"y":1},"b":2}`))
	if err != nil {
		t.Fatalf("CanonicalizeJSON: %v", err)
	}
	if string(left) != string(right) {
		t.Fatalf("canonical mismatch:\n%s\n%s", left, right)
	}
	if !CanonicalJSONEqual([]byte(`{"a":1,"b":2}`), []byte(`{"b":2,"a":1}`)) {
		t.Fatal("CanonicalJSONEqual rejected equivalent JSON")
	}
	if CanonicalJSONEqual([]byte(`{"a":1}`), []byte(`{"a":2}`)) {
		t.Fatal("CanonicalJSONEqual accepted different arguments")
	}
}

func TestCanonicalizeJSONRejectsInvalidOrTrailingInput(t *testing.T) {
	for _, raw := range []string{`{`, `{"a":1}{"b":2}`, `NaN`} {
		if _, err := CanonicalizeJSON([]byte(raw)); err == nil {
			t.Fatalf("CanonicalizeJSON(%q) succeeded, want error", raw)
		}
	}
}
