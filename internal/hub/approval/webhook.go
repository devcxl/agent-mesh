package approval

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	// HeaderWebhookTimestamp carries the Unix timestamp (seconds) covered by X-AgentMesh-Signature-256.
	HeaderWebhookTimestamp = "X-AgentMesh-Timestamp"
	// HeaderWebhookSignature256 carries "sha256=<hex>" HMAC-SHA256 over "<timestamp>.<body>".
	HeaderWebhookSignature256 = "X-AgentMesh-Signature-256"
	// HeaderWebhookEvent carries the event type identifier.
	HeaderWebhookEvent = "X-AgentMesh-Event"
	// HeaderWebhookDeliveryID carries the approval or batch identifier.
	HeaderWebhookDeliveryID = "X-AgentMesh-Delivery"
)

type webhookConfig struct {
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers,omitempty"`
}

// WebhookSender sends HMAC-SHA256 signed JSON POST requests containing only redacted summaries and deep links.
type WebhookSender struct {
	HTTPClient *http.Client
	Now        func() time.Time
}

// NewWebhookSender constructs a WebhookSender.
func NewWebhookSender(client *http.Client, now func() time.Time) *WebhookSender {
	if client == nil {
		client = &http.Client{Timeout: defaultHTTPTimeout}
	}
	if now == nil {
		now = time.Now
	}
	return &WebhookSender{
		HTTPClient: client,
		Now:        now,
	}
}

// Send dispatches an HMAC-SHA256 signed POST webhook with the sanitized payload.
func (s *WebhookSender) Send(ctx context.Context, ch ChannelRecord, secret []byte, payload NotificationPayload) error {
	var cfg webhookConfig
	if len(ch.ConfigJSON) > 0 {
		if err := json.Unmarshal(ch.ConfigJSON, &cfg); err != nil {
			return fmt.Errorf("webhook: decode config: %w", err)
		}
	}
	if _, err := validateHTTPURL(cfg.URL); err != nil {
		return fmt.Errorf("webhook: %w", err)
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("webhook: marshal payload: %w", err)
	}

	ts := strconv.FormatInt(s.Now().UTC().Unix(), 10)
	headers := make(map[string]string, len(cfg.Headers)+4)
	for k, v := range cfg.Headers {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "" || lk == "host" || lk == "content-length" || lk == "content-type" ||
			strings.HasPrefix(lk, "x-agentmesh-") {
			continue
		}
		headers[k] = v
	}
	headers[HeaderWebhookTimestamp] = ts
	headers[HeaderWebhookEvent] = payload.EventType
	if payload.BatchID != "" {
		headers[HeaderWebhookDeliveryID] = payload.BatchID
	} else if payload.ApprovalID != "" {
		headers[HeaderWebhookDeliveryID] = payload.ApprovalID
	}
	if len(secret) > 0 {
		headers[HeaderWebhookSignature256] = ComputeWebhookSignature(secret, ts, body)
	}

	return doJSONPost(ctx, s.HTTPClient, cfg.URL, headers, body)
}

// ComputeWebhookSignature returns "sha256=<hex>" for HMAC-SHA256(secret, timestamp + "." + body).
func ComputeWebhookSignature(secret []byte, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(timestamp))
	mac.Write([]byte("."))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// VerifyWebhookSignature validates a received X-AgentMesh-Signature-256 header in constant time.
func VerifyWebhookSignature(secret []byte, timestamp string, body []byte, signatureHeader string) bool {
	if len(secret) == 0 || timestamp == "" || signatureHeader == "" {
		return false
	}
	expected := ComputeWebhookSignature(secret, timestamp, body)
	return hmac.Equal([]byte(expected), []byte(signatureHeader))
}
