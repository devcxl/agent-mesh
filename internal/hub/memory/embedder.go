package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	defaultEmbeddingEndpoint = "https://api.openai.com/v1"
	defaultEmbeddingTimeout  = 20 * time.Second
	maxEmbeddingResponseSize = 8 * 1024 * 1024
)

// OpenAIEmbedder calls an OpenAI-compatible POST /embeddings endpoint.
type OpenAIEmbedder struct {
	BaseURL      string
	APIKey       string
	ModelCode    string
	ExtraHeaders map[string]string
	HTTPClient   *http.Client
	Timeout      time.Duration
}

// Embed implements Embedder.
func (e *OpenAIEmbedder) Embed(ctx context.Context, texts []string) (EmbeddingResult, error) {
	if len(texts) == 0 {
		return EmbeddingResult{}, nil
	}
	if strings.TrimSpace(e.ModelCode) == "" {
		return EmbeddingResult{}, errors.New("memory: embedding model code is not configured")
	}
	base := strings.TrimSpace(e.BaseURL)
	if base == "" {
		base = defaultEmbeddingEndpoint
	}
	base = strings.TrimRight(base, "/")
	endpoint := base + "/embeddings"
	if !strings.HasSuffix(base, "/v1") && !strings.Contains(base, "/v1/") {
		endpoint = base + "/v1/embeddings"
	}

	body, err := json.Marshal(struct {
		Model string   `json:"model"`
		Input []string `json:"input"`
	}{Model: e.ModelCode, Input: texts})
	if err != nil {
		return EmbeddingResult{}, err
	}

	timeout := e.Timeout
	if timeout <= 0 {
		timeout = defaultEmbeddingTimeout
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(callCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return EmbeddingResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if e.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+e.APIKey)
	}
	for key, value := range e.ExtraHeaders {
		if strings.TrimSpace(key) != "" {
			req.Header.Set(key, value)
		}
	}

	client := e.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return EmbeddingResult{}, fmt.Errorf("memory: embeddings request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return EmbeddingResult{}, fmt.Errorf("memory: embeddings endpoint returned status %d", resp.StatusCode)
	}

	var payload struct {
		Data []struct {
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	dec := json.NewDecoder(io.LimitReader(resp.Body, maxEmbeddingResponseSize))
	if err := dec.Decode(&payload); err != nil {
		return EmbeddingResult{}, fmt.Errorf("memory: decode embeddings response: %w", err)
	}
	vectors := make([][]float32, 0, len(payload.Data))
	for _, item := range payload.Data {
		vectors = append(vectors, item.Embedding)
	}
	return EmbeddingResult{Vectors: vectors, ModelCode: e.ModelCode}, nil
}

// LazyEmbedderConfig wires catalog resolution and decrypted provider secrets
// into a lazy embedding provider.
type LazyEmbedderConfig struct {
	Catalog    CatalogReader
	Secrets    SecretDecryptor
	Selector   ModelSelector
	HTTPClient *http.Client
	Logger     *slog.Logger
	TTL        time.Duration
}

// LazyEmbedder resolves the embedding model + provider key on first use and
// caches the binding for a short TTL so rotations take effect without restart.
// Any resolution failure is returned to the worker, which persists candidates
// without vectors (no-op fallback).
type LazyEmbedder struct {
	cfg LazyEmbedderConfig
	ttl time.Duration
	now func() time.Time

	mu        sync.Mutex
	cached    Embedder
	binding   *ModelBinding
	expiresAt time.Time
}

// NewLazyEmbedder builds a lazy embedder. Construction never performs I/O.
func NewLazyEmbedder(cfg LazyEmbedderConfig) *LazyEmbedder {
	ttl := cfg.TTL
	if ttl <= 0 {
		ttl = DefaultExtractionBindingTTL
	}
	return &LazyEmbedder{cfg: cfg, ttl: ttl, now: time.Now}
}

// Embed resolves the binding if needed and embeds the batch.
func (l *LazyEmbedder) Embed(ctx context.Context, texts []string) (EmbeddingResult, error) {
	embedder, binding, err := l.current(ctx)
	if err != nil {
		return EmbeddingResult{}, err
	}
	result, err := embedder.Embed(ctx, texts)
	if err != nil {
		return EmbeddingResult{}, err
	}
	result.ModelID = binding.ModelID
	result.ModelCode = binding.ModelCode
	return result, nil
}

// Invalidate drops the cached binding (e.g. after secret rotation).
func (l *LazyEmbedder) Invalidate() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cached = nil
	l.binding = nil
	l.expiresAt = time.Time{}
}

func (l *LazyEmbedder) current(ctx context.Context) (Embedder, *ModelBinding, error) {
	l.mu.Lock()
	if l.cached != nil && l.now().Before(l.expiresAt) {
		embedder, binding := l.cached, l.binding
		l.mu.Unlock()
		return embedder, binding, nil
	}
	l.mu.Unlock()

	binding, err := ResolveExtractionModel(ctx, l.cfg.Catalog, l.cfg.Secrets, l.cfg.Selector)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrEmbeddingBindingUnknown, err)
	}
	switch binding.ProviderType {
	case "openai_compatible", "typesafe", "opencode":
	default:
		return nil, nil, fmt.Errorf("%w: provider type %q does not expose an embeddings API", ErrEmbeddingBindingUnknown, binding.ProviderType)
	}

	embedder := &OpenAIEmbedder{
		BaseURL:      binding.BaseURL,
		APIKey:       binding.APIKey,
		ModelCode:    binding.ModelCode,
		ExtraHeaders: binding.ExtraHeaders,
		HTTPClient:   l.cfg.HTTPClient,
		Timeout:      defaultEmbeddingTimeout,
	}
	l.mu.Lock()
	l.cached = embedder
	l.binding = binding
	l.expiresAt = l.now().Add(l.ttl)
	l.mu.Unlock()

	if l.cfg.Logger != nil {
		l.cfg.Logger.InfoContext(ctx, "memory embedding model resolved",
			"model_id", binding.ModelID.String(), "model_code", binding.ModelCode, "provider", binding.ProviderName)
	}
	return embedder, binding, nil
}

var _ Embedder = (*OpenAIEmbedder)(nil)
var _ Embedder = (*LazyEmbedder)(nil)
