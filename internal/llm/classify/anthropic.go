package classify

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

const (
	defaultAnthropicBaseURL = "https://api.anthropic.com"
	anthropicAPIVersion     = "2023-06-01"
	anthropicMaxOutput      = 1024
	anthropicToolName       = "emit_tag_suggestions"
)

// Anthropic adapts the Anthropic Messages API. Structured output is obtained
// with a forced tool call whose input_schema is the same SuggestionsSchema used
// by the other JSON backends, so ParseContent validates every provider alike.
type Anthropic struct {
	kind         Kind
	modelCode    string
	baseURL      string
	apiKey       string
	extraHeaders map[string]string
	client       *http.Client
	maxBody      int64
}

// NewAnthropic constructs an Anthropic structured-output adapter.
func NewAnthropic(cfg Config) *Anthropic {
	baseURL := strings.TrimSpace(cfg.BaseURL)
	if baseURL == "" {
		baseURL = defaultAnthropicBaseURL
	}
	return &Anthropic{
		kind:         KindAnthropic,
		modelCode:    strings.TrimSpace(cfg.ModelCode),
		baseURL:      strings.TrimRight(baseURL, "/"),
		apiKey:       strings.TrimSpace(cfg.APIKey),
		extraHeaders: cfg.ExtraHeaders,
		client:       defaultClient(cfg.HTTPClient),
		maxBody:      cfg.MaxResponseBytes,
	}
}

// Kind reports the adapter family.
func (a *Anthropic) Kind() Kind { return a.kind }

type anthropicMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type anthropicTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"input_schema"`
}

type anthropicToolChoice struct {
	Type string `json:"type"`
	Name string `json:"name,omitempty"`
}

type anthropicRequest struct {
	Model       string               `json:"model"`
	MaxTokens   int                  `json:"max_tokens"`
	Temperature float64              `json:"temperature"`
	System      string               `json:"system,omitempty"`
	Messages    []anthropicMessage   `json:"messages"`
	Tools       []anthropicTool      `json:"tools,omitempty"`
	ToolChoice  *anthropicToolChoice `json:"tool_choice,omitempty"`
}

type anthropicContentBlock struct {
	Type  string          `json:"type"`
	Text  string          `json:"text,omitempty"`
	Name  string          `json:"name,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`
}

type anthropicResponse struct {
	Content []anthropicContentBlock `json:"content"`
	Usage   struct {
		InputTokens  int64 `json:"input_tokens"`
		OutputTokens int64 `json:"output_tokens"`
	} `json:"usage"`
	Error *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

// Classify forces one tool call and validates the returned suggestions object.
func (a *Anthropic) Classify(ctx context.Context, req Request) (Result, error) {
	started := time.Now()
	if err := validateRequest(req); err != nil {
		return Result{}, err
	}
	meta := providerMeta{name: "anthropic"}
	payload := anthropicRequest{
		Model:       a.modelCode,
		MaxTokens:   anthropicMaxOutput,
		Temperature: 0,
		System:      BuildInstructions(req),
		Messages: []anthropicMessage{
			{Role: "user", Content: BuildSubjectText(req.Subject)},
		},
		Tools: []anthropicTool{{
			Name:        anthropicToolName,
			Description: "Emit the tag suggestions as structured JSON.",
			InputSchema: SuggestionsSchema(req.Tags),
		}},
		ToolChoice: &anthropicToolChoice{Type: "tool", Name: anthropicToolName},
	}

	var response anthropicResponse
	if err := postJSON(ctx, a.client, meta, resolveAnthropicEndpoint(a.baseURL), a.headers(), payload, &response, a.maxBody); err != nil {
		return Result{}, err
	}
	if response.Error != nil {
		return Result{}, &Error{
			Kind:     ErrorUpstream,
			Provider: meta.name,
			Code:     response.Error.Type,
			Message:  response.Error.Message,
		}
	}

	raw := anthropicSuggestionsPayload(response.Content)
	if raw == nil {
		return Result{}, invalidOutput("anthropic response contained no suggestions payload", nil)
	}
	suggestions, dropped, err := ParseContent(raw, req)
	if err != nil {
		return Result{}, err
	}
	return Result{
		Suggestions: suggestions,
		ModelCode:   a.modelCode,
		TokenUsage: TokenUsage{
			InputTokens:  response.Usage.InputTokens,
			OutputTokens: response.Usage.OutputTokens,
		},
		Latency:        time.Since(started),
		DroppedUnknown: dropped,
	}, nil
}

// anthropicSuggestionsPayload prefers the forced tool_use input and falls back
// to a text block for gateways that ignore tool_choice.
func anthropicSuggestionsPayload(blocks []anthropicContentBlock) []byte {
	for _, block := range blocks {
		if block.Type == "tool_use" && block.Name == anthropicToolName && len(block.Input) > 0 {
			return block.Input
		}
	}
	for _, block := range blocks {
		if block.Type == "text" && strings.TrimSpace(block.Text) != "" {
			return []byte(strings.TrimSpace(block.Text))
		}
	}
	return nil
}

func (a *Anthropic) headers() map[string]string {
	headers := map[string]string{"anthropic-version": anthropicAPIVersion}
	if a.apiKey != "" {
		headers["x-api-key"] = a.apiKey
	}
	return mergeHeaders(headers, a.extraHeaders)
}

func resolveAnthropicEndpoint(baseURL string) string {
	if strings.HasSuffix(baseURL, "/v1/messages") {
		return baseURL
	}
	if strings.HasSuffix(baseURL, "/v1") {
		return baseURL + "/messages"
	}
	return baseURL + "/v1/messages"
}
