package tagging

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/llm/classify"
)

// modelChain orders the primary model followed by policy.metadata fallbacks.
// The primary comes from the frozen snapshot when present (it is part of the
// input hash); the live policy row is the fallback when the snapshot has none.
func (s *Service) modelChain(snapshot *InputSnapshot, policy *Policy) ([]uuid.UUID, error) {
	var chain []uuid.UUID
	seen := make(map[uuid.UUID]struct{})
	appendID := func(id uuid.UUID) {
		if id == uuid.Nil {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		chain = append(chain, id)
	}
	if snapshot.Policy.ModelID != nil {
		if id, err := uuid.Parse(strings.TrimSpace(*snapshot.Policy.ModelID)); err == nil {
			appendID(id)
		}
	}
	if len(chain) == 0 && policy.ModelID != nil {
		appendID(*policy.ModelID)
	}
	runtimeCfg, err := ParseRuntimeConfig(policy.Metadata)
	if err != nil {
		return nil, err
	}
	for _, id := range runtimeCfg.FallbackModelIDs {
		appendID(id)
	}
	if len(chain) == 0 {
		return nil, fmt.Errorf("%w: policy has no model_id", ErrInvalidInput)
	}
	return chain, nil
}

// classifyChain walks the primary -> fallback models in order. Each model keeps
// its own bounded retry budget. The first valid result wins; every failure is
// retained for deterministic error mapping.
func (s *Service) classifyChain(
	ctx context.Context,
	snapshot *InputSnapshot,
	models []ModelConfig,
	request classify.Request,
	cfg RuntimeConfig,
) (classify.Result, ModelConfig, error) {
	var lastErr error
	for _, model := range models {
		if !model.ModelEnabled || !model.ProviderEnabled {
			continue
		}
		kind, err := AdapterKind(snapshot.Policy.ClassifierKind, snapshot.Policy.Strategy, model.ProviderType)
		if err != nil {
			lastErr = err
			continue
		}
		adapter, err := s.buildAdapter(ctx, model, kind)
		if err != nil {
			lastErr = err
			continue
		}
		result, err := s.classifyWithRetry(ctx, adapter, request, cfg)
		if err == nil {
			return result, model, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return classify.Result{}, ModelConfig{}, ctx.Err()
		}
		s.logger.WarnContext(ctx, "classifier candidate failed",
			"model_id", model.ModelID.String(),
			"provider_type", model.ProviderType,
			"kind", adapter.Kind(),
			"error_code", classify.ErrorCode(err))
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("%w: all candidate models are disabled", ErrUnsupportedClassifier)
	}
	return classify.Result{}, ModelConfig{}, lastErr
}

func (s *Service) buildAdapter(ctx context.Context, model ModelConfig, kind classify.Kind) (classify.Adapter, error) {
	baseURL := ""
	if model.BaseURL != nil {
		baseURL = strings.TrimSpace(*model.BaseURL)
	}
	secretID := model.SecretID
	if model.DeviceEndpointID != nil {
		resolved, endpointSecret, err := s.store.ResolveDeviceEndpoint(ctx, *model.DeviceEndpointID)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidInput, err)
		}
		if resolved != "" {
			baseURL = resolved
		}
		if secretID == nil {
			secretID = endpointSecret
		}
	}
	apiKey := ""
	if secretID != nil {
		if s.secrets == nil {
			return nil, ErrMissingDecryptor
		}
		secret, err := s.secrets.DecryptSecretSystem(ctx, *secretID)
		if err != nil {
			return nil, fmt.Errorf("%w: decrypt provider secret: %v", ErrInvalidInput, err)
		}
		apiKey = string(secret.Plaintext)
	}
	headers := make(map[string]string)
	if len(strings.TrimSpace(string(model.ExtraHeaders))) > 0 {
		var raw map[string]any
		if err := json.Unmarshal(model.ExtraHeaders, &raw); err != nil {
			return nil, fmt.Errorf("%w: extra_headers is not a JSON object", ErrInvalidInput)
		}
		for key, value := range raw {
			if text, ok := value.(string); ok {
				headers[key] = text
			}
		}
	}
	adapter, err := s.adapters(kind, classify.Config{
		ModelCode:    model.ModelCode,
		BaseURL:      baseURL,
		APIKey:       apiKey,
		ExtraHeaders: headers,
		HTTPClient:   s.httpClient,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnsupportedClassifier, err)
	}
	return adapter, nil
}

// classifyWithRetry applies the 8s request timeout and the bounded in-claim
// retry budget (exponential backoff + jitter, Retry-After aware).
func (s *Service) classifyWithRetry(
	ctx context.Context,
	adapter classify.Adapter,
	request classify.Request,
	cfg RuntimeConfig,
) (classify.Result, error) {
	attempts := cfg.RetryAttempts
	if attempts < 1 {
		attempts = 1
	}
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		callCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
		result, err := adapter.Classify(callCtx, request)
		cancel()
		if err == nil {
			return result, nil
		}
		lastErr = err
		if !classify.IsRetryable(err) || attempt == attempts-1 {
			break
		}
		delay := backoffDelay(attempt, cfg.RetryBaseDelay, cfg.RetryMaxDelay, classify.RetryAfter(err))
		if sleepErr := s.sleep(ctx, delay); sleepErr != nil {
			return classify.Result{}, sleepErr
		}
	}
	return classify.Result{}, lastErr
}

// backoffDelay returns a full-jitter exponential delay in [d/2, d], extended to
// an upstream Retry-After hint and capped at maxDelay.
func backoffDelay(attempt int, base, maxDelay, retryAfter time.Duration) time.Duration {
	if base <= 0 {
		base = DefaultRetryBaseDelay
	}
	if maxDelay <= 0 || maxDelay < base {
		maxDelay = base
	}
	if attempt < 0 {
		attempt = 0
	}
	if attempt > 10 {
		attempt = 10
	}
	delay := base << attempt
	if delay <= 0 || delay > maxDelay {
		delay = maxDelay
	}
	half := delay / 2
	if half > 0 {
		if n, err := rand.Int(rand.Reader, big.NewInt(int64(half)+1)); err == nil {
			delay = half + time.Duration(n.Int64())
		}
	}
	if retryAfter > delay {
		delay = retryAfter
	}
	if delay > maxDelay {
		delay = maxDelay
	}
	return delay
}
