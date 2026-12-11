package a2a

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

func newEd25519KeyPair(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	return pub, priv
}

func signEd25519Ticket(t *testing.T, key ed25519.PrivateKey, kid string, claims TicketClaims) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	if kid != "" {
		tok.Header["kid"] = kid
	}
	signed, err := tok.SignedString(key)
	if err != nil {
		t.Fatalf("sign ed25519 ticket: %v", err)
	}
	return signed
}

func TestEd25519VerifierRoundTripAndRotation(t *testing.T) {
	pub1, priv1 := newEd25519KeyPair(t)
	pub2, priv2 := newEd25519KeyPair(t)
	_, priv3 := newEd25519KeyPair(t)

	v, err := NewEd25519VerifierWithKeys(map[string]ed25519.PublicKey{
		"kid-1": pub1,
		"kid-2": pub2,
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		kid  string
		key  ed25519.PrivateKey
	}{
		{name: "current key", kid: "kid-1", key: priv1},
		{name: "rotation key", kid: "kid-2", key: priv2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claims := baseTicketClaims(uuid.NewString(), uuid.NewString(), time.Now().Add(time.Minute))
			token := signEd25519Ticket(t, tc.key, tc.kid, claims)
			got, err := v.Verify(token)
			if err != nil {
				t.Fatalf("valid ticket rejected: %v", err)
			}
			if got.DelegationID != claims.DelegationID {
				t.Fatalf("claims mismatch: %+v", got)
			}
		})
	}

	claims := baseTicketClaims(uuid.NewString(), uuid.NewString(), time.Now().Add(time.Minute))
	if _, err := v.Verify(signEd25519Ticket(t, priv3, "kid-3", claims)); !errors.Is(err, ErrTicketInvalid) {
		t.Fatalf("unknown kid: got %v, want ErrTicketInvalid", err)
	}
	if _, err := v.Verify(signEd25519Ticket(t, priv1, "", claims)); !errors.Is(err, ErrTicketInvalid) {
		t.Fatalf("missing kid: got %v, want ErrTicketInvalid", err)
	}
	if _, err := v.Verify(signEd25519Ticket(t, priv2, "kid-1", claims)); !errors.Is(err, ErrTicketInvalid) {
		t.Fatalf("signature from wrong key: got %v, want ErrTicketInvalid", err)
	}
	// Tampering after signing must be rejected.
	valid := signEd25519Ticket(t, priv1, "kid-1", claims)
	if _, err := v.Verify(valid + "tampered"); !errors.Is(err, ErrTicketInvalid) {
		t.Fatalf("tampered token: got %v, want ErrTicketInvalid", err)
	}
}

func TestEd25519VerifierClaimValidation(t *testing.T) {
	pub, priv := newEd25519KeyPair(t)
	v, err := NewEd25519Verifier(pub, "kid-1")
	if err != nil {
		t.Fatal(err)
	}

	delegationID, workspaceID := uuid.NewString(), uuid.NewString()
	expired := baseTicketClaims(delegationID, workspaceID, time.Now().Add(-time.Minute))
	if _, err := v.Verify(signEd25519Ticket(t, priv, "kid-1", expired)); !errors.Is(err, ErrTicketExpired) {
		t.Fatalf("expired ticket: got %v, want ErrTicketExpired", err)
	}

	otherAudience := baseTicketClaims(delegationID, workspaceID, time.Now().Add(time.Minute))
	otherAudience.Audience = jwt.ClaimStrings{"other-audience"}
	if _, err := v.Verify(signEd25519Ticket(t, priv, "kid-1", otherAudience)); !errors.Is(err, ErrTicketAudience) {
		t.Fatalf("wrong audience: got %v, want ErrTicketAudience", err)
	}

	otherIssuer := baseTicketClaims(delegationID, workspaceID, time.Now().Add(time.Minute))
	otherIssuer.Issuer = "someone-else"
	if _, err := v.Verify(signEd25519Ticket(t, priv, "kid-1", otherIssuer)); !errors.Is(err, ErrTicketInvalid) {
		t.Fatalf("wrong issuer: got %v, want ErrTicketInvalid", err)
	}

	missingSubject := baseTicketClaims(delegationID, workspaceID, time.Now().Add(time.Minute))
	missingSubject.Subject = ""
	if _, err := v.Verify(signEd25519Ticket(t, priv, "kid-1", missingSubject)); !errors.Is(err, ErrTicketInvalid) {
		t.Fatalf("missing subject: got %v, want ErrTicketInvalid", err)
	}

	wrongSubject := baseTicketClaims(delegationID, workspaceID, time.Now().Add(time.Minute))
	wrongSubject.Subject = uuid.NewString()
	if _, err := v.Verify(signEd25519Ticket(t, priv, "kid-1", wrongSubject)); !errors.Is(err, ErrTicketInvalid) {
		t.Fatalf("wrong subject: got %v, want ErrTicketInvalid", err)
	}

	// UUID-bound claims are still enforced on the Ed25519 path.
	badUUID := baseTicketClaims(delegationID, workspaceID, time.Now().Add(time.Minute))
	badUUID.DelegationID = "not-a-uuid"
	badUUID.Subject = "not-a-uuid"
	if _, err := v.Verify(signEd25519Ticket(t, priv, "kid-1", badUUID)); !errors.Is(err, ErrTicketInvalid) {
		t.Fatalf("non-UUID delegation id: got %v, want ErrTicketInvalid", err)
	}
}

