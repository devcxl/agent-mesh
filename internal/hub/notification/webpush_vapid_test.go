package notification_test

import (
	"encoding/base64"
	"testing"

	"github.com/devcxl/agent-mesh/internal/hub/notification"
)

func TestParseVAPIDKeyPair(t *testing.T) {
	pair, err := notification.GenerateVAPIDKeyPair()
	if err != nil {
		t.Fatalf("GenerateVAPIDKeyPair: %v", err)
	}
	raw := make([]byte, 32)
	pair.Private.D.FillBytes(raw)
	private := base64.RawURLEncoding.EncodeToString(raw)

	parsed, err := notification.ParseVAPIDKeyPair(pair.PublicKey(), private)
	if err != nil {
		t.Fatalf("ParseVAPIDKeyPair: %v", err)
	}
	if parsed.PublicKey() != pair.PublicKey() {
		t.Fatalf("public key mismatch: %q vs %q", parsed.PublicKey(), pair.PublicKey())
	}

	other, err := notification.GenerateVAPIDKeyPair()
	if err != nil {
		t.Fatalf("GenerateVAPIDKeyPair: %v", err)
	}
	if _, err := notification.ParseVAPIDKeyPair(other.PublicKey(), private); err == nil {
		t.Fatal("expected a mismatch error for a foreign public key")
	}
	if _, err := notification.ParseVAPIDKeyPair("", "not-base64!!!"); err == nil {
		t.Fatal("expected an error for an invalid private key")
	}
	if _, err := notification.ParseVAPIDKeyPair("", ""); err == nil {
		t.Fatal("expected an error for a missing private key")
	}
}
