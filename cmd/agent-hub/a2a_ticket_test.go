package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/hub/orchestrator"
)

func a2aTicketTestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newA2AEd25519TestKey(t *testing.T) (string, ed25519.PublicKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	return base64.StdEncoding.EncodeToString(priv), pub
}

func TestNewA2ATicketIssuerSelection(t *testing.T) {
	edKey, _ := newA2AEd25519TestKey(t)
	logger := a2aTicketTestLogger()

	t.Run("disabled", func(t *testing.T) {
		issuer, err := newA2ATicketIssuer(Config{}, logger)
		if err != nil {
			t.Fatalf("disabled config returned error: %v", err)
		}
		if issuer != nil {
			t.Fatalf("disabled config returned issuer %T", issuer)
		}
	})

	t.Run("hmac fallback", func(t *testing.T) {
		issuer, err := newA2ATicketIssuer(Config{A2ATicketKey: strings.Repeat("h", 32)}, logger)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := issuer.(*orchestrator.HMACTicketIssuer); !ok {
			t.Fatalf("issuer = %T, want *HMACTicketIssuer", issuer)
		}
	})

	t.Run("ed25519 preferred", func(t *testing.T) {
		issuer, err := newA2ATicketIssuer(Config{A2ATicketEd25519PrivateKey: edKey}, logger)
		if err != nil {
			t.Fatal(err)
		}
		edIssuer, ok := issuer.(*orchestrator.Ed25519TicketIssuer)
		if !ok {
			t.Fatalf("issuer = %T, want *Ed25519TicketIssuer", issuer)
		}
		if edIssuer.KeyID() != orchestrator.DefaultDelegationTicketEd25519KeyID {
			t.Fatalf("default kid = %q", edIssuer.KeyID())
		}
	})

	t.Run("ed25519 wins over hmac", func(t *testing.T) {
		issuer, err := newA2ATicketIssuer(Config{
			A2ATicketKey:               strings.Repeat("h", 32),
			A2ATicketEd25519PrivateKey: edKey,
		}, logger)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := issuer.(*orchestrator.Ed25519TicketIssuer); !ok {
			t.Fatalf("issuer = %T, want *Ed25519TicketIssuer", issuer)
		}
	})

	t.Run("custom kid", func(t *testing.T) {
		issuer, err := newA2ATicketIssuer(Config{
			A2ATicketEd25519PrivateKey: edKey,
			A2ATicketEd25519KeyID:      "kid-2026-12",
		}, logger)
		if err != nil {
			t.Fatal(err)
		}
		if issuer.KeyID() != "kid-2026-12" {
			t.Fatalf("kid = %q", issuer.KeyID())
		}
	})

	t.Run("malformed ed25519 fails closed even with hmac", func(t *testing.T) {
		if _, err := newA2ATicketIssuer(Config{
			A2ATicketKey:               strings.Repeat("h", 32),
			A2ATicketEd25519PrivateKey: "not-base64",
		}, logger); err == nil {
			t.Fatal("malformed Ed25519 key accepted")
		}
	})
}

func TestA2AEd25519IssuerTokenHeaderAndSignature(t *testing.T) {
	edKey, edPub := newA2AEd25519TestKey(t)
	issuer, err := newA2ATicketIssuer(Config{A2ATicketEd25519PrivateKey: edKey}, a2aTicketTestLogger())
	if err != nil {
		t.Fatal(err)
	}
	delegationID := uuid.NewString()
	claims := orchestrator.DelegationTicketClaims{
		RegisteredClaims: jwt.RegisteredClaims{ID: uuid.NewString()},
		WorkspaceID:      uuid.NewString(),
		DelegationID:     delegationID,
		TargetDeviceID:   uuid.NewString(),
	}
	token, _, err := issuer.Issue(claims, time.Minute)
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	parsed, err := jwt.Parse(token, func(tok *jwt.Token) (any, error) {
		if tok.Method.Alg() != jwt.SigningMethodEdDSA.Alg() {
			t.Fatalf("alg = %v, want EdDSA", tok.Method.Alg())
		}
		if kid, _ := tok.Header["kid"].(string); kid != orchestrator.DefaultDelegationTicketEd25519KeyID {
			t.Fatalf("kid = %q", kid)
		}
		return edPub, nil
	})
	if err != nil || !parsed.Valid {
		t.Fatalf("public-key verify failed: %v", err)
	}
	if _, err := issuer.Verify(token); err != nil {
		t.Fatalf("issuer verify: %v", err)
	}
}
