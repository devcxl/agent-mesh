package notification

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/devcxl/agent-mesh/internal/db"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/types/known/timestamppb"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	"github.com/devcxl/agent-mesh/internal/hub/connectx"
	"github.com/devcxl/agent-mesh/internal/hub/vault"
)

// ============================================================================
// Mapping and validation helpers
// ============================================================================

func (r ChannelRecord) toProto() *authv1.NotificationChannel {
	return &authv1.NotificationChannel{
		Id:          r.ID.String(),
		UserId:      r.UserID.String(),
		WorkspaceId: connectx.UUIDPtrString(r.WorkspaceID),
		DeviceId:    connectx.UUIDPtrString(r.DeviceID),
		ChannelType: r.ChannelType,
		Name:        r.Name,
		ConfigJson:  string(r.ConfigJSON),
		Config:      ChannelConfigFromJSON(r.ChannelType, r.ConfigJSON),
		SecretId:    connectx.UUIDPtrString(r.SecretID),
		IsEnabled:   r.IsEnabled,
		CreatedAt:   timestamppb.New(r.CreatedAt.UTC()),
		UpdatedAt:   timestamppb.New(r.UpdatedAt.UTC()),
	}
}

// ChannelConfigToJSON converts a typed NotificationChannelConfig into canonical JSON,
// falling back to fallbackJSON when cfg is nil.
func ChannelConfigToJSON(ct authv1.NotificationChannelType, cfg *authv1.NotificationChannelConfig, fallbackJSON string) (string, error) {
	if cfg == nil || cfg.Config == nil {
		return fallbackJSON, nil
	}
	m := make(map[string]any)
	switch v := cfg.Config.(type) {
	case *authv1.NotificationChannelConfig_Webhook:
		if ct != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_UNSPECIFIED && ct != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK {
			return "", errors.New("config.webhook does not match channel_type")
		}
		m["url"] = strings.TrimSpace(v.Webhook.GetUrl())
	case *authv1.NotificationChannelConfig_WebPush:
		if ct != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_UNSPECIFIED && ct != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEB_PUSH {
			return "", errors.New("config.web_push does not match channel_type")
		}
		m["endpoint"] = strings.TrimSpace(v.WebPush.GetEndpoint())
		if k := v.WebPush.GetKeys(); k != nil {
			m["keys"] = map[string]string{
				"p256dh": strings.TrimSpace(k.GetP256Dh()),
				"auth":   strings.TrimSpace(k.GetAuth()),
			}
		}
	case *authv1.NotificationChannelConfig_Ntfy:
		if ct != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_UNSPECIFIED && ct != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_NTFY {
			return "", errors.New("config.ntfy does not match channel_type")
		}
		setIfNonEmpty(m, "server_url", v.Ntfy.GetServerUrl())
		setIfNonEmpty(m, "topic", v.Ntfy.GetTopic())
		setIfNonEmpty(m, "url", v.Ntfy.GetUrl())
		setIfNonEmpty(m, "priority", v.Ntfy.GetPriority())
	case *authv1.NotificationChannelConfig_Bark:
		if ct != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_UNSPECIFIED && ct != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_BARK {
			return "", errors.New("config.bark does not match channel_type")
		}
		setIfNonEmpty(m, "server_url", v.Bark.GetServerUrl())
		setIfNonEmpty(m, "sound", v.Bark.GetSound())
		setIfNonEmpty(m, "group", v.Bark.GetGroup())
	case *authv1.NotificationChannelConfig_Telegram:
		if ct != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_UNSPECIFIED && ct != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_TELEGRAM {
			return "", errors.New("config.telegram does not match channel_type")
		}
		setIfNonEmpty(m, "chat_id", v.Telegram.GetChatId())
		setIfNonEmpty(m, "api_base_url", v.Telegram.GetApiBaseUrl())
	case *authv1.NotificationChannelConfig_Slack:
		if ct != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_UNSPECIFIED && ct != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_SLACK {
			return "", errors.New("config.slack does not match channel_type")
		}
		setIfNonEmpty(m, "webhook_url", v.Slack.GetWebhookUrl())
		setIfNonEmpty(m, "channel", v.Slack.GetChannel())
	case *authv1.NotificationChannelConfig_Feishu:
		if ct != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_UNSPECIFIED && ct != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_FEISHU {
			return "", errors.New("config.feishu does not match channel_type")
		}
		setIfNonEmpty(m, "webhook_url", v.Feishu.GetWebhookUrl())
	case *authv1.NotificationChannelConfig_Wecom:
		if ct != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_UNSPECIFIED && ct != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WECOM {
			return "", errors.New("config.wecom does not match channel_type")
		}
		setIfNonEmpty(m, "webhook_url", v.Wecom.GetWebhookUrl())
	case *authv1.NotificationChannelConfig_Email:
		if ct != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_UNSPECIFIED && ct != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_EMAIL {
			return "", errors.New("config.email does not match channel_type")
		}
		setIfNonEmpty(m, "smtp_addr", v.Email.GetSmtpAddr())
		setIfNonEmpty(m, "from", v.Email.GetFrom())
		if len(v.Email.GetTo()) > 0 {
			m["to"] = v.Email.GetTo()
		}
		setIfNonEmpty(m, "username", v.Email.GetUsername())
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "", fmt.Errorf("encode config: %w", err)
	}
	return string(b), nil
}

