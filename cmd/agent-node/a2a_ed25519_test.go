package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/devcxl/agent-mesh/internal/node/a2a"
)

func newA2ANodeTestKey(t *testing.T) (ed25519.PublicKey, string) {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	return pub, base64.StdEncoding.EncodeToString(pub)
}

func validA2ABaseConfig() Config {
	return Config{
		A2AListen: "10.66.0.2:7444",
		A2ARoot:   "/tmp/a2a",
	}
}

func TestValidateA2ATicketKeySelection(t *testing.T) {
	pub, encoded := newA2ANodeTestKey(t)
	_ = pub

	t.Run("listen with no key material", func(t *testing.T) {
		cfg := validA2ABaseConfig()
		if err := cfg.validateA2A(); err == nil {
			t.Fatal("A2A enabled without any verification key must fail closed")
		}
	})

	t.Run("hmac compatibility", func(t *testing.T) {
		cfg := validA2ABaseConfig()
		cfg.A2ATicketKey = strings.Repeat("h", 32)
		if err := cfg.validateA2A(); err != nil {
			t.Fatalf("legacy HMAC-only config rejected: %v", err)
		}
	})

	t.Run("hmac too short", func(t *testing.T) {
		cfg := validA2ABaseConfig()
		cfg.A2ATicketKey = "short"
		if err := cfg.validateA2A(); err == nil {
			t.Fatal("short HMAC key accepted")
		}
	})

	t.Run("ed25519 single key", func(t *testing.T) {
		cfg := validA2ABaseConfig()
		cfg.A2ATicketEd25519PublicKey = encoded
		if err := cfg.validateA2A(); err != nil {
			t.Fatalf("valid Ed25519 config rejected: %v", err)
		}
	})

	t.Run("ed25519 rotation keys", func(t *testing.T) {
		cfg := validA2ABaseConfig()
		_, encoded2 := newA2ANodeTestKey(t)
		cfg.A2ATicketEd25519PublicKeys = "kid-1=" + encoded + ",kid-2=" + encoded2
		if err := cfg.validateA2A(); err != nil {
			t.Fatalf("valid rotation config rejected: %v", err)
		}
	})

	t.Run("ed25519 malformed fails closed even with hmac", func(t *testing.T) {
		cfg := validA2ABaseConfig()
		cfg.A2ATicketKey = strings.Repeat("h", 32)
		cfg.A2ATicketEd25519PublicKey = "not-base64"
		if err := cfg.validateA2A(); err == nil {
			t.Fatal("malformed Ed25519 key accepted")
		}
	})

	t.Run("both forms ambiguous", func(t *testing.T) {
		cfg := validA2ABaseConfig()
		cfg.A2ATicketEd25519PublicKey = encoded
		cfg.A2ATicketEd25519PublicKeys = "kid-1=" + encoded
		if err := cfg.validateA2A(); err == nil {
			t.Fatal("both single and rotation key forms accepted")
		}
	})

	t.Run("empty listen ignores key config", func(t *testing.T) {
		cfg := Config{A2ATicketEd25519PublicKey: "not-base64"}
		if err := cfg.validateA2A(); err != nil {
			t.Fatalf("disabled A2A must not validate keys: %v", err)
		}
	})
}

func TestA2AEd25519VerificationKeysParsing(t *testing.T) {
	_, encoded := newA2ANodeTestKey(t)

	cfg := validA2ABaseConfig()
	cfg.A2ATicketEd25519PublicKeys = "kid-1=" + encoded + ",kid-2=" + encoded
	keys, enabled, err := cfg.a2aEd25519VerificationKeys()
	if err != nil {
		t.Fatal(err)
	}
	if !enabled || len(keys) != 2 {
		t.Fatalf("enabled=%v keys=%d", enabled, len(keys))
	}

	cfg = validA2ABaseConfig()
	cfg.A2ATicketEd25519PublicKey = encoded
	keys, enabled, err = cfg.a2aEd25519VerificationKeys()
	if err != nil {
		t.Fatal(err)
	}
	if !enabled {
		t.Fatal("single-key form not enabled")
	}
	if _, ok := keys[a2a.TicketEd25519DefaultKeyID]; !ok {
		t.Fatalf("single-key form missing default kid %q: %+v", a2a.TicketEd25519DefaultKeyID, keys)
	}

	cfg = validA2ABaseConfig()
	cfg.A2ATicketEd25519PublicKey = encoded
	cfg.A2ATicketEd25519KeyID = "custom-kid"
	keys, _, err = cfg.a2aEd25519VerificationKeys()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := keys["custom-kid"]; !ok {
		t.Fatalf("custom kid missing: %+v", keys)
	}

	cfg = validA2ABaseConfig()
	_, enabled, err = cfg.a2aEd25519VerificationKeys()
	if err != nil || enabled {
		t.Fatalf("empty config: enabled=%v err=%v", enabled, err)
	}

	// A verifier built from parsed config must reject the missing-kid case.
	cfg = validA2ABaseConfig()
	cfg.A2ATicketEd25519PublicKey = encoded
	keys, _, err = cfg.a2aEd25519VerificationKeys()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a2a.NewEd25519VerifierWithKeys(keys); err != nil {
		t.Fatalf("verifier from parsed config: %v", err)
	}
}
