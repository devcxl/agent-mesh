package classify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	maxErrorBodyBytes = 64 * 1024
	defaultMaxBody    = 1 << 20 // 1 MiB
)

// providerMeta names a backend for error reporting and adapter Kind.
type providerMeta struct {
	name string
}

// postJSON sends body to endpoint and decodes a successful JSON response into
// out. All transport, timeout, HTTP status and decode failures become *Error
// with deterministic retry metadata.
func postJSON(
	ctx context.Context,
	client *http.Client,
	meta providerMeta,
	endpoint string,
	headers map[string]string,
	body any,
	out any,
	maxBody int64,
) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return &Error{Kind: ErrorConfig, Provider: meta.name, Message: "marshal request", Err: err}
	}
	if maxBody <= 0 {
		maxBody = defaultMaxBody
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return &Error{Kind: ErrorConfig, Provider: meta.name, Message: "build request", Err: err}
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	for key, value := range headers {
		if strings.TrimSpace(key) == "" {
			continue
		}
		httpReq.Header.Set(key, value)
	}

	resp, err := client.Do(httpReq)
	if err != nil {
		metaErr := &Error{Provider: meta.name, Message: "transport error", Err: err}
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			metaErr.Kind = ErrorTimeout
			metaErr.Retryable = true
			metaErr.Message = "request timed out"
		case errors.Is(err, context.Canceled):
			metaErr.Kind = ErrorTransport
			metaErr.Retryable = false
			metaErr.Message = "request canceled"
		default:
			metaErr.Kind = ErrorTransport
			metaErr.Retryable = true
		}
		return metaErr
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		return httpStatusError(meta, resp.StatusCode, resp.Header, string(errBody))
	}

	decoder := json.NewDecoder(io.LimitReader(resp.Body, maxBody))
	if err := decoder.Decode(out); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return &Error{Kind: ErrorTimeout, Provider: meta.name, Retryable: true, Message: "response read timed out", Err: err}
		}
		return &Error{Kind: ErrorInvalid, Provider: meta.name, Code: "invalid_json_response", Message: "decode response", Err: err}
	}
	return nil
}

func httpStatusError(meta providerMeta, status int, header http.Header, body string) error {
	code, message := parseErrorEnvelope(body)
	if message == "" {
		message = http.StatusText(status)
	}
	classErr := &Error{
		Provider:   meta.name,
		StatusCode: status,
		Code:       code,
		Message:    message,
		RetryAfter: parseRetryAfter(header),
	}
	switch {
	case status == http.StatusTooManyRequests:
		classErr.Kind = ErrorRateLimit
		classErr.Retryable = true
	case status == http.StatusRequestTimeout || status == http.StatusConflict:
		classErr.Kind = ErrorUpstream
		classErr.Retryable = true
	case status >= 500 && status <= 599:
		classErr.Kind = ErrorUpstream
		classErr.Retryable = true
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		classErr.Kind = ErrorAuth
	case status == http.StatusBadRequest || status == http.StatusUnprocessableEntity:
		classErr.Kind = ErrorUpstream
	default:
		classErr.Kind = ErrorUpstream
	}
	if classErr.Code == "" {
		classErr.Code = "http_" + strconv.Itoa(status)
	}
	return classErr
}

// parseErrorEnvelope extracts common provider error fields without decoding the
// body twice. It never echoes credentials: the message is provider text only.
func parseErrorEnvelope(body string) (code, message string) {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
		return "", truncateRunes(trimmed, 512)
	}
	var envelope struct {
		Error   json.RawMessage `json:"error"`
		Code    any             `json:"code"`
		Message string          `json:"message"`
	}
	if err := json.Unmarshal([]byte(trimmed), &envelope); err != nil {
		return "", truncateRunes(trimmed, 512)
	}
	if len(envelope.Error) > 0 {
		var inner struct {
			Code    any    `json:"code"`
			Type    string `json:"type"`
			Status  string `json:"status"`
			Message string `json:"message"`
		}
		if err := json.Unmarshal(envelope.Error, &inner); err == nil {
			return firstNonEmpty(stringifyAny(inner.Code), inner.Type, inner.Status), truncateRunes(inner.Message, 512)
		}
		var text string
		if err := json.Unmarshal(envelope.Error, &text); err == nil {
			return "", truncateRunes(text, 512)
		}
	}
	return stringifyAny(envelope.Code), truncateRunes(envelope.Message, 512)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func stringifyAny(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return v
	case json.Number:
		return v.String()
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	default:
		return ""
	}
}

func parseRetryAfter(header http.Header) time.Duration {
	raw := strings.TrimSpace(header.Get("Retry-After"))
	if raw == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(raw); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	if when, err := http.ParseTime(raw); err == nil {
		if delay := time.Until(when); delay > 0 {
			return delay
		}
	}
	return 0
}

func defaultClient(client *http.Client) *http.Client {
	if client != nil {
		return client
	}
	return &http.Client{Transport: http.DefaultTransport}
}

func extraAuthorization(apiKey string) map[string]string {
	if strings.TrimSpace(apiKey) == "" {
		return nil
	}
	return map[string]string{"Authorization": "Bearer " + apiKey}
}

func mergeHeaders(base map[string]string, extra map[string]string) map[string]string {
	if len(extra) == 0 {
		return base
	}
	if base == nil {
		base = make(map[string]string, len(extra))
	}
	for key, value := range extra {
		if strings.TrimSpace(key) == "" {
			continue
		}
		base[key] = value
	}
	return base
}
