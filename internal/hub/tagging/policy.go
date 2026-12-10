package tagging

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/llm/classify"
)

const snapshotSchemaV1 = "tag-classification-input.v1"

// InputSnapshot is the frozen tag-classification-input.v1 document produced by
// tag_classification_input_snapshot. The worker classifies exactly this content
// so complete_tag_classification_run's stale check can compare hashes.
type InputSnapshot struct {
	Schema         string         `json:"schema"`
	Task           SnapshotTask   `json:"task"`
	Policy         SnapshotPolicy `json:"policy"`
	VocabularyHash string         `json:"vocabulary_hash"`
}

// SnapshotTask mirrors the task slice of the frozen snapshot.
type SnapshotTask struct {
	ID          string         `json:"id"`
	WorkspaceID string         `json:"workspace_id"`
	Title       string         `json:"title"`
	Description string         `json:"description"`
	Column      SnapshotColumn `json:"column"`
	Priority    string         `json:"priority"`
	Archived    bool           `json:"archived"`
}

// SnapshotColumn is the board-column identity frozen into the snapshot.
type SnapshotColumn struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Category string `json:"category"`
}

// SnapshotPolicy is the completion-relevant policy slice of the snapshot.
type SnapshotPolicy struct {
	ID                     string  `json:"id"`
	Hash                   string  `json:"hash"`
	ClassifierKind         string  `json:"classifier_kind"`
	Strategy               string  `json:"strategy"`
	ModelID                *string `json:"model_id"`
	MinConfidence          float64 `json:"min_confidence"`
	MaxTags                int     `json:"max_tags"`
	AutoApply              bool    `json:"auto_apply"`
	AllowNewTagSuggestions bool    `json:"allow_new_tag_suggestions"`
}

// ParseInputSnapshot validates and decodes a frozen v1 snapshot.
func ParseInputSnapshot(raw []byte) (*InputSnapshot, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("%w: empty snapshot", ErrInvalidSnapshot)
	}
	var snapshot InputSnapshot
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidSnapshot, err)
	}
	if snapshot.Schema != snapshotSchemaV1 {
		return nil, fmt.Errorf("%w: unsupported schema %q", ErrInvalidSnapshot, snapshot.Schema)
	}
	if _, err := uuid.Parse(snapshot.Task.ID); err != nil {
		return nil, fmt.Errorf("%w: task.id is not a UUID", ErrInvalidSnapshot)
	}
	if _, err := uuid.Parse(snapshot.Policy.ID); err != nil {
		return nil, fmt.Errorf("%w: policy.id is not a UUID", ErrInvalidSnapshot)
	}
	if snapshot.Policy.ModelID != nil && strings.TrimSpace(*snapshot.Policy.ModelID) != "" {
		if _, err := uuid.Parse(*snapshot.Policy.ModelID); err != nil {
			return nil, fmt.Errorf("%w: policy.model_id is not a UUID", ErrInvalidSnapshot)
		}
	}
	if !classify.Strategy(snapshot.Policy.Strategy).Valid() {
		return nil, fmt.Errorf("%w: unsupported strategy %q", ErrInvalidSnapshot, snapshot.Policy.Strategy)
	}
	if snapshot.Policy.MinConfidence < 0 || snapshot.Policy.MinConfidence > 1 {
		return nil, fmt.Errorf("%w: min_confidence out of range", ErrInvalidSnapshot)
	}
	return &snapshot, nil
}

// Subject converts the frozen task slice into the redacted classification input.
func (s *InputSnapshot) Subject() classify.Subject {
	return classify.Subject{
		Title:          s.Task.Title,
		Description:    s.Task.Description,
		ColumnName:     s.Task.Column.Name,
		ColumnCategory: s.Task.Column.Category,
		Priority:       s.Task.Priority,
	}
}

