package approval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

type ntfyConfig struct {
	ServerURL string `json:"server_url"`
	Topic     string `json:"topic"`
	URL       string `json:"url,omitempty"`
	Priority  string `json:"priority,omitempty"`
	Tags      string `json:"tags,omitempty"`
}

// NtfySender delivers notifications to a self-hosted or public ntfy server.
type NtfySender struct {
	HTTPClient *http.Client
}

// NewNtfySender constructs an NtfySender.
func NewNtfySender(client *http.Client) *NtfySender {
	if client == nil {
		client = &http.Client{Timeout: defaultHTTPTimeout}
	}
	return &NtfySender{HTTPClient: client}
}

// Send posts the redacted summary and deep link to the configured ntfy topic endpoint.
func (s *NtfySender) Send(ctx context.Context, ch ChannelRecord, secret []byte, payload NotificationPayload) error {
	var cfg ntfyConfig
	if len(ch.ConfigJSON) > 0 {
		if err := json.Unmarshal(ch.ConfigJSON, &cfg); err != nil {
			return fmt.Errorf("ntfy: decode config: %w", err)
		}
	}

	targetURL := strings.TrimSpace(cfg.URL)
	if targetURL == "" {
		base := strings.TrimRight(strings.TrimSpace(cfg.ServerURL), "/")
		topic := strings.Trim(strings.TrimSpace(cfg.Topic), "/")
		if base == "" || topic == "" {
			return errors.New("ntfy: server_url and topic (or url) are required")
		}
		targetURL = base + "/" + topic
	}
	if _, err := validateHTTPURL(targetURL); err != nil {
		return fmt.Errorf("ntfy: %w", err)
	}

	msgBody := strings.TrimSpace(payload.Summary)
	if payload.DeepLink != "" {
		if msgBody != "" {
			msgBody += "\n" + payload.DeepLink
		} else {
			msgBody = payload.DeepLink
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, strings.NewReader(msgBody))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	req.Header.Set("Title", payload.Title)
	if payload.DeepLink != "" {
		req.Header.Set("Click", payload.DeepLink)
	}
	priority := strings.TrimSpace(cfg.Priority)
	if priority == "" {
		priority = "high"
	}
	req.Header.Set("Priority", priority)
	if strings.TrimSpace(cfg.Tags) != "" {
		req.Header.Set("Tags", strings.TrimSpace(cfg.Tags))
	}
	if tok := strings.TrimSpace(string(secret)); tok != "" {
		if strings.HasPrefix(strings.ToLower(tok), "bearer ") || strings.HasPrefix(strings.ToLower(tok), "basic ") {
			req.Header.Set("Authorization", tok)
		} else {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
	}

	resp, err := s.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("ntfy: http %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	return nil
}

type barkConfig struct {
	ServerURL string `json:"server_url"`
	DeviceKey string `json:"device_key,omitempty"`
	Group     string `json:"group,omitempty"`
	Sound     string `json:"sound,omitempty"`
	Level     string `json:"level,omitempty"`
}

// BarkSender delivers iOS push notifications via a Bark server.
type BarkSender struct {
	HTTPClient *http.Client
}

// NewBarkSender constructs a BarkSender.
func NewBarkSender(client *http.Client) *BarkSender {
	if client == nil {
		client = &http.Client{Timeout: defaultHTTPTimeout}
	}
	return &BarkSender{HTTPClient: client}
}

// Send POSTs a sanitized Bark v2 JSON notification to <server_url>/push.
func (s *BarkSender) Send(ctx context.Context, ch ChannelRecord, secret []byte, payload NotificationPayload) error {
	var cfg barkConfig
	if len(ch.ConfigJSON) > 0 {
		if err := json.Unmarshal(ch.ConfigJSON, &cfg); err != nil {
			return fmt.Errorf("bark: decode config: %w", err)
		}
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.ServerURL), "/")
	if base == "" {
		base = "https://api.day.app"
	}
	pushURL := base + "/push"
	if _, err := validateHTTPURL(pushURL); err != nil {
		return fmt.Errorf("bark: %w", err)
	}

	deviceKey := strings.TrimSpace(string(secret))
	if deviceKey == "" {
		deviceKey = strings.TrimSpace(cfg.DeviceKey)
	}
	if deviceKey == "" {
		return errors.New("bark: device_key (secret or config.device_key) is required")
	}

	bodyText := strings.TrimSpace(payload.Summary)
	if payload.DeepLink != "" {
		if bodyText != "" {
			bodyText += "\n" + payload.DeepLink
		} else {
			bodyText = payload.DeepLink
		}
	}

	group := strings.TrimSpace(cfg.Group)
	if group == "" {
		group = "agent-mesh"
	}
	level := strings.TrimSpace(cfg.Level)
	if level == "" {
		level = "timeSensitive"
	}

	barkPayload := map[string]any{
		"device_key": deviceKey,
		"title":      payload.Title,
		"body":       bodyText,
		"url":        payload.DeepLink,
		"group":      group,
		"level":      level,
	}
	if strings.TrimSpace(cfg.Sound) != "" {
		barkPayload["sound"] = strings.TrimSpace(cfg.Sound)
	}

	raw, err := json.Marshal(barkPayload)
	if err != nil {
		return fmt.Errorf("bark: marshal payload: %w", err)
	}
	return doJSONPost(ctx, s.HTTPClient, pushURL, nil, raw)
}
