package mcp

import (
	"unicode/utf8"

	"github.com/devcxl/agent-mesh/internal/protocol"
)

const (
	// MaxTextBytes is the inline cap for one MCP text content item. It matches
	// toolhost/local's 32 KiB default so MCP output cannot flood the LLM context
	// or the Hub persistence layer with unbounded server responses.
	MaxTextBytes = 32 * 1024

	truncationSuffix = "\n...[truncated: MCP output exceeded 32KB]"
)

// sanitizeContent redacts credentials from MCP text output and truncates any
// single item to MaxTextBytes. MCP servers are untrusted third-party processes,
// so their output must go through the same 3-exit redactor as local tools before
// it is returned to the runtime. Non-text blocks (images, resources) are left
// untouched because they are not model-visible text.
func sanitizeContent(items []Content) ([]Content, bool) {
	if len(items) == 0 {
		return items, false
	}
	out := make([]Content, len(items))
	copy(out, items)
	truncated := false
	for i := range out {
		if out[i].Text == "" {
			continue
		}
		redacted, _ := protocol.DefaultRedactor.RedactText(out[i].Text)
		if len(redacted) > MaxTextBytes {
			truncated = true
			if MaxTextBytes <= len(truncationSuffix) {
				out[i].Text = truncateUTF8(redacted, MaxTextBytes)
				continue
			}
			out[i].Text = truncateUTF8(redacted, MaxTextBytes-len(truncationSuffix)) + truncationSuffix
			continue
		}
		out[i].Text = redacted
	}
	return out, truncated
}

func truncateUTF8(s string, maxBytes int) string {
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
	if cut == 0 {
		return ""
	}
	return s[:cut]
}
