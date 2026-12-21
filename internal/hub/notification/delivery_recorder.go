package notification

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

// Delivery statuses persisted in notification_deliveries.status.
const (
	DeliveryStatusPending    = "pending"
	DeliveryStatusSending    = "sending"
	DeliveryStatusDelivered  = "delivered"
	DeliveryStatusFailed     = "failed"
	DeliveryStatusDeadLetter = "dead_letter"
)

const maxRecipientHintLen = 160

var httpStatusPattern = regexp.MustCompile(`\bhttp (\d{3})\b`)

// DeliveryAttempt is the immutable part of a delivery row, written before the
// network call. Only the channel label and routing ids are persisted; config,
// endpoints, chat ids, email addresses, and secrets never leave the sender.
type DeliveryAttempt struct {
	WorkspaceID     *uuid.UUID
	Channel         ChannelRecord
	EventType       string
	ApprovalBatchID *uuid.UUID
	ApprovalID      *uuid.UUID
	DeliveryKey     string
	Attempt         int32
	RecipientHint   string
}

// DeliveryOutcome is the mutable tail of a delivery row, written after the
// send. ErrorRedacted must already be redacted by the caller.
type DeliveryOutcome struct {
	Status        string
	HTTPStatus    *int32
	ErrorCode     string
	ErrorRedacted string
	DurationMS    *int32
	NextRetryAt   *time.Time
}

// DeliveryRecorder persists delivery attempt history. A nil/no-op recorder is
// valid; callers must never fail a delivery because recording failed.
type DeliveryRecorder interface {
	Begin(ctx context.Context, attempt DeliveryAttempt) (uuid.UUID, error)
	MarkSending(ctx context.Context, id uuid.UUID) error
	Finish(ctx context.Context, id uuid.UUID, outcome DeliveryOutcome) error
}

type dbDeliveryRecorder struct {
	pool *pgxpool.Pool
}

// NewDBDeliveryRecorder returns a recorder backed by notification_deliveries.
// Writes run in system transactions so a background dispatch never depends on
// an ambient user scope; RLS still marks these rows as system-authored.
func NewDBDeliveryRecorder(pool *pgxpool.Pool) DeliveryRecorder {
	if pool == nil {
		return noopDeliveryRecorder{}
	}
	return &dbDeliveryRecorder{pool: pool}
}

type noopDeliveryRecorder struct{}

func (noopDeliveryRecorder) Begin(context.Context, DeliveryAttempt) (uuid.UUID, error) {
	return uuid.Nil, nil
}
func (noopDeliveryRecorder) MarkSending(context.Context, uuid.UUID) error { return nil }
func (noopDeliveryRecorder) Finish(context.Context, uuid.UUID, DeliveryOutcome) error {
	return nil
}

func (r *dbDeliveryRecorder) Begin(ctx context.Context, attempt DeliveryAttempt) (uuid.UUID, error) {
	if r == nil || r.pool == nil {
		return uuid.Nil, nil
	}
	status := DeliveryStatusPending
	key := strings.TrimSpace(attempt.DeliveryKey)
	if key == "" {
		return uuid.Nil, errors.New("approval: delivery key is required")
	}
	attemptNo := attempt.Attempt
	if attemptNo <= 0 {
		attemptNo = 1
	}
	hint := recipientHint(attempt.Channel, attempt.RecipientHint)
	channelType, _ := channelTypeToDB(attempt.Channel.ChannelType)
	channelName := strings.TrimSpace(attempt.Channel.Name)
	if len(channelName) > 128 {
		channelName = channelName[:128]
	}

	var id uuid.UUID
	err := db.WithSystemTx(ctx, r.pool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			INSERT INTO notification_deliveries (
				workspace_id, channel_id, channel_type, channel_name,
				user_id, device_id,
				event_type, approval_batch_id, approval_id,
				delivery_key, attempt, status, recipient_hint
			) VALUES (
				$1, $2, $3, $4,
				$5, $6,
				$7, $8, $9,
				$10, $11, $12, $13
			)
			RETURNING id`,
			attempt.WorkspaceID, attempt.Channel.ID, channelType, channelName,
			attempt.Channel.UserID, attempt.Channel.DeviceID,
			strings.TrimSpace(attempt.EventType), attempt.ApprovalBatchID, attempt.ApprovalID,
			key, attemptNo, status, hint,
		).Scan(&id)
	})
	if err != nil {
		return uuid.Nil, fmt.Errorf("approval: begin delivery record: %w", err)
	}
	return id, nil
}

// MarkSending transitions a pending attempt to sending before the network call.
func (r *dbDeliveryRecorder) MarkSending(ctx context.Context, id uuid.UUID) error {
	if r == nil || r.pool == nil || id == uuid.Nil {
		return nil
	}
	return db.WithSystemTx(ctx, r.pool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE notification_deliveries
			SET status = $2
			WHERE id = $1 AND status = $3`,
			id, DeliveryStatusSending, DeliveryStatusPending,
		)
		return err
	})
}

