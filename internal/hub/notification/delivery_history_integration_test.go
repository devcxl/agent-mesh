package notification_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	notificationv1 "github.com/devcxl/agent-mesh/gen/proto/notification/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
	"github.com/devcxl/agent-mesh/internal/hub/notification"
)

const (
	deliveryTestSecretToken = "sk-deliverytestsecret000000000001"
	deliveryTestEndpoint    = "https://notify.invalid/hook/" + deliveryTestSecretToken
)

type deliveryStubSender struct {
	err error
}

func (s deliveryStubSender) Send(context.Context, notification.ChannelRecord, []byte, notification.NotificationPayload) error {
	return s.err
}

// TestNotificationDeliveryHistoryRecordsRedactedAttempts proves that both the
// asynchronous approval dispatch and the synchronous channel test persist one
// durable delivery row per channel, with statuses, attempt, duration, HTTP
// classification, and no channel config/secret leakage.
func TestNotificationDeliveryHistoryRecordsRedactedAttempts(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	fx := seedDeliveryFixture(t, ctx, sysPool)
	defer cleanupDeliveryFixture(t, sysPool, fx)

	senders := map[authv1.NotificationChannelType]notification.ChannelSender{
		authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK: deliveryStubSender{},
		authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_SLACK: deliveryStubSender{
			err: fmt.Errorf("http 503 upstream unavailable token=%s", deliveryTestSecretToken),
		},
	}
	notifier := notification.NewNotifier(notification.NotifierConfig{
		Pool:    appPool,
		Senders: senders,
	})
	svc, err := notification.NewService(notification.ServiceConfig{Pool: appPool, Notifier: notifier})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	scope := db.Scope{UserID: &fx.userID, WorkspaceID: &fx.wsID}
	scopedCtx := auth.WithScope(ctx, scope)

	// Channel create/delete leave durable audit rows (never config/secrets).
	createdChannel, err := svc.CreateChannel(scopedCtx, connect.NewRequest(&notificationv1.CreateChannelRequest{
		WorkspaceId: fx.wsID.String(),
		ChannelType: authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK,
		Name:        "Audited hook",
		ConfigJson:  `{"url":"` + deliveryTestEndpoint + `"}`,
		IsEnabled:   true,
	}))
	if err != nil {
		t.Fatalf("CreateChannel: %v", err)
	}
	if _, err := svc.DeleteChannel(scopedCtx, connect.NewRequest(&notificationv1.DeleteChannelRequest{
		ChannelId: createdChannel.Msg.GetChannel().GetId(),
	})); err != nil {
		t.Fatalf("DeleteChannel: %v", err)
	}
	var auditCount int
	var auditText string
	if err := sysPool.QueryRow(ctx, `
		SELECT count(*)::int, COALESCE(string_agg(event_type || '|' || summary || '|' || COALESCE(payload::text, ''), E'\n'), '')
		FROM audit_events
		WHERE workspace_id = $1 AND source = 'notification'`, fx.wsID).Scan(&auditCount, &auditText); err != nil {
		t.Fatalf("read notification audit rows: %v", err)
	}
	if auditCount != 2 {
		t.Fatalf("notification audit rows = %d, want 2\n%s", auditCount, auditText)
	}
	if !strings.Contains(auditText, "notification.channel_created") || !strings.Contains(auditText, "notification.channel_deleted") {
		t.Fatalf("missing channel audit event types:\n%s", auditText)
	}
	if strings.Contains(auditText, deliveryTestEndpoint) || strings.Contains(auditText, deliveryTestSecretToken) {
		t.Fatalf("channel audit rows leaked config/secrets:\n%s", auditText)
	}

	// Synchronous channel test through the RPC path.
	testResp, err := svc.TestChannel(scopedCtx, connect.NewRequest(&notificationv1.TestChannelRequest{
		ChannelId: fx.webhookChannelID.String(),
	}))
	if err != nil {
		t.Fatalf("TestChannel: %v", err)
	}
	if !testResp.Msg.GetDelivered() {
		t.Fatalf("TestChannel delivered=false: %s", testResp.Msg.GetErrorMessage())
	}

	// Asynchronous approval batch dispatch: one success, one failure.
	batchID := uuid.New()
	approvalID := uuid.New()
	if err := notifier.DispatchApprovalBatch(ctx, notification.ApprovalNotification{
		WorkspaceID:     fx.wsID,
		SessionID:       uuid.New(),
		ApprovalBatchID: batchID,
		ApprovalIDs:     []uuid.UUID{approvalID},
		Title:           "Approval required",
		Summary:         "A redacted summary",
		DeepLink:        "agentmesh://workspace/" + fx.wsID.String() + "/task/" + uuid.NewString(),
		CreatedAt:       time.Now().UTC(),
	}); err != nil {
		t.Fatalf("DispatchApprovalBatch: %v", err)
	}

	var (
		total     int
		delivered int
		failed    int
		rowsText  string
	)
	if err := sysPool.QueryRow(ctx, `
		SELECT count(*)::int,
		       count(*) FILTER (WHERE status = 'delivered')::int,
		       count(*) FILTER (WHERE status = 'failed')::int,
		       COALESCE(string_agg(
		           concat_ws('|', event_type, status, COALESCE(error_code, ''),
		                     COALESCE(error_redacted, ''), recipient_hint, delivery_key),
		           E'\n'), '')
		FROM notification_deliveries
		WHERE workspace_id = $1`, fx.wsID).Scan(&total, &delivered, &failed, &rowsText); err != nil {
		t.Fatalf("summarize deliveries: %v", err)
	}
	if total != 3 {
		t.Fatalf("delivery rows = %d, want 3 (1 test + 2 dispatch)\n%s", total, rowsText)
	}
	if delivered != 2 || failed != 1 {
		t.Fatalf("delivered=%d failed=%d, want 2/1\n%s", delivered, failed, rowsText)
	}

	type row struct {
		EventType     string
		Status        string
		Attempt       int16
		HTTPStatus    int32
		ErrorCode     string
		ErrorRedacted string
		DurationMS    int32
		RecipientHint string
		DeliveryKey   string
		Finished      bool
	}
	rows, err := sysPool.Query(ctx, `
		SELECT event_type, status, attempt, COALESCE(http_status, 0), COALESCE(error_code, ''),
		       COALESCE(error_redacted, ''), COALESCE(duration_ms, 0), recipient_hint, delivery_key,
		       finished_at IS NOT NULL
		FROM notification_deliveries
		WHERE workspace_id = $1
		ORDER BY created_at ASC`, fx.wsID)
	if err != nil {
		t.Fatalf("query deliveries: %v", err)
	}
	defer rows.Close()
	var got []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.EventType, &r.Status, &r.Attempt, &r.HTTPStatus, &r.ErrorCode,
			&r.ErrorRedacted, &r.DurationMS, &r.RecipientHint, &r.DeliveryKey, &r.Finished); err != nil {
			t.Fatalf("scan delivery: %v", err)
		}
		got = append(got, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("delivery rows: %v", err)
	}

	var sawTest, sawFailure bool
	for _, r := range got {
		if r.Attempt != 1 {
			t.Errorf("attempt = %d, want 1", r.Attempt)
		}
		if !r.Finished {
			t.Errorf("row %s/%s has no finished_at", r.EventType, r.Status)
		}
		if r.Status == "failed" {
			sawFailure = true
			if r.HTTPStatus != 503 {
				t.Errorf("failed http_status = %d, want 503", r.HTTPStatus)
			}
			if r.ErrorCode != "http_5xx" {
				t.Errorf("failed error_code = %q, want http_5xx", r.ErrorCode)
			}
			if strings.Contains(r.ErrorRedacted, deliveryTestSecretToken) {
				t.Errorf("error_redacted leaked the sender token: %q", r.ErrorRedacted)
			}
			if !strings.Contains(r.ErrorRedacted, "[REDACTED]") {
				t.Errorf("error_redacted was not redacted: %q", r.ErrorRedacted)
			}
			if !strings.HasPrefix(r.RecipientHint, "slack/") {
				t.Errorf("failed recipient_hint = %q, want slack/<name>", r.RecipientHint)
			}
		}
		if r.EventType == "notification.test" {
			sawTest = true
			if r.Status != "delivered" || r.HTTPStatus != 0 {
				t.Errorf("test row status=%s http=%d, want delivered/0", r.Status, r.HTTPStatus)
			}
		}
		if strings.Contains(r.RecipientHint+r.DeliveryKey+r.ErrorRedacted, deliveryTestEndpoint) {
			t.Errorf("delivery row leaked the channel endpoint: %+v", r)
		}
	}
	if !sawTest {
		t.Fatalf("no notification.test delivery row\n%s", rowsText)
	}
	if !sawFailure {
		t.Fatalf("no failed delivery row\n%s", rowsText)
	}

	// No config/endpoint/token anywhere in the persisted row text.
	var leaked int
	if err := sysPool.QueryRow(ctx, `
		SELECT count(*)::int
		FROM notification_deliveries
		WHERE workspace_id = $1
		  AND (recipient_hint || COALESCE(error_redacted, '') || delivery_key)
		      LIKE '%' || $2 || '%'`, fx.wsID, deliveryTestSecretToken).Scan(&leaked); err != nil {
		t.Fatalf("check leakage: %v", err)
	}
	if leaked != 0 {
		t.Fatalf("%d delivery rows leaked the secret token", leaked)
	}
}

