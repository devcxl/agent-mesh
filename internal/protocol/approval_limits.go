package protocol

import "unicode/utf8"

// Approval execution result persistence bounds shared by the Hub persistence
// boundary and the node-side completion adapter. Both sides must agree so a
// benign large tool result is deterministically bounded (with Truncated=true)
// instead of being rejected over the RPC and leaving the claim ambiguous.
const (
	ApprovalExecutionContentLimit    = 64 << 10
	ApprovalExecutionFullOutputLimit = 1 << 20
	ApprovalExecutionMetadataLimit   = 16 << 10
	ApprovalExecutionAggregateLimit  = 1 << 20
)

// TruncateUTF8 returns at most maxBytes of s without splitting a UTF-8 rune.
func TruncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 0 {
		return ""
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
