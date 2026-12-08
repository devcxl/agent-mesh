package tagging

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestNormalizeConfidence(t *testing.T) {
	cases := map[string]string{
		"0.93":   "0.930",
		"1":      "1.000",
		"0":      "0.000",
		"-0.2":   "0.000",
		"2.5":    "1.000",
		"":       "0.000",
		"junk":   "0.000",
		"0.0004": "0.000",
		"0.9995": "1.000",
	}
	for in, want := range cases {
		if got := normalizeConfidence(in); got != want {
			t.Errorf("normalizeConfidence(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestOffsetTokenRoundTrip(t *testing.T) {
	for _, offset := range []int{0, 1, 50, 12345} {
		got, err := decodeOffsetToken(encodeOffsetToken(offset))
		if err != nil || got != offset {
			t.Fatalf("offset %d round trip: got %d err %v", offset, got, err)
		}
	}
	if _, err := decodeOffsetToken("!!!"); err == nil {
		t.Fatal("invalid token accepted")
	}
}

func TestNormalizeProposedName(t *testing.T) {
	cases := map[string]string{
		"  INFRA ": "infra",
		"Bug\\t":   "bug\\t",
		"payment":  "payment",
		" 混合 Tag ": "混合 tag",
	}
	for in, want := range cases {
		got, err := normalizeProposedName(in)
		if err != nil || got != want {
			t.Errorf("normalizeProposedName(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "   ", strings.Repeat("a", maxTagNameLen+1)} {
		if _, err := normalizeProposedName(in); err == nil {
			t.Errorf("normalizeProposedName(%q) accepted", in)
		}
	}
}

func TestResolveDismissTarget(t *testing.T) {
	tagID := uuid.New()
	if name, err := resolveDismissTarget(&tagID, ""); err != nil || name != "" {
		t.Fatalf("tag target: %q %v", name, err)
	}
	if name, err := resolveDismissTarget(nil, " INFRA "); err != nil || name != "infra" {
		t.Fatalf("proposed target: %q %v", name, err)
	}
	if _, err := resolveDismissTarget(nil, ""); err == nil {
		t.Fatal("empty target accepted")
	}
	if _, err := resolveDismissTarget(&tagID, "infra"); err == nil {
		t.Fatal("both targets accepted")
	}
	if _, err := resolveDismissTarget(nil, "   "); err == nil {
		t.Fatal("whitespace-only target accepted")
	}
}

func TestFindStoredSuggestion(t *testing.T) {
	tagID := uuid.New()
	raw := []byte(`[
		{"tag_id":"` + tagID.String() + `","tag_name":"backend","confidence":0.9},
		{"tag_name":"infra","proposed_name":"infra","confidence":0.7}
	]`)

	byID, err := findStoredSuggestion(raw, &tagID, "")
	if err != nil || byID.TagID != tagID || byID.TagName != "backend" {
		t.Fatalf("by id: %+v %v", byID, err)
	}
	byName, err := findStoredSuggestion(raw, nil, "INFRA")
	if err != nil || byName.ProposedName != "infra" {
		t.Fatalf("by name: %+v %v", byName, err)
	}
	if _, err := findStoredSuggestion(raw, nil, "missing"); err != ErrSuggestionNotFound {
		t.Fatalf("missing name: %v", err)
	}
	other := uuid.New()
	if _, err := findStoredSuggestion(raw, &other, ""); err != ErrSuggestionNotFound {
		t.Fatalf("missing id: %v", err)
	}
}

func TestNormalizeTagMetadata(t *testing.T) {
	out, err := normalizeTagMetadata(`{"a":1}`)
	if err != nil || string(out) != `{"a":1}` {
		t.Fatalf("valid metadata: %s %v", out, err)
	}
	out, err = normalizeTagMetadata("")
	if err != nil || string(out) != "{}" {
		t.Fatalf("empty metadata: %s %v", out, err)
	}
	if _, err := normalizeTagMetadata(`[1,2]`); err == nil {
		t.Fatal("array metadata accepted")
	}
}
