package main

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/devcxl/agent-mesh/internal/node/runtime"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

func TestBoundApprovalResultForHubMultibyteBoundaries(t *testing.T) {
	t.Parallel()

	t.Run("content multibyte clamp stays valid and bounded", func(t *testing.T) {
		content := strings.Repeat("界", protocol.ApprovalExecutionContentLimit/3+5)
		bounded := boundApprovalResultForHub(runtime.ToolResult{Content: content})
		if !bounded.Truncated {
			t.Fatal("multibyte content over limit must be marked truncated")
		}
		if !utf8.ValidString(bounded.Content) {
			t.Fatalf("clamped content is not valid UTF-8: %q", bounded.Content)
		}
		if len(bounded.Content) > protocol.ApprovalExecutionContentLimit {
			t.Fatalf("content len = %d, want <= %d", len(bounded.Content), protocol.ApprovalExecutionContentLimit)
		}
		if !strings.HasSuffix(bounded.Content, approvalContentTruncationSuffix) {
			t.Fatalf("content missing truncation suffix: %q", bounded.Content[len(bounded.Content)-80:])
		}
	})

	t.Run("full output multibyte clamp stays valid and bounded", func(t *testing.T) {
		full := strings.Repeat("😀", protocol.ApprovalExecutionFullOutputLimit/4+7)
		bounded := boundApprovalResultForHub(runtime.ToolResult{FullOutput: full})
		if !bounded.Truncated {
			t.Fatal("multibyte full output over limit must be marked truncated")
		}
		if !utf8.ValidString(bounded.FullOutput) {
			t.Fatal("clamped full output is not valid UTF-8")
		}
		if len(bounded.FullOutput) > protocol.ApprovalExecutionFullOutputLimit {
			t.Fatalf("full output len = %d, want <= %d", len(bounded.FullOutput), protocol.ApprovalExecutionFullOutputLimit)
		}
		if !strings.HasSuffix(bounded.FullOutput, approvalFullTruncationSuffix) {
			t.Fatalf("full output missing truncation suffix")
		}
	})

	t.Run("multibyte fields obey aggregate limit together", func(t *testing.T) {
		bounded := boundApprovalResultForHub(runtime.ToolResult{
			Content:    strings.Repeat("界", protocol.ApprovalExecutionContentLimit/3+3),
			FullOutput: strings.Repeat("😀", protocol.ApprovalExecutionFullOutputLimit/4+3),
			Metadata: map[string]any{
				"detail": strings.Repeat("好", protocol.ApprovalExecutionMetadataLimit/3+50),
			},
		})
		if !bounded.Truncated {
			t.Fatal("oversized multibyte result must be truncated")
		}
		for name, value := range map[string]string{
			"content":       bounded.Content,
			"full output":   bounded.FullOutput,
			"metadata json": bounded.MetadataJSON,
		} {
			if !utf8.ValidString(value) {
				t.Fatalf("%s is not valid UTF-8", name)
			}
		}
		if len(bounded.Content) > protocol.ApprovalExecutionContentLimit {
			t.Fatalf("content len = %d", len(bounded.Content))
		}
		if len(bounded.FullOutput) > protocol.ApprovalExecutionFullOutputLimit {
			t.Fatalf("full output len = %d", len(bounded.FullOutput))
		}
		if bounded.MetadataJSON == "" || !strings.HasPrefix(bounded.MetadataJSON, "{") {
			t.Fatalf("metadata must be a JSON object or truncation marker: %q", bounded.MetadataJSON)
		}
		total := len(bounded.Content) + len(bounded.FullOutput) + len(bounded.MetadataJSON)
		if total > protocol.ApprovalExecutionAggregateLimit {
			t.Fatalf("aggregate len = %d, want <= %d", total, protocol.ApprovalExecutionAggregateLimit)
		}
	})

	t.Run("exact limit multibyte content unchanged", func(t *testing.T) {
		content := strings.Repeat("a", protocol.ApprovalExecutionContentLimit-3) + "界"
		if len(content) != protocol.ApprovalExecutionContentLimit {
			t.Fatalf("fixture len = %d", len(content))
		}
		bounded := boundApprovalResultForHub(runtime.ToolResult{Content: content})
		if bounded.Truncated || bounded.Content != content {
			t.Fatalf("exact-limit content was modified: truncated=%v len=%d", bounded.Truncated, len(bounded.Content))
		}
	})
}

func TestTruncateFieldUTF8Boundaries(t *testing.T) {
	t.Parallel()

	suffix := "\n...cut"
	for _, tc := range []struct {
		name string
		in   string
		max  int
		want string
	}{
		{name: "no truncation exact", in: "你好", max: 6, want: "你好"},
		{name: "multibyte before suffix boundary", in: "你好世界", max: len("你") + len(suffix), want: "你" + suffix},
		{name: "multibyte cut inside second rune", in: "你好世界啊", max: len("你") + 2 + len(suffix), want: "你" + suffix},
		{name: "suffix does not fit", in: "你好世界", max: 4, want: "你"},
		{name: "zero max", in: "你好", max: 0, want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := truncateFieldUTF8(tc.in, tc.max, suffix)
			if got != tc.want {
				t.Fatalf("truncateFieldUTF8(%q, %d) = %q, want %q", tc.in, tc.max, got, tc.want)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("result %q is not valid UTF-8", got)
			}
			if tc.max >= 0 && len(got) > tc.max {
				t.Fatalf("len(%q) = %d > max %d", got, len(got), tc.max)
			}
		})
	}
}