// ChannelConfigFromJSON parses raw channel config JSON into its typed oneof representation.
func ChannelConfigFromJSON(ct authv1.NotificationChannelType, raw []byte) *authv1.NotificationChannelConfig {
	if len(raw) == 0 {
		return nil
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil || len(obj) == 0 {
		return nil
	}
	str := func(k string) string {
		s, _ := obj[k].(string)
		return s
	}
	switch ct {
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK:
		return &authv1.NotificationChannelConfig{Config: &authv1.NotificationChannelConfig_Webhook{
			Webhook: &authv1.WebhookChannelConfig{Url: str("url")},
		}}
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEB_PUSH:
		var keys *authv1.WebPushKeys
		if km, ok := obj["keys"].(map[string]any); ok {
			p256dh, _ := km["p256dh"].(string)
			auth, _ := km["auth"].(string)
			keys = &authv1.WebPushKeys{P256Dh: p256dh, Auth: auth}
		}
		return &authv1.NotificationChannelConfig{Config: &authv1.NotificationChannelConfig_WebPush{
			WebPush: &authv1.WebPushChannelConfig{Endpoint: str("endpoint"), Keys: keys},
		}}
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_NTFY:
		return &authv1.NotificationChannelConfig{Config: &authv1.NotificationChannelConfig_Ntfy{
			Ntfy: &authv1.NtfyChannelConfig{ServerUrl: str("server_url"), Topic: str("topic"), Url: str("url"), Priority: str("priority")},
		}}
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_BARK:
		return &authv1.NotificationChannelConfig{Config: &authv1.NotificationChannelConfig_Bark{
			Bark: &authv1.BarkChannelConfig{ServerUrl: str("server_url"), Sound: str("sound"), Group: str("group")},
		}}
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_TELEGRAM:
		return &authv1.NotificationChannelConfig{Config: &authv1.NotificationChannelConfig_Telegram{
			Telegram: &authv1.TelegramChannelConfig{ChatId: str("chat_id"), ApiBaseUrl: str("api_base_url")},
		}}
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_SLACK:
		return &authv1.NotificationChannelConfig{Config: &authv1.NotificationChannelConfig_Slack{
			Slack: &authv1.SlackChannelConfig{WebhookUrl: str("webhook_url"), Channel: str("channel")},
		}}
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_FEISHU:
		return &authv1.NotificationChannelConfig{Config: &authv1.NotificationChannelConfig_Feishu{
			Feishu: &authv1.FeishuChannelConfig{WebhookUrl: str("webhook_url")},
		}}
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WECOM:
		return &authv1.NotificationChannelConfig{Config: &authv1.NotificationChannelConfig_Wecom{
			Wecom: &authv1.WeComChannelConfig{WebhookUrl: str("webhook_url")},
		}}
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_EMAIL:
		var ec emailConfig
		if err := json.Unmarshal(raw, &ec); err != nil {
			return nil
		}
		return &authv1.NotificationChannelConfig{Config: &authv1.NotificationChannelConfig_Email{
			Email: &authv1.EmailChannelConfig{SmtpAddr: ec.SMTPAddr, From: ec.From, To: ec.To, Username: ec.Username},
		}}
	default:
		return nil
	}
}

func setIfNonEmpty(m map[string]any, key, value string) {
	if trimmed := strings.TrimSpace(value); trimmed != "" {
		m[key] = trimmed
	}
}

func protoToChannelRecord(pb *authv1.NotificationChannel) ChannelRecord {
	if pb == nil {
		return ChannelRecord{}
	}
	rec := ChannelRecord{
		ChannelType: pb.GetChannelType(),
		Name:        pb.GetName(),
		ConfigJSON:  json.RawMessage(pb.GetConfigJson()),
		IsEnabled:   pb.GetIsEnabled(),
	}
	if id, err := uuid.Parse(pb.GetId()); err == nil {
		rec.ID = id
	}
	if uid, err := uuid.Parse(pb.GetUserId()); err == nil {
		rec.UserID = uid
	}
	if wid, err := uuid.Parse(pb.GetWorkspaceId()); err == nil && wid != uuid.Nil {
		rec.WorkspaceID = &wid
	}
	if did, err := uuid.Parse(pb.GetDeviceId()); err == nil && did != uuid.Nil {
		rec.DeviceID = &did
	}
	if sid, err := uuid.Parse(pb.GetSecretId()); err == nil && sid != uuid.Nil {
		rec.SecretID = &sid
	}
	if pb.GetCreatedAt() != nil {
		rec.CreatedAt = pb.GetCreatedAt().AsTime()
	}
	if pb.GetUpdatedAt() != nil {
		rec.UpdatedAt = pb.GetUpdatedAt().AsTime()
	}
	return rec
}

func channelTypeToDB(ct authv1.NotificationChannelType) (string, error) {
	switch ct {
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEB_PUSH:
		return "web_push", nil
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK:
		return "webhook", nil
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_NTFY:
		return "ntfy", nil
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_BARK:
		return "bark", nil
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_TELEGRAM:
		return "telegram", nil
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_SLACK:
		return "slack", nil
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_FEISHU:
		return "feishu", nil
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WECOM:
		return "wecom", nil
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_EMAIL:
		return "email", nil
	default:
		return "", errors.New("unsupported channel_type")
	}
}

func channelTypeFromDB(s string) authv1.NotificationChannelType {
	switch s {
	case "web_push":
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEB_PUSH
	case "webhook":
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK
	case "ntfy":
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_NTFY
	case "bark":
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_BARK
	case "telegram":
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_TELEGRAM
	case "slack":
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_SLACK
	case "feishu":
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_FEISHU
	case "wecom":
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WECOM
	case "email":
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_EMAIL
	default:
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_UNSPECIFIED
	}
}

func validateChannelConfig(ct authv1.NotificationChannelType, obj map[string]any) error {
	for _, urlKey := range []string{"url", "endpoint", "webhook_url", "server_url", "api_base_url"} {
		if raw, ok := obj[urlKey]; ok {
			s, isStr := raw.(string)
			if !isStr {
				return fmt.Errorf("config.%s must be a string", urlKey)
			}
			if strings.TrimSpace(s) != "" {
				if _, err := validateHTTPURL(s); err != nil {
					return fmt.Errorf("config.%s: %w", urlKey, err)
				}
			}
		}
	}
	switch ct {
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK:
		if u, _ := obj["url"].(string); strings.TrimSpace(u) == "" {
			return errors.New("webhook config requires non-empty url")
		}
	case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEB_PUSH:
		if u, _ := obj["endpoint"].(string); strings.TrimSpace(u) == "" {
			return errors.New("web_push config requires non-empty endpoint")
		}
		if raw, ok := obj["keys"]; ok && raw != nil {
			keys, isObj := raw.(map[string]any)
			if !isObj {
				return errors.New("web_push config.keys must be an object")
			}
			p256dh, _ := keys["p256dh"].(string)
			auth, _ := keys["auth"].(string)
			p256dh = strings.TrimSpace(p256dh)
			auth = strings.TrimSpace(auth)
			if p256dh == "" || auth == "" {
				return errors.New("web_push config.keys requires p256dh and auth")
			}
			pub, err := decodeBase64Flexible(p256dh)
			if err != nil || len(pub) != 65 || pub[0] != 0x04 {
				return errors.New("web_push keys.p256dh must be a base64 uncompressed P-256 point")
			}
			secret, err := decodeBase64Flexible(auth)
			if err != nil || len(secret) != 16 {
				return errors.New("web_push keys.auth must be base64 encoding of 16 bytes")
			}
		}
	}
	return nil
}

func deliveryStatusFilter(status adminv1.NotificationDeliveryStatus) (*string, error) {
	switch status {
	case adminv1.NotificationDeliveryStatus_NOTIFICATION_DELIVERY_STATUS_UNSPECIFIED:
		return nil, nil
	case adminv1.NotificationDeliveryStatus_NOTIFICATION_DELIVERY_STATUS_PENDING:
		v := "pending"
		return &v, nil
	case adminv1.NotificationDeliveryStatus_NOTIFICATION_DELIVERY_STATUS_SENDING:
		v := "sending"
		return &v, nil
	case adminv1.NotificationDeliveryStatus_NOTIFICATION_DELIVERY_STATUS_DELIVERED:
		v := "delivered"
		return &v, nil
	case adminv1.NotificationDeliveryStatus_NOTIFICATION_DELIVERY_STATUS_FAILED:
		v := "failed"
		return &v, nil
	case adminv1.NotificationDeliveryStatus_NOTIFICATION_DELIVERY_STATUS_DEAD_LETTER:
		v := "dead_letter"
		return &v, nil
	default:
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("unsupported delivery status %s", status))
	}
}

