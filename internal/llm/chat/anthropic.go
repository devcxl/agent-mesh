package chat

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/devcxl/agent-mesh/internal/protocol"
)

const (
	defaultAnthropicBaseURL = "https://api.anthropic.com"
	anthropicAPIVersion     = "2023-06-01"
	anthropicCacheBeta      = "prompt-caching-2024-07-31"
	defaultAnthropicMaxToks = 4096
)

// AnthropicProvider implements Provider for the Anthropic Messages streaming SSE API.
type AnthropicProvider struct {
	baseURL      string
	apiKey       string
	extraHeaders map[string]string
	client       *http.Client
}

// NewAnthropicProvider constructs an Anthropic Messages API streaming adapter.
func NewAnthropicProvider(cfg ProviderConfig) *AnthropicProvider {
	baseURL := strings.TrimSpace(cfg.BaseURL)
	if baseURL == "" {
		baseURL = defaultAnthropicBaseURL
	}
	return &AnthropicProvider{
		baseURL:      strings.TrimRight(baseURL, "/"),
		apiKey:       cfg.APIKey,
		extraHeaders: cfg.ExtraHeaders,
		client:       defaultHTTPClient(cfg.HTTPClient),
	}
}

type anthropicCacheControl struct {
	Type string `json:"type"`
}

type anthropicSystemBlock struct {
	Type         string                 `json:"type"`
	Text         string                 `json:"text"`
	CacheControl *anthropicCacheControl `json:"cache_control,omitempty"`
}

type anthropicThinkingConfig struct {
	Type         string `json:"type"`
	BudgetTokens int32  `json:"budget_tokens"`
}

type anthropicTool struct {
	Name         string                 `json:"name"`
	Description  string                 `json:"description,omitempty"`
	InputSchema  json.RawMessage        `json:"input_schema"`
	CacheControl *anthropicCacheControl `json:"cache_control,omitempty"`
}

type anthropicSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

type anthropicContentBlock struct {
	Type         string                 `json:"type"`
	Text         string                 `json:"text,omitempty"`
	Thinking     string                 `json:"thinking,omitempty"`
	Signature    string                 `json:"signature,omitempty"`
	ID           string                 `json:"id,omitempty"`
	Name         string                 `json:"name,omitempty"`
	Input        json.RawMessage        `json:"input,omitempty"`
	ToolUseID    string                 `json:"tool_use_id,omitempty"`
	Content      string                 `json:"content,omitempty"`
	IsError      bool                   `json:"is_error,omitempty"`
	Source       *anthropicSource       `json:"source,omitempty"`
	CacheControl *anthropicCacheControl `json:"cache_control,omitempty"`
}

type anthropicMessage struct {
	Role    string                  `json:"role"`
	Content []anthropicContentBlock `json:"content"`
}

type anthropicRequest struct {
	Model       string                   `json:"model"`
	MaxTokens   int32                    `json:"max_tokens"`
	Stream      bool                     `json:"stream"`
	System      any                      `json:"system,omitempty"`
	Messages    []anthropicMessage       `json:"messages"`
	Tools       []anthropicTool          `json:"tools,omitempty"`
	Temperature *float64                 `json:"temperature,omitempty"`
	Thinking    *anthropicThinkingConfig `json:"thinking,omitempty"`
}

