package classify

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
)

const (
	defaultMaxTags       = 5
	maxReasonRunes       = 500
	maxTagNameRunes      = 64
	maxSuggestionEntries = 256
	schemaVersion        = "tag_suggestions_v1"
)

// BuildSubjectText renders the redacted task snapshot for a provider. It is the
// single source of truth for the state string so all backends see identical
// content (no code, credentials, attachments or session history).
func BuildSubjectText(subject Subject) string {
	var b strings.Builder
	writeField := func(label, value string) {
		value = strings.TrimSpace(value)
		if value == "" {
			return
		}
		b.WriteString(label)
		b.WriteString("：")
		b.WriteString(value)
		b.WriteString("\n")
	}
	writeField("标题", subject.Title)
	writeField("描述", subject.Description)
	if subject.ColumnName != "" {
		column := subject.ColumnName
		if subject.ColumnCategory != "" {
			column += "（" + subject.ColumnCategory + "）"
		}
		writeField("看板列", column)
	}
	writeField("优先级", subject.Priority)
	return strings.TrimRight(b.String(), "\n")
}

// BuildInstructions renders the system prompt for structured LLM backends.
func BuildInstructions(req Request) string {
	var b strings.Builder
	b.WriteString("你是任务标签分类器。只能从给定标签中选择，不要创造新标签")
	if req.AllowNewTagSuggestions {
		b.WriteString("（除非确有需要，可用 proposed_name 提出新标签草稿，但不要声称它已存在）")
	}
	b.WriteString("。只输出 JSON，不要输出解释或 Markdown。\n\n可用标签：\n")
	tags := append([]Tag(nil), req.Tags...)
	sort.Slice(tags, func(i, j int) bool {
		if tags[i].Name != tags[j].Name {
			return tags[i].Name < tags[j].Name
		}
		return tags[i].ID.String() < tags[j].ID.String()
	})
	for _, tag := range tags {
		b.WriteString("- ")
		b.WriteString(tag.Name)
		if desc := strings.TrimSpace(tag.Description); desc != "" {
			b.WriteString("：")
			b.WriteString(desc)
		}
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "\n规则：最多返回 %d 个标签；confidence 为 0 到 1 的小数；reason 不超过 %d 字。\n",
		effectiveMaxTags(req.MaxTags), maxReasonRunes)
	b.WriteString(`输出格式：{"suggestions":[{"tag_name":"标签名","confidence":0.9,"reason":"依据"}]}`)
	return b.String()
}

// SuggestionsSchema returns the JSON Schema used by structured backends. The
// root is an object so OpenAI-compatible strict mode and Gemini both accept it;
// ParseContent also tolerates a bare array for lenient local models.
func SuggestionsSchema(tags []Tag) map[string]any {
	entry := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"tag_name":      map[string]any{"type": "string", "maxLength": maxTagNameRunes},
			"confidence":    map[string]any{"type": "number", "minimum": 0, "maximum": 1},
			"reason":        map[string]any{"type": "string", "maxLength": maxReasonRunes},
			"proposed_name": map[string]any{"type": "string", "maxLength": maxTagNameRunes},
		},
		// OpenAI strict json_schema requires every property to be listed; local
		// models simply emit empty strings for the optional ones.
		"required":             []string{"tag_name", "confidence", "reason", "proposed_name"},
		"additionalProperties": false,
	}
	// Constrain the vocabulary when it is small enough to stay under provider
	// enum limits. Large vocabularies fall back to a free-form string.
	if len(tags) > 0 && len(tags) <= 100 {
		names := make([]string, 0, len(tags))
		for _, tag := range tags {
			if name := strings.TrimSpace(tag.Name); name != "" {
				names = append(names, name)
			}
		}
		sort.Strings(names)
		if len(names) > 0 {
			entry["properties"].(map[string]any)["tag_name"] = map[string]any{
				"type": "string", "enum": names,
			}
		}
	}
	return map[string]any{
		"$schema": "https://json-schema.org/draft/2020-12/schema",
		"title":   schemaVersion,
		"type":    "object",
		"properties": map[string]any{
			"suggestions": map[string]any{
				"type":     "array",
				"maxItems": 20,
				"items":    entry,
			},
		},
		"required":             []string{"suggestions"},
		"additionalProperties": false,
	}
}

func effectiveMaxTags(maxTags int) int {
	if maxTags <= 0 {
		return defaultMaxTags
	}
	if maxTags > 20 {
		return 20
	}
	return maxTags
}

// suggestionEntry is the provider-independent scored candidate fed into the
// shared normaliser (JSON adapters and System One both converge here).
type suggestionEntry struct {
	name       string
	confidence float64
	reason     string
	proposed   string
}

type rawSuggestion struct {
	TagName      string          `json:"tag_name"`
	Confidence   json.RawMessage `json:"confidence"`
	Reason       string          `json:"reason"`
	ProposedName string          `json:"proposed_name"`
}

