package approval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/vault"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

const (
	defaultHTTPTimeout       = 10 * time.Second
	defaultDispatchTimeout   = 15 * time.Second
	defaultMaxConcurrentSend = 16
	maxResponseBodyBytes     = 64 * 1024
)

// ChannelRecord mirrors a row from notification_channels.
type ChannelRecord struct {
	ID          uuid.UUID
	UserID      uuid.UUID
	WorkspaceID *uuid.UUID
	DeviceID    *uuid.UUID
	ChannelType authv1.NotificationChannelType
	Name        string
	ConfigJSON  json.RawMessage
	SecretID    *uuid.UUID
	IsEnabled   bool
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// NotificationPayload contains the redacted summary and deep link delivered to notification channels.
// Raw tool arguments and secret values are never included.
type NotificationPayload struct {
	EventType   string    `json:"event_type"`
	WorkspaceID string    `json:"workspace_id,omitempty"`
	TaskID      string    `json:"task_id,omitempty"`
	SessionID   string    `json:"session_id,omitempty"`
	BatchID     string    `json:"approval_batch_id,omitempty"`
	ApprovalID  string    `json:"approval_id,omitempty"`
	Title       string    `json:"title"`
	Summary     string    `json:"summary"`
	DeepLink    string    `json:"deep_link"`
	Timestamp   time.Time `json:"timestamp"`
}

// ApprovalNotification describes an approval batch event to dispatch to notification channels.
type ApprovalNotification struct {
	WorkspaceID     uuid.UUID
	TaskID          *uuid.UUID
	SessionID       uuid.UUID
	ApprovalBatchID uuid.UUID
	ApprovalIDs     []uuid.UUID
	Title           string
	Summary         string
	DeepLink        string
	CreatedAt       time.Time
}

// NotificationDispatcher dispatches approval batch notifications asynchronously or synchronously.
type NotificationDispatcher interface {
	DispatchApprovalBatchAsync(ctx context.Context, note ApprovalNotification)
	SendToChannel(ctx context.Context, ch ChannelRecord, secret []byte, payload NotificationPayload) error
}

// ChannelSender delivers a sanitized NotificationPayload to a specific channel type.
type ChannelSender interface {
	Send(ctx context.Context, ch ChannelRecord, secret []byte, payload NotificationPayload) error
}

// SecretDecryptor retrieves decrypted channel secrets for internal Hub dispatch only.
type SecretDecryptor interface {
	DecryptSecretSystem(ctx context.Context, secretID uuid.UUID) (*vault.DecryptedSecret, error)
}

// NotifierConfig configures the multi-channel notification dispatcher.
type NotifierConfig struct {
	Pool           *pgxpool.Pool
	Vault          SecretDecryptor
	HTTPClient     *http.Client
	EmailTransport EmailTransport
	Senders        map[authv1.NotificationChannelType]ChannelSender
	// WebPushVAPID is the Hub-managed key used when a web_push channel has no
	// per-channel VAPID secret. Defaults to a disabled Web Push sender.
	WebPushVAPID  *VAPIDKeyPair
	Now           func() time.Time
	MaxConcurrent int
	OnError       func(channelID uuid.UUID, channelType authv1.NotificationChannelType, err error)
}

// Notifier dispatches redacted approval summaries and deep links across self-hosted notification channels.
type Notifier struct {
	pool    *pgxpool.Pool
	vault   SecretDecryptor
	client  *http.Client
	senders map[authv1.NotificationChannelType]ChannelSender
	now     func() time.Time
	sem     chan struct{}
	wg      sync.WaitGroup
	onError func(channelID uuid.UUID, channelType authv1.NotificationChannelType, err error)
}

// NewNotifier constructs a Notifier wired with Web Push, Webhook, ntfy, Bark, Telegram, Slack, Feishu, WeCom, and Email senders.
func NewNotifier(cfg NotifierConfig) *Notifier {
	client := cfg.HTTPClient
	if client == nil {
		client = NewSafeHTTPClient(defaultHTTPTimeout)
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	maxConc := cfg.MaxConcurrent
	if maxConc <= 0 {
		maxConc = defaultMaxConcurrentSend
	}

	senders := map[authv1.NotificationChannelType]ChannelSender{
		authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEB_PUSH: NewWebPushSender(client, nowFn, cfg.WebPushVAPID),
		authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK:  NewWebhookSender(client, nowFn),
		authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_NTFY:     NewNtfySender(client),
		authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_BARK:     NewBarkSender(client),
		authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_TELEGRAM: NewTelegramSender(client),
		authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_SLACK:    NewSlackSender(client),
		authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_FEISHU:   NewFeishuSender(client, nowFn),
		authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WECOM:    NewWeComSender(client),
		authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_EMAIL:    NewEmailSender(cfg.EmailTransport),
	}
	for ct, sender := range cfg.Senders {
		if sender != nil {
			senders[ct] = sender
		}
	}

	return &Notifier{
		pool:    cfg.Pool,
		vault:   cfg.Vault,
		client:  client,
		senders: senders,
		now:     nowFn,
		sem:     make(chan struct{}, maxConc),
		onError: cfg.OnError,
	}
}

// BuildApprovalDeepLink builds the canonical Agent-Mesh mobile/web deep link for an approval item.
func BuildApprovalDeepLink(workspaceID uuid.UUID, taskID *uuid.UUID, sessionID, approvalID uuid.UUID) string {
	taskSegment := sessionID.String()
	if taskID != nil && *taskID != uuid.Nil {
		taskSegment = taskID.String()
	}
	return fmt.Sprintf("agentmesh://workspace/%s/task/%s?approval=%s", workspaceID.String(), taskSegment, approvalID.String())
}

// SanitizePayload enforces 3-exit redaction on all outbound notification text fields.
func SanitizePayload(p NotificationPayload) NotificationPayload {
	p.Title, _ = protocol.DefaultRedactor.RedactText(strings.TrimSpace(p.Title))
	p.Summary, _ = protocol.DefaultRedactor.RedactText(strings.TrimSpace(p.Summary))
	p.DeepLink, _ = protocol.DefaultRedactor.RedactText(strings.TrimSpace(p.DeepLink))
	if p.Title == "" {
		p.Title = "Agent-Mesh Approval Required"
	}
	if p.Timestamp.IsZero() {
		p.Timestamp = time.Now().UTC()
	}
	return p
}

// SendToChannel sanitizes payload through protocol.DefaultRedactor.RedactText and dispatches to the channel's sender.
func (n *Notifier) SendToChannel(ctx context.Context, ch ChannelRecord, secret []byte, payload NotificationPayload) error {
	if n == nil {
		return errors.New("approval: notifier is nil")
	}
	sender, ok := n.senders[ch.ChannelType]
	if !ok || sender == nil {
		return fmt.Errorf("approval: unsupported notification channel type %v", ch.ChannelType)
	}
	sanitized := SanitizePayload(payload)
	if err := sender.Send(ctx, ch, secret, sanitized); err != nil {
		redactedMsg, _ := protocol.DefaultRedactor.RedactText(err.Error())
		return errors.New(redactedMsg)
	}
	return nil
}

// DispatchApprovalBatchAsync schedules asynchronous delivery of an approval batch notification.
func (n *Notifier) DispatchApprovalBatchAsync(ctx context.Context, note ApprovalNotification) {
	if n == nil || n.pool == nil {
		return
	}
	baseCtx := context.WithoutCancel(ctx)
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		dispatchCtx, cancel := context.WithTimeout(baseCtx, defaultDispatchTimeout)
		defer cancel()
		_ = n.DispatchApprovalBatch(dispatchCtx, note)
	}()
}

// Wait blocks until all pending asynchronous notification dispatches have completed.
func (n *Notifier) Wait() {
	if n == nil {
		return
	}
	n.wg.Wait()
}

// DispatchApprovalBatch resolves all enabled channels for workspace members and dispatches the redacted notification.
func (n *Notifier) DispatchApprovalBatch(ctx context.Context, note ApprovalNotification) error {
	if n == nil || n.pool == nil {
		return nil
	}

	var channels []ChannelRecord
	err := db.WithSystemTx(ctx, n.pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT nc.id, nc.user_id, nc.workspace_id, nc.device_id, nc.channel_type,
			       nc.name, nc.config, nc.secret_id, nc.is_enabled, nc.created_at, nc.updated_at
			FROM notification_channels nc
			JOIN workspace_members wm
			  ON wm.workspace_id = $1
			 AND wm.user_id = nc.user_id
			WHERE nc.is_enabled = true
			  AND (nc.workspace_id = $1 OR nc.workspace_id IS NULL)
			ORDER BY nc.created_at ASC, nc.id ASC`,
			note.WorkspaceID,
		)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			rec, err := scanChannelRow(rows)
			if err != nil {
				return err
			}
			channels = append(channels, rec)
		}
		return rows.Err()
	})
	if err != nil {
		return err
	}
	if len(channels) == 0 {
		return nil
	}

	var taskIDStr string
	if note.TaskID != nil && *note.TaskID != uuid.Nil {
		taskIDStr = note.TaskID.String()
	}
	var firstApprovalID string
	if len(note.ApprovalIDs) > 0 {
		firstApprovalID = note.ApprovalIDs[0].String()
	}
	createdAt := note.CreatedAt
	if createdAt.IsZero() {
		createdAt = n.now().UTC()
	}

	payload := SanitizePayload(NotificationPayload{
		EventType:   "approval.required",
		WorkspaceID: note.WorkspaceID.String(),
		TaskID:      taskIDStr,
		SessionID:   note.SessionID.String(),
		BatchID:     note.ApprovalBatchID.String(),
		ApprovalID:  firstApprovalID,
		Title:       note.Title,
		Summary:     note.Summary,
		DeepLink:    note.DeepLink,
		Timestamp:   createdAt,
	})

	var dispatchWG sync.WaitGroup
	for _, ch := range channels {
		ch := ch
		dispatchWG.Add(1)
		go func() {
			defer dispatchWG.Done()
			select {
			case n.sem <- struct{}{}:
				defer func() { <-n.sem }()
			case <-ctx.Done():
				return
			}

			var secretPlain []byte
			if ch.SecretID != nil {
				if n.vault == nil {
					if n.onError != nil {
						n.onError(ch.ID, ch.ChannelType, errors.New("vault is not configured for channel secret"))
					}
					return
				}
				dec, err := n.vault.DecryptSecretSystem(ctx, *ch.SecretID)
				if err != nil {
					if n.onError != nil {
						n.onError(ch.ID, ch.ChannelType, err)
					}
					return
				}
				secretPlain = dec.Plaintext
				defer clear(secretPlain)
			}

			if err := n.SendToChannel(ctx, ch, secretPlain, payload); err != nil && n.onError != nil {
				n.onError(ch.ID, ch.ChannelType, err)
			}
		}()
	}
	dispatchWG.Wait()
	return nil
}

func validateHTTPURL(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("url is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid url: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("url must use http or https with non-empty host")
	}
	return u, nil
}

func doJSONPost(ctx context.Context, client *http.Client, targetURL string, headers map[string]string, body []byte) error {
	if _, err := validateHTTPURL(targetURL); err != nil {
		return err
	}
	if client == nil {
		client = NewSafeHTTPClient(defaultHTTPTimeout)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBodyBytes))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Never echo the upstream body: TestNotificationChannel returns this
		// error to the caller and a hostile endpoint can reflect secrets.
		return fmt.Errorf("http %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	return nil
}

func scanChannelRow(row pgx.Row) (ChannelRecord, error) {
	var rec ChannelRecord
	var ctStr string
	err := row.Scan(
		&rec.ID,
		&rec.UserID,
		&rec.WorkspaceID,
		&rec.DeviceID,
		&ctStr,
		&rec.Name,
		&rec.ConfigJSON,
		&rec.SecretID,
		&rec.IsEnabled,
		&rec.CreatedAt,
		&rec.UpdatedAt,
	)
	if err != nil {
		return ChannelRecord{}, err
	}
	rec.ChannelType = channelTypeFromDB(ctStr)
	return rec, nil
}
