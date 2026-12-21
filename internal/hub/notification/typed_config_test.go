package notification

import (
	"testing"

	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
)

func TestChannelConfigTypedRoundTripAndMismatchRejected(t *testing.T) {
	cfg := &authv1.NotificationChannelConfig{
		Config: &authv1.NotificationChannelConfig_Webhook{
			Webhook: &authv1.WebhookChannelConfig{Url: "https://hooks.example.invalid/abc"},
		},
	}
	raw, err := ChannelConfigToJSON(authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK, cfg, "{}")
	if err != nil {
		t.Fatalf("ChannelConfigToJSON: %v", err)
	}
	roundTrip := ChannelConfigFromJSON(authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK, []byte(raw))
	wh := roundTrip.GetWebhook()
	if wh == nil || wh.GetUrl() != "https://hooks.example.invalid/abc" {
		t.Fatalf("unexpected round-trip webhook config: %+v", roundTrip)
	}

	if _, err := ChannelConfigToJSON(authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_SLACK, cfg, "{}"); err == nil {
		t.Fatal("expected error when channel_type does not match oneof variant")
	}
}
