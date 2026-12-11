package chat

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/devcxl/agent-mesh/internal/protocol"
)

const defaultOllamaBaseURL = "http://127.0.0.1:11434"

// OllamaProvider implements Provider for internal Ollama /api/chat NDJSON streaming.
type OllamaProvider struct {
	baseURL      string
	apiKey       string
	extraHeaders map[string]string
	client       *http.Client
}

// NewOllamaProvider constructs an Ollama streaming adapter.
func NewOllamaProvider(cfg ProviderConfig) *OllamaProvider {
	baseURL := strings.TrimSpace(cfg.BaseURL)
	if baseURL == "" {
		baseURL = defaultOllamaBaseURL
	}
	return &OllamaProvider{
		baseURL:      strings.TrimRight(baseURL, "/"),
		apiKey:       cfg.APIKey,
		extraHeaders: cfg.ExtraHeaders,
		client:       defaultHTTPClient(cfg.HTTPClient),
	}
}

type ollamaToolCall struct {
	Function struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	} `json:"function"`
}

type ollamaMessage struct {
	Role       string           `json:"role"`
	Content    string           `json:"content,omitempty"`
	Thinking   string           `json:"thinking,omitempty"`
	ToolCalls  []ollamaToolCall `json:"tool_calls,omitempty"`
	ToolName   string           `json:"tool_name,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
}

type ollamaOptions struct {
	Temperature *float64 `json:"temperature,omitempty"`
	NumPredict  int32    `json:"num_predict,omitempty"`
}

type ollamaChatRequest struct {
	Model    string          `json:"model"`
	Messages []ollamaMessage `json:"messages"`
	Tools    []openAITool    `json:"tools,omitempty"`
	Stream   bool            `json:"stream"`
	Think    bool            `json:"think,omitempty"`
	Options  *ollamaOptions  `json:"options,omitempty"`
}

// StreamChat sends a streaming /api/chat NDJSON request to Ollama and emits normalized StreamEvents.
func (p *OllamaProvider) StreamChat(ctx context.Context, req ChatRequest) (<-chan StreamEvent, error) {
	if strings.TrimSpace(req.ModelCode) == "" {
		return nil, fmt.Errorf("%w: model_code is required", ErrInvalidRequest)
	}
	if err := validateAttachments("ollama", req.Messages, false, false); err != nil {
		return nil, err
	}

	payload := buildOllamaRequest(req)
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("ollama: marshal request: %w", err)
	}

	endpoint := resolveOllamaEndpoint(p.baseURL)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("ollama: create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/x-ndjson")
	if p.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	applyExtraHeaders(httpReq.Header, p.extraHeaders)

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, &ProviderError{
			Provider:  "ollama",
			Code:      "transport_error",
			Message:   err.Error(),
			Retryable: ctx.Err() == nil,
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody := readErrorBody(resp.Body)
		_ = resp.Body.Close()
		return nil, &ProviderError{
			Provider:   "ollama",
			StatusCode: resp.StatusCode,
			Code:       fmt.Sprintf("http_%d", resp.StatusCode),
			Message:    errBody,
			Retryable:  isRetryableStatusCode(resp.StatusCode),
			RetryAfter: parseRetryAfterHeader(resp.Header),
		}
	}

	ch := make(chan StreamEvent, defaultStreamBufferSize)
	go func() {
		defer close(ch)
		defer resp.Body.Close()

		if err := p.consumeNDJSON(ctx, resp.Body, ch); err != nil && ctx.Err() == nil {
			sendStreamEvent(ctx, ch, StreamEvent{
				Type:     EventError,
				Provider: "ollama",
				Error:    err,
			})
		}
	}()
	return ch, nil
}

func resolveOllamaEndpoint(baseURL string) string {
	if strings.HasSuffix(baseURL, "/api/chat") {
		return baseURL
	}
	return baseURL + "/api/chat"
}

func buildOllamaRequest(req ChatRequest) ollamaChatRequest {
	msgs := make([]ollamaMessage, 0, len(req.Messages)+1)
	if req.SystemPrompt != "" {
		msgs = append(msgs, ollamaMessage{
			Role:    "system",
			Content: req.SystemPrompt,
		})
	}

	for _, m := range req.Messages {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		switch role {
		case "system":
			var textBuf strings.Builder
			for _, b := range m.Blocks {
				textBuf.WriteString(b.Text)
			}
			if textBuf.Len() > 0 {
				msgs = append(msgs, ollamaMessage{Role: "system", Content: textBuf.String()})
			}
		case "tool":
			for _, b := range m.Blocks {
				content := b.ResultJSON
				if content == "" {
					content = b.Text
				}
				msgs = append(msgs, ollamaMessage{
					Role:       "tool",
					Content:    content,
					ToolName:   b.ToolName,
					ToolCallID: b.ToolCallID,
				})
			}
		case "assistant":
			var textBuf strings.Builder
			var thinkBuf strings.Builder
			var toolCalls []ollamaToolCall
			for _, b := range m.Blocks {
				switch b.Type {
				case protocol.BlockTypeText, "":
					textBuf.WriteString(b.Text)
				case protocol.BlockTypeThinking:
					thinkBuf.WriteString(b.Thinking)
				case protocol.BlockTypeToolUse:
					args := json.RawMessage(`{}`)
					if trimmed := strings.TrimSpace(b.ArgumentsJSON); trimmed != "" && json.Valid([]byte(trimmed)) {
						args = json.RawMessage(trimmed)
					}
					var tc ollamaToolCall
					tc.Function.Name = b.ToolName
					tc.Function.Arguments = args
					toolCalls = append(toolCalls, tc)
				}
			}
			if textBuf.Len() > 0 || thinkBuf.Len() > 0 || len(toolCalls) > 0 {
				msgs = append(msgs, ollamaMessage{
					Role:      "assistant",
					Content:   textBuf.String(),
					Thinking:  thinkBuf.String(),
					ToolCalls: toolCalls,
				})
			}
		default:
			var textBuf strings.Builder
			for _, b := range m.Blocks {
				if b.Type == protocol.BlockTypeToolResult {
					msgs = append(msgs, ollamaMessage{
						Role:       "tool",
						Content:    b.ResultJSON,
						ToolName:   b.ToolName,
						ToolCallID: b.ToolCallID,
					})
					continue
				}
				if b.Type == protocol.BlockTypeAttachment {
					// Rejected up-front by validateAttachments; never downgrade
					// image/PDF payloads to a text placeholder.
					continue
				}
				textBuf.WriteString(b.Text)
			}
			if textBuf.Len() > 0 {
				msgs = append(msgs, ollamaMessage{
					Role:    "user",
					Content: textBuf.String(),
				})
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

	var opts *ollamaOptions
	if req.Temperature != nil || req.MaxOutputTokens > 0 {
		opts = &ollamaOptions{
			Temperature: req.Temperature,
			NumPredict:  req.MaxOutputTokens,
		}
	}

	return ollamaChatRequest{
		Model:    req.ModelCode,
		Messages: msgs,
		Tools:    tools,
		Stream:   true,
		Think:    req.EnableThinking,
		Options:  opts,
	}
}

func (p *OllamaProvider) consumeNDJSON(ctx context.Context, body interface{ Read([]byte) (int, error) }, ch chan<- StreamEvent) error {
	completedSent := false
	toolSeq := 0

	err := parseNDJSONStream(ctx, body, func(line []byte) (bool, error) {
		var chunk struct {
			Error   string `json:"error"`
			Done    bool   `json:"done"`
			DoneRsn string `json:"done_reason"`
			Message *struct {
				Role      string           `json:"role"`
				Content   string           `json:"content"`
				Thinking  string           `json:"thinking"`
				ToolCalls []ollamaToolCall `json:"tool_calls"`
			} `json:"message"`
			PromptEvalCount int64 `json:"prompt_eval_count"`
			EvalCount       int64 `json:"eval_count"`
		}
		if err := json.Unmarshal(line, &chunk); err != nil {
			return false, fmt.Errorf("ollama: decode NDJSON line: %w", err)
		}

		if chunk.Error != "" {
			return true, &ProviderError{
				Provider: "ollama",
				Code:     "stream_error",
				Message:  chunk.Error,
			}
		}

		if chunk.Message != nil {
			if chunk.Message.Thinking != "" {
				if !sendStreamEvent(ctx, ch, StreamEvent{
					Type:     EventThinkingDelta,
					Provider: "ollama",
					Thinking: chunk.Message.Thinking,
				}) {
					return true, ctx.Err()
				}
			}
			if chunk.Message.Content != "" {
				if !sendStreamEvent(ctx, ch, StreamEvent{
					Type:     EventTextDelta,
					Provider: "ollama",
					Text:     chunk.Message.Content,
				}) {
					return true, ctx.Err()
				}
			}
			for _, tc := range chunk.Message.ToolCalls {
				toolSeq++
				args := "{}"
				if trimmed := bytes.TrimSpace(tc.Function.Arguments); len(trimmed) > 0 {
					args = string(trimmed)
				}
				if !sendStreamEvent(ctx, ch, StreamEvent{
					Type:               EventToolUseDelta,
					Provider:           "ollama",
					ToolCallID:         fmt.Sprintf("ollama_call_%d_%s", toolSeq, tc.Function.Name),
					ToolName:           tc.Function.Name,
					ArgumentsJSONDelta: args,
					ToolCallComplete:   true,
				}) {
					return true, ctx.Err()
				}
			}
		}

		if chunk.Done {
			if chunk.PromptEvalCount > 0 || chunk.EvalCount > 0 {
				if !sendStreamEvent(ctx, ch, StreamEvent{
					Type:     EventUsage,
					Provider: "ollama",
					Usage: &TokenUsage{
						InputTokens:  chunk.PromptEvalCount,
						OutputTokens: chunk.EvalCount,
					},
				}) {
					return true, ctx.Err()
				}
			}
			stopReason := chunk.DoneRsn
			if stopReason == "" {
				stopReason = "stop"
			}
			completedSent = true
			if !sendStreamEvent(ctx, ch, StreamEvent{
				Type:       EventCompleted,
				Provider:   "ollama",
				StopReason: stopReason,
			}) {
				return true, ctx.Err()
			}
			return true, nil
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