type policyMetadata struct {
	FallbackModelIDs        []string `json:"fallback_model_ids"`
	MaxQuestionsPerRequest  *int     `json:"max_questions_per_request"`
	TimeoutSeconds          *float64 `json:"timeout_seconds"`
	RetryAttempts           *int     `json:"retry_attempts"`
	RetryBaseDelayMillis    *int     `json:"retry_base_delay_ms"`
	RetryMaxDelayMillis     *int     `json:"retry_max_delay_ms"`
	CircuitFailureThreshold *int     `json:"circuit_failure_threshold"`
	CircuitOpenSeconds      *int     `json:"circuit_open_seconds"`
	MaxInputRunes           *int     `json:"max_input_chars"`
}

// ParseRuntimeConfig decodes policy.metadata into bounded classification knobs.
// Invalid values are hard errors: silently clamping a typo would make provider
// spend and retry behaviour unpredictable.
func ParseRuntimeConfig(metadata []byte) (RuntimeConfig, error) {
	cfg := RuntimeConfig{
		MaxQuestionsPerRequest:  DefaultMaxQuestionsPerRequest,
		Timeout:                 DefaultTimeoutSeconds * time.Second,
		RetryAttempts:           DefaultRetryAttempts,
		RetryBaseDelay:          DefaultRetryBaseDelay,
		RetryMaxDelay:           DefaultRetryMaxDelay,
		CircuitFailureThreshold: DefaultCircuitFailureThreshold,
		CircuitOpenDuration:     DefaultCircuitOpenSeconds * time.Second,
		MaxInputRunes:           DefaultMaxInputRunes,
	}
	trimmed := strings.TrimSpace(string(metadata))
	if trimmed == "" || trimmed == "null" || trimmed == "{}" {
		return cfg, nil
	}
	var raw policyMetadata
	decoder := json.NewDecoder(strings.NewReader(trimmed))
	if err := decoder.Decode(&raw); err != nil {
		return RuntimeConfig{}, fmt.Errorf("%w: policy metadata is not valid JSON: %v", ErrInvalidInput, err)
	}
	for _, value := range raw.FallbackModelIDs {
		id, err := uuid.Parse(strings.TrimSpace(value))
		if err != nil {
			return RuntimeConfig{}, fmt.Errorf("%w: fallback_model_ids contains %q", ErrInvalidInput, value)
		}
		if id == uuid.Nil {
			return RuntimeConfig{}, fmt.Errorf("%w: fallback_model_ids contains a nil UUID", ErrInvalidInput)
		}
		cfg.FallbackModelIDs = append(cfg.FallbackModelIDs, id)
	}
	if raw.MaxQuestionsPerRequest != nil {
		if *raw.MaxQuestionsPerRequest < 1 || *raw.MaxQuestionsPerRequest > 128 {
			return RuntimeConfig{}, fmt.Errorf("%w: max_questions_per_request must be 1..128", ErrInvalidInput)
		}
		cfg.MaxQuestionsPerRequest = *raw.MaxQuestionsPerRequest
	}
	if raw.TimeoutSeconds != nil {
		if *raw.TimeoutSeconds < 1 || *raw.TimeoutSeconds > 120 {
			return RuntimeConfig{}, fmt.Errorf("%w: timeout_seconds must be 1..120", ErrInvalidInput)
		}
		cfg.Timeout = time.Duration(*raw.TimeoutSeconds * float64(time.Second))
	}
	if raw.RetryAttempts != nil {
		if *raw.RetryAttempts < 1 || *raw.RetryAttempts > 3 {
			return RuntimeConfig{}, fmt.Errorf("%w: retry_attempts must be 1..3", ErrInvalidInput)
		}
		cfg.RetryAttempts = *raw.RetryAttempts
	}
	if raw.RetryBaseDelayMillis != nil {
		if *raw.RetryBaseDelayMillis < 1 || *raw.RetryBaseDelayMillis > 30000 {
			return RuntimeConfig{}, fmt.Errorf("%w: retry_base_delay_ms must be 1..30000", ErrInvalidInput)
		}
		cfg.RetryBaseDelay = time.Duration(*raw.RetryBaseDelayMillis) * time.Millisecond
	}
	if raw.RetryMaxDelayMillis != nil {
		if *raw.RetryMaxDelayMillis < 1 || *raw.RetryMaxDelayMillis > 60000 {
			return RuntimeConfig{}, fmt.Errorf("%w: retry_max_delay_ms must be 1..60000", ErrInvalidInput)
		}
		cfg.RetryMaxDelay = time.Duration(*raw.RetryMaxDelayMillis) * time.Millisecond
	}
	if raw.CircuitFailureThreshold != nil {
		if *raw.CircuitFailureThreshold < 1 || *raw.CircuitFailureThreshold > 20 {
			return RuntimeConfig{}, fmt.Errorf("%w: circuit_failure_threshold must be 1..20", ErrInvalidInput)
		}
		cfg.CircuitFailureThreshold = *raw.CircuitFailureThreshold
	}
	if raw.CircuitOpenSeconds != nil {
		if *raw.CircuitOpenSeconds < 30 || *raw.CircuitOpenSeconds > 3600 {
			return RuntimeConfig{}, fmt.Errorf("%w: circuit_open_seconds must be 30..3600", ErrInvalidInput)
		}
		cfg.CircuitOpenDuration = time.Duration(*raw.CircuitOpenSeconds) * time.Second
	}
	if raw.MaxInputRunes != nil {
		if *raw.MaxInputRunes < 256 || *raw.MaxInputRunes > 32000 {
			return RuntimeConfig{}, fmt.Errorf("%w: max_input_chars must be 256..32000", ErrInvalidInput)
		}
		cfg.MaxInputRunes = *raw.MaxInputRunes
	}
	if cfg.RetryMaxDelay < cfg.RetryBaseDelay {
		cfg.RetryMaxDelay = cfg.RetryBaseDelay
	}
	return cfg, nil
}

