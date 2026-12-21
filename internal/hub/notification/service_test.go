package notification_test

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/smtp"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	notificationv1 "github.com/devcxl/agent-mesh/gen/proto/notification/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
	"github.com/devcxl/agent-mesh/internal/hub/notification"
	"github.com/devcxl/agent-mesh/internal/hub/vault"
)

type memChannelStore struct {
	mu       sync.Mutex
	now      func() time.Time
	channels map[uuid.UUID]notification.ChannelRecord
}

func newMemChannelStore(now func() time.Time) *memChannelStore {
	if now == nil {
		now = time.Now
	}
	return &memChannelStore{now: now, channels: make(map[uuid.UUID]notification.ChannelRecord)}
}

func (m *memChannelStore) CreateNotificationChannel(ctx context.Context, p notification.CreateChannelParams, v notification.ChannelVault) (*notification.ChannelRecord, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	secretID := p.SecretID
	if p.SecretPlaintext != "" {
		var meta *vault.SecretMetadata
		var err error
		in := vault.CreateSecretInput{
			WorkspaceID:     p.WorkspaceID,
			Name:            "notify-" + p.ChannelID.String(),
			SecretType:      "endpoint_token",
			Plaintext:       []byte(p.SecretPlaintext),
			CreatedByUserID: &p.UserID,
		}
		if p.WorkspaceID != nil {
			meta, err = v.EncryptAndStore(ctx, db.Scope{UserID: &p.UserID, WorkspaceID: p.WorkspaceID}, in)
		} else {
			meta, err = v.EncryptAndStoreSystem(ctx, in)
		}
		if err != nil {
			return nil, false, err
		}
		secretID = &meta.ID
	}

	ct := authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK
	switch p.ChannelTypeDB {
	case "web_push":
		ct = authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEB_PUSH
	case "ntfy":
		ct = authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_NTFY
	case "bark":
		ct = authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_BARK
	case "telegram":
		ct = authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_TELEGRAM
	case "slack":
		ct = authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_SLACK
	case "feishu":
		ct = authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_FEISHU
	case "wecom":
		ct = authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WECOM
	case "email":
		ct = authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_EMAIL
	}

	now := m.now().UTC()
	rec := notification.ChannelRecord{
		ID:          p.ChannelID,
		UserID:      p.UserID,
		WorkspaceID: p.WorkspaceID,
		DeviceID:    p.DeviceID,
		ChannelType: ct,
		Name:        p.Name,
		ConfigJSON:  p.ConfigJSON,
		SecretID:    secretID,
		IsEnabled:   p.IsEnabled,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	m.channels[rec.ID] = rec
	return &rec, false, nil
}

func (m *memChannelStore) ListNotificationChannels(_ context.Context, userID uuid.UUID, filterWS *uuid.UUID) ([]notification.ChannelRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []notification.ChannelRecord
	for _, ch := range m.channels {
		if ch.UserID != userID {
			continue
		}
		if filterWS != nil && (ch.WorkspaceID == nil || *ch.WorkspaceID != *filterWS) {
			continue
		}
		out = append(out, ch)
	}
	return out, nil
}

func (m *memChannelStore) DeleteNotificationChannel(_ context.Context, userID uuid.UUID, scopeWS *uuid.UUID, channelID uuid.UUID) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ch, ok := m.channels[channelID]
	if !ok || ch.UserID != userID {
		return false, nil
	}
	if scopeWS != nil && (ch.WorkspaceID == nil || *ch.WorkspaceID != *scopeWS) {
		return false, connect.NewError(connect.CodePermissionDenied, errors.New("workspace mismatch"))
	}
	delete(m.channels, channelID)
	return true, nil
}

func (m *memChannelStore) GetNotificationChannel(_ context.Context, scope db.Scope, channelID uuid.UUID) (*notification.ChannelRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ch, ok := m.channels[channelID]
	if !ok || scope.UserID == nil || ch.UserID != *scope.UserID {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("channel not found"))
	}
	return &ch, nil
}

