package memory

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

// DefaultExtractionBindingTTL bounds how long a decrypted provider binding is
// cached. A short TTL lets a Vault KEK/secret rotation take effect without a
// Hub restart while avoiding a catalog+Vault round trip per extraction run.
const DefaultExtractionBindingTTL = 30 * time.Second

// LazyLLMExtractor resolves the extraction model + decrypted provider key on
// demand (per batch, with a short cache) instead of at process startup. An empty
// model catalog therefore never prevents the Hub from booting; extraction falls
// back to the configured deterministic fallback until a catalog is configured.
type LazyLLMExtractor struct {
	cfg LLMExtractorConfig
	ttl time.Duration
	now func() time.Time

	mu            sync.Mutex
	cached        Extractor
	cachedBinding *ModelBinding
	expiresAt     time.Time
}

// NewLazyLLMExtractor builds a lazy, fail-open extractor. It never performs I/O
// during construction and never returns an error for an unconfigured catalog.
func NewLazyLLMExtractor(cfg LLMExtractorConfig) *LazyLLMExtractor {
	ttl := cfg.BindingTTL
	if ttl <= 0 {
		ttl = DefaultExtractionBindingTTL
	}
	return &LazyLLMExtractor{cfg: cfg, ttl: ttl, now: time.Now}
}

// Extract resolves (or reuses) a cached binding and extracts. Resolution and
// upstream failures are fail-open: the configured deterministic fallback runs.
func (l *LazyLLMExtractor) Extract(ctx context.Context, input ExtractionInput) (ExtractionResult, error) {
	extractor := l.current(ctx)
	return extractor.Extract(ctx, input)
}

func (l *LazyLLMExtractor) current(ctx context.Context) Extractor {
	now := l.now()
	l.mu.Lock()
	if l.cached != nil && now.Before(l.expiresAt) {
		extractor := l.cached
		l.mu.Unlock()
		return extractor
	}
	l.mu.Unlock()

	extractor, binding, err := NewLLMExtractor(ctx, l.cfg)
	if err != nil {
		if l.cfg.Logger != nil {
			l.cfg.Logger.WarnContext(ctx, "memory LLM binding unavailable; falling back to deterministic extractor",
				"error", redactBindingError(l.cfg.Redactor, err))
		}
		if l.cfg.Fallback != nil {
			return l.cfg.Fallback
		}
		return NoopExtractor{}
	}

	l.mu.Lock()
	l.cached = extractor
	l.cachedBinding = binding
	l.expiresAt = l.now().Add(l.ttl)
	l.mu.Unlock()
	return extractor
}

// Binding returns the currently cached binding, if any (diagnostics/tests).
func (l *LazyLLMExtractor) Binding() *ModelBinding {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.cachedBinding
}

// Invalidate drops the cached binding so the next Extract re-resolves it (for
// example right after an operator rotates the provider secret).
func (l *LazyLLMExtractor) Invalidate() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cached = nil
	l.cachedBinding = nil
	l.expiresAt = time.Time{}
}

func redactBindingError(redactor TextRedactor, err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if redactor != nil {
		msg, _ = redactor.RedactText(msg)
	}
	msg = strings.TrimSpace(msg)
	if len(msg) > 512 {
		msg = msg[:512]
	}
	return fmt.Sprintf("%s", msg)
}
