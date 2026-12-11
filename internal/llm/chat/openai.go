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

const defaultOpenAIBaseURL = "https://api.openai.com"

// OpenAIProvider implements Provider for OpenAI-compatible Chat Completions SSE endpoints
// (covering openai_compatible, typesafe, and opencode provider types).
type OpenAIProvider struct {
	providerType string
	baseURL      string
	apiKey       string
	extraHeaders map[string]string
	client       *http.Client
	options      OpenAIOptions
}

// NewOpenAIProvider constructs an OpenAI-compatible streaming adapter.
func NewOpenAIProvider(cfg ProviderConfig) *OpenAIProvider {
	pt := strings.ToLower(strings.TrimSpace(cfg.ProviderType))
	if pt == "" {
		pt = "openai_compatible"
	}
	baseURL := strings.TrimSpace(cfg.BaseURL)
	if baseURL == "" {
		baseURL = defaultOpenAIBaseURL
	}
	return &OpenAIProvider{
		providerType: pt,
		baseURL:      strings.TrimRight(baseURL, "/"),
		apiKey:       cfg.APIKey,
		extraHeaders: cfg.ExtraHeaders,
		client:       defaultHTTPClient(cfg.HTTPClient),
		options:      cfg.OpenAIOptions,
	}
}

type openAIToolCallFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type openAIToolCall struct {
	ID       string                 `json:"id"`
	Type     string                 `json:"type"`
	Function openAIToolCallFunction `json:"function"`
}