func (r *dbDeliveryRecorder) Finish(ctx context.Context, id uuid.UUID, outcome DeliveryOutcome) error {
	if r == nil || r.pool == nil || id == uuid.Nil {
		return nil
	}
	status, err := normalizeDeliveryStatus(outcome.Status)
	if err != nil {
		return err
	}
	var errorCode *string
	if trimmed := strings.TrimSpace(outcome.ErrorCode); trimmed != "" {
		if len(trimmed) > 64 {
			trimmed = trimmed[:64]
		}
		errorCode = &trimmed
	}
	var errorRedacted *string
	if trimmed := strings.TrimSpace(outcome.ErrorRedacted); trimmed != "" {
		errorRedacted = &trimmed
	}
	var httpStatus *int32
	if outcome.HTTPStatus != nil && *outcome.HTTPStatus >= 100 && *outcome.HTTPStatus <= 599 {
		httpStatus = outcome.HTTPStatus
	}
	return db.WithSystemTx(ctx, r.pool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE notification_deliveries
			SET status = $2,
			    http_status = $3,
			    error_code = $4,
			    error_redacted = $5,
			    duration_ms = $6,
			    next_retry_at = $7,
			    finished_at = now()
			WHERE id = $1`,
			id, status, httpStatus, errorCode, errorRedacted, outcome.DurationMS, outcome.NextRetryAt,
		)
		return err
	})
}

func normalizeDeliveryStatus(status string) (string, error) {
	switch strings.TrimSpace(status) {
	case DeliveryStatusPending:
		return DeliveryStatusPending, nil
	case DeliveryStatusSending:
		return DeliveryStatusSending, nil
	case DeliveryStatusDelivered:
		return DeliveryStatusDelivered, nil
	case DeliveryStatusFailed:
		return DeliveryStatusFailed, nil
	case DeliveryStatusDeadLetter:
		return DeliveryStatusDeadLetter, nil
	default:
		return "", fmt.Errorf("approval: unsupported delivery status %q", status)
	}
}

// recipientHint builds the masked "channel type + channel name" label. It never
// includes config, endpoint, chat id, email, or secret material.
func recipientHint(ch ChannelRecord, fallback string) string {
	label := strings.TrimSpace(fallback)
	if label == "" {
		typeLabel, _ := channelTypeToDB(ch.ChannelType)
		if typeLabel == "" {
			typeLabel = "channel"
		}
		label = typeLabel
		if name := strings.TrimSpace(ch.Name); name != "" {
			label = typeLabel + "/" + name
		}
	}
	label, _ = protocol.DefaultRedactor.RedactText(label)
	return truncateHint(label, maxRecipientHintLen)
}

func truncateHint(value string, max int) string {
	if utf8.RuneCountInString(value) <= max {
		return value
	}
	runes := []rune(value)
	return string(runes[:max])
}

// deliveryErrorOutcome turns a sender error into a redacted, classified
// outcome. The HTTP status is best-effort: HTTP senders format errors as
// "http <code> <text>".
func deliveryErrorOutcome(err error) DeliveryOutcome {
	if err == nil {
		return DeliveryOutcome{Status: DeliveryStatusDelivered}
	}
	redacted, _ := protocol.DefaultRedactor.RedactText(err.Error())
	msg := strings.TrimSpace(redacted)
	if len(msg) > 1024 {
		msg = msg[:1024]
	}
	var httpStatus *int32
	if match := httpStatusPattern.FindStringSubmatch(msg); len(match) == 2 {
		if code, convErr := strconv.Atoi(match[1]); convErr == nil {
			c := int32(code)
			httpStatus = &c
		}
	}
	return DeliveryOutcome{
		Status:        DeliveryStatusFailed,
		HTTPStatus:    httpStatus,
		ErrorCode:     classifyDeliveryError(msg),
		ErrorRedacted: msg,
	}
}

func classifyDeliveryError(message string) string {
	lower := strings.ToLower(message)
	switch {
	case strings.Contains(lower, "unsupported notification channel"):
		return "unsupported_channel"
	case strings.Contains(lower, "vault"), strings.Contains(lower, "secret"):
		return "secret_unavailable"
	case strings.Contains(lower, "timeout"), strings.Contains(lower, "deadline exceeded"):
		return "timeout"
	case httpStatusPattern.MatchString(lower):
		if strings.Contains(lower, "http 5") {
			return "http_5xx"
		}
		if strings.Contains(lower, "http 4") {
			return "http_4xx"
		}
		return "http_error"
	case strings.Contains(lower, "connection refused"),
		strings.Contains(lower, "no such host"),
		strings.Contains(lower, "network is unreachable"),
		strings.Contains(lower, "connection reset"):
		return "network"
	default:
		return "delivery_failed"
	}
}

func durationMillis(start time.Time, now func() time.Time) *int32 {
	if start.IsZero() {
		return nil
	}
	d := now().Sub(start).Milliseconds()
	if d < 0 {
		d = 0
	}
	v := int32(d)
	return &v
}

// warnRecorderFailure logs a redacted warning. Delivery must continue on a
// recorder failure; only operability suffers.
func warnRecorderFailure(channelID uuid.UUID, stage string, err error) {
	if err == nil {
		return
	}
	redacted, _ := protocol.DefaultRedactor.RedactText(err.Error())
	slog.Default().Warn("notification delivery history write failed",
		"channel_id", channelID.String(),
		"stage", stage,
		"error", redacted,
	)
}
