package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/hub/modelcatalog"
	"github.com/devcxl/agent-mesh/internal/hub/vault"
	"github.com/devcxl/agent-mesh/internal/llm/chat"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

var (
	// ErrExtractionModelNotFound reports a model selector that matches no catalog row.
	ErrExtractionModelNotFound = errors.New("memory: extraction model not found")
	// ErrExtractionModelAmbiguous reports a model_code shared by multiple providers.
	ErrExtractionModelAmbiguous = errors.New("memory: extraction model code is ambiguous")
	// ErrExtractionModelDisabled reports a disabled model row.
	ErrExtractionModelDisabled = errors.New("memory: extraction model is disabled")
	// ErrExtractionProviderNotFound reports a missing or disabled model provider.
	ErrExtractionProviderNotFound = errors.New("memory: extraction model provider not found or disabled")
	// ErrExtractionSecretUnavailable reports a provider secret that could not be decrypted.
	ErrExtractionSecretUnavailable = errors.New("memory: extraction provider secret unavailable")
)

// SecretDecryptor decrypts provider credentials inside the Hub. vault.Service satisfies it.
type SecretDecryptor interface {
	DecryptSecretSystem(ctx context.Context, secretID uuid.UUID) (*vault.DecryptedSecret, error)
}

// CatalogReader is the narrow model-catalog surface used to resolve an extraction
// model. *modelcatalog.Service satisfies it without exposing catalog RPCs to the worker.
type CatalogReader interface {
	GetModel(ctx context.Context, id uuid.UUID) (*modelcatalog.ModelRecord, error)
	ListModelRecords(ctx context.Context, providerID *uuid.UUID, enabledOnly bool) ([]modelcatalog.ModelRecord, error)
	GetProvider(ctx context.Context, id uuid.UUID) (*modelcatalog.ModelProviderRecord, error)
	ListProviders(ctx context.Context, enabledOnly bool) ([]modelcatalog.ModelProviderRecord, error)
}

// ModelSelector identifies the extraction model. ModelID takes precedence over
// ModelCode; Provider optionally pins a provider by id or name.
type ModelSelector struct {
	ModelID   string
	ModelCode string
	Provider  string
}

// ModelPricing is fixed-point USD per 1M tokens copied from the models row.
type ModelPricing struct {
	InputPer1MUSD      protocol.USDAmount
	OutputPer1MUSD     protocol.USDAmount
	CacheReadPer1MUSD  protocol.USDAmount
	CacheWritePer1MUSD protocol.USDAmount
}

// ModelBinding is a fully resolved extraction model. APIKey is the only secret
// field and must never be logged or copied into candidate metadata.
type ModelBinding struct {
	ModelID         uuid.UUID
	ModelCode       string
	ProviderID      uuid.UUID
	ProviderName    string
	ProviderType    string
	BaseURL         string
	APIKey          string
	ExtraHeaders    map[string]string
	MaxOutputTokens int32
	ContextWindow   int32
	Pricing         ModelPricing
}

// String redacts the credential so bindings can be logged.
func (b ModelBinding) String() string {
	return fmt.Sprintf("ModelBinding{ModelID:%s, ModelCode:%q, Provider:%q, ProviderType:%q, APIKey:[REDACTED]}",
		b.ModelID, b.ModelCode, b.ProviderName, b.ProviderType)
}

// GoString redacts the credential for %#v formatting.
func (b ModelBinding) GoString() string { return b.String() }

