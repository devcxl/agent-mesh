package classify

import (
	"context"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

const (
	defaultGeminiBaseURL = "https://generativelanguage.googleapis.com"
	geminiMaxOutput      = 1024
)

// Gemini adapts Google Gemini generateContent with a native responseSchema.
type Gemini struct {
	kind         Kind
	modelCode    string
	baseURL      string
	apiKey       string
	extraHeaders map[string]string
	client       *http.Client
	maxBody      int64
}

// NewGemini constructs a Gemini structured-output adapter.
func NewGemini(cfg Config) *Gemini {
	baseURL := strings.TrimSpace(cfg.BaseURL)
	if baseURL == "" {
		baseURL = defaultGeminiBaseURL
	}
	return &Gemini{
		kind:         KindGemini,
		modelCode:    strings.TrimSpace(cfg.ModelCode),
		baseURL:      strings.TrimRight(baseURL, "/"),
		apiKey:       strings.TrimSpace(cfg.APIKey),
		extraHeaders: cfg.ExtraHeaders,
		client:       defaultClient(cfg.HTTPClient),
		maxBody:      cfg.MaxResponseBytes,
	}
}

// Kind reports the adapter family.
func (g *Gemini) Kind() Kind { return g.kind }

type geminiPart struct {
	Text string `json:"text"`
}

type geminiContent struct {
	Role  string       `json:"role,omitempty"`
	Parts []geminiPart `json:"parts"`
}

type geminiGenerationConfig struct {
	Temperature      float64        `json:"temperature"`
	MaxOutputTokens  int            `json:"maxOutputTokens"`
	ResponseMimeType string         `json:"responseMimeType"`
	ResponseSchema   map[string]any `json:"responseSchema,omitempty"`
}

type geminiRequest struct {
	SystemInstruction *geminiContent          `json:"systemInstruction,omitempty"`
	Contents          []geminiContent         `json:"contents"`
	GenerationConfig  *geminiGenerationConfig `json:"generationConfig,omitempty"`
}

type geminiResponse struct {
	Candidates []struct {
		Content struct {
			Parts []geminiPart `json:"parts"`
		} `json:"content"`
		FinishReason string `json:"finishReason"`
	} `json:"candidates"`
	UsageMetadata struct {
		PromptTokenCount     int64 `json:"promptTokenCount"`
		CandidatesTokenCount int64 `json:"candidatesTokenCount"`
		ThoughtsTokenCount   int64 `json:"thoughtsTokenCount"`
	} `json:"usageMetadata"`
}

// Classify calls Gemini and validates the JSON suggestion payload.
func (g *Gemini) Classify(ctx context.Context, req Request) (Result, error) {
	started := time.Now()
	if err := validateRequest(req); err != nil {
		return Result{}, err
	}
	meta := providerMeta{name: "gemini"}
	endpoint, err := resolveGeminiEndpoint(g.baseURL, g.modelCode)
	if err != nil {
		return Result{}, WrapConfig("gemini", err)
	}

	payload := geminiRequest{
		SystemInstruction: &geminiContent{Parts: []geminiPart{{Text: BuildInstructions(req)}}},
		Contents: []geminiContent{{
			Role:  "user",
			Parts: []geminiPart{{Text: BuildSubjectText(req.Subject)}},
		}},
		GenerationConfig: &geminiGenerationConfig{
			Temperature:      0,
			MaxOutputTokens:  geminiMaxOutput,
			ResponseMimeType: "application/json",
			ResponseSchema:   geminiSchema(SuggestionsSchema(req.Tags)),
		},
	}
	headers := mergeHeaders(nil, g.extraHeaders)
	if g.apiKey != "" {
		if headers == nil {
			headers = map[string]string{}
		}
		headers["x-goog-api-key"] = g.apiKey
	}

	var response geminiResponse
	if err := postJSON(ctx, g.client, meta, endpoint, headers, payload, &response, g.maxBody); err != nil {
		return Result{}, err
	}

	var content strings.Builder
	for _, candidate := range response.Candidates {
		for _, part := range candidate.Content.Parts {
			content.WriteString(part.Text)
		}
		if content.Len() > 0 {
			break
		}
	}
	if content.Len() == 0 {
		return Result{}, invalidOutput("Gemini returned no text candidate", nil)
	}
	suggestions, dropped, err := ParseContent([]byte(content.String()), req)
	if err != nil {
		return Result{}, err
	}
	return Result{
		Suggestions: suggestions,
		ModelCode:   g.modelCode,
		TokenUsage: TokenUsage{
			InputTokens:  response.UsageMetadata.PromptTokenCount,
			OutputTokens: response.UsageMetadata.CandidatesTokenCount + response.UsageMetadata.ThoughtsTokenCount,
		},
		Latency:        time.Since(started),
		DroppedUnknown: dropped,
	}, nil
}

func resolveGeminiEndpoint(baseURL, modelCode string) (string, error) {
	modelEsc := url.PathEscape(strings.TrimPrefix(modelCode, "models/"))
	var raw string
	switch {
	case strings.Contains(baseURL, ":generateContent"):
		raw = baseURL
	case strings.HasSuffix(baseURL, "/v1beta") || strings.HasSuffix(baseURL, "/v1"):
		raw = baseURL + "/models/" + modelEsc + ":generateContent"
	default:
		raw = baseURL + "/v1beta/models/" + modelEsc + ":generateContent"
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	return parsed.String(), nil
}

// geminiSchema converts the JSON Schema into Gemini's OpenAPI-subset dialect
// (upper-case types + propertyOrdering). Unsupported keywords are dropped.
func geminiSchema(schema map[string]any) map[string]any {
	out := convertGeminiSchemaNode(schema).(map[string]any)
	return out
}

func convertGeminiSchemaNode(node any) any {
	switch value := node.(type) {
	case map[string]any:
		result := make(map[string]any, len(value))
		keys := make([]string, 0, len(value))
		for key := range value {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			switch key {
			case "$schema", "title", "additionalProperties":
				// Gemini's responseSchema OpenAPI subset rejects JSON Schema
				// keywords it does not model; validation still happens locally.
				continue
			case "type":
				if s, ok := value[key].(string); ok {
					result["type"] = strings.ToUpper(s)
					continue
				}
				result[key] = value[key]
			case "properties":
				props, ok := value[key].(map[string]any)
				if !ok {
					continue
				}
				converted := make(map[string]any, len(props))
				names := make([]string, 0, len(props))
				for name := range props {
					names = append(names, name)
				}
				sort.Strings(names)
				for _, name := range names {
					converted[name] = convertGeminiSchemaNode(props[name])
				}
				result["properties"] = converted
				result["propertyOrdering"] = names
			default:
				result[key] = convertGeminiSchemaNode(value[key])
			}
		}
		return result
	case []any:
		out := make([]any, len(value))
		for i, item := range value {
			out[i] = convertGeminiSchemaNode(item)
		}
		return out
	default:
		return value
	}
}