type openAIMessage struct {
	Role string `json:"role"`
	// Content is either a plain string (text-only messages, tool results) or a
	// []openAIContentPart slice when a user message carries image/PDF parts.
	Content    any              `json:"content,omitempty"`
	ToolCalls  []openAIToolCall `json:"tool_calls,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
}

type openAIImageURL struct {
	URL    string `json:"url"`
	Detail string `json:"detail,omitempty"`
}

type openAIFilePart struct {
	Filename string `json:"filename,omitempty"`
	FileData string `json:"file_data,omitempty"`
}

type openAIContentPart struct {
	Type     string          `json:"type"`
	Text     string          `json:"text,omitempty"`
	ImageURL *openAIImageURL `json:"image_url,omitempty"`
	File     *openAIFilePart `json:"file,omitempty"`
}

type openAITool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description,omitempty"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

type openAIStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type openAIChatRequest struct {
	Model               string               `json:"model"`
	Messages            []openAIMessage      `json:"messages"`
	Tools               []openAITool         `json:"tools,omitempty"`
	Stream              bool                 `json:"stream"`
	StreamOptions       *openAIStreamOptions `json:"stream_options,omitempty"`
	Temperature         *float64             `json:"temperature,omitempty"`
	MaxTokens           int32                `json:"max_tokens,omitempty"`
	MaxCompletionTokens int32                `json:"max_completion_tokens,omitempty"`
}

// StreamChat sends a streaming Chat Completions request and emits normalized StreamEvents.
func (p *OpenAIProvider) StreamChat(ctx context.Context, req ChatRequest) (<-chan StreamEvent, error) {
	if strings.TrimSpace(req.ModelCode) == "" {
		return nil, fmt.Errorf("%w: model_code is required", ErrInvalidRequest)
	}
	if err := validateAttachments(p.providerType, req.Messages, true, p.options.FileInput); err != nil {
		return nil, err
	}

	payload, err := buildOpenAIRequest(req, p.options)
	if err != nil {
		return nil, err
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("%s: marshal request: %w", p.providerType, err)
	}

	endpoint := resolveOpenAIEndpoint(p.baseURL)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("%s: create request: %w", p.providerType, err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	if p.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	applyExtraHeaders(httpReq.Header, p.extraHeaders)

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, &ProviderError{
			Provider:  p.providerType,
			Code:      "transport_error",
			Message:   err.Error(),
			Retryable: ctx.Err() == nil,
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody := readErrorBody(resp.Body)
		_ = resp.Body.Close()
		return nil, parseOpenAIHTTPError(p.providerType, resp.StatusCode, resp.Header, errBody)
	}

	ch := make(chan StreamEvent, defaultStreamBufferSize)
	go func() {
		defer close(ch)
		defer resp.Body.Close()

		if err := p.consumeSSE(ctx, resp.Body, ch); err != nil && ctx.Err() == nil {
			sendStreamEvent(ctx, ch, StreamEvent{
				Type:     EventError,
				Provider: p.providerType,
				Error:    err,
			})
		}
	}()
	return ch, nil
}

func resolveOpenAIEndpoint(baseURL string) string {
	switch {
	case strings.HasSuffix(baseURL, "/chat/completions"):
		return baseURL
	case strings.HasSuffix(baseURL, "/v1"):
		return baseURL + "/chat/completions"
	default:
		return baseURL + "/v1/chat/completions"
	}
}

func buildOpenAIRequest(req ChatRequest, opts OpenAIOptions) (openAIChatRequest, error) {
	msgs := make([]openAIMessage, 0, len(req.Messages)+1)
	if req.SystemPrompt != "" {
		msgs = append(msgs, openAIMessage{
			Role:    "system",
			Content: req.SystemPrompt,
		})
	}

	for mi, m := range req.Messages {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		switch role {
		case "system":
			var textBuf strings.Builder
			for _, b := range m.Blocks {
				if b.Text != "" {
					textBuf.WriteString(b.Text)
				}
			}
			if textBuf.Len() > 0 {
				msgs = append(msgs, openAIMessage{Role: "system", Content: textBuf.String()})
			}

		case "tool":
			for _, b := range m.Blocks {
				if b.Type == protocol.BlockTypeToolResult || b.ToolCallID != "" {
					content := b.ResultJSON
					if content == "" {
						content = b.Text
					}
					msgs = append(msgs, openAIMessage{
						Role:       "tool",
						ToolCallID: b.ToolCallID,
						Content:    content,
					})
				}
			}

		case "assistant":
			var textBuf strings.Builder
			var toolCalls []openAIToolCall
			for _, b := range m.Blocks {
				switch b.Type {
				case protocol.BlockTypeText, "":
					textBuf.WriteString(b.Text)
				case protocol.BlockTypeToolUse:
					args := strings.TrimSpace(b.ArgumentsJSON)
					if args == "" {
						args = "{}"
					}
					toolCalls = append(toolCalls, openAIToolCall{
						ID:   b.ToolCallID,
						Type: "function",
						Function: openAIToolCallFunction{
							Name:      b.ToolName,
							Arguments: args,
						},
					})
				case protocol.BlockTypeAttachment:
					return openAIChatRequest{}, fmt.Errorf("%w: openai assistant messages[%d] cannot carry attachments", ErrUnsupportedAttachment, mi)
				}
			}
			if textBuf.Len() > 0 || len(toolCalls) > 0 {
				msgs = append(msgs, openAIMessage{
					Role:      "assistant",
					Content:   textBuf.String(),
					ToolCalls: toolCalls,
				})
			}

		default: // user
			var textBuf strings.Builder
			parts := make([]openAIContentPart, 0, len(m.Blocks))
			hasAttachment := false
			for _, b := range m.Blocks {
				switch b.Type {
				case protocol.BlockTypeToolResult:
					msgs = append(msgs, openAIMessage{
						Role:       "tool",
						ToolCallID: b.ToolCallID,
						Content:    b.ResultJSON,
					})
				case protocol.BlockTypeAttachment:
					part, err := openAIAttachmentPart(b, opts)
					if err != nil {
						return openAIChatRequest{}, err
					}
					hasAttachment = true
					parts = append(parts, part)
				default:
					textBuf.WriteString(b.Text)
				}
			}
			if hasAttachment {
				content := make([]openAIContentPart, 0, len(parts)+1)
				if textBuf.Len() > 0 {
					content = append(content, openAIContentPart{Type: "text", Text: textBuf.String()})
				}
				content = append(content, parts...)
				msgs = append(msgs, openAIMessage{Role: "user", Content: content})
			} else if textBuf.Len() > 0 {
				msgs = append(msgs, openAIMessage{Role: "user", Content: textBuf.String()})
			}
		}
	}

	tools := make([]openAITool, 0, len(req.Tools))
	for _, t := range req.Tools {
		params := json.RawMessage(`{"type":"object","properties":{}}`)
		if trimmed := bytes.TrimSpace(t.InputSchemaJSON); len(trimmed) > 0 && json.Valid(trimmed) {
			params = trimmed
		}
		var ot openAITool
		ot.Type = "function"
		ot.Function.Name = t.Name
		ot.Function.Description = t.Description
		ot.Function.Parameters = params
		tools = append(tools, ot)
	}

	out := openAIChatRequest{
		Model:       req.ModelCode,
		Messages:    msgs,
		Tools:       tools,
		Stream:      true,
		Temperature: req.Temperature,
	}
	// Only opt-in capabilities are serialized: generic OpenAI-compatible proxies
	// reject unknown fields, and reasoning models reject max_tokens.
	if opts.StreamUsage {
		out.StreamOptions = &openAIStreamOptions{IncludeUsage: true}
	}
	if req.MaxOutputTokens > 0 {
		if opts.MaxCompletionTokens {
			out.MaxCompletionTokens = req.MaxOutputTokens
		} else {
			out.MaxTokens = req.MaxOutputTokens
		}
	}
	return out, nil
}

func openAIAttachmentPart(block ChatBlock, opts OpenAIOptions) (openAIContentPart, error) {
	mimeType := NormalizeAttachmentMIMEType(block.AttachmentMIMEType)
	kind, ok := ClassifyAttachmentMIME(mimeType)
	if !ok {
		return openAIContentPart{}, fmt.Errorf("%w: openai cannot forward %s with mime type %q",
			ErrUnsupportedAttachment, attachmentLabel(block), mimeType)
	}
	encoded := base64.StdEncoding.EncodeToString(block.AttachmentData)
	dataURL := "data:" + mimeType + ";base64," + encoded

	switch kind {
	case AttachmentKindImage:
		return openAIContentPart{
			Type:     "image_url",
			ImageURL: &openAIImageURL{URL: dataURL},
		}, nil
	case AttachmentKindPDF:
		if !opts.FileInput {
			return openAIContentPart{}, fmt.Errorf("%w: openai cannot forward PDF %s (file_input capability is disabled)",
				ErrUnsupportedAttachment, attachmentLabel(block))
		}
		filename := strings.TrimSpace(block.AttachmentFilename)
		if filename == "" {
			filename = "attachment.pdf"
		}
		return openAIContentPart{
			Type: "file",
			File: &openAIFilePart{Filename: filename, FileData: dataURL},
		}, nil
	default:
		return openAIContentPart{}, fmt.Errorf("%w: openai cannot forward %s", ErrUnsupportedAttachment, attachmentLabel(block))
	}
}

func (p *OpenAIProvider) consumeSSE(ctx context.Context, body interface{ Read([]byte) (int, error) }, ch chan<- StreamEvent) error {
	type activeTool struct {
		id        string
		name      string
		completed bool
	}
	activeTools := make(map[int]*activeTool)
	toolOrder := make([]int, 0)

	var usage TokenUsage
	hasUsage := false
	stopReason := "stop"
	completedSent := false
	sawFinishReason := false

	finalizeTools := func() bool {
		for _, idx := range toolOrder {
			tc := activeTools[idx]
			if tc != nil && !tc.completed {
				tc.completed = true
				if !sendStreamEvent(ctx, ch, StreamEvent{
					Type:             EventToolUseDelta,
					Provider:         p.providerType,
					ToolCallID:       tc.id,
					ToolName:         tc.name,
					ToolCallComplete: true,
				}) {
					return false
				}
			}
		}
		return true
	}

	emitDone := func() bool {
		if !finalizeTools() {
			return false
		}
		if hasUsage {
			uCopy := usage
			if !sendStreamEvent(ctx, ch, StreamEvent{
				Type:     EventUsage,
				Provider: p.providerType,
				Usage:    &uCopy,
			}) {
				return false
			}
		}
		completedSent = true
		return sendStreamEvent(ctx, ch, StreamEvent{
			Type:       EventCompleted,
			Provider:   p.providerType,
			StopReason: stopReason,
		})
	}

	err := parseSSEStream(ctx, body, func(frame sseFrame) (bool, error) {
		data := strings.TrimSpace(frame.Data)
		if data == "" {
			return false, nil
		}
		if data == "[DONE]" {
			if !emitDone() {
				return true, ctx.Err()
			}
			return true, nil
		}

		var chunk struct {
			Choices []struct {
				Delta struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
					Reasoning        string `json:"reasoning"`
					ToolCalls        []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
			Usage *struct {
				PromptTokens        int64 `json:"prompt_tokens"`
				CompletionTokens    int64 `json:"completion_tokens"`
				PromptCacheHit      int64 `json:"prompt_cache_hit_tokens"`
				PromptTokensDetails *struct {
					CachedTokens int64 `json:"cached_tokens"`
				} `json:"prompt_tokens_details"`
			} `json:"usage"`
			Error *struct {
				Code    any    `json:"code"`
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return false, fmt.Errorf("%s: decode SSE chunk: %w", p.providerType, err)
		}

		if chunk.Error != nil {
			code := chunk.Error.Type
			if code == "" && chunk.Error.Code != nil {
				code = fmt.Sprint(chunk.Error.Code)
			}
			return true, &ProviderError{
				Provider:  p.providerType,
				Code:      code,
				Message:   chunk.Error.Message,
				Retryable: code == "rate_limit_exceeded" || code == "server_error",
			}
		}

		if chunk.Usage != nil {
			hasUsage = true
			cached := chunk.Usage.PromptCacheHit
			if chunk.Usage.PromptTokensDetails != nil && chunk.Usage.PromptTokensDetails.CachedTokens > cached {
				cached = chunk.Usage.PromptTokensDetails.CachedTokens
			}
			inTok := chunk.Usage.PromptTokens
			if cached > 0 && inTok >= cached {
				inTok -= cached
			}
			usage.InputTokens = inTok
			usage.OutputTokens = chunk.Usage.CompletionTokens
			usage.CacheReadTokens = cached
		}

		for _, c := range chunk.Choices {
			reasoning := c.Delta.ReasoningContent
			if reasoning == "" {
				reasoning = c.Delta.Reasoning
			}
			if reasoning != "" {
				if !sendStreamEvent(ctx, ch, StreamEvent{
					Type:     EventThinkingDelta,
					Provider: p.providerType,
					Thinking: reasoning,
				}) {
					return true, ctx.Err()
				}
			}
			if c.Delta.Content != "" {
				if !sendStreamEvent(ctx, ch, StreamEvent{
					Type:     EventTextDelta,
					Provider: p.providerType,
					Text:     c.Delta.Content,
				}) {
					return true, ctx.Err()
				}
			}
			for _, tc := range c.Delta.ToolCalls {
				entry, exists := activeTools[tc.Index]
				if !exists {
					entry = &activeTool{}
					activeTools[tc.Index] = entry
					toolOrder = append(toolOrder, tc.Index)
				}
				if tc.ID != "" {
					entry.id = tc.ID
				}
				if tc.Function.Name != "" {
					entry.name = tc.Function.Name
				}
				if tc.ID != "" || tc.Function.Name != "" || tc.Function.Arguments != "" {
					if !sendStreamEvent(ctx, ch, StreamEvent{
						Type:               EventToolUseDelta,
						Provider:           p.providerType,
						ToolCallID:         entry.id,
						ToolName:           entry.name,
						ArgumentsJSONDelta: tc.Function.Arguments,
					}) {
						return true, ctx.Err()
					}
				}
			}
			if c.FinishReason != nil && *c.FinishReason != "" {
				stopReason = *c.FinishReason
				sawFinishReason = true
				if !finalizeTools() {
					return true, ctx.Err()
				}
			}
		}
		return false, nil
	})
	if err != nil {
		return err
	}
	if completedSent {
		return nil
	}
	// EOF without `[DONE]` or a finish_reason means the upstream connection was
	// truncated. Some OpenAI-compatible servers close after the final
	// finish_reason chunk without `[DONE]`, so a finish_reason alone is enough to
	// complete; neither marker means the turn is incomplete and must not be
	// reported as EventCompleted.
	if !sawFinishReason {
		return ErrStreamUnexpectedEOF
	}
	if !emitDone() {
		return ctx.Err()
	}
	return nil
}

func parseOpenAIHTTPError(provider string, statusCode int, headers http.Header, body string) error {
	pe := &ProviderError{
		Provider:   provider,
		StatusCode: statusCode,
		Code:       fmt.Sprintf("http_%d", statusCode),
		Message:    body,
		Retryable:  isRetryableStatusCode(statusCode),
		RetryAfter: parseRetryAfterHeader(headers),
	}
	var parsed struct {
		Error *struct {
			Code    any    `json:"code"`
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(body), &parsed) == nil && parsed.Error != nil {
		if parsed.Error.Code != nil {
			pe.Code = fmt.Sprint(parsed.Error.Code)
		} else if parsed.Error.Type != "" {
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
