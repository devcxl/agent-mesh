package classify

import (
	"context"
	"net/http"
	"strings"
	"time"
)

const (
	defaultChatBaseURL = "https://api.openai.com"
	chatMaxOutput      = 1024
)

// Chat adapts an OpenAI-compatible chat completions endpoint (OpenCode Chat)
// using response_format json_schema for strict structured output.
type Chat struct {
	kind         Kind
	modelCode    string
	baseURL      string
	apiKey       string
	extraHeaders map[string]string
	client       *http.Client
	maxBody      int64
}

// NewChat constructs an OpenAI-compatible structured-output adapter.
func NewChat(cfg Config) *Chat {
	baseURL := strings.TrimSpace(cfg.BaseURL)
	if baseURL == "" {
		baseURL = defaultChatBaseURL
	}
	return &Chat{
		kind:         KindChat,
		modelCode:    strings.TrimSpace(cfg.ModelCode),
		baseURL:      strings.TrimRight(baseURL, "/"),
		apiKey:       strings.TrimSpace(cfg.APIKey),
		extraHeaders: cfg.ExtraHeaders,
		client:       defaultClient(cfg.HTTPClient),
		maxBody:      cfg.MaxResponseBytes,
	}
}

// Kind reports the adapter family.
func (c *Chat) Kind() Kind { return c.kind }

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatJSONSchema struct {
	Name   string         `json:"name"`
	Strict bool           `json:"strict"`
	Schema map[string]any `json:"schema"`
}

type chatResponseFormat struct {
	Type       string         `json:"type"`
	JSONSchema chatJSONSchema `json:"json_schema"`
}

type chatRequest struct {
	Model          string             `json:"model"`
	Messages       []chatMessage      `json:"messages"`
	Temperature    float64            `json:"temperature"`
	MaxTokens      int                `json:"max_tokens"`
	Stream         bool               `json:"stream"`
	ResponseFormat chatResponseFormat `json:"response_format"`
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int64 `json:"prompt_tokens"`
		CompletionTokens int64 `json:"completion_tokens"`
	} `json:"usage"`
	Error *struct {
		Code    any    `json:"code"`
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

// Classify calls the chat endpoint and validates the JSON suggestion payload.
func (c *Chat) Classify(ctx context.Context, req Request) (Result, error) {
	started := time.Now()
	if err := validateRequest(req); err != nil {
		return Result{}, err
	}
	meta := providerMeta{name: "opencode_chat"}
	payload := chatRequest{
		Model: c.modelCode,
		Messages: []chatMessage{
			{Role: "system", Content: BuildInstructions(req)},
			{Role: "user", Content: BuildSubjectText(req.Subject)},
		},
		Temperature: 0,
		MaxTokens:   chatMaxOutput,
		Stream:      false,
		ResponseFormat: chatResponseFormat{
			Type: "json_schema",
			JSONSchema: chatJSONSchema{
				Name:   schemaVersion,
				Strict: true,
				Schema: SuggestionsSchema(req.Tags),
			},
		},
	}

	var response chatResponse
	if err := postJSON(ctx, c.client, meta, resolveChatEndpoint(c.baseURL), c.headers(), payload, &response, c.maxBody); err != nil {
		return Result{}, err
	}
	if response.Error != nil {
		return Result{}, &Error{
			Kind:     ErrorUpstream,
			Provider: meta.name,
			Code:     stringifyAny(response.Error.Code),
			Message:  response.Error.Message,
		}
	}
	if len(response.Choices) == 0 {
		return Result{}, invalidOutput("chat completion returned no choices", nil)
	}
	content := strings.TrimSpace(response.Choices[0].Message.Content)
	if content == "" {
		return Result{}, invalidOutput("chat completion returned empty content", nil)
	}
	suggestions, dropped, err := ParseContent([]byte(content), req)
	if err != nil {
		return Result{}, err
	}
	return Result{
		Suggestions: suggestions,
		ModelCode:   c.modelCode,
		TokenUsage: TokenUsage{
			InputTokens:  response.Usage.PromptTokens,
			OutputTokens: response.Usage.CompletionTokens,
		},
		Latency:        time.Since(started),
		DroppedUnknown: dropped,
	}, nil
}

func (c *Chat) headers() map[string]string {
	return mergeHeaders(extraAuthorization(c.apiKey), c.extraHeaders)
}

func resolveChatEndpoint(baseURL string) string {
	switch {
	case strings.HasSuffix(baseURL, "/chat/completions"):
		return baseURL
	case strings.HasSuffix(baseURL, "/v1"):
		return baseURL + "/chat/completions"
	default:
		return baseURL + "/v1/chat/completions"
	}
}
