package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/protocol"
)

// TextRedactor is the subset of protocol.Redactor used by extraction and
// persistence boundaries. protocol.DefaultRedactor satisfies it.
type TextRedactor interface {
	RedactText(input string) (string, []protocol.RedactionFinding)
}

// JSONRedactor is the optional JSON-shaped redaction surface. protocol.Redactor
// implements it; custom test redactors may not.
type JSONRedactor interface {
	RedactJSON(raw []byte) ([]byte, []protocol.RedactionFinding)
}

// redactMetadata scrubs secret material from candidate metadata before persistence.
func redactMetadata(redactor TextRedactor, raw []byte) []byte {
	if jr, ok := redactor.(JSONRedactor); ok {
		out, _ := jr.RedactJSON(raw)
		return ensureJSON(out)
	}
	return ensureJSON(raw)
}

// NoopExtractor intentionally extracts nothing. It is the safe default when no
// model-backed extraction is configured; the queue still drains deterministically.
type NoopExtractor struct{}

// Extract returns an empty result.
func (NoopExtractor) Extract(context.Context, ExtractionInput) (ExtractionResult, error) {
	return ExtractionResult{}, nil
}

var deterministicMarker = regexp.MustCompile(`(?i)^\s*(?:remember|preference|fact)\s*:\s*(.+?)\s*$`)

// DeterministicExtractor is a no-network fallback that turns explicit markers
// ("remember: ...", "preference: ...", "fact: ...") into candidates. It gives
// the queue a working, auditable extractor without any cloud LLM dependency.
type DeterministicExtractor struct {
	// MaxCandidates caps output per run; zero uses 10.
	MaxCandidates int
}

// Extract scans redacted blocks for explicit markers.
func (d DeterministicExtractor) Extract(_ context.Context, input ExtractionInput) (ExtractionResult, error) {
	limit := d.MaxCandidates
	if limit <= 0 {
		limit = 10
	}

	seen := make(map[string]struct{}, limit)
	candidates := make([]Candidate, 0, limit)
	for _, block := range input.Blocks {
		if block.BlockType != "text" {
			continue
		}
		for _, line := range strings.Split(block.Content, "\n") {
			if len(candidates) >= limit {
				break
			}
			match := deterministicMarker.FindStringSubmatch(line)
			if len(match) != 2 {
				continue
			}
			content := strings.TrimSpace(match[1])
			if content == "" || validateContent(content) != nil {
				continue
			}
			key := strings.ToLower(content)
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}

			memoryType := MemoryTypeFact
			importance := int16(6)
			confidence := float32(0.8)
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(line)), "preference") {
				memoryType = MemoryTypePreference
				importance = 7
			}
			if block.Role == "user" {
				confidence = 1.0
			}
			metadata, _ := json.Marshal(map[string]string{
				"extractor":  "deterministic",
				"source":     block.BlockType,
				"message_id": block.MessageID.String(),
			})
			messageID := block.MessageID
			candidates = append(candidates, Candidate{
				MemoryType:      memoryType,
				Content:         content,
				Importance:      importance,
				Confidence:      confidence,
				TrustLevel:      trustForRole(block.Role),
				Metadata:        metadata,
				SourceMessageID: &messageID,
			})
		}
	}
	return ExtractionResult{Candidates: candidates}, nil
}

// trustForRole maps conversation provenance to a trust level. Only explicit user
// statements may become verified; assistant output is always inferred.
func trustForRole(role string) string {
	switch role {
	case "user":
		return TrustVerified
	case "assistant":
		return TrustAgentInferred
	default:
		return TrustUnverified
	}
}

// LLMRequest is the exact payload an ExtractionLLM adapter receives. Input is
// guaranteed to be redacted by LLMExtractor before this struct is built.
type LLMRequest struct {
	WorkspaceID  string
	SystemPrompt string
	Input        string
	ModelID      string
}

// LLMResponse carries raw candidates from a model adapter.
type LLMResponse struct {
	Candidates []Candidate
	TokenUsage []byte
	CostUSD    string
	ModelID    *uuid.UUID
}

// ExtractionLLM is the minimal cloud-LLM adapter. Implementations must treat
// req.Input as untrusted but already redacted; they must never log it verbatim.
type ExtractionLLM interface {
	ExtractCandidates(ctx context.Context, req LLMRequest) (LLMResponse, error)
}

// LLMExtractor adapts an ExtractionLLM into an Extractor with defense-in-depth
// redaction: the worker redacts input, and this adapter redacts again immediately
// before the prompt is assembled, so a mis-wired caller cannot leak secrets.
type LLMExtractor struct {
	LLM          ExtractionLLM
	Redactor     TextRedactor
	SystemPrompt string
	ModelID      *uuid.UUID
	// MaxInputRunes bounds the redacted prompt so one session cannot become an
	// unbounded spend. Zero uses DefaultExtractionInputRunes.
	MaxInputRunes int
	// MaxCandidates caps normalized output. Zero uses 10.
	MaxCandidates int
}

