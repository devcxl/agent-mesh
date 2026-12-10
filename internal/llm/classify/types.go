// Package classify implements the pluggable multi-backend tag classifier that
// turns a redacted task snapshot + workspace tag vocabulary into structured,
// confidence-scored tag suggestions.
//
// Every adapter answers the same decision question ("which existing tags apply
// to this task?") but speaks a different wire protocol:
//
//   - KindSystemOne / KindConsole: TypeSafe System One (noul / choice). Console
//     is the OpenCode-hosted, wire-compatible deployment of the same protocol.
//   - KindGemini: Google Gemini generateContent with responseSchema.
//   - KindChat: OpenAI-compatible chat completions with response_format
//     json_schema (OpenCode Chat gateway).
//   - KindOllama: local Ollama /api/chat with a JSON format schema.
//   - KindAnthropic: Anthropic Messages API with a forced structured tool call.
//
// Adapters never invent tags: unknown names are dropped, and empty/unsafe
// output produces a typed error so the caller can fall back deterministically.
package classify

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Kind identifies one classifier wire protocol / backend family.
type Kind string

const (
	// KindSystemOne is the TypeSafe official System One endpoint.
	KindSystemOne Kind = "typesafe_system_one"
	// KindConsole is the OpenCode Console System One endpoint (wire compatible).
	KindConsole Kind = "opencode_console_systemone"
	// KindGemini is Google Gemini with native responseSchema structured output.
	KindGemini Kind = "gemini"
	// KindChat is an OpenAI-compatible chat completion endpoint with json_schema.
	KindChat Kind = "opencode_chat"
	// KindOllama is a local (internal network) Ollama /api/chat endpoint.
	KindOllama Kind = "ollama"
	// KindAnthropic is the Anthropic Messages API with a forced tool call.
	KindAnthropic Kind = "anthropic"
)

// Strategy mirrors tag_classification_policies.strategy.
type Strategy string

const (
	// StrategyPerTagNoul asks one noul question per tag (System One).
	StrategyPerTagNoul Strategy = "per_tag_noul"
	// StrategySingleChoice asks for the single best tag (System One choice).
	StrategySingleChoice Strategy = "single_choice"
	// StrategyJSONMultiLabel asks an LLM for a JSON suggestions array.
	StrategyJSONMultiLabel Strategy = "json_multi_label"
)

// Valid reports whether s is a known strategy.
func (s Strategy) Valid() bool {
	switch s {
	case StrategyPerTagNoul, StrategySingleChoice, StrategyJSONMultiLabel:
		return true
	default:
		return false
	}
}

// Config configures one adapter instance. Credentials are provided already
// decrypted by the Hub vault; this package never reads the database.
type Config struct {
	ModelCode    string
	BaseURL      string
	APIKey       string
	ExtraHeaders map[string]string
	HTTPClient   *http.Client
	// MaxResponseBytes bounds upstream response bodies (default 1 MiB).
	MaxResponseBytes int64
}

// Tag is one existing workspace tag offered to the classifier.
type Tag struct {
	ID          uuid.UUID
	Name        string
	Description string
}

// Subject is the redacted task content sent to a provider. Secrets must already
// be removed by the caller; adapters never persist or log this value.
type Subject struct {
	Title          string
	Description    string
	ColumnName     string
	ColumnCategory string
	Priority       string
}

// Request is the provider-neutral classification input.
type Request struct {
	Strategy               Strategy
	Subject                Subject
	Tags                   []Tag
	MinConfidence          float64
	MaxTags                int
	AllowNewTagSuggestions bool
	MaxQuestionsPerRequest int
}

// Suggestion is a validated, thresholded tag suggestion.
type Suggestion struct {
	TagID        uuid.UUID // uuid.Nil for an unconfirmed new-tag draft
	TagName      string
	ProposedName string
	Confidence   float64
	Reason       string
}

// TokenUsage is the token accounting reported by the provider, if any.
type TokenUsage struct {
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
}

// Result is a validated classification result.
type Result struct {
	Suggestions    []Suggestion
	ModelCode      string
	TokenUsage     TokenUsage
	Latency        time.Duration
	DroppedUnknown []string
}

