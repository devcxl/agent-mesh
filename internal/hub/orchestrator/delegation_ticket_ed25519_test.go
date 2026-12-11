package orchestrator

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

func newTicketIssuerTestClaims() DelegationTicketClaims {
	return DelegationTicketClaims{
		RegisteredClaims: jwtRegisteredClaims(uuid.New(), uuid.New()),
		WorkspaceID:      uuid.NewString(),
		DelegationID:     uuid.NewString(),
		ParentSessionID:  uuid.NewString(),
		SourceDeviceID:   uuid.NewString(),
		TargetDeviceID:   uuid.NewString(),
		TargetAgentID:    uuid.NewString(),
		BudgetLimitUSD:   "1.000000",
		CallChain:        []string{uuid.NewString()},
		DelegationDepth:  1,
	}
}

func newEd25519TestKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	return pub, priv
}

func TestEd25519TicketIssueVerify(t *testing.T) {
	pub, priv := newEd25519TestKey(t)
	now := time.Now().UTC()
	issuer, err := NewEd25519TicketIssuer(priv, "kid-ed-1", WithEd25519TicketIssuerClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	if issuer.KeyID() != "kid-ed-1" {
		t.Fatalf("key id = %q", issuer.KeyID())
	}

	claims := newTicketIssuerTestClaims()
	token, exp, err := issuer.Issue(claims, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if !exp.After(now) {
		t.Fatalf("exp %v not after now %v", exp, now)
	}

	parsed, err := jwt.Parse(token, func(tok *jwt.Token) (any, error) {
		if tok.Method.Alg() != jwt.SigningMethodEdDSA.Alg() {
			t.Fatalf("alg = %v, want EdDSA", tok.Method.Alg())
		}
		if kid, _ := tok.Header["kid"].(string); kid != "kid-ed-1" {
			t.Fatalf("kid = %q, want kid-ed-1", kid)
		}
		return pub, nil
	})
	if err != nil || !parsed.Valid {
		t.Fatalf("public-key verify failed: %v", err)
	}

	got, err := issuer.Verify(token)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if got.DelegationID != claims.DelegationID || got.WorkspaceID != claims.WorkspaceID || got.ID != claims.ID {
		t.Fatalf("claims mismatch: %+v", got)
	}

	expiredIssuer, _ := NewEd25519TicketIssuer(priv, "kid-ed-1", WithEd25519TicketIssuerClock(func() time.Time { return now.Add(2 * time.Minute) }))
	if _, err := expiredIssuer.Verify(token); !errors.Is(err, ErrDelegationTicketInvalid) {
		t.Fatalf("expired ticket: got %v, want ErrDelegationTicketInvalid", err)
	}

	// A different signing key must not validate the ticket.
	_, otherPriv := newEd25519TestKey(t)
	otherIssuer, _ := NewEd25519TicketIssuer(otherPriv, "kid-ed-1", WithEd25519TicketIssuerClock(func() time.Time { return now }))
	if _, err := otherIssuer.Verify(token); !errors.Is(err, ErrDelegationTicketInvalid) {
		t.Fatalf("wrong key: got %v, want ErrDelegationTicketInvalid", err)
	}

	// Unknown or missing kid is rejected by the issuer verifier.
	otherKIDIssuer, err := NewEd25519TicketIssuer(priv, "kid-other")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := otherKIDIssuer.Verify(token); !errors.Is(err, ErrDelegationTicketInvalid) {
		t.Fatalf("unknown kid: got %v, want ErrDelegationTicketInvalid", err)
	}
	noKid := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	noKidToken, err := noKid.SignedString(priv)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := issuer.Verify(noKidToken); !errors.Is(err, ErrDelegationTicketInvalid) {
		t.Fatalf("missing kid: got %v, want ErrDelegationTicketInvalid", err)
	}
}

func TestEd25519TicketIssuerDefaultsKeyID(t *testing.T) {
	_, priv := newEd25519TestKey(t)
	issuer, err := NewEd25519TicketIssuer(priv, "  ")
	if err != nil {
		t.Fatal(err)
	}
	if issuer.KeyID() != DefaultDelegationTicketEd25519KeyID {
		t.Fatalf("default kid = %q, want %q", issuer.KeyID(), DefaultDelegationTicketEd25519KeyID)
	}
}

func TestEd25519TicketIssuerRejectsAlgConfusion(t *testing.T) {
	_, priv := newEd25519TestKey(t)
	issuer, err := NewEd25519TicketIssuer(priv, "kid-ed-1")
	if err != nil {
		t.Fatal(err)
	}
	claims := newTicketIssuerTestClaims()

	hs := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	hs.Header["kid"] = "kid-ed-1"
	hsToken, err := hs.SignedString([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := issuer.Verify(hsToken); !errors.Is(err, ErrDelegationTicketInvalid) {
		t.Fatalf("HS256 ticket: got %v, want ErrDelegationTicketInvalid", err)
	}

	none := jwt.NewWithClaims(jwt.SigningMethodNone, claims)
	none.Header["kid"] = "kid-ed-1"
	noneToken, err := none.SignedString(jwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := issuer.Verify(noneToken); !errors.Is(err, ErrDelegationTicketInvalid) {
		t.Fatalf("none ticket: got %v, want ErrDelegationTicketInvalid", err)
	}

	// The HS256 issuer must reject an EdDSA ticket too.
	edToken, _, err := issuer.Issue(claims, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	hmacIssuer, err := NewHMACTicketIssuer([]byte("0123456789abcdef0123456789abcdef"), "a2a-ticket-v1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hmacIssuer.Verify(edToken); !errors.Is(err, ErrDelegationTicketInvalid) {
		t.Fatalf("EdDSA ticket on HMAC issuer: got %v, want ErrDelegationTicketInvalid", err)
	}
}

func TestParseEd25519TicketPrivateKey(t *testing.T) {
	pub, priv := newEd25519TestKey(t)
	seed := priv.Seed()
	b64 := func(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

	for _, tc := range []struct {
		name  string
		input string
	}{
		{name: "32-byte seed", input: b64(seed)},
		{name: "64-byte private key", input: b64(priv)},
		{name: "raw base64 seed", input: base64.RawStdEncoding.EncodeToString(seed)},
		{name: "padded whitespace", input: "  " + b64(priv) + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseEd25519TicketPrivateKey(tc.input)
			if err != nil {
				t.Fatalf("valid key rejected: %v", err)
			}
			if !got.Public().(ed25519.PublicKey).Equal(pub) {
				t.Fatal("parsed key public half mismatch")
			}
		})
	}

	mismatched := append([]byte(nil), priv...)
	copy(mismatched[32:], make([]byte, 32))
	for _, tc := range []struct {
		name  string
		input string
	}{
		{name: "empty", input: ""},
		{name: "not base64", input: "not-a-key"},
		{name: "31 bytes", input: b64(seed[:31])},
		{name: "63 bytes", input: b64(priv[:63])},
		{name: "mismatched public half", input: b64(mismatched)},
	} {
		t.Run("reject/"+strings.ReplaceAll(tc.name, " ", "-"), func(t *testing.T) {
			if _, err := ParseEd25519TicketPrivateKey(tc.input); err == nil {
				t.Fatalf("malformed key %q accepted", tc.name)
			}
		})
	}

	if _, err := NewEd25519TicketIssuer(ed25519.PrivateKey(make([]byte, 32)), "kid"); err == nil {
		t.Fatal("short private key accepted by constructor")
	}
}
