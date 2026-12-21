package notification

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/smtp"
	"strconv"
	"strings"
	"time"
)

func formatTextNotification(payload NotificationPayload) string {
	var parts []string
	if payload.Title != "" {
		parts = append(parts, payload.Title)
	}
	if payload.Summary != "" {
		parts = append(parts, payload.Summary)
	}
	if payload.DeepLink != "" {
		parts = append(parts, payload.DeepLink)
	}
	return strings.Join(parts, "\n")
}

// ============================================================================
// Telegram Adapter
// ============================================================================

type telegramConfig struct {
	ChatID     string `json:"chat_id"`
	APIBaseURL string `json:"api_base_url,omitempty"`
}

// TelegramSender sends approval notifications via the Telegram Bot API.
type TelegramSender struct {
	HTTPClient *http.Client
}

// NewTelegramSender constructs a TelegramSender.
func NewTelegramSender(client *http.Client) *TelegramSender {
	if client == nil {
		client = NewSafeHTTPClient(defaultHTTPTimeout)
	}
	return &TelegramSender{HTTPClient: client}
}

func (s *TelegramSender) Send(ctx context.Context, ch ChannelRecord, secret []byte, payload NotificationPayload) error {
	var cfg telegramConfig
	if len(ch.ConfigJSON) > 0 {
		if err := json.Unmarshal(ch.ConfigJSON, &cfg); err != nil {
			return fmt.Errorf("telegram: decode config: %w", err)
		}
	}
	chatID := strings.TrimSpace(cfg.ChatID)
	if chatID == "" {
		return errors.New("telegram: chat_id is required")
	}
	botToken := strings.TrimSpace(string(secret))
	if botToken == "" {
		return errors.New("telegram: bot token secret is required")
	}
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.APIBaseURL), "/")
	if baseURL == "" {
		baseURL = "https://api.telegram.org"
	}
	targetURL := fmt.Sprintf("%s/bot%s/sendMessage", baseURL, botToken)
	body, err := json.Marshal(map[string]any{
		"chat_id":                  chatID,
		"text":                     formatTextNotification(payload),
		"disable_web_page_preview": true,
	})
	if err != nil {
		return err
	}
	return doJSONPost(ctx, s.HTTPClient, targetURL, nil, body)
}

// ============================================================================
// Slack Adapter
// ============================================================================

type slackConfig struct {
	WebhookURL string `json:"webhook_url,omitempty"`
	Channel    string `json:"channel,omitempty"`
	APIBaseURL string `json:"api_base_url,omitempty"`
}

// SlackSender sends approval notifications via Slack Incoming Webhooks or chat.postMessage.
type SlackSender struct {
	HTTPClient *http.Client
}

// NewSlackSender constructs a SlackSender.
func NewSlackSender(client *http.Client) *SlackSender {
	if client == nil {
		client = NewSafeHTTPClient(defaultHTTPTimeout)
	}
	return &SlackSender{HTTPClient: client}
}

func (s *SlackSender) Send(ctx context.Context, ch ChannelRecord, secret []byte, payload NotificationPayload) error {
	var cfg slackConfig
	if len(ch.ConfigJSON) > 0 {
		if err := json.Unmarshal(ch.ConfigJSON, &cfg); err != nil {
			return fmt.Errorf("slack: decode config: %w", err)
		}
	}

	text := fmt.Sprintf("*%s*\n%s\n%s", payload.Title, payload.Summary, payload.DeepLink)
	secretStr := strings.TrimSpace(string(secret))

	webhookURL := strings.TrimSpace(cfg.WebhookURL)
	if webhookURL == "" && (strings.HasPrefix(secretStr, "https://") || strings.HasPrefix(secretStr, "http://")) {
		webhookURL = secretStr
	}

	if webhookURL != "" {
		msg := map[string]any{"text": text}
		if strings.TrimSpace(cfg.Channel) != "" {
			msg["channel"] = strings.TrimSpace(cfg.Channel)
		}
		body, err := json.Marshal(msg)
		if err != nil {
			return err
		}
		return doJSONPost(ctx, s.HTTPClient, webhookURL, nil, body)
	}

	if secretStr != "" && strings.TrimSpace(cfg.Channel) != "" {
		baseURL := strings.TrimRight(strings.TrimSpace(cfg.APIBaseURL), "/")
		if baseURL == "" {
			baseURL = "https://slack.com/api"
		}
		body, err := json.Marshal(map[string]any{
			"channel": strings.TrimSpace(cfg.Channel),
			"text":    text,
		})
		if err != nil {
			return err
		}
		return doJSONPost(ctx, s.HTTPClient, baseURL+"/chat.postMessage", map[string]string{
			"Authorization": "Bearer " + secretStr,
		}, body)
	}

	return errors.New("slack: webhook_url (or bot token + channel) is required")
}

