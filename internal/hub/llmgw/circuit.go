package llmgw

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"math/big"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/hub/modelcatalog"
	"github.com/devcxl/agent-mesh/internal/llm/chat"
)

// CircuitState represents the state of a per-provider circuit breaker.
type CircuitState string

const (
	CircuitClosed   CircuitState = "closed"
	CircuitOpen     CircuitState = "open"
	CircuitHalfOpen CircuitState = "half_open"
)

// CircuitConfig configures per-provider circuit breaker thresholds.
type CircuitConfig struct {
	FailureThreshold int
	OpenTimeout      time.Duration
	Now              func() time.Time
}

func (c CircuitConfig) withDefaults() CircuitConfig {
	if c.FailureThreshold <= 0 {
		c.FailureThreshold = 3
	}
	if c.OpenTimeout <= 0 {
		c.OpenTimeout = 30 * time.Second
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	return c
}

type providerBreaker struct {
	state               CircuitState
	consecutiveFailures int
	openedAt            time.Time
	probeInFlight       bool
}

// CircuitBreakerRegistry tracks isolated circuit breakers keyed by provider_id.
type CircuitBreakerRegistry struct {
	mu       sync.Mutex
	cfg      CircuitConfig
	breakers map[uuid.UUID]*providerBreaker
}

// NewCircuitBreakerRegistry creates a thread-safe per-provider circuit breaker registry.
func NewCircuitBreakerRegistry(cfg CircuitConfig) *CircuitBreakerRegistry {
	return &CircuitBreakerRegistry{
		cfg:      cfg.withDefaults(),
		breakers: make(map[uuid.UUID]*providerBreaker),
	}
}

// Allow reports whether a request may be dispatched to providerID.
// When an open circuit's cooldown expires, it admits a single half-open probe.
func (r *CircuitBreakerRegistry) Allow(providerID uuid.UUID) bool {
	now := r.cfg.Now()

	r.mu.Lock()
	defer r.mu.Unlock()

	b, ok := r.breakers[providerID]
	if !ok {
		return true
	}

	switch b.state {
	case CircuitClosed:
		return true
	case CircuitOpen:
		if now.Sub(b.openedAt) >= r.cfg.OpenTimeout {
			b.state = CircuitHalfOpen
			b.probeInFlight = true
			return true
		}
		return false
	case CircuitHalfOpen:
		if !b.probeInFlight {
			b.probeInFlight = true
			return true
		}
		return false
	default:
		return true
	}
}

// ReleaseProbe releases a half-open probe lease without changing the breaker
// outcome. Callers use it when a request failed before it could be classified
// as a provider success or failure (for example a local configuration error),
// so the provider does not stay permanently stuck in half-open.
func (r *CircuitBreakerRegistry) ReleaseProbe(providerID uuid.UUID) {
	r.mu.Lock()
	defer r.mu.Unlock()

	b, ok := r.breakers[providerID]
	if !ok {
		return
	}
	if b.state == CircuitHalfOpen && b.probeInFlight {
		b.probeInFlight = false
	}
}

// RecordSuccess resets the provider circuit breaker to Closed.
func (r *CircuitBreakerRegistry) RecordSuccess(providerID uuid.UUID) {
	r.mu.Lock()
	defer r.mu.Unlock()

	b, ok := r.breakers[providerID]
	if !ok {
		return
	}
	b.state = CircuitClosed
	b.consecutiveFailures = 0
	b.openedAt = time.Time{}
	b.probeInFlight = false
}

// RecordFailure records a transient/5xx failure for providerID and opens the circuit
// once FailureThreshold is reached (or immediately if a half-open probe fails).
func (r *CircuitBreakerRegistry) RecordFailure(providerID uuid.UUID) {
	now := r.cfg.Now()

	r.mu.Lock()
	defer r.mu.Unlock()

	b, ok := r.breakers[providerID]
	if !ok {
		b = &providerBreaker{state: CircuitClosed}
		r.breakers[providerID] = b
	}

	if b.state == CircuitHalfOpen {
		b.state = CircuitOpen
		b.openedAt = now
		b.probeInFlight = false
		return
	}

	b.consecutiveFailures++
	if b.consecutiveFailures >= r.cfg.FailureThreshold {
		b.state = CircuitOpen
		b.openedAt = now
		b.probeInFlight = false
	}
}

// State returns the effective CircuitState for providerID at the current clock time.
func (r *CircuitBreakerRegistry) State(providerID uuid.UUID) CircuitState {
	now := r.cfg.Now()

	r.mu.Lock()
	defer r.mu.Unlock()

	b, ok := r.breakers[providerID]
	if !ok {
		return CircuitClosed
	}
	if b.state == CircuitOpen && now.Sub(b.openedAt) >= r.cfg.OpenTimeout {
		return CircuitHalfOpen
	}
	return b.state
}

// RetryConfig configures exponential backoff retries on 429/5xx provider failures.
type RetryConfig struct {
	MaxAttempts int
	BaseDelay   time.Duration
	MaxDelay    time.Duration
	Sleep       func(ctx context.Context, d time.Duration) error
}

func (c RetryConfig) withDefaults() RetryConfig {
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = 3
	}
	if c.BaseDelay <= 0 {
		c.BaseDelay = 200 * time.Millisecond
	}
	if c.MaxDelay <= 0 {
		c.MaxDelay = 5 * time.Second
	}
	if c.Sleep == nil {
		c.Sleep = sleepWithContext
	}
	return c
}