func deliveryStatusFromDB(status string) adminv1.NotificationDeliveryStatus {
	switch strings.TrimSpace(status) {
	case "pending":
		return adminv1.NotificationDeliveryStatus_NOTIFICATION_DELIVERY_STATUS_PENDING
	case "sending":
		return adminv1.NotificationDeliveryStatus_NOTIFICATION_DELIVERY_STATUS_SENDING
	case "delivered":
		return adminv1.NotificationDeliveryStatus_NOTIFICATION_DELIVERY_STATUS_DELIVERED
	case "failed":
		return adminv1.NotificationDeliveryStatus_NOTIFICATION_DELIVERY_STATUS_FAILED
	case "dead_letter":
		return adminv1.NotificationDeliveryStatus_NOTIFICATION_DELIVERY_STATUS_DEAD_LETTER
	default:
		return adminv1.NotificationDeliveryStatus_NOTIFICATION_DELIVERY_STATUS_UNSPECIFIED
	}
}

func parseDeliveryWindow(startTS, endTS *timestamppb.Timestamp) (from, to *time.Time, err error) {
	if startTS != nil {
		if err := startTS.CheckValid(); err != nil {
			return nil, nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid from: %w", err))
		}
		t := startTS.AsTime()
		from = &t
	}
	if endTS != nil {
		if err := endTS.CheckValid(); err != nil {
			return nil, nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid to: %w", err))
		}
		t := endTS.AsTime()
		to = &t
	}
	if from != nil && to != nil && !to.After(*from) {
		return nil, nil, connect.NewError(connect.CodeInvalidArgument, errors.New("to must be after from"))
	}
	return from, to, nil
}