func (m *memChannelStore) ListNotificationDeliveries(context.Context, notification.ListDeliveriesParams) ([]*adminv1.NotificationDelivery, int64, error) {
	return nil, 0, nil
}

func TestNotificationServiceRejectsDeviceOnlyCaller(t *testing.T) {
	store := newMemChannelStore(nil)
	svc, err := notification.NewService(notification.ServiceConfig{Store: store})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	wsID, devID := uuid.New(), uuid.New()
	devCtx := auth.WithScope(context.Background(), db.Scope{DeviceID: &devID, WorkspaceID: &wsID})
	if _, err := svc.CreateChannel(devCtx, connect.NewRequest(&notificationv1.CreateChannelRequest{
		WorkspaceId: wsID.String(),
		ChannelType: authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK,
		Name:        "dev-hook",
		ConfigJson:  `{"url":"https://example.com/hook"}`,
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("expected CodePermissionDenied for device on CreateChannel, got %v", err)
	}
}

type memVault struct {
	mu      sync.Mutex
	secrets map[uuid.UUID][]byte
}

func newMemVault() *memVault {
	return &memVault{secrets: make(map[uuid.UUID][]byte)}
}

func (v *memVault) EncryptAndStore(_ context.Context, _ db.Scope, input vault.CreateSecretInput) (*vault.SecretMetadata, error) {
	return v.store(input)
}

func (v *memVault) EncryptAndStoreSystem(_ context.Context, input vault.CreateSecretInput) (*vault.SecretMetadata, error) {
	return v.store(input)
}

func (v *memVault) store(input vault.CreateSecretInput) (*vault.SecretMetadata, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	id := uuid.New()
	cp := make([]byte, len(input.Plaintext))
	copy(cp, input.Plaintext)
	v.secrets[id] = cp
	return &vault.SecretMetadata{
		ID:          id,
		WorkspaceID: input.WorkspaceID,
		Name:        input.Name,
		SecretType:  input.SecretType,
	}, nil
}

func (v *memVault) DecryptSecretSystem(_ context.Context, secretID uuid.UUID) (*vault.DecryptedSecret, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	pt, ok := v.secrets[secretID]
	if !ok {
		return nil, vault.ErrSecretNotFound
	}
	cp := make([]byte, len(pt))
	copy(cp, pt)
	return &vault.DecryptedSecret{
		Metadata:  vault.SecretMetadata{ID: secretID},
		Plaintext: cp,
	}, nil
}

type mockEmailTransport struct {
	mu   sync.Mutex
	addr string
	from string
	to   []string
	msg  []byte
}

func (m *mockEmailTransport) SendMail(_ context.Context, addr string, _ smtp.Auth, from string, to []string, msg []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.addr = addr
	m.from = from
	m.to = append([]string(nil), to...)
	m.msg = append([]byte(nil), msg...)
	return nil
}

func TestNotificationChannelPayloadsRedactionAndDeepLinks(t *testing.T) {
	wsID := uuid.New()
	taskID := uuid.New()
	sessID := uuid.New()
	appID := uuid.New()
	deepLink := notification.BuildApprovalDeepLink(wsID, &taskID, sessID, appID)

	rawPayload := notification.NotificationPayload{
		EventType:   "approval.required",
		WorkspaceID: wsID.String(),
		TaskID:      taskID.String(),
		SessionID:   sessID.String(),
		ApprovalID:  appID.String(),
		Title:       "Approval Needed sk-ant-api03-abcdefghijklmnop123456",
		Summary:     "bash tool wants to run with AKIAIOSFODNN7EXAMPLE and ghp_0123456789abcdef0123456789",
		DeepLink:    deepLink,
		Timestamp:   time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC),
	}

	assertNoSecrets := func(t *testing.T, body string) {
		t.Helper()
		for _, secret := range []string{"sk-ant-api03", "AKIAIOSFODNN7EXAMPLE", "ghp_0123456789"} {
			if strings.Contains(body, secret) {
				t.Fatalf("secret %q leaked in notification payload: %s", secret, body)
			}
		}
		if !strings.Contains(body, "[REDACTED]") {
			t.Fatalf("expected [REDACTED] in payload: %s", body)
		}
		if !strings.Contains(body, deepLink) {
			t.Fatalf("expected deep link %q in payload: %s", deepLink, body)
		}
	}

	// 1. Webhook
	t.Run("webhook_hmac_sha256", func(t *testing.T) {
		var gotHeaders http.Header
		var gotBody []byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotHeaders = r.Header.Clone()
			gotBody, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		n := notification.NewNotifier(notification.NotifierConfig{
			HTTPClient: srv.Client(),
			Now:        func() time.Time { return time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC) },
		})
		secret := []byte("whsec_super_secret")
		ch := notification.ChannelRecord{
			ID:          uuid.New(),
			ChannelType: authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK,
			ConfigJSON:  json.RawMessage(fmt.Sprintf(`{"url":%q}`, srv.URL)),
		}
		if err := n.SendToChannel(context.Background(), ch, secret, rawPayload); err != nil {
			t.Fatalf("Webhook SendToChannel: %v", err)
		}
		assertNoSecrets(t, string(gotBody))
		if !notification.VerifyWebhookSignature(secret, gotHeaders.Get(notification.HeaderWebhookTimestamp), gotBody, gotHeaders.Get(notification.HeaderWebhookSignature256)) {
			t.Fatalf("invalid webhook HMAC signature: %q", gotHeaders.Get(notification.HeaderWebhookSignature256))
		}
	})

	// 2. Web Push (VAPID JWT + RFC 8291 aes128gcm)
	t.Run("webpush_vapid_and_aes128gcm", func(t *testing.T) {
		vapidPriv, err := ecdh.P256().GenerateKey(rand.Reader)
		if err != nil {
			t.Fatalf("gen vapid key: %v", err)
		}
		uaPriv, err := ecdh.P256().GenerateKey(rand.Reader)
		if err != nil {
			t.Fatalf("gen ua key: %v", err)
		}
		authSecret := make([]byte, 16)
		if _, err := io.ReadFull(rand.Reader, authSecret); err != nil {
			t.Fatalf("rand auth: %v", err)
		}

		var gotAuthHeader, gotEncoding string
		var gotBody []byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAuthHeader = r.Header.Get("Authorization")
			gotEncoding = r.Header.Get("Content-Encoding")
			gotBody, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusCreated)
		}))
		defer srv.Close()

		n := notification.NewNotifier(notification.NotifierConfig{HTTPClient: srv.Client()})
		cfgJSON, _ := json.Marshal(map[string]any{
			"endpoint":         srv.URL + "/push/sub1",
			"subject":          "mailto:ops@agent-mesh.local",
			"vapid_public_key": base64.RawURLEncoding.EncodeToString(vapidPriv.PublicKey().Bytes()),
			"keys": map[string]string{
				"p256dh": base64.RawURLEncoding.EncodeToString(uaPriv.PublicKey().Bytes()),
				"auth":   base64.RawURLEncoding.EncodeToString(authSecret),
			},
		})
		ch := notification.ChannelRecord{
			ID:          uuid.New(),
			ChannelType: authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEB_PUSH,
			ConfigJSON:  cfgJSON,
		}
		if err := n.SendToChannel(context.Background(), ch, vapidPriv.Bytes(), rawPayload); err != nil {
			t.Fatalf("WebPush SendToChannel: %v", err)
		}

		if gotEncoding != "aes128gcm" {
			t.Fatalf("Content-Encoding = %q, want aes128gcm", gotEncoding)
		}
		if !strings.HasPrefix(gotAuthHeader, "vapid t=") {
			t.Fatalf("unexpected VAPID Authorization header: %q", gotAuthHeader)
		}

		// Verify VAPID JWT ES256 signature with VAPID public key.
		parts := strings.Split(strings.TrimPrefix(gotAuthHeader, "vapid t="), ",")
		jwtStr := strings.TrimSpace(parts[0])
		jwtSegs := strings.Split(jwtStr, ".")
		if len(jwtSegs) != 3 {
			t.Fatalf("invalid JWT format")
		}
		sigBytes, err := base64.RawURLEncoding.DecodeString(jwtSegs[2])
		if err != nil || len(sigBytes) != 64 {
			t.Fatalf("invalid ES256 signature bytes")
		}
		vapidPubBytes := vapidPriv.PublicKey().Bytes()
		ecdsaPub := &ecdsa.PublicKey{
			Curve: elliptic.P256(),
			X:     new(big.Int).SetBytes(vapidPubBytes[1:33]),
			Y:     new(big.Int).SetBytes(vapidPubBytes[33:65]),
		}
		digest := sha256.Sum256([]byte(jwtSegs[0] + "." + jwtSegs[1]))
		if !ecdsa.Verify(ecdsaPub, digest[:], new(big.Int).SetBytes(sigBytes[:32]), new(big.Int).SetBytes(sigBytes[32:])) {
			t.Fatalf("VAPID ES256 signature verification failed")
		}

		// Decrypt RFC 8291 aes128gcm body using uaPriv + authSecret and verify redacted payload + deep link!
		decrypted := decryptRFC8291ForTest(t, gotBody, uaPriv, authSecret)
		assertNoSecrets(t, string(decrypted))
	})

	// 2b. Web Push with the Hub-managed VAPID key (no per-channel secret).
	t.Run("webpush_hub_managed_vapid", func(t *testing.T) {
		hubVAPID, err := notification.GenerateVAPIDKeyPair()
		if err != nil {
			t.Fatalf("GenerateVAPIDKeyPair: %v", err)
		}
		uaPriv, err := ecdh.P256().GenerateKey(rand.Reader)
		if err != nil {
			t.Fatalf("gen ua key: %v", err)
		}
		authSecret := make([]byte, 16)
		if _, err := io.ReadFull(rand.Reader, authSecret); err != nil {
			t.Fatalf("rand auth: %v", err)
		}

		var gotAuthHeader string
		var gotBody []byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAuthHeader = r.Header.Get("Authorization")
			gotBody, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusCreated)
		}))
		defer srv.Close()

		n := notification.NewNotifier(notification.NotifierConfig{
			HTTPClient:   srv.Client(),
			WebPushVAPID: hubVAPID,
		})
		cfgJSON, _ := json.Marshal(map[string]any{
			"endpoint": srv.URL + "/push/hub-key",
			"subject":  "mailto:ops@agent-mesh.local",
			"keys": map[string]string{
				"p256dh": base64.RawURLEncoding.EncodeToString(uaPriv.PublicKey().Bytes()),
				"auth":   base64.RawURLEncoding.EncodeToString(authSecret),
			},
		})
		ch := notification.ChannelRecord{
			ID:          uuid.New(),
			ChannelType: authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEB_PUSH,
			ConfigJSON:  cfgJSON,
		}
		// Empty secret: the Hub key must be used instead of failing.
		if err := n.SendToChannel(context.Background(), ch, nil, rawPayload); err != nil {
			t.Fatalf("Hub-managed WebPush SendToChannel: %v", err)
		}
		if !strings.Contains(gotAuthHeader, "k="+hubVAPID.PublicKey()) {
			t.Fatalf("Authorization must advertise the Hub VAPID key: %q", gotAuthHeader)
		}
		decrypted := decryptRFC8291ForTest(t, gotBody, uaPriv, authSecret)
		assertNoSecrets(t, string(decrypted))
	})

	// 3. ntfy
	t.Run("ntfy", func(t *testing.T) {
		var gotHeaders http.Header
		var gotBody []byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotHeaders = r.Header.Clone()
			gotBody, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		n := notification.NewNotifier(notification.NotifierConfig{HTTPClient: srv.Client()})
		ch := notification.ChannelRecord{
			ID:          uuid.New(),
			ChannelType: authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_NTFY,
			ConfigJSON:  json.RawMessage(fmt.Sprintf(`{"server_url":%q,"topic":"approvals"}`, srv.URL)),
		}
		if err := n.SendToChannel(context.Background(), ch, []byte("ntfy-token"), rawPayload); err != nil {
			t.Fatalf("ntfy SendToChannel: %v", err)
		}
		if gotHeaders.Get("Click") != deepLink {
			t.Fatalf("ntfy Click header = %q, want %q", gotHeaders.Get("Click"), deepLink)
		}
		if gotHeaders.Get("Authorization") != "Bearer ntfy-token" {
			t.Fatalf("unexpected Authorization header %q", gotHeaders.Get("Authorization"))
		}
		assertNoSecrets(t, gotHeaders.Get("Title")+"\n"+string(gotBody))
	})

	// 4. Bark
	t.Run("bark", func(t *testing.T) {
		var gotBody []byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotBody, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		n := notification.NewNotifier(notification.NotifierConfig{HTTPClient: srv.Client()})
		ch := notification.ChannelRecord{
			ID:          uuid.New(),
			ChannelType: authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_BARK,
			ConfigJSON:  json.RawMessage(fmt.Sprintf(`{"server_url":%q}`, srv.URL)),
		}
		if err := n.SendToChannel(context.Background(), ch, []byte("bark-device-key"), rawPayload); err != nil {
			t.Fatalf("Bark SendToChannel: %v", err)
		}
		assertNoSecrets(t, string(gotBody))
		if !strings.Contains(string(gotBody), `"device_key":"bark-device-key"`) {
			t.Fatalf("missing device_key in bark payload: %s", gotBody)
		}
	})

	// 5-8. IM Adapters (Telegram, Slack, Feishu, WeCom)
	for _, ct := range []authv1.NotificationChannelType{
		authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_TELEGRAM,
		authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_SLACK,
		authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_FEISHU,
		authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WECOM,
	} {
		t.Run(ct.String(), func(t *testing.T) {
			var gotBody []byte
			var gotPath string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				gotBody, _ = io.ReadAll(r.Body)
				w.WriteHeader(http.StatusOK)
			}))
			defer srv.Close()

			var cfgJSON string
			var secret []byte
			switch ct {
			case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_TELEGRAM:
				cfgJSON = fmt.Sprintf(`{"chat_id":"-100123","api_base_url":%q}`, srv.URL)
				secret = []byte("123456:ABC-bot-token")
			case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_SLACK:
				cfgJSON = fmt.Sprintf(`{"webhook_url":%q,"channel":"#approvals"}`, srv.URL+"/services/T/B/X")
			case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_FEISHU:
				cfgJSON = fmt.Sprintf(`{"webhook_url":%q}`, srv.URL+"/open-apis/bot/v2/hook/abc")
				secret = []byte("feishu-sign-secret")
			case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WECOM:
				cfgJSON = fmt.Sprintf(`{"webhook_url":%q}`, srv.URL+"/cgi-bin/webhook/send?key=xyz")
			}

			n := notification.NewNotifier(notification.NotifierConfig{HTTPClient: srv.Client()})
			ch := notification.ChannelRecord{
				ID:          uuid.New(),
				ChannelType: ct,
				ConfigJSON:  json.RawMessage(cfgJSON),
			}
			if err := n.SendToChannel(context.Background(), ch, secret, rawPayload); err != nil {
				t.Fatalf("%s SendToChannel: %v", ct, err)
			}
			assertNoSecrets(t, string(gotBody))
			if ct == authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_TELEGRAM && !strings.Contains(gotPath, "/bot123456:ABC-bot-token/sendMessage") {
				t.Fatalf("unexpected telegram path: %s", gotPath)
			}
			if ct == authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_FEISHU && !strings.Contains(string(gotBody), `"sign"`) {
				t.Fatalf("expected feishu signature field: %s", gotBody)
			}
		})
	}

	// 9. Email
	t.Run("email", func(t *testing.T) {
		em := &mockEmailTransport{}
		n := notification.NewNotifier(notification.NotifierConfig{EmailTransport: em})
		ch := notification.ChannelRecord{
			ID:          uuid.New(),
			ChannelType: authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_EMAIL,
			ConfigJSON:  json.RawMessage(`{"smtp_addr":"smtp.example.com:587","from":"bot@agent-mesh.local","to":["alice@agent-mesh.local"],"username":"bot"}`),
		}
		if err := n.SendToChannel(context.Background(), ch, []byte("smtp-pass"), rawPayload); err != nil {
			t.Fatalf("Email SendToChannel: %v", err)
		}
		assertNoSecrets(t, string(em.msg))
	})
}

