package classify

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSystemOnePerTagNoul(t *testing.T) {
	var calls atomic.Int32
	server := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/v1/systemone" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Errorf("unexpected auth header %q", got)
		}
		var body struct {
			Model     string `json:"model"`
			State     string `json:"state"`
			Questions map[string]struct {
				Type string `json:"type"`
			} `json:"questions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		if body.Model != "jev-1.13-free" {
			t.Errorf("unexpected model %q", body.Model)
		}
		if strings.Contains(body.State, "sk-") {
			t.Errorf("state must be redacted by the caller, got %q", body.State)
		}
		answers := map[string]any{}
		for key, question := range body.Questions {
			if question.Type != "noul" {
				t.Errorf("expected noul question, got %q", question.Type)
			}
			switch key {
			case "tag_11111111111141118111111111111111", "tag_33333333333343338333333333333333":
				answers[key] = map[string]any{"type": "noul", "noul": 0.91}
			default:
				answers[key] = map[string]any{"type": "noul", "noul": 0.2}
			}
		}
		writeJSON(t, w, http.StatusOK, map[string]any{
			"model":   "jev-1.13",
			"answers": answers,
			"usage":   map[string]any{"input_tokens": 120, "output_tokens": 12},
		})
	})

	adapter := NewSystemOne(providerTypeTypesafe, Config{
		ModelCode: "jev-1.13-free",
		BaseURL:   server.URL,
		APIKey:    "test-key",
	})
	request := baseRequest()
	request.Strategy = StrategyPerTagNoul
	request.MinConfidence = 0.6
	result, err := adapter.Classify(context.Background(), request)
	if err != nil {
		t.Fatalf("Classify: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 call, got %d", calls.Load())
	}
	if len(result.Suggestions) != 2 {
		t.Fatalf("expected backend+security above threshold, got %+v", result.Suggestions)
	}
	for _, suggestion := range result.Suggestions {
		if suggestion.TagName != "backend" && suggestion.TagName != "security" {
			t.Fatalf("unexpected suggestion %+v", suggestion)
		}
	}
	if result.TokenUsage.InputTokens != 120 || result.TokenUsage.OutputTokens != 12 {
		t.Fatalf("unexpected usage %+v", result.TokenUsage)
	}
}

func TestSystemOneChunksQuestions(t *testing.T) {
	var calls atomic.Int32
	server := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var body struct {
			Questions map[string]json.RawMessage `json:"questions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		answers := map[string]any{}
		for key := range body.Questions {
			answers[key] = map[string]any{"type": "noul", "noul": 0.7}
		}
		writeJSON(t, w, http.StatusOK, map[string]any{"answers": answers})
	})
	adapter := NewSystemOne(providerTypeOpenCode, Config{ModelCode: "jev", BaseURL: server.URL})
	request := baseRequest()
	request.Strategy = StrategyPerTagNoul
	request.MaxQuestionsPerRequest = 2
	result, err := adapter.Classify(context.Background(), request)
	if err != nil {
		t.Fatalf("Classify: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 chunked calls, got %d", calls.Load())
	}
	if len(result.Suggestions) != 3 {
		t.Fatalf("expected all 3 tags merged, got %+v", result.Suggestions)
	}
}

func TestSystemOneSingleChoice(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Questions map[string]struct {
				Type     string            `json:"type"`
				Criteria map[string]string `json:"criteria"`
			} `json:"questions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		question := body.Questions["primary_tag"]
		if question.Type != "choice" || len(question.Criteria) != 3 {
			t.Fatalf("unexpected choice question %+v", question)
		}
		writeJSON(t, w, http.StatusOK, map[string]any{
			"answers": map[string]any{
				"primary_tag": map[string]any{
					"type": "choice", "choice": "backend", "confidence": 0.77,
					"probabilities": map[string]float64{"backend": 0.77, "frontend": 0.2},
				},
			},
		})
	})
	adapter := NewSystemOne(providerTypeTypesafe, Config{ModelCode: "jev", BaseURL: server.URL})
	request := baseRequest()
	request.Strategy = StrategySingleChoice
	result, err := adapter.Classify(context.Background(), request)
	if err != nil {
		t.Fatalf("Classify: %v", err)
	}
	if len(result.Suggestions) != 1 || result.Suggestions[0].TagID.String() != "11111111-1111-4111-8111-111111111111" {
		t.Fatalf("unexpected choice result %+v", result.Suggestions)
	}
	if result.Suggestions[0].Confidence != 0.77 {
		t.Fatalf("unexpected confidence %v", result.Suggestions[0].Confidence)
	}
}

func TestSystemOneErrorMapping(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "7")
		writeJSON(t, w, http.StatusTooManyRequests, map[string]any{
			"error": map[string]any{"type": "rate_limit_exceeded", "message": "slow down"},
		})
	})
	adapter := NewSystemOne(providerTypeTypesafe, Config{ModelCode: "jev", BaseURL: server.URL})
	request := baseRequest()
	request.Strategy = StrategyPerTagNoul
	_, err := adapter.Classify(context.Background(), request)
	if err == nil {
		t.Fatal("expected error")
	}
	classifyErr := errorKind(t, err)
	if classifyErr.Kind != ErrorRateLimit || !classifyErr.Retryable {
		t.Fatalf("expected retryable rate limit, got %+v", classifyErr)
	}
	if classifyErr.RetryAfter != 7*time.Second {
		t.Fatalf("expected Retry-After 7s, got %v", classifyErr.RetryAfter)
	}
	if code := ErrorCode(err); code != "provider_rate_limited" {
		t.Fatalf("unexpected error code %q", code)
	}
}

func TestSystemOneAuthFailureIsNotRetryable(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusUnauthorized, map[string]any{"error": map[string]any{"message": "bad key"}})
	})
	adapter := NewSystemOne(providerTypeTypesafe, Config{ModelCode: "jev", BaseURL: server.URL})
	request := baseRequest()
	request.Strategy = StrategyPerTagNoul
	_, err := adapter.Classify(context.Background(), request)
	if err == nil {
		t.Fatal("expected error")
	}
	classifyErr := errorKind(t, err)
	if classifyErr.Kind != ErrorAuth || classifyErr.Retryable {
		t.Fatalf("expected non-retryable auth error, got %+v", classifyErr)
	}
}

func TestSystemOneTimeoutIsRetryable(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		// Deliberately outlive the client deadline; the handler returns so the
		// test server can shut down cleanly.
		select {
		case <-r.Context().Done():
		case <-time.After(500 * time.Millisecond):
		}
		writeJSON(t, w, http.StatusOK, map[string]any{"answers": map[string]any{}})
	})
	adapter := NewSystemOne(providerTypeTypesafe, Config{ModelCode: "jev", BaseURL: server.URL})
	request := baseRequest()
	request.Strategy = StrategyPerTagNoul
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err := adapter.Classify(ctx, request)
	if err == nil {
		t.Fatal("expected timeout")
	}
	classifyErr := errorKind(t, err)
	if classifyErr.Kind != ErrorTimeout || !classifyErr.Retryable {
		t.Fatalf("expected retryable timeout, got %+v", classifyErr)
	}
}