func TestEd25519VerifierRejectsAlgConfusion(t *testing.T) {
	pub, priv := newEd25519KeyPair(t)
	v, err := NewEd25519Verifier(pub, "kid-1")
	if err != nil {
		t.Fatal(err)
	}
	claims := baseTicketClaims(uuid.NewString(), uuid.NewString(), time.Now().Add(time.Minute))

	// HS256 signed with arbitrary bytes must not be accepted by the Ed25519
	// verifier even though the kid matches.
	hs := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	hs.Header["kid"] = "kid-1"
	hsToken, err := hs.SignedString([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.Verify(hsToken); !errors.Is(err, ErrTicketInvalid) {
		t.Fatalf("HS256 ticket: got %v, want ErrTicketInvalid", err)
	}

	none := jwt.NewWithClaims(jwt.SigningMethodNone, claims)
	none.Header["kid"] = "kid-1"
	noneToken, err := none.SignedString(jwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.Verify(noneToken); !errors.Is(err, ErrTicketInvalid) {
		t.Fatalf("none-alg ticket: got %v, want ErrTicketInvalid", err)
	}

	// And the symmetric verifier must reject an EdDSA ticket.
	hmacVerifier, err := NewHMACVerifier([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hmacVerifier.Verify(signEd25519Ticket(t, priv, "kid-1", claims)); !errors.Is(err, ErrTicketInvalid) {
		t.Fatalf("EdDSA ticket on HMAC verifier: got %v, want ErrTicketInvalid", err)
	}
}

func TestParseEd25519PublicKeys(t *testing.T) {
	pub1, _ := newEd25519KeyPair(t)
	pub2, _ := newEd25519KeyPair(t)
	b64 := func(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

	keys, err := ParseEd25519PublicKeys(" kid-1=" + b64(pub1) + " , kid-2=" + b64(pub2) + " ")
	if err != nil {
		t.Fatalf("valid spec rejected: %v", err)
	}
	if len(keys) != 2 || !keys["kid-1"].Equal(pub1) || !keys["kid-2"].Equal(pub2) {
		t.Fatalf("unexpected parsed keys: %+v", keys)
	}

	if _, err := ParseEd25519PublicKeys("kid-1=" + base64.RawStdEncoding.EncodeToString(pub1)); err != nil {
		t.Fatalf("raw base64 rejected: %v", err)
	}
	for _, spec := range []string{
		"",
		"kid-1",
		"=abc",
		"kid-1=",
		"kid-1=%%%",
		"kid-1=" + b64(make([]byte, 31)),
		"kid-1=" + b64(pub1) + ",kid-1=" + b64(pub2),
	} {
		t.Run(strings.ReplaceAll(spec, "/", "_"), func(t *testing.T) {
			if _, err := ParseEd25519PublicKeys(spec); err == nil {
				t.Fatalf("malformed spec %q accepted", spec)
			}
		})
	}
}

func TestNewEd25519VerifierRejectsInvalidKeys(t *testing.T) {
	if _, err := NewEd25519VerifierWithKeys(nil); err == nil {
		t.Fatal("empty key set accepted")
	}
	if _, err := NewEd25519VerifierWithKeys(map[string]ed25519.PublicKey{"": ed25519.PublicKey(make([]byte, 32))}); err == nil {
		t.Fatal("empty kid accepted")
	}
	if _, err := NewEd25519VerifierWithKeys(map[string]ed25519.PublicKey{"kid": ed25519.PublicKey(make([]byte, 31))}); err == nil {
		t.Fatal("short public key accepted")
	}
}