func TestNotificationChannelServiceVaultEncryptionAndNoPlaintextReturn(t *testing.T) {
	store := newMemChannelStore(nil)
	mv := newMemVault()
	em := &mockEmailTransport{}
	notifier := notification.NewNotifier(notification.NotifierConfig{EmailTransport: em})

	svc, err := notification.NewService(notification.ServiceConfig{
		Store:    store,
		Vault:    mv,
		Notifier: notifier,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	userID := uuid.New()
	wsID := uuid.New()
	ctx := auth.WithScope(context.Background(), db.Scope{UserID: &userID, WorkspaceID: &wsID})

	createResp, err := svc.CreateChannel(ctx, connect.NewRequest(&notificationv1.CreateChannelRequest{
		WorkspaceId:     wsID.String(),
		ChannelType:     authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_EMAIL,
		Name:            "ops-email",
		ConfigJson:      `{"smtp_addr":"smtp.example.com:587","from":"hub@example.com","to":["ops@example.com"],"username":"hub"}`,
		SecretPlaintext: "super-secret-smtp-password",
		IsEnabled:       true,
	}))
	if err != nil {
		t.Fatalf("CreateChannel: %v", err)
	}
	ch := createResp.Msg.Channel
	if ch.SecretId == "" {
		t.Fatalf("expected non-empty secret_id after Vault encryption")
	}
	if strings.Contains(ch.String(), "super-secret-smtp-password") {
		t.Fatalf("plaintext secret leaked in CreateNotificationChannel response")
	}

	listResp, err := svc.ListChannels(ctx, connect.NewRequest(&notificationv1.ListChannelsRequest{
		WorkspaceId: wsID.String(),
	}))
	if err != nil {
		t.Fatalf("ListChannels: %v", err)
	}
	if len(listResp.Msg.Channels) != 1 || strings.Contains(listResp.Msg.Channels[0].String(), "super-secret-smtp-password") {
		t.Fatalf("unexpected ListNotificationChannels result: %+v", listResp.Msg.Channels)
	}

	testResp, err := svc.TestChannel(ctx, connect.NewRequest(&notificationv1.TestChannelRequest{
		ChannelId: ch.Id,
		Title:     "Test Alert",
		Body:      "Check key sk-ant-api03-abcdefghijklmnop123456",
	}))
	if err != nil {
		t.Fatalf("TestChannel: %v", err)
	}
	if !testResp.Msg.Delivered {
		t.Fatalf("expected Delivered=true, got error=%q", testResp.Msg.ErrorMessage)
	}
	if strings.Contains(string(em.msg), "sk-ant-api03") || !strings.Contains(string(em.msg), "[REDACTED]") {
		t.Fatalf("expected redacted email body, got %s", em.msg)
	}

	delResp, err := svc.DeleteChannel(ctx, connect.NewRequest(&notificationv1.DeleteChannelRequest{
		ChannelId: ch.Id,
	}))
	if err != nil || !delResp.Msg.Deleted {
		t.Fatalf("DeleteChannel: deleted=%v err=%v", delResp.Msg.Deleted, err)
	}
}

func decryptRFC8291ForTest(t *testing.T, body []byte, uaPriv *ecdh.PrivateKey, authSecret []byte) []byte {
	t.Helper()
	if len(body) < 21 {
		t.Fatalf("aes128gcm body too short: %d", len(body))
	}
	salt := body[0:16]
	_ = binary.BigEndian.Uint32(body[16:20])
	idLen := int(body[20])
	if len(body) < 21+idLen {
		t.Fatalf("invalid keyid len %d", idLen)
	}
	asPubBytes := body[21 : 21+idLen]
	ciphertext := body[21+idLen:]

	asPubKey, err := ecdh.P256().NewPublicKey(asPubBytes)
	if err != nil {
		t.Fatalf("parse asPubKey: %v", err)
	}
	shared, err := uaPriv.ECDH(asPubKey)
	if err != nil {
		t.Fatalf("ECDH: %v", err)
	}

	hkdfExtract := func(s, ikm []byte) []byte {
		m := hmac.New(sha256.New, s)
		m.Write(ikm)
		return m.Sum(nil)
	}
	hkdfExpand1 := func(prk, info []byte, n int) []byte {
		m := hmac.New(sha256.New, prk)
		m.Write(info)
		m.Write([]byte{0x01})
		return m.Sum(nil)[:n]
	}

	prkKey := hkdfExtract(authSecret, shared)
	keyInfo := append([]byte("WebPush: info\x00"), uaPriv.PublicKey().Bytes()...)
	keyInfo = append(keyInfo, asPubBytes...)
	ikm := hkdfExpand1(prkKey, keyInfo, 32)

	prk := hkdfExtract(salt, ikm)
	cek := hkdfExpand1(prk, []byte("Content-Encoding: aes128gcm\x00"), 16)
	nonce := hkdfExpand1(prk, []byte("Content-Encoding: nonce\x00"), 12)

	blk, err := aes.NewCipher(cek)
	if err != nil {
		t.Fatalf("aes.NewCipher: %v", err)
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		t.Fatalf("cipher.NewGCM: %v", err)
	}
	plain, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		t.Fatalf("gcm.Open: %v", err)
	}
	return bytes.TrimSuffix(plain, []byte{0x02})
}

func TestSafeHTTPClientBlocksInternalDestinations(t *testing.T) {
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer internal.Close()

	client := notification.NewSafeHTTPClient(2 * time.Second)
	resp, err := client.Get(internal.URL)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("safe HTTP client connected to a loopback destination")
	}
	if !strings.Contains(err.Error(), "not a public address") {
		t.Fatalf("unexpected SSRF rejection error: %v", err)
	}
}

func TestWebhookErrorDoesNotEchoUpstreamBody(t *testing.T) {
	secretBody := strings.Repeat("SECRET-UPSTREAM-BODY-", 4000)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(secretBody))
	}))
	defer upstream.Close()

	n := notification.NewNotifier(notification.NotifierConfig{HTTPClient: upstream.Client()})
	ch := notification.ChannelRecord{
		ID:          uuid.New(),
		ChannelType: authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK,
		ConfigJSON:  json.RawMessage(fmt.Sprintf(`{"url":%q}`, upstream.URL)),
	}
	err := n.SendToChannel(context.Background(), ch, []byte("secret"), notification.NotificationPayload{Title: "t", Summary: "s"})
	if err == nil {
		t.Fatal("expected upstream 500 to fail")
	}
	if strings.Contains(err.Error(), "SECRET-UPSTREAM-BODY") {
		t.Fatalf("error leaked upstream body: %v", err)
	}
	if len(err.Error()) > 200 {
		t.Fatalf("error message unexpectedly large: %d bytes", len(err.Error()))
	}
}