// AdapterKind maps a policy's (classifier_kind, strategy) plus the resolved
// provider_type to a concrete adapter family. The mapping is intentionally
// strict: a decision model never silently becomes a chat model.
func AdapterKind(classifierKind, strategy, providerType string) (classify.Kind, error) {
	providerType = strings.ToLower(strings.TrimSpace(providerType))
	classifierKind = strings.ToLower(strings.TrimSpace(classifierKind))
	strategy = strings.ToLower(strings.TrimSpace(strategy))

	switch classifierKind {
	case "typesafe_systemone":
		if strategy != string(classify.StrategyPerTagNoul) && strategy != string(classify.StrategySingleChoice) {
			return "", fmt.Errorf("%w: %s cannot use strategy %q", ErrUnsupportedClassifier, classifierKind, strategy)
		}
		switch providerType {
		case "typesafe":
			return classify.KindSystemOne, nil
		case "opencode", "console", "opencode_console":
			return classify.KindConsole, nil
		default:
			return "", fmt.Errorf("%w: system one provider_type %q", ErrUnsupportedClassifier, providerType)
		}
	case "llm_structured":
		if strategy != string(classify.StrategyJSONMultiLabel) {
			return "", fmt.Errorf("%w: %s cannot use strategy %q", ErrUnsupportedClassifier, classifierKind, strategy)
		}
		switch providerType {
		case "google":
			return classify.KindGemini, nil
		case "ollama":
			return classify.KindOllama, nil
		case "anthropic":
			return classify.KindAnthropic, nil
		case "opencode", "openai_compatible", "typesafe":
			return classify.KindChat, nil
		default:
			return "", fmt.Errorf("%w: structured provider_type %q", ErrUnsupportedClassifier, providerType)
		}
	default:
		return "", fmt.Errorf("%w: classifier_kind %q", ErrUnsupportedClassifier, classifierKind)
	}
}

// MaxTags/strategy pair sanity used by the service.
func (p *Policy) validate() error {
	if p == nil {
		return fmt.Errorf("%w: nil policy", ErrInvalidInput)
	}
	if !classify.Strategy(p.Strategy).Valid() {
		return fmt.Errorf("%w: unknown strategy %q", ErrUnsupportedClassifier, p.Strategy)
	}
	if p.RequestsPerMinute <= 0 {
		return fmt.Errorf("%w: requests_per_minute must be positive", ErrInvalidInput)
	}
	return nil
}