// ResolveExtractionModel resolves a catalog model + provider and decrypts its
// API key. It never returns an error that contains secret plaintext.
func ResolveExtractionModel(
	ctx context.Context,
	cat CatalogReader,
	secrets SecretDecryptor,
	selector ModelSelector,
) (*ModelBinding, error) {
	if cat == nil {
		return nil, fmt.Errorf("%w: catalog reader is required", ErrInvalidInput)
	}
	sel, err := selector.normalized()
	if err != nil {
		return nil, err
	}

	providers, err := cat.ListProviders(ctx, true)
	if err != nil {
		return nil, fmt.Errorf("%w: list providers: %v", ErrExtractionProviderNotFound, err)
	}
	providerByID := make(map[uuid.UUID]modelcatalog.ModelProviderRecord, len(providers))
	for _, p := range providers {
		providerByID[p.ID] = p
	}

	var override *modelcatalog.ModelProviderRecord
	if sel.Provider != "" {
		override, err = findProvider(providers, sel.Provider)
		if err != nil {
			return nil, err
		}
	}

	model, err := selectModel(ctx, cat, sel, override)
	if err != nil {
		return nil, err
	}
	if !model.IsEnabled {
		return nil, fmt.Errorf("%w: %s", ErrExtractionModelDisabled, model.ModelCode)
	}
	if override != nil && override.ID != model.ProviderID {
		return nil, fmt.Errorf("%w: model %s belongs to another provider", ErrExtractionProviderNotFound, model.ModelCode)
	}

	provider, ok := providerByID[model.ProviderID]
	if !ok {
		// The provider may be disabled: fetch it only to give a precise error.
		got, getErr := cat.GetProvider(ctx, model.ProviderID)
		if getErr != nil || got == nil {
			return nil, fmt.Errorf("%w: %s", ErrExtractionProviderNotFound, model.ProviderID)
		}
		return nil, fmt.Errorf("%w: provider %s is disabled", ErrExtractionProviderNotFound, got.Name)
	}

	headers := parseExtraHeaders(provider.ExtraHeadersJSON)
	apiKey, err := decryptProviderKey(ctx, secrets, provider)
	if err != nil {
		return nil, err
	}

	baseURL := ""
	if provider.BaseURL != nil {
		baseURL = strings.TrimSpace(*provider.BaseURL)
	}
	return &ModelBinding{
		ModelID:         model.ID,
		ModelCode:       model.ModelCode,
		ProviderID:      provider.ID,
		ProviderName:    provider.Name,
		ProviderType:    provider.ProviderType,
		BaseURL:         baseURL,
		APIKey:          apiKey,
		ExtraHeaders:    headers,
		MaxOutputTokens: model.MaxOutputTokens,
		ContextWindow:   model.ContextWindow,
		Pricing: ModelPricing{
			InputPer1MUSD:      model.Pricing.InputUSD,
			OutputPer1MUSD:     model.Pricing.OutputUSD,
			CacheReadPer1MUSD:  model.Pricing.CacheReadUSD,
			CacheWritePer1MUSD: model.Pricing.CacheWriteUSD,
		},
	}, nil
}

func (s ModelSelector) normalized() (ModelSelector, error) {
	s.ModelID = strings.TrimSpace(s.ModelID)
	s.ModelCode = strings.TrimSpace(s.ModelCode)
	s.Provider = strings.TrimSpace(s.Provider)
	if s.ModelID == "" && s.ModelCode == "" {
		return ModelSelector{}, fmt.Errorf("%w: model_id or model_code is required", ErrInvalidInput)
	}
	if s.ModelID != "" {
		id, err := uuid.Parse(s.ModelID)
		if err != nil || id == uuid.Nil {
			return ModelSelector{}, fmt.Errorf("%w: invalid model_id", ErrInvalidInput)
		}
	}
	return s, nil
}

func findProvider(providers []modelcatalog.ModelProviderRecord, ref string) (*modelcatalog.ModelProviderRecord, error) {
	if id, err := uuid.Parse(ref); err == nil && id != uuid.Nil {
		for i := range providers {
			if providers[i].ID == id {
				return &providers[i], nil
			}
		}
		return nil, fmt.Errorf("%w: %s", ErrExtractionProviderNotFound, ref)
	}
	for i := range providers {
		if strings.EqualFold(providers[i].Name, ref) {
			return &providers[i], nil
		}
	}
	return nil, fmt.Errorf("%w: %s", ErrExtractionProviderNotFound, ref)
}