// StreamChat sends a streaming Messages request to Anthropic and emits normalized StreamEvents.
func (p *AnthropicProvider) StreamChat(ctx context.Context, req ChatRequest) (<-chan StreamEvent, error) {
	if strings.TrimSpace(req.ModelCode) == "" {
		return nil, fmt.Errorf("%w: model_code is required", ErrInvalidRequest)
	}
	if err := validateAttachments("anthropic", req.Messages, true, true); err != nil {
		return nil, err
	}

	payload, err := buildAnthropicRequest(req)
	if err != nil {
		return nil, err
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("anthropic: marshal request: %w", err)
	}

	endpoint := resolveAnthropicEndpoint(p.baseURL)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("anthropic: create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("anthropic-version", anthropicAPIVersion)
	if p.apiKey != "" {
		httpReq.Header.Set("x-api-key", p.apiKey)
	}
	if req.EnablePromptCache {
		httpReq.Header.Set("anthropic-beta", anthropicCacheBeta)
	}
	applyExtraHeaders(httpReq.Header, p.extraHeaders)

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, &ProviderError{
			Provider:  "anthropic",
			Code:      "transport_error",
			Message:   err.Error(),
			Retryable: ctx.Err() == nil,
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody := readErrorBody(resp.Body)
		_ = resp.Body.Close()
		return nil, parseAnthropicHTTPError(resp.StatusCode, resp.Header, errBody)
	}

	ch := make(chan StreamEvent, defaultStreamBufferSize)
	go func() {
		defer close(ch)
		defer resp.Body.Close()

		if err := p.consumeSSE(ctx, resp.Body, ch); err != nil && ctx.Err() == nil {
			sendStreamEvent(ctx, ch, StreamEvent{
				Type:     EventError,
				Provider: "anthropic",
				Error:    err,
			})
		}
	}()
	return ch, nil
}

func resolveAnthropicEndpoint(baseURL string) string {
	switch {
	case strings.HasSuffix(baseURL, "/v1/messages"):
		return baseURL
	case strings.HasSuffix(baseURL, "/v1"):
		return baseURL + "/messages"
	default:
		return baseURL + "/v1/messages"
	}
}

func buildAnthropicRequest(req ChatRequest) (anthropicRequest, error) {
	maxTokens := req.MaxOutputTokens
	if maxTokens <= 0 {
		maxTokens = defaultAnthropicMaxToks
	}

	var thinkingCfg *anthropicThinkingConfig
	if req.EnableThinking {
		budget := req.ThinkingBudgetTokens
		if budget <= 0 {
			budget = 2048
		}
		if maxTokens <= budget {
			maxTokens = budget + 1024
		}
		thinkingCfg = &anthropicThinkingConfig{
			Type:         "enabled",
			BudgetTokens: budget,
		}
	}

	var sysPayload any
	if req.SystemPrompt != "" {
		if req.EnablePromptCache {
			sysPayload = []anthropicSystemBlock{{
				Type:         "text",
				Text:         req.SystemPrompt,
				CacheControl: &anthropicCacheControl{Type: "ephemeral"},
			}}
		} else {
			sysPayload = req.SystemPrompt
		}
	}

	tools := make([]anthropicTool, 0, len(req.Tools))
	for i, t := range req.Tools {
		schema := json.RawMessage(`{"type":"object","properties":{}}`)
		if trimmed := bytes.TrimSpace(t.InputSchemaJSON); len(trimmed) > 0 && json.Valid(trimmed) {
			schema = trimmed
		}
		var cc *anthropicCacheControl
		if req.EnablePromptCache && i == len(req.Tools)-1 {
			cc = &anthropicCacheControl{Type: "ephemeral"}
		}
		tools = append(tools, anthropicTool{
			Name:         t.Name,
			Description:  t.Description,
			InputSchema:  schema,
			CacheControl: cc,
		})
	}

	msgs := make([]anthropicMessage, 0, len(req.Messages))
	for _, m := range req.Messages {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		if role == "system" {
			continue
		}
		if role == "tool" {
			role = "user"
		}
		if role != "user" && role != "assistant" {
			role = "user"
		}

		blocks := make([]anthropicContentBlock, 0, len(m.Blocks))
		for _, b := range m.Blocks {
			switch b.Type {
			case protocol.BlockTypeText, "":
				if b.Text == "" {
					continue
				}
				blocks = append(blocks, anthropicContentBlock{
					Type: "text",
					Text: b.Text,
				})
			case protocol.BlockTypeThinking:
				if b.Thinking == "" && b.Signature == "" {
					continue
				}
				blocks = append(blocks, anthropicContentBlock{
					Type:      "thinking",
					Thinking:  b.Thinking,
					Signature: b.Signature,
				})
			case protocol.BlockTypeToolUse:
				inputRaw := json.RawMessage(`{}`)
				if trimmed := strings.TrimSpace(b.ArgumentsJSON); trimmed != "" && json.Valid([]byte(trimmed)) {
					inputRaw = json.RawMessage(trimmed)
				}
				blocks = append(blocks, anthropicContentBlock{
					Type:  "tool_use",
					ID:    b.ToolCallID,
					Name:  b.ToolName,
					Input: inputRaw,
				})
			case protocol.BlockTypeToolResult:
				blocks = append(blocks, anthropicContentBlock{
					Type:      "tool_result",
					ToolUseID: b.ToolCallID,
					Content:   b.ResultJSON,
					IsError:   b.IsError,
				})
			case protocol.BlockTypeAttachment:
				src, err := anthropicAttachmentSource(b)
				if err != nil {
					return anthropicRequest{}, err
				}
				blockType := "image"
				if kind, _ := ClassifyAttachmentMIME(b.AttachmentMIMEType); kind == AttachmentKindPDF {
					blockType = "document"
				}
				blocks = append(blocks, anthropicContentBlock{
					Type:   blockType,
					Source: src,
				})
			}
		}
		if len(blocks) == 0 {
			continue
		}
		// Merge consecutive messages of the same role as required by Anthropic API.
		if len(msgs) > 0 && msgs[len(msgs)-1].Role == role {
			msgs[len(msgs)-1].Content = append(msgs[len(msgs)-1].Content, blocks...)
		} else {
			msgs = append(msgs, anthropicMessage{
				Role:    role,
				Content: blocks,
			})
		}
	}

	if req.EnablePromptCache && len(msgs) > 0 {
		// Anthropic rejects cache_control on a trailing thinking block. Attach
		// the marker to the last cacheable block (text/tool_use/tool_result)
		// instead, and skip the message entirely when it has none.
		markAnthropicCacheableBlock(msgs[len(msgs)-1].Content)
	}

	var tempPtr *float64
	if req.Temperature != nil && !req.EnableThinking {
		tempPtr = req.Temperature
	}

	return anthropicRequest{
		Model:       req.ModelCode,
		MaxTokens:   maxTokens,
		Stream:      true,
		System:      sysPayload,
		Messages:    msgs,
		Tools:       tools,
		Temperature: tempPtr,
		Thinking:    thinkingCfg,
	}, nil
}

// markAnthropicCacheableBlock sets cache_control on the last block type
// Anthropic accepts a cache breakpoint on. Thinking blocks are never cacheable
// (the API rejects cache_control on them), and a message with only thinking
// content simply gets no marker.
func markAnthropicCacheableBlock(blocks []anthropicContentBlock) {
	for i := len(blocks) - 1; i >= 0; i-- {
		switch blocks[i].Type {
		case "text", "tool_use", "tool_result":
			blocks[i].CacheControl = &anthropicCacheControl{Type: "ephemeral"}
			return
		}
	}
}

func anthropicAttachmentSource(block ChatBlock) (*anthropicSource, error) {
	mimeType := NormalizeAttachmentMIMEType(block.AttachmentMIMEType)
	if _, ok := ClassifyAttachmentMIME(mimeType); !ok {
		return nil, fmt.Errorf("%w: anthropic cannot forward %s with mime type %q",
			ErrUnsupportedAttachment, attachmentLabel(block), mimeType)
	}
	return &anthropicSource{
		Type:      "base64",
		MediaType: mimeType,
		Data:      base64.StdEncoding.EncodeToString(block.AttachmentData),
	}, nil
}

func (p *AnthropicProvider) consumeSSE(ctx context.Context, body interface{ Read([]byte) (int, error) }, ch chan<- StreamEvent) error {
	type activeBlock struct {
		blockType string
		toolID    string
		toolName  string
	}
	blocks := make(map[int]activeBlock)
	var usage TokenUsage
	hasUsage := false
	stopReason := "end_turn"
	completedSent := false

	err := parseSSEStream(ctx, body, func(frame sseFrame) (bool, error) {
		if frame.Data == "" {
			return false, nil
		}
		var env struct {
			Type    string `json:"type"`
			Index   int    `json:"index"`
			Message *struct {
				Usage *struct {
					InputTokens              int64 `json:"input_tokens"`
					OutputTokens             int64 `json:"output_tokens"`
					CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
					CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
				} `json:"usage"`
			} `json:"message"`
			ContentBlock *struct {
				Type string `json:"type"`
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"content_block"`
			Delta *struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				Thinking    string `json:"thinking"`
				Signature   string `json:"signature"`
				PartialJSON string `json:"partial_json"`
				StopReason  string `json:"stop_reason"`
			} `json:"delta"`
			Usage *struct {
				InputTokens              *int64 `json:"input_tokens"`
				OutputTokens             *int64 `json:"output_tokens"`
				CacheReadInputTokens     *int64 `json:"cache_read_input_tokens"`
				CacheCreationInputTokens *int64 `json:"cache_creation_input_tokens"`
			} `json:"usage"`
			Error *struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(frame.Data), &env); err != nil {
			return false, fmt.Errorf("anthropic: decode SSE frame: %w", err)
		}

		eventType := env.Type
		if eventType == "" {
			eventType = frame.Event
		}

		switch eventType {
		case "ping":
			return false, nil

		case "message_start":
			if env.Message != nil && env.Message.Usage != nil {
				u := env.Message.Usage
				usage.InputTokens = u.InputTokens
				usage.OutputTokens = u.OutputTokens
				usage.CacheReadTokens = u.CacheReadInputTokens
				usage.CacheWriteTokens = u.CacheCreationInputTokens
				hasUsage = true
			}

		case "content_block_start":
			if env.ContentBlock != nil {
				ab := activeBlock{
					blockType: env.ContentBlock.Type,
					toolID:    env.ContentBlock.ID,
					toolName:  env.ContentBlock.Name,
				}
				blocks[env.Index] = ab
				if ab.blockType == "tool_use" {
					if !sendStreamEvent(ctx, ch, StreamEvent{
						Type:       EventToolUseDelta,
						Provider:   "anthropic",
						ToolCallID: ab.toolID,
						ToolName:   ab.toolName,
					}) {
						return true, ctx.Err()
					}
				}
			}

		case "content_block_delta":
			if env.Delta == nil {
				return false, nil
			}
			ab := blocks[env.Index]
			switch env.Delta.Type {
			case "text_delta":
				if env.Delta.Text != "" {
					if !sendStreamEvent(ctx, ch, StreamEvent{
						Type:     EventTextDelta,
						Provider: "anthropic",
						Text:     env.Delta.Text,
					}) {
						return true, ctx.Err()
					}
				}
			case "thinking_delta":
				if env.Delta.Thinking != "" {
					if !sendStreamEvent(ctx, ch, StreamEvent{
						Type:     EventThinkingDelta,
						Provider: "anthropic",
						Thinking: env.Delta.Thinking,
					}) {
						return true, ctx.Err()
					}
				}
			case "signature_delta":
				if env.Delta.Signature != "" {
					if !sendStreamEvent(ctx, ch, StreamEvent{
						Type:      EventThinkingDelta,
						Provider:  "anthropic",
						Signature: env.Delta.Signature,
					}) {
						return true, ctx.Err()
					}
				}
			case "input_json_delta":
				if env.Delta.PartialJSON != "" {
					if !sendStreamEvent(ctx, ch, StreamEvent{
						Type:               EventToolUseDelta,
						Provider:           "anthropic",
						ToolCallID:         ab.toolID,
						ToolName:           ab.toolName,
						ArgumentsJSONDelta: env.Delta.PartialJSON,
					}) {
						return true, ctx.Err()
					}
				}
			}

		case "content_block_stop":
			if ab, ok := blocks[env.Index]; ok {
				if ab.blockType == "tool_use" {
					if !sendStreamEvent(ctx, ch, StreamEvent{
						Type:             EventToolUseDelta,
						Provider:         "anthropic",
						ToolCallID:       ab.toolID,
						ToolName:         ab.toolName,
						ToolCallComplete: true,
					}) {
						return true, ctx.Err()
					}
				}
				delete(blocks, env.Index)
			}

		case "message_delta":
			if env.Delta != nil && env.Delta.StopReason != "" {
				stopReason = env.Delta.StopReason
			}
			if env.Usage != nil {
				hasUsage = true
				if env.Usage.InputTokens != nil {
					usage.InputTokens = *env.Usage.InputTokens
				}
				if env.Usage.OutputTokens != nil {
					usage.OutputTokens = *env.Usage.OutputTokens
				}
				if env.Usage.CacheReadInputTokens != nil {
					usage.CacheReadTokens = *env.Usage.CacheReadInputTokens
				}
				if env.Usage.CacheCreationInputTokens != nil {
					usage.CacheWriteTokens = *env.Usage.CacheCreationInputTokens
				}
			}

		case "message_stop":
			if hasUsage {
				uCopy := usage
				if !sendStreamEvent(ctx, ch, StreamEvent{
					Type:     EventUsage,
					Provider: "anthropic",
					Usage:    &uCopy,
				}) {
					return true, ctx.Err()
				}
			}
			completedSent = true
			if !sendStreamEvent(ctx, ch, StreamEvent{
				Type:       EventCompleted,
				Provider:   "anthropic",
				StopReason: stopReason,
			}) {
				return true, ctx.Err()
			}
			return true, nil

		case "error":
			code := "stream_error"
			msg := "upstream anthropic stream error"
			if env.Error != nil {
				if env.Error.Type != "" {
					code = env.Error.Type
				}
				if env.Error.Message != "" {
					msg = env.Error.Message
				}
			}
			return true, &ProviderError{
				Provider:  "anthropic",
				Code:      code,
				Message:   msg,
				Retryable: code == "overloaded_error" || code == "rate_limit_error" || code == "api_error",
			}
		}
		return false, nil
	})
	if err != nil {
		return err
	}
	if !completedSent {
		return ErrStreamUnexpectedEOF
	}
	return nil
}

func parseAnthropicHTTPError(statusCode int, headers http.Header, body string) error {
	pe := &ProviderError{
		Provider:   "anthropic",
		StatusCode: statusCode,
		Code:       fmt.Sprintf("http_%d", statusCode),
		Message:    body,
		Retryable:  isRetryableStatusCode(statusCode) || statusCode == 529,
		RetryAfter: parseRetryAfterHeader(headers),
	}
	var parsed struct {
		Error *struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(body), &parsed) == nil && parsed.Error != nil {
		if parsed.Error.Type != "" {
			pe.Code = parsed.Error.Type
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
