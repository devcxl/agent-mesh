package chat

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/devcxl/agent-mesh/internal/protocol"
)

const defaultGeminiBaseURL = "https://generativelanguage.googleapis.com"

// GeminiProvider implements Provider for Google Gemini streamGenerateContent SSE API.
type GeminiProvider struct {
	baseURL      string
	apiKey       string
	extraHeaders map[string]string
	client       *http.Client
}

// NewGeminiProvider constructs a Google Gemini streaming adapter.
func NewGeminiProvider(cfg ProviderConfig) *GeminiProvider {
	baseURL := strings.TrimSpace(cfg.BaseURL)
	if baseURL == "" {
		baseURL = defaultGeminiBaseURL
	}
	return &GeminiProvider{
		baseURL:      strings.TrimRight(baseURL, "/"),
		apiKey:       cfg.APIKey,
		extraHeaders: cfg.ExtraHeaders,
		client:       defaultHTTPClient(cfg.HTTPClient),
	}
}

type geminiFunctionCall struct {
	ID   string          `json:"id,omitempty"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args,omitempty"`
}

type geminiFunctionResponse struct {
	ID       string          `json:"id,omitempty"`
	Name     string          `json:"name"`
	Response json.RawMessage `json:"response"`
}

type geminiInlineData struct {
	MIMEType string `json:"mimeType"`
	Data     string `json:"data"`
}

type geminiPart struct {
	Text             string                  `json:"text,omitempty"`
	Thought          bool                    `json:"thought,omitempty"`
	ThoughtSignature string                  `json:"thoughtSignature,omitempty"`
	FunctionCall     *geminiFunctionCall     `json:"functionCall,omitempty"`
	FunctionResponse *geminiFunctionResponse `json:"functionResponse,omitempty"`
	InlineData       *geminiInlineData       `json:"inlineData,omitempty"`
}

type geminiContent struct {
	Role  string       `json:"role,omitempty"`
	Parts []geminiPart `json:"parts"`
}

type geminiFunctionDecl struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type geminiTool struct {
	FunctionDeclarations []geminiFunctionDecl `json:"functionDeclarations,omitempty"`
}

type geminiThinkingConfig struct {
	IncludeThoughts bool  `json:"includeThoughts"`
	ThinkingBudget  int32 `json:"thinkingBudget,omitempty"`
}

type geminiGenerationConfig struct {
	Temperature     *float64              `json:"temperature,omitempty"`
	MaxOutputTokens int32                 `json:"maxOutputTokens,omitempty"`
	ThinkingConfig  *geminiThinkingConfig `json:"thinkingConfig,omitempty"`
}

type geminiRequest struct {
	SystemInstruction *geminiContent          `json:"systemInstruction,omitempty"`
	Contents          []geminiContent         `json:"contents"`
	Tools             []geminiTool            `json:"tools,omitempty"`
	GenerationConfig  *geminiGenerationConfig `json:"generationConfig,omitempty"`
}

// StreamChat sends a streamGenerateContent?alt=sse request to Gemini and emits normalized StreamEvents.
func (p *GeminiProvider) StreamChat(ctx context.Context, req ChatRequest) (<-chan StreamEvent, error) {
	if strings.TrimSpace(req.ModelCode) == "" {
		return nil, fmt.Errorf("%w: model_code is required", ErrInvalidRequest)
	}
	if err := validateAttachments("google", req.Messages, true, true); err != nil {
		return nil, err
	}

	payload, err := buildGeminiRequest(req)
	if err != nil {
		return nil, err
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("gemini: marshal request: %w", err)
	}

	endpoint, err := resolveGeminiEndpoint(p.baseURL, req.ModelCode)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("gemini: create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	if p.apiKey != "" {
		httpReq.Header.Set("x-goog-api-key", p.apiKey)
	}
	applyExtraHeaders(httpReq.Header, p.extraHeaders)

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, &ProviderError{
			Provider:  "google",
			Code:      "transport_error",
			Message:   err.Error(),
			Retryable: ctx.Err() == nil,
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody := readErrorBody(resp.Body)
		_ = resp.Body.Close()
		return nil, parseGeminiHTTPError(resp.StatusCode, resp.Header, errBody)
	}

	ch := make(chan StreamEvent, defaultStreamBufferSize)
	go func() {
		defer close(ch)
		defer resp.Body.Close()

		if err := p.consumeSSE(ctx, resp.Body, ch); err != nil && ctx.Err() == nil {
			sendStreamEvent(ctx, ch, StreamEvent{
				Type:     EventError,
				Provider: "google",
				Error:    err,
			})
		}
	}()
	return ch, nil
}