// DefaultExtractionInputRunes is a conservative prompt budget (~6k tokens for
// English/code). Extraction only needs recent context, not the full transcript.
const DefaultExtractionInputRunes = 24000

// Extract redacts input, calls the adapter, and normalizes candidates.
func (l *LLMExtractor) Extract(ctx context.Context, input ExtractionInput) (ExtractionResult, error) {
	if l.LLM == nil {
		return ExtractionResult{}, fmt.Errorf("%w: extraction LLM adapter is not configured", ErrInvalidInput)
	}
	redactor := l.Redactor
	if redactor == nil {
		redactor = protocol.DefaultRedactor
	}
	maxInput := l.MaxInputRunes
	if maxInput <= 0 {
		maxInput = DefaultExtractionInputRunes
	}

	var b strings.Builder
	inputRunes := 0
	for _, block := range input.Blocks {
		if inputRunes >= maxInput {
			break
		}
		content, _ := redactor.RedactText(block.Content)
		content = strings.TrimSpace(content)
		if content == "" {
			continue
		}
		remaining := maxInput - inputRunes
		if remaining <= 0 {
			break
		}
		content = truncateRunes(content, remaining)
		line := fmt.Sprintf("[msg=%s role=%s seq=%d] %s\n", block.MessageID, block.Role, block.SeqIndex, content)
		b.WriteString(line)
		inputRunes += utf8.RuneCountInString(line)
	}
	if strings.TrimSpace(b.String()) == "" {
		return ExtractionResult{}, nil
	}

	systemPrompt := l.SystemPrompt
	if strings.TrimSpace(systemPrompt) == "" {
		systemPrompt = DefaultMemoryExtractionPrompt
	}
	modelID := ""
	if l.ModelID != nil {
		modelID = l.ModelID.String()
	}
	resp, err := l.LLM.ExtractCandidates(ctx, LLMRequest{
		WorkspaceID:  input.WorkspaceID.String(),
		SystemPrompt: systemPrompt,
		Input:        b.String(),
		ModelID:      modelID,
	})
	if err != nil {
		return ExtractionResult{}, err
	}

	out := ExtractionResult{
		TokenUsage: resp.TokenUsage,
		CostUSD:    resp.CostUSD,
		ModelID:    resp.ModelID,
	}
	if out.ModelID == nil {
		out.ModelID = l.ModelID
	}
	limit := l.MaxCandidates
	if limit <= 0 {
		limit = 10
	}
	if limit > MaxExtractionCandidates {
		limit = MaxExtractionCandidates
	}
	for _, c := range resp.Candidates {
		if len(out.Candidates) >= limit {
			break
		}
		if len(strings.TrimSpace(string(c.Metadata))) == 0 || string(c.Metadata) == "{}" {
			c.Metadata = extractionMetadata(modelID)
		} else {
			c.Metadata = mergeExtractionMetadata(c.Metadata, modelID)
		}
		normalized, ok := normalizeCandidate(c, redactor)
		if !ok {
			continue
		}
		// A model may only ever assert inference, never user verification.
		if normalized.TrustLevel == TrustVerified {
			normalized.TrustLevel = TrustAgentInferred
		}
		out.Candidates = append(out.Candidates, normalized)
	}
	return out, nil
}

// truncateRunes returns at most max runes of s without splitting UTF-8 sequences.
func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	count := 0
	for idx := range s {
		if count == max {
			return s[:idx]
		}
		count++
	}
	return s
}

// normalizeCandidate enforces schema-level constraints and redacts candidate
// text before it can reach PostgreSQL.
func normalizeCandidate(c Candidate, redactor TextRedactor) (Candidate, bool) {
	content, _ := redactor.RedactText(c.Content)
	content = strings.TrimSpace(content)
	if validateContent(content) != nil {
		return Candidate{}, false
	}
	c.Content = content
	if !ValidMemoryType(c.MemoryType) {
		c.MemoryType = MemoryTypeFact
	}
	if c.Importance < 1 || c.Importance > 10 {
		c.Importance = 5
	}
	if c.Confidence < 0 || c.Confidence > 1 {
		c.Confidence = 0.5
	}
	if !ValidTrustLevel(c.TrustLevel) {
		c.TrustLevel = TrustUnverified
	}
	c.Metadata = redactMetadata(redactor, c.Metadata)
	if len(c.Embedding) > 0 && len(c.Embedding) != EmbeddingDimensions {
		c.Embedding = nil
	}
	return c, true
}