// Adapter classifies a redacted Subject against an existing tag vocabulary.
type Adapter interface {
	Kind() Kind
	Classify(ctx context.Context, req Request) (Result, error)
}

// ErrorKind is a stable, provider-independent failure category.
type ErrorKind string

const (
	ErrorTransport   ErrorKind = "transport"
	ErrorTimeout     ErrorKind = "timeout"
	ErrorRateLimit   ErrorKind = "rate_limit"
	ErrorAuth        ErrorKind = "auth"
	ErrorUpstream    ErrorKind = "upstream"
	ErrorInvalid     ErrorKind = "invalid_output"
	ErrorConfig      ErrorKind = "config"
	ErrorUnsupported ErrorKind = "unsupported"
)

// Error is a typed classifier failure with deterministic retry semantics.
type Error struct {
	Kind       ErrorKind
	Provider   string
	StatusCode int
	Code       string
	Message    string
	Retryable  bool
	RetryAfter time.Duration
	Err        error
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("classify: ")
	if e.Provider != "" {
		b.WriteString(e.Provider)
		b.WriteString(" ")
	}
	b.WriteString(string(e.Kind))
	if e.StatusCode > 0 {
		fmt.Fprintf(&b, " (status=%d", e.StatusCode)
		if e.Code != "" {
			fmt.Fprintf(&b, ", code=%s", e.Code)
		}
		b.WriteString(")")
	} else if e.Code != "" {
		fmt.Fprintf(&b, " (code=%s)", e.Code)
	}
	if e.Message != "" {
		b.WriteString(": ")
		b.WriteString(e.Message)
	}
	if e.Err != nil {
		b.WriteString(": ")
		b.WriteString(e.Err.Error())
	}
	return b.String()
}

func (e *Error) Unwrap() error { return e.Err }

// IsRetryable reports whether err is a transient failure worth retrying against
// the same model (429, 5xx, transport, timeout).
func IsRetryable(err error) bool {
	var ce *Error
	if errors.As(err, &ce) {
		return ce.Retryable
	}
	return false
}

// RetryAfter extracts an upstream Retry-After hint, if any.
func RetryAfter(err error) time.Duration {
	var ce *Error
	if errors.As(err, &ce) {
		return ce.RetryAfter
	}
	return 0
}

// ErrorCode maps err to the machine error_code persisted on the queue row.
// The mapping is deterministic and stable for dashboards/alerting.
func ErrorCode(err error) string {
	if err == nil {
		return ""
	}
	var ce *Error
	if !errors.As(err, &ce) {
		return "classification_failed"
	}
	switch ce.Kind {
	case ErrorTimeout:
		return "model_timeout"
	case ErrorRateLimit:
		return "provider_rate_limited"
	case ErrorAuth:
		return "provider_auth_failed"
	case ErrorUpstream:
		if ce.StatusCode >= 500 {
			return "provider_unavailable"
		}
		return "provider_rejected"
	case ErrorInvalid:
		return "invalid_model_output"
	case ErrorConfig:
		return "classifier_config_invalid"
	case ErrorUnsupported:
		return "classifier_unsupported"
	case ErrorTransport:
		return "provider_transport_error"
	default:
		return "classification_failed"
	}
}

// WrapConfig wraps an adapter construction/validation failure.
func WrapConfig(provider string, err error) error {
	return &Error{Kind: ErrorConfig, Provider: provider, Message: "invalid classifier configuration", Err: err}
}

// NewAdapter builds the adapter for kind. Unknown kinds fail with ErrorUnsupported.
func NewAdapter(kind Kind, cfg Config) (Adapter, error) {
	switch kind {
	case KindSystemOne:
		return NewSystemOne(providerTypeTypesafe, cfg), nil
	case KindConsole:
		return NewSystemOne(providerTypeOpenCode, cfg), nil
	case KindGemini:
		return NewGemini(cfg), nil
	case KindChat:
		return NewChat(cfg), nil
	case KindOllama:
		return NewOllama(cfg), nil
	case KindAnthropic:
		return NewAnthropic(cfg), nil
	default:
		return nil, &Error{Kind: ErrorUnsupported, Message: fmt.Sprintf("unknown classifier kind %q", kind)}
	}
}
