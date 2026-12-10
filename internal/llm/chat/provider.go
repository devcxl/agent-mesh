package chat

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/devcxl/agent-mesh/internal/protocol"
)

const (
	// maxStreamLineBytes bounds a single SSE/NDJSON frame to 4 MiB to protect Hub memory.
	maxStreamLineBytes = 4 * 1024 * 1024
	// maxErrorBodyBytes bounds upstream error response reads to 64 KiB.
	maxErrorBodyBytes = 64 * 1024
	// defaultStreamBufferSize is the buffered channel capacity for StreamEvent delivery.
	defaultStreamBufferSize = 32
)

var (
	ErrUnsupportedProvider = errors.New("chat: unsupported provider type")
	ErrInvalidRequest      = errors.New("chat: invalid chat request")
	ErrStreamUnexpectedEOF = errors.New("chat: stream ended without completion event")
	// ErrUnsupportedAttachment reports an attachment content block that the
	// adapter cannot forward. ChatBlock only carries an attachment ID reference,
	// not image/PDF bytes, so a provider-neutral adapter cannot build native
	// multimodal parts (OpenAI image_url, Anthropic image, Gemini inlineData).
	// Callers must inline attachment content before calling StreamChat; silently
	// downgrading an image/PDF to text would let the model answer about content
	// it never received.
	ErrUnsupportedAttachment = errors.New("chat: attachment content blocks require inlined bytes")
)

// Provider is the unified streaming interface implemented by all Hub LLM adapters.
type Provider interface {
	StreamChat(ctx context.Context, req ChatRequest) (<-chan StreamEvent, error)
}

// ProviderConfig configures an upstream LLM HTTP streaming adapter.
type ProviderConfig struct {
	ProviderType string
	BaseURL      string
	APIKey       string
	ExtraHeaders map[string]string
	HTTPClient   *http.Client
}

// NewProvider constructs a streaming Provider adapter for cfg.ProviderType.
func NewProvider(cfg ProviderConfig) (Provider, error) {
	switch strings.ToLower(strings.TrimSpace(cfg.ProviderType)) {
	case "anthropic":
		return NewAnthropicProvider(cfg), nil
	case "openai_compatible", "typesafe", "opencode":
		return NewOpenAIProvider(cfg), nil
	case "google":
		return NewGeminiProvider(cfg), nil
	case "ollama":
		return NewOllamaProvider(cfg), nil
	default:
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedProvider, cfg.ProviderType)
	}
}

// validateAttachments rejects attachment blocks instead of silently replacing
// them with a text placeholder. ChatBlock has no MIME type or byte source, so an
// adapter cannot build a real multimodal part; failing loudly is required to
// avoid sending an image/PDF reference the model silently cannot read.
func validateAttachments(provider string, messages []ChatMessage) error {
	for mi, m := range messages {
		for bi, b := range m.Blocks {
			if b.Type != protocol.BlockTypeAttachment {
				continue
			}
			id := strings.TrimSpace(b.AttachmentID)
			if id == "" {
				return fmt.Errorf("%w: %s messages[%d].blocks[%d]: attachment block is missing attachment_id",
					ErrInvalidRequest, provider, mi, bi)
			}
			return fmt.Errorf("%w: %s cannot forward attachment %q (messages[%d].blocks[%d]); inline image/PDF bytes or drop the block",
				ErrUnsupportedAttachment, provider, id, mi, bi)
		}
	}
	return nil
}

// ChatRequest is the provider-neutral input for a single LLM streaming turn.
type ChatRequest struct {
	ModelCode            string
	SystemPrompt         string
	Messages             []ChatMessage
	Tools                []ToolDefinition
	Temperature          *float64
	MaxOutputTokens      int32
	EnablePromptCache    bool
	EnableThinking       bool
	ThinkingBudgetTokens int32
}

// ChatMessage represents a single turn in conversation history.
type ChatMessage struct {
	Role   string // "system", "user", "assistant", "tool"
	Blocks []ChatBlock
}

// ChatBlock is a structured content block within a ChatMessage.
type ChatBlock struct {
	Type             protocol.BlockType
	Text             string
	Thinking         string
	Signature        string // Anthropic thinking cryptographic signature
	ThoughtSignature string // Google Gemini thought_signature
	ToolCallID       string
	ToolName         string
	ArgumentsJSON    string
	ResultJSON       string
	IsError          bool
	AttachmentID     string
}

// ToolDefinition declares a callable tool schema to the model.
type ToolDefinition struct {
	Name            string
	Description     string
	InputSchemaJSON []byte
}

// EventType identifies the kind of incremental event emitted by StreamChat.
type EventType string

const (
	EventTextDelta     EventType = "text_delta"
	EventThinkingDelta EventType = "thinking_delta"
	EventToolUseDelta  EventType = "tool_use_delta"
	EventUsage         EventType = "usage"
	EventCompleted     EventType = "completed"
	EventError         EventType = "error"
)