// ============================================================================
// Feishu (Lark) Adapter
// ============================================================================

type feishuConfig struct {
	WebhookURL string `json:"webhook_url,omitempty"`
}

// FeishuSender sends approval notifications via Feishu custom bot webhook (with optional HMAC-SHA256 signing).
type FeishuSender struct {
	HTTPClient *http.Client
	Now        func() time.Time
}

// NewFeishuSender constructs a FeishuSender.
func NewFeishuSender(client *http.Client, now func() time.Time) *FeishuSender {
	if client == nil {
		client = NewSafeHTTPClient(defaultHTTPTimeout)
	}
	if now == nil {
		now = time.Now
	}
	return &FeishuSender{HTTPClient: client, Now: now}
}

func (s *FeishuSender) Send(ctx context.Context, ch ChannelRecord, secret []byte, payload NotificationPayload) error {
	var cfg feishuConfig
	if len(ch.ConfigJSON) > 0 {
		if err := json.Unmarshal(ch.ConfigJSON, &cfg); err != nil {
			return fmt.Errorf("feishu: decode config: %w", err)
		}
	}
	secretStr := strings.TrimSpace(string(secret))
	webhookURL := strings.TrimSpace(cfg.WebhookURL)
	signingSecret := ""
	if webhookURL == "" && (strings.HasPrefix(secretStr, "https://") || strings.HasPrefix(secretStr, "http://")) {
		webhookURL = secretStr
	} else {
		signingSecret = secretStr
	}
	if webhookURL == "" {
		return errors.New("feishu: webhook_url is required")
	}

	msg := map[string]any{
		"msg_type": "text",
		"content": map[string]string{
			"text": formatTextNotification(payload),
		},
	}
	if signingSecret != "" {
		ts := strconv.FormatInt(s.Now().UTC().Unix(), 10)
		signKey := ts + "\n" + signingSecret
		mac := hmac.New(sha256.New, []byte(signKey))
		msg["timestamp"] = ts
		msg["sign"] = base64.StdEncoding.EncodeToString(mac.Sum(nil))
	}

	body, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	return doJSONPost(ctx, s.HTTPClient, webhookURL, nil, body)
}

// ============================================================================
// WeCom (Enterprise WeChat) Adapter
// ============================================================================

type wecomConfig struct {
	WebhookURL string `json:"webhook_url,omitempty"`
}

// WeComSender sends approval notifications via WeCom group robot webhook.
type WeComSender struct {
	HTTPClient *http.Client
}

// NewWeComSender constructs a WeComSender.
func NewWeComSender(client *http.Client) *WeComSender {
	if client == nil {
		client = NewSafeHTTPClient(defaultHTTPTimeout)
	}
	return &WeComSender{HTTPClient: client}
}

func (s *WeComSender) Send(ctx context.Context, ch ChannelRecord, secret []byte, payload NotificationPayload) error {
	var cfg wecomConfig
	if len(ch.ConfigJSON) > 0 {
		if err := json.Unmarshal(ch.ConfigJSON, &cfg); err != nil {
			return fmt.Errorf("wecom: decode config: %w", err)
		}
	}
	secretStr := strings.TrimSpace(string(secret))
	webhookURL := strings.TrimSpace(cfg.WebhookURL)
	if webhookURL == "" {
		if strings.HasPrefix(secretStr, "https://") || strings.HasPrefix(secretStr, "http://") {
			webhookURL = secretStr
		} else if secretStr != "" {
			webhookURL = "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=" + secretStr
		}
	}
	if webhookURL == "" {
		return errors.New("wecom: webhook_url or robot key secret is required")
	}

	body, err := json.Marshal(map[string]any{
		"msgtype": "text",
		"text": map[string]string{
			"content": formatTextNotification(payload),
		},
	})
	if err != nil {
		return err
	}
	return doJSONPost(ctx, s.HTTPClient, webhookURL, nil, body)
}

// ============================================================================
// Email (SMTP) Adapter
// ============================================================================

