package sessions

import (
	"encoding/json"
	"strings"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
)

func normalizeBlockType(s string) string {
	return hubclient.NormalizeBlockType(s)
}

func normalizeBlockStatus(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "completed", "complete", "final", "is_final":
		return BlockCompleted
	case "streaming", "partial":
		return BlockStreaming
	default:
		return strings.ToLower(strings.TrimSpace(s))
	}
}

func normalizeRole(s string) string {
	s = strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(s)), "MESSAGE_ROLE_")
	return strings.ToLower(s)
}

func normalizeMessageStatus(s string) string {
	s = strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(s)), "MESSAGE_STATUS_")
	return strings.ToLower(s)
}

func NormalizeSessionStatus(s string) string {
	s = strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(s)), "SESSION_STATUS_")
	return strings.ToLower(s)
}

func isStreamingStatus(s string) bool {
	switch NormalizeSessionStatus(s) {
	case "queued", "active", "waiting_approval", "paused":
		return true
	default:
		return false
	}
}

func terminalStatus(s string) bool {
	switch NormalizeSessionStatus(s) {
	case "completed", "failed", "aborted", "archived":
		return true
	default:
		return false
	}
}

func failedStatus(s string) bool {
	switch NormalizeSessionStatus(s) {
	case "failed", "aborted":
		return true
	default:
		return false
	}
}

func approvalStatus(s string) bool { return NormalizeSessionStatus(s) == "waiting_approval" }

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func cloneBlock(b Block) Block {
	out := b
	if b.Thinking != nil {
		th := *b.Thinking
		out.Thinking = &th
	}
	if b.Diff != nil {
		d := *b.Diff
		out.Diff = &d
	}
	return out
}

func mergePayloadJSON(old, patch string) string {
	patch = strings.TrimSpace(patch)
	if patch == "" {
		return old
	}
	if !json.Valid([]byte(patch)) {
		return old
	}
	old = strings.TrimSpace(old)
	if old == "" || !json.Valid([]byte(old)) {
		return patch
	}
	var oldObj, newObj map[string]any
	if json.Unmarshal([]byte(old), &oldObj) != nil {
		return patch
	}
	if json.Unmarshal([]byte(patch), &newObj) != nil {
		return patch
	}
	if oldObj == nil || newObj == nil {
		return patch
	}
	for k, v := range newObj {
		oldObj[k] = v
	}
	raw, err := json.Marshal(oldObj)
	if err != nil {
		return patch
	}
	return string(raw)
}
