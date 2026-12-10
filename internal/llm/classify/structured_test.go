package classify

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestGeminiStructuredOutput(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1beta/models/gemini-3-pro:generateContent" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		if r.Header.Get("x-goog-api-key") != "gemini-key" {
			t.Errorf("missing api key header")
		}
		var body struct {
			SystemInstruction struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"systemInstruction"`
			GenerationConfig struct {
				ResponseMimeType string         `json:"responseMimeType"`
				ResponseSchema   map[string]any `json:"responseSchema"`
			} `json:"generationConfig"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(body.SystemInstruction.Parts) == 0 || !strings.Contains(body.SystemInstruction.Parts[0].Text, "backend") {
			t.Fatalf("system instruction missing vocabulary")
		}
		if body.GenerationConfig.ResponseMimeType != "application/json" {
			t.Fatalf("unexpected mime type %q", body.GenerationConfig.ResponseMimeType)
		}
		if body.GenerationConfig.ResponseSchema["type"] != "OBJECT" {
			t.Fatalf("gemini schema must use upper-case types, got %#v", body.GenerationConfig.ResponseSchema["type"])
		}
		writeJSON(t, w, http.StatusOK, map[string]any{
			"candidates": []any{map[string]any{
				"content": map[string]any{"parts": []any{map[string]any{
					"text": `{"suggestions":[{"tag_name":"security","confidence":0.88,"reason":"oauth"}]}`,
				}}},
			}},
			"usageMetadata": map[string]any{"promptTokenCount": 90, "candidatesTokenCount": 20},
		})
	})
	adapter := NewGemini(Config{ModelCode: "gemini-3-pro", BaseURL: server.URL, APIKey: "gemini-key"})
	result, err := adapter.Classify(context.Background(), baseRequest())
	if err != nil {
		t.Fatalf("Classify: %v", err)
	}
	if len(result.Suggestions) != 1 || result.Suggestions[0].TagName != "security" {
		t.Fatalf("unexpected suggestions %+v", result.Suggestions)
	}
	if result.TokenUsage.InputTokens != 90 || result.TokenUsage.OutputTokens != 20 {
		t.Fatalf("unexpected usage %+v", result.TokenUsage)
	}
}

func TestChatStructuredOutput(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/inference/openai/v1/chat/completions" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer console-key" {
			t.Errorf("missing bearer auth")
		}
		var body struct {
			Model          string `json:"model"`
			Stream         bool   `json:"stream"`
			ResponseFormat struct {
				Type       string `json:"type"`
				JSONSchema struct {
					Name   string         `json:"name"`
					Strict bool           `json:"strict"`
					Schema map[string]any `json:"schema"`
				} `json:"json_schema"`
			} `json:"response_format"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if body.Model != "deepseek-v4.1-flash" || body.Stream {
			t.Fatalf("unexpected request model/stream: %+v", body)
		}
		if body.ResponseFormat.Type != "json_schema" || !body.ResponseFormat.JSONSchema.Strict {
			t.Fatalf("unexpected response_format %+v", body.ResponseFormat)
		}
		if body.ResponseFormat.JSONSchema.Schema["additionalProperties"] != false {
			t.Fatalf("strict schema must forbid additionalProperties")
		}
		writeJSON(t, w, http.StatusOK, map[string]any{
			"choices": []any{map[string]any{
				"message":       map[string]any{"content": `{"suggestions":[{"tag_name":"frontend","confidence":0.72}]}`},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{"prompt_tokens": 50, "completion_tokens": 10},
		})
	})
	adapter := NewChat(Config{
		ModelCode: "deepseek-v4.1-flash",
		BaseURL:   server.URL + "/inference/openai",
		APIKey:    "console-key",
	})
	result, err := adapter.Classify(context.Background(), baseRequest())
	if err != nil {
		t.Fatalf("Classify: %v", err)
	}
	if len(result.Suggestions) != 1 || result.Suggestions[0].TagName != "frontend" {
		t.Fatalf("unexpected suggestions %+v", result.Suggestions)
	}
}

func TestOllamaStructuredOutput(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/chat" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		var body struct {
			Model  string         `json:"model"`
			Stream bool           `json:"stream"`
			Format map[string]any `json:"format"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if body.Stream || body.Format["type"] != "object" {
			t.Fatalf("unexpected ollama request %+v", body)
		}
		writeJSON(t, w, http.StatusOK, map[string]any{
			"message":           map[string]any{"role": "assistant", "content": `{"suggestions":[{"tag_name":"backend","confidence":0.66}]}`},
			"done":              true,
			"prompt_eval_count": 33,
			"eval_count":        7,
		})
	})
	adapter := NewOllama(Config{ModelCode: "qwen2.5:7b", BaseURL: server.URL})
	result, err := adapter.Classify(context.Background(), baseRequest())
	if err != nil {
		t.Fatalf("Classify: %v", err)
	}
	if len(result.Suggestions) != 1 || result.Suggestions[0].TagName != "backend" {
		t.Fatalf("unexpected suggestions %+v", result.Suggestions)
	}
	if result.TokenUsage.InputTokens != 33 || result.TokenUsage.OutputTokens != 7 {
		t.Fatalf("unexpected usage %+v", result.TokenUsage)
	}
}

