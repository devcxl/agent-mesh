package approval

import (
	"strings"
	"testing"
	"unicode/utf8"

	"connectrpc.com/connect"

	"github.com/devcxl/agent-mesh/internal/protocol"
)

func TestSanitizeApprovalExecutionResultMultibyteBoundaries(t *testing.T) {
	t.Parallel()

	exactMultibyte := strings.Repeat("a", protocol.ApprovalExecutionContentLimit-3) + "界"
	if len(exactMultibyte) != protocol.ApprovalExecutionContentLimit {
		t.Fatalf("fixture len = %d", len(exactMultibyte))
	}
	got, err := sanitizeApprovalExecutionResult(ApprovalExecutionResult{Content: exactMultibyte})
	if err != nil {
		t.Fatalf("exact-limit multibyte content rejected: %v", err)
	}
	if got.Content != exactMultibyte || !utf8.ValidString(got.Content) {
		t.Fatalf("exact-limit content changed or invalid UTF-8")
	}

	cases := []struct {
		name string
		in   ApprovalExecutionResult
	}{
		{
			name: "content over limit by one byte after multibyte",
			in:   ApprovalExecutionResult{Content: exactMultibyte + "a"},
		},
		{
			name: "content multibyte crossing limit",
			in:   ApprovalExecutionResult{Content: strings.Repeat("界", protocol.ApprovalExecutionContentLimit/3+1)},
		},
		{
			name: "full output multibyte crossing limit",
			in:   ApprovalExecutionResult{FullOutput: strings.Repeat("😀", protocol.ApprovalExecutionFullOutputLimit/4+1)},
		},
		{
			name: "metadata multibyte crossing limit",
			in:   ApprovalExecutionResult{MetadataJSON: `{"x":"` + strings.Repeat("好", protocol.ApprovalExecutionMetadataLimit/3+1) + `"}`},
		},
		{
			name: "aggregate boundary exceeded by one byte",
			in: ApprovalExecutionResult{
				Content:    strings.Repeat("a", protocol.ApprovalExecutionContentLimit),
				FullOutput: strings.Repeat("b", protocol.ApprovalExecutionAggregateLimit-protocol.ApprovalExecutionContentLimit+1),
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := sanitizeApprovalExecutionResult(tc.in); connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Fatalf("error = %v, want InvalidArgument", err)
			}
		})
	}

	// Exactly at the aggregate bound (content + full + empty metadata) is accepted.
	boundary := ApprovalExecutionResult{
		Content:    strings.Repeat("a", protocol.ApprovalExecutionContentLimit),
		FullOutput: strings.Repeat("b", protocol.ApprovalExecutionAggregateLimit-protocol.ApprovalExecutionContentLimit),
	}
	if got, err := sanitizeApprovalExecutionResult(boundary); err != nil {
		t.Fatalf("exact aggregate boundary rejected: %v", err)
	} else if len(got.Content)+len(got.FullOutput)+len(got.MetadataJSON) != protocol.ApprovalExecutionAggregateLimit {
		t.Fatalf("accepted aggregate len = %d, want %d",
			len(got.Content)+len(got.FullOutput)+len(got.MetadataJSON),
			protocol.ApprovalExecutionAggregateLimit)
	}
}
