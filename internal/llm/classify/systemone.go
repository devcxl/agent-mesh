package classify

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	providerTypeTypesafe = "typesafe"
	providerTypeOpenCode = "opencode"

	defaultTypeSafeBaseURL = "https://api.typesafe.ai/v1/systemone"
	defaultConsoleBaseURL  = "https://opencode.ai/inference/systemone/v1/systemone"

	defaultQuestionsPerRequest = 64
	maxQuestionsPerRequest     = 128
)

// SystemOne implements the TypeSafe System One decision protocol
// (noul / choice). OpenCode Console speaks the same wire protocol, so both
// providers share this adapter and differ only in default endpoint + kind.
type SystemOne struct {
	providerType string
	kind         Kind
	modelCode    string
	baseURL      string
	apiKey       string
	extraHeaders map[string]string
	client       *http.Client
	maxBody      int64
}

// NewSystemOne constructs a System One adapter for providerType
// ("typesafe" or "opencode").
func NewSystemOne(providerType string, cfg Config) *SystemOne {
	pt := strings.ToLower(strings.TrimSpace(providerType))
	kind := KindSystemOne
	defaultURL := defaultTypeSafeBaseURL
	if pt == providerTypeOpenCode || pt == "console" || pt == "opencode_console" {
		pt = providerTypeOpenCode
		kind = KindConsole
		defaultURL = defaultConsoleBaseURL
	}
	baseURL := strings.TrimSpace(cfg.BaseURL)
	if baseURL == "" {
		baseURL = defaultURL
	}
	return &SystemOne{
		providerType: pt,
		kind:         kind,
		modelCode:    strings.TrimSpace(cfg.ModelCode),
		baseURL:      strings.TrimRight(baseURL, "/"),
		apiKey:       strings.TrimSpace(cfg.APIKey),
		extraHeaders: cfg.ExtraHeaders,
		client:       defaultClient(cfg.HTTPClient),
		maxBody:      cfg.MaxResponseBytes,
	}
}

// Kind reports the concrete backend family.
func (s *SystemOne) Kind() Kind { return s.kind }

type systemOneQuestion struct {
	Type         string            `json:"type"`
	Instructions string            `json:"instructions"`
	Criteria     map[string]string `json:"criteria,omitempty"`
}

type systemOneRequest struct {
	Model     string                       `json:"model"`
	State     string                       `json:"state"`
	Questions map[string]systemOneQuestion `json:"questions"`
}

type systemOneAnswer struct {
	Type          string             `json:"type"`
	Noul          *float64           `json:"noul"`
	Choice        string             `json:"choice"`
	Confidence    *float64           `json:"confidence"`
	Probabilities map[string]float64 `json:"probabilities"`
}

type systemOneResponse struct {
	Model   string                     `json:"model"`
	Answers map[string]systemOneAnswer `json:"answers"`
	Usage   *systemOneUsage            `json:"usage"`
	Error   json.RawMessage            `json:"error"`
}

type systemOneUsage struct {
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
}

// Classify issues one or more System One requests (chunked by
// MaxQuestionsPerRequest) and normalises the answers through the shared
// suggestion validator.
func (s *SystemOne) Classify(ctx context.Context, req Request) (Result, error) {
	started := time.Now()
	if err := validateRequest(req); err != nil {
		return Result{}, err
	}
	meta := providerMeta{name: string(s.kind)}
	endpoint := resolveSystemOneEndpoint(s.baseURL)

	if req.Strategy == StrategySingleChoice {
		return s.classifyChoice(ctx, endpoint, meta, req, started)
	}

	batch := effectiveQuestions(req.MaxQuestionsPerRequest)
	var (
		usage     TokenUsage
		modelCode string
		entries   []suggestionEntry
		answered  int
	)
	for offset := 0; offset < len(req.Tags); offset += batch {
		end := offset + batch
		if end > len(req.Tags) {
			end = len(req.Tags)
		}
		chunk := req.Tags[offset:end]
		payload := systemOneRequest{
			Model:     s.modelCode,
			State:     BuildSubjectText(req.Subject),
			Questions: make(map[string]systemOneQuestion, len(chunk)),
		}
		keys := make(map[string]Tag, len(chunk))
		for _, tag := range chunk {
			if tag.ID == uuid.Nil {
				continue
			}
			key := "tag_" + strings.ReplaceAll(tag.ID.String(), "-", "")
			keys[key] = tag
			payload.Questions[key] = systemOneQuestion{
				Type:         "noul",
				Instructions: questionFor(tag),
			}
		}
		var response systemOneResponse
		if err := postJSON(ctx, s.client, meta, endpoint, s.headers(), payload, &response, s.maxBody); err != nil {
			return Result{}, err
		}
		if modelCode == "" {
			modelCode = response.Model
		}
		if response.Usage != nil {
			usage.InputTokens += response.Usage.InputTokens
			usage.OutputTokens += response.Usage.OutputTokens
		}
		for key, tag := range keys {
			answer, ok := response.Answers[key]
			if !ok || answer.Noul == nil {
				continue
			}
			answered++
			entries = append(entries, suggestionEntry{name: tag.Name, confidence: *answer.Noul})
		}
	}

	if answered == 0 {
		return Result{}, invalidOutput("System One returned no usable answers", nil)
	}
	suggestions, dropped, err := parseEntries(entries, req)
	if err != nil {
		return Result{}, err
	}
	return Result{
		Suggestions:    suggestions,
		ModelCode:      modelCode,
		TokenUsage:     usage,
		Latency:        time.Since(started),
		DroppedUnknown: dropped,
	}, nil
}