func TestAnthropicForcedToolCall(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		if r.Header.Get("x-api-key") != "anthropic-key" {
			t.Errorf("missing x-api-key header")
		}
		if r.Header.Get("anthropic-version") == "" {
			t.Errorf("missing anthropic-version header")
		}
		var body struct {
			Model      string `json:"model"`
			System     string `json:"system"`
			ToolChoice struct {
				Type string `json:"type"`
				Name string `json:"name"`
			} `json:"tool_choice"`
			Tools []struct {
				Name        string         `json:"name"`
				InputSchema map[string]any `json:"input_schema"`
			} `json:"tools"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if body.ToolChoice.Type != "tool" || body.ToolChoice.Name != anthropicToolName {
			t.Fatalf("expected forced tool choice, got %+v", body.ToolChoice)
		}
		if len(body.Tools) != 1 || body.Tools[0].InputSchema["type"] != "object" {
			t.Fatalf("expected an object input_schema, got %+v", body.Tools)
		}
		if !strings.Contains(body.System, "backend") {
			t.Fatalf("system prompt missing vocabulary")
		}
		writeJSON(t, w, http.StatusOK, map[string]any{
			"content": []any{map[string]any{
				"type": "tool_use",
				"name": anthropicToolName,
				"input": map[string]any{
					"suggestions": []any{map[string]any{
						"tag_name": "security", "confidence": 0.87, "reason": "oauth",
					}},
				},
			}},
			"usage": map[string]any{"input_tokens": 70, "output_tokens": 12},
		})
	})
	adapter := NewAnthropic(Config{ModelCode: "claude-sonnet-4-5", BaseURL: server.URL, APIKey: "anthropic-key"})
	result, err := adapter.Classify(context.Background(), baseRequest())
	if err != nil {
		t.Fatalf("Classify: %v", err)
	}
	if len(result.Suggestions) != 1 || result.Suggestions[0].TagName != "security" {
		t.Fatalf("unexpected suggestions %+v", result.Suggestions)
	}
	if result.TokenUsage.InputTokens != 70 || result.TokenUsage.OutputTokens != 12 {
		t.Fatalf("unexpected usage %+v", result.TokenUsage)
	}
}

func TestAnthropicTextFallback(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{
			"content": []any{map[string]any{
				"type": "text",
				"text": `{"suggestions":[{"tag_name":"backend","confidence":0.9,"reason":"api"}]}`,
			}},
		})
	})
	adapter := NewAnthropic(Config{ModelCode: "claude", BaseURL: server.URL})
	result, err := adapter.Classify(context.Background(), baseRequest())
	if err != nil {
		t.Fatalf("Classify: %v", err)
	}
	if len(result.Suggestions) != 1 || result.Suggestions[0].TagName != "backend" {
		t.Fatalf("unexpected suggestions %+v", result.Suggestions)
	}
}

func TestOllamaInlineErrorIsNotRetryable(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{"error": "model not found"})
	})
	adapter := NewOllama(Config{ModelCode: "missing", BaseURL: server.URL})
	_, err := adapter.Classify(context.Background(), baseRequest())
	if err == nil {
		t.Fatal("expected error")
	}
	if code := ErrorCode(err); code != "provider_rejected" {
		t.Fatalf("unexpected error code %q", code)
	}
}

func TestStructuredInvalidJSONFallsBackToError(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"content": "not json"}}},
		})
	})
	adapter := NewChat(Config{ModelCode: "m", BaseURL: server.URL})
	_, err := adapter.Classify(context.Background(), baseRequest())
	if err == nil {
		t.Fatal("expected invalid output error")
	}
	if code := ErrorCode(err); code != "invalid_model_output" {
		t.Fatalf("unexpected error code %q", code)
	}
}