func resolveGeminiEndpoint(baseURL, modelCode string) (string, error) {
	modelEsc := url.PathEscape(strings.TrimPrefix(modelCode, "models/"))
	var raw string
	switch {
	case strings.Contains(baseURL, ":streamGenerateContent"):
		raw = baseURL
	case strings.HasSuffix(baseURL, "/v1beta") || strings.HasSuffix(baseURL, "/v1"):
		raw = baseURL + "/models/" + modelEsc + ":streamGenerateContent"
	default:
		raw = baseURL + "/v1beta/models/" + modelEsc + ":streamGenerateContent"
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("gemini: invalid endpoint URL: %w", err)
	}
	q := u.Query()
	if q.Get("alt") == "" {
		q.Set("alt", "sse")
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func buildGeminiRequest(req ChatRequest) (geminiRequest, error) {
	var sysInstr *geminiContent
	if req.SystemPrompt != "" {
		sysInstr = &geminiContent{
			Parts: []geminiPart{{Text: req.SystemPrompt}},
		}
	}

	contents := make([]geminiContent, 0, len(req.Messages))
	for _, m := range req.Messages {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		if role == "system" {
			continue
		}
		geminiRole := "user"
		if role == "assistant" || role == "model" {
			geminiRole = "model"
		}

		parts := make([]geminiPart, 0, len(m.Blocks))
		for _, b := range m.Blocks {
			switch b.Type {
			case protocol.BlockTypeText, "":
				if b.Text == "" && b.ThoughtSignature == "" {
					continue
				}
				parts = append(parts, geminiPart{
					Text:             b.Text,
					ThoughtSignature: b.ThoughtSignature,
				})
			case protocol.BlockTypeThinking:
				if b.Thinking == "" && b.ThoughtSignature == "" {
					continue
				}
				parts = append(parts, geminiPart{
					Text:             b.Thinking,
					Thought:          true,
					ThoughtSignature: b.ThoughtSignature,
				})
			case protocol.BlockTypeToolUse:
				argsRaw := json.RawMessage(`{}`)
				if trimmed := strings.TrimSpace(b.ArgumentsJSON); trimmed != "" && json.Valid([]byte(trimmed)) {
					argsRaw = json.RawMessage(trimmed)
				}
				parts = append(parts, geminiPart{
					ThoughtSignature: b.ThoughtSignature,
					FunctionCall: &geminiFunctionCall{
						ID:   b.ToolCallID,
						Name: b.ToolName,
						Args: argsRaw,
					},
				})
			case protocol.BlockTypeToolResult:
				respObj := wrapGeminiToolResult(b.ResultJSON, b.IsError)
				fnName := b.ToolName
				if fnName == "" {
					fnName = b.ToolCallID
				}
				parts = append(parts, geminiPart{
					FunctionResponse: &geminiFunctionResponse{
						ID:       b.ToolCallID,
						Name:     fnName,
						Response: respObj,
					},
				})
			case protocol.BlockTypeAttachment:
				if geminiRole != "user" {
					return geminiRequest{}, fmt.Errorf("%w: gemini only supports attachments in user messages (message role %q)",
						ErrUnsupportedAttachment, role)
				}
				mimeType := NormalizeAttachmentMIMEType(b.AttachmentMIMEType)
				if _, ok := ClassifyAttachmentMIME(mimeType); !ok {
					return geminiRequest{}, fmt.Errorf("%w: gemini cannot forward %s with mime type %q",
						ErrUnsupportedAttachment, attachmentLabel(b), mimeType)
				}
				parts = append(parts, geminiPart{
					InlineData: &geminiInlineData{
						MIMEType: mimeType,
						Data:     base64.StdEncoding.EncodeToString(b.AttachmentData),
					},
				})
			}
		}
		if len(parts) == 0 {
			continue
		}
		contents = append(contents, geminiContent{
			Role:  geminiRole,
			Parts: parts,
		})
	}

	var tools []geminiTool
	if len(req.Tools) > 0 {
		decls := make([]geminiFunctionDecl, 0, len(req.Tools))
		for _, t := range req.Tools {
			params := json.RawMessage(`{"type":"object","properties":{}}`)
			if trimmed := bytes.TrimSpace(t.InputSchemaJSON); len(trimmed) > 0 && json.Valid(trimmed) {
				params = trimmed
			}
			decls = append(decls, geminiFunctionDecl{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  params,
			})
		}
		tools = []geminiTool{{FunctionDeclarations: decls}}
	}

	var genCfg *geminiGenerationConfig
	if req.Temperature != nil || req.MaxOutputTokens > 0 || req.EnableThinking {
		genCfg = &geminiGenerationConfig{
			Temperature:     req.Temperature,
			MaxOutputTokens: req.MaxOutputTokens,
		}
		if req.EnableThinking {
			genCfg.ThinkingConfig = &geminiThinkingConfig{
				IncludeThoughts: true,
				ThinkingBudget:  req.ThinkingBudgetTokens,
			}
		}
	}

	return geminiRequest{
		SystemInstruction: sysInstr,
		Contents:          contents,
		Tools:             tools,
		GenerationConfig:  genCfg,
	}, nil
}

func wrapGeminiToolResult(raw string, isError bool) json.RawMessage {
	trimmed := strings.TrimSpace(raw)
	if trimmed != "" && strings.HasPrefix(trimmed, "{") && json.Valid([]byte(trimmed)) {
		return json.RawMessage(trimmed)
	}
	payload := map[string]any{
		"result":   raw,
		"is_error": isError,
	}
	b, _ := json.Marshal(payload)
	return json.RawMessage(b)
}

func (p *GeminiProvider) consumeSSE(ctx context.Context, body interface{ Read([]byte) (int, error) }, ch chan<- StreamEvent) error {
	var usage TokenUsage
	hasUsage := false
	stopReason := "STOP"
	sawFinishReason := false
	toolSeq := 0

	err := parseSSEStream(ctx, body, func(frame sseFrame) (bool, error) {
		data := strings.TrimSpace(frame.Data)
		if data == "" {
			return false, nil
		}

		var chunk struct {
			Candidates []struct {
				Content *struct {
					Parts []geminiPart `json:"parts"`
				} `json:"content"`
				FinishReason string `json:"finishReason"`
			} `json:"candidates"`
			UsageMetadata *struct {
				PromptTokenCount        int64 `json:"promptTokenCount"`
				CandidatesTokenCount    int64 `json:"candidatesTokenCount"`
				ThoughtsTokenCount      int64 `json:"thoughtsTokenCount"`
				CachedContentTokenCount int64 `json:"cachedContentTokenCount"`
			} `json:"usageMetadata"`
			Error *struct {
				Code    int    `json:"code"`
				Status  string `json:"status"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return false, fmt.Errorf("gemini: decode SSE chunk: %w", err)
		}

		if chunk.Error != nil {
			return true, &ProviderError{
				Provider:   "google",
				StatusCode: chunk.Error.Code,
				Code:       chunk.Error.Status,
				Message:    chunk.Error.Message,
				Retryable:  isRetryableStatusCode(chunk.Error.Code),
			}
		}

		if chunk.UsageMetadata != nil {
			hasUsage = true
			inTok := chunk.UsageMetadata.PromptTokenCount
			cached := chunk.UsageMetadata.CachedContentTokenCount
			if cached > 0 && inTok >= cached {
				inTok -= cached
			}
			usage.InputTokens = inTok
			usage.OutputTokens = chunk.UsageMetadata.CandidatesTokenCount + chunk.UsageMetadata.ThoughtsTokenCount
			usage.CacheReadTokens = cached
		}

		for _, cand := range chunk.Candidates {
			if cand.Content != nil {
				for _, part := range cand.Content.Parts {
					if part.Thought {
						if !sendStreamEvent(ctx, ch, StreamEvent{
							Type:             EventThinkingDelta,
							Provider:         "google",
							Thinking:         part.Text,
							ThoughtSignature: part.ThoughtSignature,
						}) {
							return true, ctx.Err()
						}
						continue
					}

					// A functionCall part may carry a thoughtSignature without any
					// visible thought text. Gemini 3 requires that signature to be
					// replayed on the matching functionCall part, so keep it attached
					// to the tool-use event instead of splitting it into a standalone
					// thinking delta (which replay cannot associate with the call).
					if part.FunctionCall != nil {
						toolSeq++
						callID := part.FunctionCall.ID
						if callID == "" {
							callID = fmt.Sprintf("gemini_call_%d_%s", toolSeq, part.FunctionCall.Name)
						}
						argsStr := "{}"
						if trimmed := bytes.TrimSpace(part.FunctionCall.Args); len(trimmed) > 0 {
							argsStr = string(trimmed)
						}
						if !sendStreamEvent(ctx, ch, StreamEvent{
							Type:               EventToolUseDelta,
							Provider:           "google",
							ThoughtSignature:   part.ThoughtSignature,
							ToolCallID:         callID,
							ToolName:           part.FunctionCall.Name,
							ArgumentsJSONDelta: argsStr,
							ToolCallComplete:   true,
						}) {
							return true, ctx.Err()
						}
						continue
					}

					if part.ThoughtSignature != "" {
						if !sendStreamEvent(ctx, ch, StreamEvent{
							Type:             EventThinkingDelta,
							Provider:         "google",
							ThoughtSignature: part.ThoughtSignature,
						}) {
							return true, ctx.Err()
						}
					}

					if part.Text != "" {
						if !sendStreamEvent(ctx, ch, StreamEvent{
							Type:     EventTextDelta,
							Provider: "google",
							Text:     part.Text,
						}) {
							return true, ctx.Err()
						}
					}
				}
			}
			if cand.FinishReason != "" {
				stopReason = cand.FinishReason
				sawFinishReason = true
			}
		}
		return false, nil
	})
	if err != nil {
		return err
	}

	// EOF before any candidate reported a finishReason means the upstream stream
	// was truncated (proxy idle timeout, network reset). Reporting EventCompleted
	// here would silently truncate generated code, so surface an incomplete stream
	// instead and let the caller mark the turn failed/aborted.
	if !sawFinishReason {
		return ErrStreamUnexpectedEOF
	}

	if hasUsage {
		uCopy := usage
		if !sendStreamEvent(ctx, ch, StreamEvent{
			Type:     EventUsage,
			Provider: "google",
			Usage:    &uCopy,
		}) {
			return ctx.Err()
		}
	}
	if !sendStreamEvent(ctx, ch, StreamEvent{
		Type:       EventCompleted,
		Provider:   "google",
		StopReason: stopReason,
	}) {
		return ctx.Err()
	}
	return nil
}

func parseGeminiHTTPError(statusCode int, headers http.Header, body string) error {
	pe := &ProviderError{
		Provider:   "google",
		StatusCode: statusCode,
		Code:       fmt.Sprintf("http_%d", statusCode),
		Message:    body,
		Retryable:  isRetryableStatusCode(statusCode),
		RetryAfter: parseRetryAfterHeader(headers),
	}
	var parsed struct {
		Error *struct {
			Code    int    `json:"code"`
			Status  string `json:"status"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(body), &parsed) == nil && parsed.Error != nil {
		if parsed.Error.Status != "" {
			pe.Code = parsed.Error.Status
		}
		if parsed.Error.Message != "" {
			pe.Message = parsed.Error.Message
		}
	}
	if pe.Message == "" {
		pe.Message = http.StatusText(statusCode)
	}
	return pe
}
