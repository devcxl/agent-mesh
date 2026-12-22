package protocol

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTruncateUTF8MultibyteBoundaries(t *testing.T) {
	t.Parallel()

	// Each CJK rune is 3 bytes; each emoji is 4 bytes.
	for _, tc := range []struct {
		name string
		in   string
		max  int
		want string
	}{
		{name: "exact ascii", in: "abcdef", max: 6, want: "abcdef"},
		{name: "ascii one short", in: "abcdef", max: 5, want: "abcde"},
		{name: "zero max", in: "你好", max: 0, want: ""},
		{name: "negative max", in: "你好", max: -1, want: ""},
		{name: "cjk exact 3", in: "你好世界", max: 3, want: "你"},
		{name: "cjk mid rune 4", in: "你好世界", max: 4, want: "你"},
		{name: "cjk mid rune 5", in: "你好世界", max: 5, want: "你"},
		{name: "cjk exact 6", in: "你好世界", max: 6, want: "你好"},
		{name: "cjk no split past end", in: "你好", max: 99, want: "你好"},
		{name: "emoji mid rune", in: "a😀b", max: 3, want: "a"},
		{name: "emoji exact", in: "a😀b", max: 5, want: "a😀"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := TruncateUTF8(tc.in, tc.max)
			if got != tc.want {
				t.Fatalf("TruncateUTF8(%q, %d) = %q, want %q", tc.in, tc.max, got, tc.want)
			}
			if len(got) > tc.max && tc.max >= 0 {
				t.Fatalf("len(%q) = %d exceeds max %d", got, len(got), tc.max)
			}
			if utf8.ValidString(tc.in) && !utf8.ValidString(got) {
				t.Fatalf("TruncateUTF8 split a UTF-8 rune in %q", tc.in)
			}
		})
	}

	// A multibyte rune straddling the content limit must not leave a partial
	// sequence or exceed the shared approved-result bound.
	content := strings.Repeat("界", ApprovalExecutionContentLimit/3+2)
	clamped := TruncateUTF8(content, ApprovalExecutionContentLimit)
	if !utf8.ValidString(clamped) {
		t.Fatal("clamped content is not valid UTF-8")
	}
	if len(clamped) > ApprovalExecutionContentLimit {
		t.Fatalf("clamped content len = %d, want <= %d", len(clamped), ApprovalExecutionContentLimit)
	}
	if len(clamped) != ApprovalExecutionContentLimit-ApprovalExecutionContentLimit%3 {
		t.Fatalf("clamped content len = %d, want rune-aligned prefix near %d", len(clamped), ApprovalExecutionContentLimit)
	}
}
