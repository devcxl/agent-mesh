package sessions

import (
	"encoding/json"
	"strings"
)

// parseThinking reads the provider reasoning payload. The Hub persists the
// Anthropic signature and the Gemini thought_signature in payload_json; both
// must survive so a multi-turn replay is accepted by the provider.
func parseThinking(payload string) *Thinking {
	payload = strings.TrimSpace(payload)
	if payload == "" {
		return nil
	}
	var doc any
	if err := json.Unmarshal([]byte(payload), &doc); err != nil {
		return nil
	}
	switch v := doc.(type) {
	case string:
		if v == "" {
			return nil
		}
		return &Thinking{Text: v}
	case map[string]any:
		out := &Thinking{
			Provider:         stringValue(v["provider"]),
			Text:             stringValue(v["thinking"]),
			Signature:        stringValue(v["signature"]),
			ThoughtSignature: stringValue(v["thought_signature"]),
		}
		if out.Text == "" {
			out.Text = stringValue(v["text"])
		}
		if nested, ok := v["thinking"].(map[string]any); ok {
			if out.Text == "" {
				out.Text = stringValue(nested["thinking"])
			}
			if out.Signature == "" {
				out.Signature = stringValue(nested["signature"])
			}
			if out.ThoughtSignature == "" {
				out.ThoughtSignature = stringValue(nested["thought_signature"])
			}
			if out.Provider == "" {
				out.Provider = stringValue(nested["provider"])
			}
		}
		if *out == (Thinking{}) {
			return nil
		}
		return out
	default:
		return nil
	}
}

func stringValue(v any) string {
	s, _ := v.(string)
	return s
}