func selectModel(
	ctx context.Context,
	cat CatalogReader,
	sel ModelSelector,
	override *modelcatalog.ModelProviderRecord,
) (*modelcatalog.ModelRecord, error) {
	if sel.ModelID != "" {
		id, _ := uuid.Parse(sel.ModelID)
		model, err := cat.GetModel(ctx, id)
		if err != nil {
			if errors.Is(err, modelcatalog.ErrModelNotFound) {
				return nil, fmt.Errorf("%w: %s", ErrExtractionModelNotFound, sel.ModelID)
			}
			return nil, fmt.Errorf("%w: %v", ErrExtractionModelNotFound, err)
		}
		if override != nil && model.ProviderID != override.ID {
			return nil, fmt.Errorf("%w: model %s belongs to another provider", ErrExtractionProviderNotFound, model.ModelCode)
		}
		return model, nil
	}

	models, err := cat.ListModelRecords(ctx, nil, true)
	if err != nil {
		return nil, fmt.Errorf("%w: list models: %v", ErrExtractionModelNotFound, err)
	}
	var matches []modelcatalog.ModelRecord
	for _, model := range models {
		if !strings.EqualFold(strings.TrimSpace(model.ModelCode), sel.ModelCode) {
			continue
		}
		if override != nil && model.ProviderID != override.ID {
			continue
		}
		matches = append(matches, model)
	}
	switch len(matches) {
	case 0:
		return nil, fmt.Errorf("%w: %s", ErrExtractionModelNotFound, sel.ModelCode)
	case 1:
		return &matches[0], nil
	default:
		return nil, fmt.Errorf("%w: %s matches %d providers; set a provider override", ErrExtractionModelAmbiguous, sel.ModelCode, len(matches))
	}
}

func decryptProviderKey(ctx context.Context, secrets SecretDecryptor, provider modelcatalog.ModelProviderRecord) (string, error) {
	if provider.SecretID == nil {
		return "", nil
	}
	if secrets == nil {
		return "", fmt.Errorf("%w: provider %s requires a decryptor", ErrExtractionSecretUnavailable, provider.Name)
	}
	secret, err := secrets.DecryptSecretSystem(ctx, *provider.SecretID)
	if err != nil {
		return "", fmt.Errorf("%w: provider %s: %v", ErrExtractionSecretUnavailable, provider.Name, err)
	}
	return strings.TrimSpace(string(secret.Plaintext)), nil
}

func parseExtraHeaders(raw []byte) map[string]string {
	headers := make(map[string]string)
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return headers
	}
	var decoded map[string]any
	if err := json.Unmarshal(trimmed, &decoded); err != nil {
		return headers
	}
	for key, value := range decoded {
		if text, ok := value.(string); ok && strings.TrimSpace(key) != "" {
			headers[key] = text
		}
	}
	return headers
}

// LLMExtractorConfig wires the catalog resolver, chat provider and deterministic
// fallback into one Extractor.
type LLMExtractorConfig struct {
	Catalog  CatalogReader
	Secrets  SecretDecryptor
	Selector ModelSelector
	Redactor TextRedactor
	Logger   *slog.Logger

	// Optional overrides; zero values use conservative extraction defaults.
	SystemPrompt    string
	MaxInputRunes   int
	MaxCandidates   int
	MaxOutputTokens int32
	Timeout         time.Duration
	HTTPClient      *http.Client
	// BindingTTL bounds the lazy extractor's decrypted binding cache.
	BindingTTL time.Duration

	// Fallback receives deterministic extraction when the cloud call fails.
	Fallback Extractor
}

// NewLLMExtractor resolves the selector and builds a redacting LLM extractor
// wrapped in a fail-open deterministic fallback.
func NewLLMExtractor(ctx context.Context, cfg LLMExtractorConfig) (Extractor, *ModelBinding, error) {
	binding, err := ResolveExtractionModel(ctx, cfg.Catalog, cfg.Secrets, cfg.Selector)
	if err != nil {
		return nil, nil, err
	}

	provider, err := chat.NewProvider(chat.ProviderConfig{
		ProviderType: binding.ProviderType,
		BaseURL:      binding.BaseURL,
		APIKey:       binding.APIKey,
		ExtraHeaders: binding.ExtraHeaders,
		HTTPClient:   cfg.HTTPClient,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrExtractionProviderNotFound, err)
	}

	modelID := binding.ModelID
	llm := &ChatExtractionLLM{
		Provider:        provider,
		ModelCode:       binding.ModelCode,
		MaxOutputTokens: selectMaxOutputTokens(cfg.MaxOutputTokens, binding.MaxOutputTokens),
		Timeout:         cfg.Timeout,
		Pricing:         binding.Pricing,
	}
	extractor := &LLMExtractor{
		LLM:           llm,
		Redactor:      cfg.Redactor,
		SystemPrompt:  cfg.SystemPrompt,
		ModelID:       &modelID,
		MaxInputRunes: cfg.MaxInputRunes,
		MaxCandidates: cfg.MaxCandidates,
	}
	return &FallbackExtractor{
		Primary:  extractor,
		Fallback: cfg.Fallback,
		Logger:   cfg.Logger,
	}, binding, nil
}
