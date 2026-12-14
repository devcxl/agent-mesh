package main

import (
	"encoding/json"
	"fmt"

	"connectrpc.com/connect"

	"github.com/devcxl/agent-mesh/internal/node/runtime"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

const (
	approvalContentTruncationSuffix = "\n...[truncated: content exceeded 64KB]"
	approvalFullTruncationSuffix    = "\n...[truncated: full output exceeded 1MB]"
)

// boundedApprovalResult is the node-side view of one approval completion result
// normalized to the Hub's documented persistence limits.
type boundedApprovalResult struct {
	Content      string
	FullOutput   string
	MetadataJSON string
	Truncated    bool
	IsError      bool
}

// boundApprovalResultForHub redacts and bounds every result field before the
// CompleteApprovalExecution RPC so benign large outputs (unbounded local
// FullOutput, multi-part MCP joined Content, large metadata) are stored as a
// completed claim with Truncated=true instead of being rejected by the Hub and
// leaving the claim stuck in-flight. Redaction is applied here so the byte
// accounting matches the Hub's post-redaction validation exactly.
func boundApprovalResultForHub(result runtime.ToolResult) boundedApprovalResult {
	content, _ := protocol.RedactText(result.Content)
	full, _ := protocol.RedactText(result.FullOutput)
	truncated := result.Truncated

	if len(content) > protocol.ApprovalExecutionContentLimit {
		content = truncateFieldUTF8(content, protocol.ApprovalExecutionContentLimit, approvalContentTruncationSuffix)
		truncated = true
	}
	if len(full) > protocol.ApprovalExecutionFullOutputLimit {
		full = truncateFieldUTF8(full, protocol.ApprovalExecutionFullOutputLimit, approvalFullTruncationSuffix)
		truncated = true
	}

	metaJSON := ""
	if len(result.Metadata) > 0 {
		raw, err := json.Marshal(result.Metadata)
		if err != nil {
			truncated = true
			metaJSON = `{"truncated":true,"error":"metadata_not_serializable"}`
		} else {
			redacted, _ := protocol.RedactJSON(raw)
			var obj map[string]json.RawMessage
			if err := json.Unmarshal(redacted, &obj); err != nil || obj == nil {
				truncated = true
				metaJSON = `{"truncated":true,"error":"metadata_not_object"}`
			} else if len(redacted) > protocol.ApprovalExecutionMetadataLimit {
				truncated = true
				metaJSON = fmt.Sprintf(`{"truncated":true,"original_bytes":%d}`, len(redacted))
			} else {
				metaJSON = string(redacted)
			}
		}
	}

	maxFull := protocol.ApprovalExecutionAggregateLimit - len(content) - len(metaJSON)
	if maxFull < 0 {
		maxFull = 0
	}
	if len(full) > maxFull {
		full = truncateFieldUTF8(full, maxFull, approvalFullTruncationSuffix)
		truncated = true
	}

	return boundedApprovalResult{
		Content:      content,
		FullOutput:   full,
		MetadataJSON: metaJSON,
		Truncated:    truncated,
		IsError:      result.IsError,
	}
}

func truncateFieldUTF8(s string, maxBytes int, suffix string) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 0 {
		return ""
	}
	if len(suffix) >= maxBytes {
		return protocol.TruncateUTF8(s, maxBytes)
	}
	return protocol.TruncateUTF8(s, maxBytes-len(suffix)) + suffix
}

// isDeterministicCompletionError reports whether the Hub rejected a completion
// request for a client-side/contract reason. Retrying such an error can never
// succeed, so the adapter stops immediately and reports an actionable
// non-retryable outcome while still reconciling with an authoritative lookup.
func isDeterministicCompletionError(err error) bool {
	if err == nil {
		return false
	}
	switch connect.CodeOf(err) {
	case connect.CodeInvalidArgument, connect.CodeNotFound, connect.CodeAlreadyExists,
		connect.CodePermissionDenied, connect.CodeFailedPrecondition,
		connect.CodeOutOfRange, connect.CodeUnimplemented, connect.CodeUnauthenticated:
		return true
	default:
		return false
	}
}