// TokenUsage holds integer token counts reported by the upstream provider.
type TokenUsage struct {
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
}

// StreamEvent represents a single normalized streaming event from any LLM adapter.
type StreamEvent struct {
	Type               EventType
	Text               string
	Thinking           string
	Provider           string
	Signature          string
	ThoughtSignature   string
	ToolCallID         string
	ToolName           string
	ArgumentsJSONDelta string
	ToolCallComplete   bool
	Usage              *TokenUsage
	StopReason         string
	Error              error
}

// ProviderError represents a structured HTTP or upstream error from an LLM provider.
type ProviderError struct {
	Provider   string
	StatusCode int
	Code       string
	Message    string
	Retryable  bool
	RetryAfter time.Duration
}

func (e *ProviderError) Error() string {
	if e == nil {
		return ""
	}
	if e.StatusCode > 0 {
		return fmt.Sprintf("%s error (status=%d, code=%s, retryable=%v): %s",
			e.Provider, e.StatusCode, e.Code, e.Retryable, e.Message)
	}
	return fmt.Sprintf("%s error (code=%s, retryable=%v): %s",
		e.Provider, e.Code, e.Retryable, e.Message)
}

// IsRetryable reports whether err is a transient/rate-limit/5xx provider error eligible for backoff retry.
func IsRetryable(err error) bool {
	if err == nil {
		return false
	}
	var pe *ProviderError
	if errors.As(err, &pe) {
		return pe.Retryable
	}
	return false
}

// RetryAfterDelay extracts any upstream Retry-After hint from err.
func RetryAfterDelay(err error) time.Duration {
	var pe *ProviderError
	if errors.As(err, &pe) && pe.RetryAfter > 0 {
		return pe.RetryAfter
	}
	return 0
}

func defaultHTTPClient(c *http.Client) *http.Client {
	if c != nil {
		return c
	}
	return &http.Client{
		Transport: http.DefaultTransport,
	}
}

func applyExtraHeaders(dst http.Header, extra map[string]string) {
	for k, v := range extra {
		if strings.TrimSpace(k) == "" {
			continue
		}
		dst.Set(k, v)
	}
}

func isRetryableStatusCode(code int) bool {
	return code == http.StatusTooManyRequests ||
		code == http.StatusRequestTimeout ||
		code == http.StatusConflict ||
		(code >= 500 && code <= 599)
}

func parseRetryAfterHeader(h http.Header) time.Duration {
	raw := strings.TrimSpace(h.Get("Retry-After"))
	if raw == "" {
		return 0
	}
	if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(raw); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

func readErrorBody(r io.Reader) string {
	b, _ := io.ReadAll(io.LimitReader(r, maxErrorBodyBytes))
	return strings.TrimSpace(string(b))
}

func sendStreamEvent(ctx context.Context, ch chan<- StreamEvent, ev StreamEvent) bool {
	select {
	case ch <- ev:
		return true
	case <-ctx.Done():
		return false
	}
}

type sseFrame struct {
	Event string
	Data  string
}

// parseSSEStream reads standard text/event-stream frames from r and invokes fn for each
// non-empty event frame until EOF, error, or context cancellation.
func parseSSEStream(ctx context.Context, r io.Reader, fn func(sseFrame) (stop bool, err error)) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), maxStreamLineBytes)

	var eventName string
	var dataLines []string

	flush := func() (bool, error) {
		if eventName == "" && len(dataLines) == 0 {
			return false, nil
		}
		frame := sseFrame{
			Event: eventName,
			Data:  strings.Join(dataLines, "\n"),
		}
		eventName = ""
		dataLines = dataLines[:0]
		if frame.Data == "" && frame.Event == "" {
			return false, nil
		}
		return fn(frame)
	}

	for scanner.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if line == "" {
			stop, err := flush()
			if err != nil {
				return err
			}
			if stop {
				return nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, val, hasColon := strings.Cut(line, ":")
		if hasColon && strings.HasPrefix(val, " ") {
			val = val[1:]
		}
		switch field {
		case "event":
			eventName = val
		case "data":
			dataLines = append(dataLines, val)
		}
	}

	if err := scanner.Err(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	if eventName != "" || len(dataLines) > 0 {
		_, err := flush()
		return err
	}
	return nil
}

// parseNDJSONStream reads newline-delimited JSON lines from r and invokes fn for each non-empty line.
func parseNDJSONStream(ctx context.Context, r io.Reader, fn func([]byte) (stop bool, err error)) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), maxStreamLineBytes)

	for scanner.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		stop, err := fn(line)
		if err != nil {
			return err
		}
		if stop {
			return nil
		}
	}
	if err := scanner.Err(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	return nil
}
