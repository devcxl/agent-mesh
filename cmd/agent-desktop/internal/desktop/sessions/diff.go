package sessions

import (
	"encoding/json"
	"strings"
)

// Diff payload field names accepted from tool results. Tools differ: some
// return a unified diff, others a before/after pair.
var (
	unifiedDiffKeys = []string{"diff", "patch", "unified_diff", "unifiedDiff", "diff_text", "diffText", "git_diff"}
	oldTextKeys     = []string{"old_string", "oldString", "old_text", "oldText", "old", "before", "original"}
	newTextKeys     = []string{"new_string", "newString", "new_text", "newText", "new", "after", "updated"}
)

// ExtractDiff finds a change set inside a tool result payload, falling back to
// the block content. It returns nil when the result carries no diff.
func ExtractDiff(payloadJSON, content string) *Diff {
	if d := diffFromString(content); d != nil {
		return d
	}
	payload := strings.TrimSpace(payloadJSON)
	if payload == "" {
		return nil
	}
	if d := diffFromString(payload); d != nil {
		return d
	}
	var doc any
	if err := json.Unmarshal([]byte(payload), &doc); err != nil {
		return nil
	}
	out := &Diff{}
	collectDiff(doc, out, 0)
	if out.Empty() {
		return nil
	}
	return out
}

func diffFromString(s string) *Diff {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	if looksUnified(s) {
		return &Diff{Unified: s}
	}
	return nil
}

func looksUnified(s string) bool {
	return strings.Contains(s, "@@ ") &&
		(strings.Contains(s, "\n--- ") || strings.HasPrefix(s, "--- ") || strings.Contains(s, "diff --git"))
}

func collectDiff(v any, out *Diff, depth int) {
	if depth > 3 || v == nil {
		return
	}
	switch val := v.(type) {
	case string:
		if out.Unified == "" && looksUnified(val) {
			out.Unified = val
		}
	case []any:
		for _, item := range val {
			collectDiff(item, out, depth+1)
		}
	case map[string]any:
		for _, key := range unifiedDiffKeys {
			if s, ok := stringField(val, key); ok && out.Unified == "" && looksUnified(s) {
				out.Unified = s
			}
		}
		for _, key := range oldTextKeys {
			if s, ok := stringField(val, key); ok && out.Old == "" {
				out.Old = s
			}
		}
		for _, key := range newTextKeys {
			if s, ok := stringField(val, key); ok && out.New == "" {
				out.New = s
			}
		}
		for _, nested := range val {
			switch nested.(type) {
			case map[string]any, []any:
				collectDiff(nested, out, depth+1)
			}
		}
	}
}

func stringField(m map[string]any, key string) (string, bool) {
	raw, ok := m[key]
	if !ok {
		return "", false
	}
	s, ok := raw.(string)
	if !ok {
		return "", false
	}
	return s, true
}

// splitUnified turns a unified diff into the old and new texts so a side-by-side
// viewer can show it. Multi-file diffs are concatenated; unparsable input
// yields empty texts.
func splitUnified(unified string) (string, string) {
	if strings.TrimSpace(unified) == "" {
		return "", ""
	}
	var oldLines, newLines []string
	inHunk := false
	for _, line := range strings.Split(unified, "\n") {
		switch {
		case strings.HasPrefix(line, "diff --git"),
			strings.HasPrefix(line, "index "),
			strings.HasPrefix(line, "new file mode"),
			strings.HasPrefix(line, "deleted file mode"),
			strings.HasPrefix(line, "similarity index"),
			strings.HasPrefix(line, "rename "):
			continue
		case strings.HasPrefix(line, "--- "), strings.HasPrefix(line, "+++ "):
			inHunk = false
			continue
		case strings.HasPrefix(line, "@@"):
			inHunk = true
			continue
		case !inHunk:
			continue
		case strings.HasPrefix(line, "\\"):
			continue
		case strings.HasPrefix(line, "+"):
			newLines = append(newLines, line[1:])
		case strings.HasPrefix(line, "-"):
			oldLines = append(oldLines, line[1:])
		default:
			text := line
			if strings.HasPrefix(text, " ") {
				text = text[1:]
			}
			oldLines = append(oldLines, text)
			newLines = append(newLines, text)
		}
	}
	return strings.Join(oldLines, "\n"), strings.Join(newLines, "\n")
}