func (c RetryConfig) backoffDelay(attempt int, retryAfter time.Duration) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	exp := c.BaseDelay << min(attempt, 10)
	if exp > c.MaxDelay || exp <= 0 {
		exp = c.MaxDelay
	}
	// Full jitter in [exp/2, exp] using crypto/rand without float64.
	half := exp / 2
	jitter := time.Duration(0)
	if half > 0 {
		if n, err := rand.Int(rand.Reader, big.NewInt(int64(half)+1)); err == nil {
			jitter = time.Duration(n.Int64())
		} else {
			var buf [8]byte
			_, _ = rand.Read(buf[:])
			jitter = time.Duration(binary.LittleEndian.Uint64(buf[:]) % uint64(half+1))
		}
	}
	delay := half + jitter
	if retryAfter > delay {
		delay = retryAfter
	}
	if delay > c.MaxDelay {
		delay = c.MaxDelay
	}
	return delay
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// RequiredCapabilities summarizes capabilities needed by an outbound ChatRequest.
type RequiredCapabilities struct {
	Tools       bool
	Reasoning   bool
	PromptCache bool
}

// ModelCandidate represents an enabled model joined with its enabled provider.
type ModelCandidate struct {
	ModelID          uuid.UUID
	ProviderID       uuid.UUID
	ModelCode        string
	DisplayName      string
	ContextWindow    int32
	MaxOutputTokens  int32
	CapabilitiesJSON []byte
	Pricing          modelcatalog.ModelPricingMicros
	ProviderName     string
	ProviderType     string
	BaseURL          *string
	SecretID         *uuid.UUID
	DeviceEndpointID *uuid.UUID
	ExtraHeadersJSON []byte
}

// SupportsCapabilities checks whether capabilitiesJSON satisfies required capabilities.
func SupportsCapabilities(capabilitiesJSON []byte, req RequiredCapabilities) (supported bool, score int) {
	if len(capabilitiesJSON) == 0 {
		return true, 0
	}
	var caps map[string]any
	if err := json.Unmarshal(capabilitiesJSON, &caps); err != nil || len(caps) == 0 {
		return true, 0
	}

	checkCap := func(key string) (present bool, enabled bool) {
		val, ok := caps[key]
		if !ok {
			return false, false
		}
		b, ok := val.(bool)
		if !ok {
			return false, false
		}
		return true, b
	}

	if req.Tools {
		present, ok := checkCap("tools")
		if !present || !ok {
			return false, 0
		}
		score += 2
	}
	if req.Reasoning {
		present, ok := checkCap("reasoning")
		if !present || !ok {
			return false, 0
		}
		score += 2
	}
	if req.PromptCache {
		if present, ok := checkCap("prompt_cache"); present && ok {
			score++
		}
	}
	return true, score
}

// SelectCandidateChain builds an ordered slice of candidates starting with primary (if enabled)
// followed by enabled fallback models that satisfy reqCaps.
func SelectCandidateChain(primary *ModelCandidate, allEnabled []ModelCandidate, reqCaps RequiredCapabilities) []ModelCandidate {
	var chain []ModelCandidate
	seenModels := make(map[uuid.UUID]struct{})

	if primary != nil {
		if ok, _ := SupportsCapabilities(primary.CapabilitiesJSON, reqCaps); ok {
			chain = append(chain, *primary)
		}
		seenModels[primary.ModelID] = struct{}{}
	}

	type scoredCandidate struct {
		cand  ModelCandidate
		score int
	}
	var fallbacks []scoredCandidate
	for _, c := range allEnabled {
		if _, exists := seenModels[c.ModelID]; exists {
			continue
		}
		ok, score := SupportsCapabilities(c.CapabilitiesJSON, reqCaps)
		if !ok {
			continue
		}
		// Prefer a different provider first when primary failed.
		if primary != nil && c.ProviderID != primary.ProviderID {
			score += 4
		}
		fallbacks = append(fallbacks, scoredCandidate{cand: c, score: score})
	}

	sort.SliceStable(fallbacks, func(i, j int) bool {
		if fallbacks[i].score != fallbacks[j].score {
			return fallbacks[i].score > fallbacks[j].score
		}
		return fallbacks[i].cand.ModelCode < fallbacks[j].cand.ModelCode
	})

	for _, sc := range fallbacks {
		chain = append(chain, sc.cand)
	}
	return chain
}

func retryWithBackoff(
	ctx context.Context,
	cfg RetryConfig,
	fn func() (<-chan chat.StreamEvent, error),
) (<-chan chat.StreamEvent, error) {
	cfg = cfg.withDefaults()
	var lastErr error
	for attempt := 0; attempt < cfg.MaxAttempts; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		ch, err := fn()
		if err == nil {
			return ch, nil
		}
		lastErr = err
		if !chat.IsRetryable(err) || attempt == cfg.MaxAttempts-1 {
			return nil, err
		}
		delay := cfg.backoffDelay(attempt, chat.RetryAfterDelay(err))
		if sleepErr := cfg.Sleep(ctx, delay); sleepErr != nil {
			return nil, sleepErr
		}
	}
	return nil, lastErr
}