// ParseContent validates a provider JSON payload (object wrapper or bare array)
// against the suggestion contract and resolves tag names to workspace tag IDs.
//
// Structural violations are hard failures (ErrorInvalid) so the caller can fall
// back to another model. Unknown tag names are dropped and reported: a model may
// not invent vocabulary. Below-threshold suggestions are dropped, duplicates are
// collapsed to the highest confidence, and the list is capped at MaxTags.
func ParseContent(raw []byte, req Request) ([]Suggestion, []string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil, invalidOutput("empty model output", nil)
	}

	var entries []rawSuggestion
	if trimmed[0] == '[' {
		if err := json.Unmarshal(trimmed, &entries); err != nil {
			return nil, nil, invalidOutput("model output is not a suggestion array", err)
		}
	} else {
		var wrapper struct {
			Suggestions json.RawMessage `json:"suggestions"`
		}
		if err := json.Unmarshal(trimmed, &wrapper); err != nil {
			return nil, nil, invalidOutput("model output is not valid JSON", err)
		}
		if len(wrapper.Suggestions) == 0 {
			return nil, nil, invalidOutput("model output is missing the suggestions field", nil)
		}
		if err := json.Unmarshal(wrapper.Suggestions, &entries); err != nil {
			return nil, nil, invalidOutput("suggestions is not an array", err)
		}
	}
	if len(entries) > maxSuggestionEntries {
		return nil, nil, invalidOutput("model returned too many suggestion entries", nil)
	}

	converted := make([]suggestionEntry, 0, len(entries))
	for _, entry := range entries {
		confidence, ok := parseConfidence(entry.Confidence)
		if !ok {
			return nil, nil, invalidOutput("suggestion confidence must be a number in [0,1]", nil)
		}
		name := strings.TrimSpace(entry.TagName)
		if name == "" {
			return nil, nil, invalidOutput("suggestion tag_name must not be empty", nil)
		}
		converted = append(converted, suggestionEntry{
			name:       truncateRunes(name, maxTagNameRunes),
			confidence: confidence,
			reason:     truncateRunes(strings.TrimSpace(entry.Reason), maxReasonRunes),
			proposed:   truncateRunes(strings.TrimSpace(entry.ProposedName), maxTagNameRunes),
		})
	}
	return normalizeEntries(converted, req)
}

// parseEntries normalises already-scored candidates (System One answers) with
// the same rules as JSON model output.
func parseEntries(entries []suggestionEntry, req Request) ([]Suggestion, []string, error) {
	if len(entries) == 0 {
		return nil, nil, nil
	}
	return normalizeEntries(entries, req)
}

// normalizeEntries applies the vocabulary join, threshold, dedupe, draft and cap
// rules. It is the deterministic fallback shared by every adapter.
func normalizeEntries(entries []suggestionEntry, req Request) ([]Suggestion, []string, error) {
	byName := make(map[string]Tag, len(req.Tags))
	for _, tag := range req.Tags {
		name := strings.TrimSpace(tag.Name)
		if name == "" {
			continue
		}
		byName[name] = tag
	}

	minConfidence := req.MinConfidence
	if minConfidence < 0 {
		minConfidence = 0
	}
	if minConfidence > 1 {
		minConfidence = 1
	}

	best := make(map[uuid.UUID]Suggestion, len(entries))
	drafts := make([]Suggestion, 0, len(entries))
	seenDraft := make(map[string]struct{})
	var dropped []string

	for _, entry := range entries {
		if entry.confidence < 0 || entry.confidence > 1 {
			return nil, nil, invalidOutput("suggestion confidence must be in [0,1]", nil)
		}
		tag, known := resolveTag(entry.name, byName)
		if !known {
			dropped = append(dropped, entry.name)
			if !req.AllowNewTagSuggestions || entry.confidence < minConfidence {
				continue
			}
			proposed := entry.proposed
			if proposed == "" {
				proposed = entry.name
			}
			proposed = strings.TrimSpace(proposed)
			if proposed == "" {
				continue
			}
			if _, dup := seenDraft[proposed]; dup {
				continue
			}
			seenDraft[proposed] = struct{}{}
			drafts = append(drafts, Suggestion{
				TagName:      proposed,
				ProposedName: proposed,
				Confidence:   entry.confidence,
				Reason:       entry.reason,
			})
			continue
		}
		if entry.confidence < minConfidence {
			continue
		}
		existing, ok := best[tag.ID]
		if !ok || entry.confidence > existing.Confidence {
			best[tag.ID] = Suggestion{
				TagID:      tag.ID,
				TagName:    tag.Name,
				Confidence: entry.confidence,
				Reason:     entry.reason,
			}
		}
	}

	suggestions := make([]Suggestion, 0, len(best)+len(drafts))
	for _, suggestion := range best {
		suggestions = append(suggestions, suggestion)
	}
	sort.Slice(suggestions, func(i, j int) bool {
		if suggestions[i].Confidence != suggestions[j].Confidence {
			return suggestions[i].Confidence > suggestions[j].Confidence
		}
		return suggestions[i].TagName < suggestions[j].TagName
	})
	sort.Slice(drafts, func(i, j int) bool {
		if drafts[i].Confidence != drafts[j].Confidence {
			return drafts[i].Confidence > drafts[j].Confidence
		}
		return drafts[i].TagName < drafts[j].TagName
	})
	suggestions = append(suggestions, drafts...)
	if max := effectiveMaxTags(req.MaxTags); len(suggestions) > max {
		suggestions = suggestions[:max]
	}
	return suggestions, dropped, nil
}

// resolveTag prefers an exact name match, then a case-insensitive match that is
// unambiguous within the vocabulary (models routinely change casing).
func resolveTag(name string, byName map[string]Tag) (Tag, bool) {
	if tag, ok := byName[name]; ok {
		return tag, true
	}
	var match Tag
	found := 0
	for candidate, tag := range byName {
		if strings.EqualFold(candidate, name) {
			match = tag
			found++
		}
	}
	return match, found == 1
}

func parseConfidence(raw json.RawMessage) (float64, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return 0, false
	}
	var number json.Number
	if err := json.Unmarshal(raw, &number); err != nil {
		return 0, false
	}
	value, err := number.Float64()
	if err != nil || value < 0 || value > 1 {
		return 0, false
	}
	return value, true
}

func truncateRunes(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	return string(runes[:limit])
}

func invalidOutput(message string, cause error) error {
	return &Error{Kind: ErrorInvalid, Code: "invalid_model_output", Message: message, Err: cause}
}