func (s *SystemOne) classifyChoice(
	ctx context.Context,
	endpoint string,
	meta providerMeta,
	req Request,
	started time.Time,
) (Result, error) {
	criteria := make(map[string]string, len(req.Tags))
	names := make(map[string]Tag, len(req.Tags))
	for _, tag := range req.Tags {
		name := strings.TrimSpace(tag.Name)
		if name == "" {
			continue
		}
		criteria[name] = strings.TrimSpace(tag.Description)
		names[name] = tag
	}
	if len(criteria) == 0 {
		return Result{Suggestions: nil, Latency: time.Since(started)}, nil
	}
	payload := systemOneRequest{
		Model: s.modelCode,
		State: BuildSubjectText(req.Subject),
		Questions: map[string]systemOneQuestion{
			"primary_tag": {
				Type:         "choice",
				Instructions: "选择最匹配的一个标签。",
				Criteria:     criteria,
			},
		},
	}
	var response systemOneResponse
	if err := postJSON(ctx, s.client, meta, endpoint, s.headers(), payload, &response, s.maxBody); err != nil {
		return Result{}, err
	}
	answer, ok := response.Answers["primary_tag"]
	if !ok {
		return Result{}, invalidOutput("System One choice answer is missing", nil)
	}
	name := strings.TrimSpace(answer.Choice)
	if name == "" {
		return Result{Suggestions: nil, ModelCode: response.Model, Latency: time.Since(started)}, nil
	}
	if _, known := names[name]; !known {
		// The model selected something outside the offered criteria.
		return Result{}, invalidOutput(fmt.Sprintf("System One choice %q is not in the offered criteria", name), nil)
	}
	confidence := 0.0
	if answer.Confidence != nil {
		confidence = *answer.Confidence
	} else if value, ok := answer.Probabilities[name]; ok {
		confidence = value
	} else {
		confidence = 1
	}
	entries := []suggestionEntry{{name: name, confidence: confidence}}
	suggestions, dropped, err := parseEntries(entries, req)
	if err != nil {
		return Result{}, err
	}
	var usage TokenUsage
	if response.Usage != nil {
		usage = TokenUsage{InputTokens: response.Usage.InputTokens, OutputTokens: response.Usage.OutputTokens}
	}
	return Result{
		Suggestions:    suggestions,
		ModelCode:      response.Model,
		TokenUsage:     usage,
		Latency:        time.Since(started),
		DroppedUnknown: dropped,
	}, nil
}

func (s *SystemOne) headers() map[string]string {
	return mergeHeaders(extraAuthorization(s.apiKey), s.extraHeaders)
}

func resolveSystemOneEndpoint(baseURL string) string {
	switch {
	case strings.HasSuffix(baseURL, "/systemone"):
		return baseURL
	case strings.HasSuffix(baseURL, "/v1"):
		return baseURL + "/systemone"
	default:
		return baseURL + "/v1/systemone"
	}
}

func questionFor(tag Tag) string {
	instructions := fmt.Sprintf("该任务是否属于「%s」标签？", strings.TrimSpace(tag.Name))
	if desc := strings.TrimSpace(tag.Description); desc != "" {
		instructions += desc
	}
	return instructions
}

func effectiveQuestions(max int) int {
	if max <= 0 {
		return defaultQuestionsPerRequest
	}
	if max > maxQuestionsPerRequest {
		return maxQuestionsPerRequest
	}
	return max
}

func validateRequest(req Request) error {
	if !req.Strategy.Valid() {
		return &Error{Kind: ErrorConfig, Message: fmt.Sprintf("unsupported strategy %q", req.Strategy)}
	}
	if strings.TrimSpace(req.Subject.Title) == "" && strings.TrimSpace(req.Subject.Description) == "" {
		return &Error{Kind: ErrorConfig, Message: "subject title and description are both empty"}
	}
	if len(req.Tags) == 0 {
		return &Error{Kind: ErrorConfig, Message: "tag vocabulary is empty"}
	}
	return nil
}