type deliveryFixture struct {
	userID           uuid.UUID
	wsID             uuid.UUID
	webhookChannelID uuid.UUID
	slackChannelID   uuid.UUID
}

func seedDeliveryFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool) deliveryFixture {
	t.Helper()
	fx := deliveryFixture{
		userID:           uuid.New(),
		wsID:             uuid.New(),
		webhookChannelID: uuid.New(),
		slackChannelID:   uuid.New(),
	}
	err := db.WithSystemTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO users (id, email, display_name, system_role, status)
			VALUES ($1, $2, 'Delivery Owner', 'member', 'active')`,
			fx.userID, "delivery-"+fx.userID.String()[:8]+"@example.invalid"); err != nil {
			return fmt.Errorf("insert user: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspaces (id, name, owner_user_id)
			VALUES ($1, $2, $3)`, fx.wsID, "Delivery "+fx.wsID.String()[:8], fx.userID); err != nil {
			return fmt.Errorf("insert workspace: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspace_members (workspace_id, user_id, role)
			VALUES ($1, $2, 'owner')`, fx.wsID, fx.userID); err != nil {
			return fmt.Errorf("insert membership: %w", err)
		}
		for _, ch := range []struct {
			id   uuid.UUID
			kind string
			name string
			cfg  string
		}{
			{fx.webhookChannelID, "webhook", "Delivery webhook", `{"url":"` + deliveryTestEndpoint + `"}`},
			{fx.slackChannelID, "slack", "Delivery slack", `{"webhook_url":"` + deliveryTestEndpoint + `"}`},
		} {
			if _, err := tx.Exec(ctx, `
				INSERT INTO notification_channels (id, user_id, workspace_id, channel_type, name, config)
				VALUES ($1, $2, $3, $4, $5, $6::jsonb)`,
				ch.id, fx.userID, fx.wsID, ch.kind, ch.name, ch.cfg); err != nil {
				return fmt.Errorf("insert channel %s: %w", ch.kind, err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed delivery fixture: %v", err)
	}
	return fx
}

func cleanupDeliveryFixture(t *testing.T, pool *pgxpool.Pool, fx deliveryFixture) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, _ = pool.Exec(ctx, `DELETE FROM workspaces WHERE id = $1`, fx.wsID)
	_, _ = pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, fx.userID)
}
