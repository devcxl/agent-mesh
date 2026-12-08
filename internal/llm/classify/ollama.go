package classify

import (
	"context"
	"net/http"
	"strings"
	"time"
)

const (
	defaultOllamaBaseURL = "http://127.0.0.1:11434"
	ollamaMaxOutput      = 1024
)

// Ollama adapts a local / internal-network Ollama /api/chat endpoint. Data never
// leaves the workspace network, which is why it is the safe default for
// sensitive private workspaces.
type Ollama struct {
	kind         Kind
	modelCode    string
	baseURL      string
	apiKey       string
	extraHeaders map[string]string
	client       *http.Client
	maxBody      int64
}

// NewOllama constructs an Ollama structured-output adapter.
func NewOllama(cfg Config) *Ollama {
	baseURL := strings.TrimSpace(cfg.BaseURL)
	if baseURL == "" {
		baseURL = defaultOllamaBaseURL
	}
	return &Ollama{
		kind:         KindOllama,
		modelCode:    strings.TrimSpace(cfg.ModelCode),
		baseURL:      strings.TrimRight(baseURL, "/"),
		apiKey:       strings.TrimSpace(cfg.APIKey),
		extraHeaders: cfg.ExtraHeaders,
		client:       defaultClient(cfg.HTTPClient),
		maxBody:      cfg.MaxResponseBytes,
	}
}

// Kind reports the adapter family.
func (o *Ollama) Kind() Kind { return o.kind }

type ollamaMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type ollamaOptions struct {
	Temperature float64 `json:"temperature"`
	NumPredict  int     `json:"num_predict"`
}

type ollamaRequest struct {
	Model    string          `json:"model"`
	Messages []ollamaMessage `json:"messages"`
	Stream   bool            `json:"stream"`
	Format   map[string]any  `json:"format,omitempty"`
	Options  ollamaOptions   `json:"options"`
}

type ollamaResponse struct {
	Message struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	} `json:"message"`
	Done            bool   `json:"done"`
	DoneReason      string `json:"done_reason"`
	PromptEvalCount int64  `json:"prompt_eval_count"`
	EvalCount       int64  `json:"eval_count"`
	Error           string `json:"error"`
}

// Classify calls Ollama and validates the JSON suggestion payload.
func (o *Ollama) Classify(ctx context.Context, req Request) (Result, error) {
	started := time.Now()
	if err := validateRequest(req); err != nil {
		return Result{}, err
	}
	meta := providerMeta{name: "ollama"}
	payload := ollamaRequest{
		Model: o.modelCode,
		Messages: []ollamaMessage{
			{Role: "system", Content: BuildInstructions(req)},
			{Role: "user", Content: BuildSubjectText(req.Subject)},
		},
		Stream:  false,
		Format:  SuggestionsSchema(req.Tags),
		Options: ollamaOptions{Temperature: 0, NumPredict: ollamaMaxOutput},
	}

	var response ollamaResponse
	if err := postJSON(ctx, o.client, meta, resolveOllamaEndpoint(o.baseURL), o.headers(), payload, &response, o.maxBody); err != nil {
		return Result{}, err
	}
	if strings.TrimSpace(response.Error) != "" {
		return Result{}, &Error{Kind: ErrorUpstream, Provider: meta.name, Message: response.Error}
	}
	content := strings.TrimSpace(response.Message.Content)
	if content == "" {
		return Result{}, invalidOutput("ollama returned empty content", nil)
	}
	suggestions, dropped, err := ParseContent([]byte(content), req)
	if err != nil {
		return Result{}, err
	}
	return Result{
		Suggestions: suggestions,
		ModelCode:   o.modelCode,
		TokenUsage: TokenUsage{
			InputTokens:  response.PromptEvalCount,
			OutputTokens: response.EvalCount,
		},
		Latency:        time.Since(started),
		DroppedUnknown: dropped,
	}, nil
}

func (o *Ollama) headers() map[string]string {
	return mergeHeaders(extraAuthorization(o.apiKey), o.extraHeaders)
}

func resolveOllamaEndpoint(baseURL string) string {
	if strings.HasSuffix(baseURL, "/api/chat") {
		return baseURL
	}
	return baseURL + "/api/chat"
}