// EmailTransport abstracts SMTP delivery for testing and production.
type EmailTransport interface {
	SendMail(ctx context.Context, addr string, auth smtp.Auth, from string, to []string, msg []byte) error
}

type stdSMTPTransport struct{}

// SendMail dials with the caller's context and a hard deadline. smtp.SendMail
// ignores ctx and can block forever on a black-holed SMTP server.
func (stdSMTPTransport) SendMail(ctx context.Context, addr string, auth smtp.Auth, from string, to []string, msg []byte) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("email: invalid smtp_addr %q: %w", addr, err)
	}
	dialer := &net.Dialer{Timeout: defaultHTTPTimeout, KeepAlive: 30 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("email: dial smtp: %w", err)
	}
	defer conn.Close()

	// Unblock reads/writes when the context is cancelled or its deadline fires.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(defaultHTTPTimeout))
	}

	client, err := smtp.NewClient(conn, host)
	if err != nil {
		return fmt.Errorf("email: smtp handshake: %w", err)
	}
	defer client.Close()
	if ok, _ := client.Extension("STARTTLS"); ok {
		if err := client.StartTLS(&tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}); err != nil {
			return fmt.Errorf("email: starttls: %w", err)
		}
	}
	if auth != nil {
		if err := client.Auth(auth); err != nil {
			return fmt.Errorf("email: smtp auth: %w", err)
		}
	}
	if err := client.Mail(from); err != nil {
		return fmt.Errorf("email: mail from: %w", err)
	}
	for _, rcpt := range to {
		if err := client.Rcpt(rcpt); err != nil {
			return fmt.Errorf("email: rcpt: %w", err)
		}
	}
	w, err := client.Data()
	if err != nil {
		return fmt.Errorf("email: data: %w", err)
	}
	if _, err := w.Write(msg); err != nil {
		_ = w.Close()
		return fmt.Errorf("email: write message: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("email: close message: %w", err)
	}
	return client.Quit()
}

type emailConfig struct {
	SMTPAddr string   `json:"smtp_addr"`
	From     string   `json:"from"`
	To       []string `json:"to"`
	Username string   `json:"username,omitempty"`
}

// EmailSender delivers approval notifications via SMTP.
type EmailSender struct {
	Transport EmailTransport
}

// NewEmailSender constructs an EmailSender.
func NewEmailSender(transport EmailTransport) *EmailSender {
	if transport == nil {
		transport = stdSMTPTransport{}
	}
	return &EmailSender{Transport: transport}
}

func (s *EmailSender) Send(ctx context.Context, ch ChannelRecord, secret []byte, payload NotificationPayload) error {
	var cfg emailConfig
	if len(ch.ConfigJSON) > 0 {
		if err := json.Unmarshal(ch.ConfigJSON, &cfg); err != nil {
			return fmt.Errorf("email: decode config: %w", err)
		}
	}
	addr := strings.TrimSpace(cfg.SMTPAddr)
	from := strings.TrimSpace(cfg.From)
	if addr == "" || from == "" || len(cfg.To) == 0 {
		return errors.New("email: smtp_addr, from, and to are required")
	}
	if strings.ContainsAny(from, "\r\n") {
		return errors.New("email: invalid from address")
	}

	recipients := make([]string, 0, len(cfg.To))
	for _, r := range cfg.To {
		rt := strings.TrimSpace(r)
		if rt == "" || strings.ContainsAny(rt, "\r\n") {
			return errors.New("email: invalid recipient address")
		}
		recipients = append(recipients, rt)
	}

	var auth smtp.Auth
	password := string(secret)
	if strings.TrimSpace(cfg.Username) != "" && password != "" {
		host := addr
		if idx := strings.LastIndex(addr, ":"); idx > 0 {
			host = addr[:idx]
		}
		auth = smtp.PlainAuth("", strings.TrimSpace(cfg.Username), password, host)
	}

	subject := strings.ReplaceAll(strings.ReplaceAll(payload.Title, "\r", ""), "\n", " ")
	msg := fmt.Sprintf(
		"From: %s\r\nTo: %s\r\nSubject: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=UTF-8\r\n\r\n%s\r\n\r\n%s\r\n",
		from,
		strings.Join(recipients, ", "),
		subject,
		payload.Summary,
		payload.DeepLink,
	)

	return s.Transport.SendMail(ctx, addr, auth, from, recipients, []byte(msg))
}