func normalizePagination(limit, offset int32) (int32, int32, error) {
	if limit < 0 {
		return 0, 0, connect.NewError(connect.CodeInvalidArgument, errors.New("limit must be non-negative"))
	}
	if offset < 0 {
		return 0, 0, connect.NewError(connect.CodeInvalidArgument, errors.New("offset must be non-negative"))
	}
	if limit == 0 {
		limit = defaultPageLimit
	}
	if limit > maxPageLimit {
		limit = maxPageLimit
	}
	return limit, offset, nil
}

func mapPGToConnectError(err error) error {
	if err == nil {
		return nil
	}
	if mapped, ok := connectx.CommonError(err); ok {
		return mapped
	}
	if errors.Is(err, db.ErrNilUUID) {
		return connect.NewError(connect.CodeInvalidArgument, err)
	}
	if errors.Is(err, vault.ErrPermissionDenied) {
		return connect.NewError(connect.CodePermissionDenied, err)
	}
	if errors.Is(err, vault.ErrSecretNotFound) {
		return connect.NewError(connect.CodeNotFound, err)
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "25006":
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("write attempted in read-only transaction"))
		}
	}
	if mapped, ok := connectx.MapPGError(err); ok {
		return mapped
	}
	return connect.NewError(connect.CodeInternal, err)
}

func pgUUID(id uuid.UUID) pgtype.UUID {
	return pgtype.UUID{Bytes: id, Valid: true}
}

func uuidPtrToPG(id *uuid.UUID) pgtype.UUID {
	if id == nil || *id == uuid.Nil {
		return pgtype.UUID{}
	}
	return pgtype.UUID{Bytes: *id, Valid: true}
}

func timePtrToPG(t *time.Time) pgtype.Timestamptz {
	if t == nil {
		return pgtype.Timestamptz{}
	}
	return pgtype.Timestamptz{Time: *t, Valid: true}
}

func pgUUIDString(id pgtype.UUID) string {
	if !id.Valid {
		return ""
	}
	return uuid.UUID(id.Bytes).String()
}

func timestampOrNil(ts pgtype.Timestamptz) *timestamppb.Timestamp {
	if !ts.Valid {
		return nil
	}
	return timestamppb.New(ts.Time)
}
