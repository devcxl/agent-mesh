package auth_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/fxamacker/cbor/v2"
	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/hub/auth"
)

const (
	testRPID   = "hub.example.com"
	testOrigin = "https://hub.example.com"
)

func TestNewWebAuthnVerifierValidation(t *testing.T) {
	if _, err := auth.NewWebAuthnVerifier(auth.WebAuthnVerifierConfig{Origins: []string{testOrigin}}); !errors.Is(err, auth.ErrPasskeyNotConfigured) {
		t.Fatalf("missing RP ID: got %v", err)
	}
	if _, err := auth.NewWebAuthnVerifier(auth.WebAuthnVerifierConfig{RPID: testRPID}); !errors.Is(err, auth.ErrPasskeyNotConfigured) {
		t.Fatalf("missing origin: got %v", err)
	}
	if _, err := auth.NewWebAuthnVerifier(auth.WebAuthnVerifierConfig{RPID: testRPID, Origins: []string{"not-an-origin"}}); err == nil {
		t.Fatal("expected invalid origin to be rejected")
	}
	v, err := auth.NewWebAuthnVerifier(auth.WebAuthnVerifierConfig{RPID: testRPID, Origins: []string{testOrigin}, Now: func() time.Time { return time.Unix(1, 0) }})
	if err != nil || v == nil {
		t.Fatalf("valid config rejected: %v", err)
	}
}

func TestWebAuthnVerifierRegistrationAndAssertion(t *testing.T) {
	verifier, err := auth.NewWebAuthnVerifier(auth.WebAuthnVerifierConfig{
		RPID:    testRPID,
		RPName:  "Agent Mesh",
		Origins: []string{testOrigin},
		Now:     time.Now,
	})
	if err != nil {
		t.Fatalf("NewWebAuthnVerifier: %v", err)
	}
	user := auth.PasskeyUser{ID: uuid.New(), Email: "dev@example.invalid", DisplayName: "Dev"}
	rp := auth.PasskeyRelyingParty{ID: testRPID, DisplayName: "Agent Mesh", AllowedOrigin: testOrigin}
	credID := randomBytes(t, 32)
	key, coseKey := newTestCredentialKey(t)

	regOpts, challenge, err := verifier.BeginRegistration(context.Background(), rp, user, nil)
	if err != nil {
		t.Fatalf("BeginRegistration: %v", err)
	}
	if len(regOpts.OptionsJSON) == 0 || challenge.ID == uuid.Nil || challenge.UserID == nil {
		t.Fatalf("unexpected registration options: %+v", regOpts)
	}
	var creationOptions struct {
		Challenge string `json:"challenge"`
		RP        struct {
			ID string `json:"id"`
		} `json:"rp"`
	}
	if err := json.Unmarshal(regOpts.OptionsJSON, &creationOptions); err != nil {
		t.Fatalf("decode creation options: %v", err)
	}
	if creationOptions.RP.ID != testRPID || creationOptions.Challenge == "" {
		t.Fatalf("unexpected creation options: %+v", creationOptions)
	}

	registrationJSON := buildRegistrationResponse(t, testRPID, testOrigin, creationOptions.Challenge, credID, coseKey, 1)
	cred, err := verifier.FinishRegistration(context.Background(), rp, user, challenge, auth.RegistrationAttestation{CredentialJSON: registrationJSON, Label: "Test"})
	if err != nil {
		t.Fatalf("FinishRegistration: %v", err)
	}
	if cred.UserID != user.ID || string(cred.CredentialID) != string(credID) || len(cred.PublicKeyCOSE) == 0 {
		t.Fatalf("unexpected credential: %+v", cred)
	}
	if cred.SignCount != 1 || cred.BackupEligible {
		t.Fatalf("unexpected credential flags: %+v", cred)
	}

	assertOpts, assertionChallenge, err := verifier.BeginAssertion(context.Background(), rp, &user.ID, []auth.PasskeyCredential{*cred})
	if err != nil {
		t.Fatalf("BeginAssertion: %v", err)
	}
	var requestOptions struct {
		Challenge string `json:"challenge"`
	}
	if err := json.Unmarshal(assertOpts.OptionsJSON, &requestOptions); err != nil {
		t.Fatalf("decode request options: %v", err)
	}

	assertionJSON := buildAssertionResponse(t, testRPID, testOrigin, requestOptions.Challenge, credID, key, user.ID[:], 2)
	newCount, err := verifier.FinishAssertion(context.Background(), rp, assertionChallenge, *cred, auth.AssertionResponse{CredentialJSON: assertionJSON})
	if err != nil {
		t.Fatalf("FinishAssertion: %v", err)
	}
	if newCount != 2 {
		t.Fatalf("new sign count = %d, want 2", newCount)
	}

	// A signature counter that does not advance is a clone signal.
	cred.SignCount = 2
	regressionJSON := buildAssertionResponse(t, testRPID, testOrigin, requestOptions.Challenge, credID, key, user.ID[:], 2)
	if _, err := verifier.FinishAssertion(context.Background(), rp, assertionChallenge, *cred, auth.AssertionResponse{CredentialJSON: regressionJSON}); !errors.Is(err, auth.ErrPasskeySignCountRegression) {
		t.Fatalf("expected sign-count regression, got %v", err)
	}

	// Zero counters are allowed (platform authenticators that do not count) and
	// must not lower the stored value.
	cred.SignCount = 7
	zeroJSON := buildAssertionResponse(t, testRPID, testOrigin, requestOptions.Challenge, credID, key, user.ID[:], 0)
	count, err := verifier.FinishAssertion(context.Background(), rp, assertionChallenge, *cred, auth.AssertionResponse{CredentialJSON: zeroJSON})
	if err != nil || count != 7 {
		t.Fatalf("zero counter: count=%d err=%v, want preserved 7", count, err)
	}

	// Wrong origin fails even with a valid signature.
	wrongOrigin := buildAssertionResponse(t, testRPID, "https://evil.example", requestOptions.Challenge, credID, key, user.ID[:], 9)
	if _, err := verifier.FinishAssertion(context.Background(), rp, assertionChallenge, *cred, auth.AssertionResponse{CredentialJSON: wrongOrigin}); !errors.Is(err, auth.ErrPasskeyVerificationFailed) {
		t.Fatalf("expected origin rejection, got %v", err)
	}

	// A credential owned by another user cannot complete the challenge.
	otherUser := user.ID
	otherUser[0] ^= 0xff
	otherCred := *cred
	otherCred.UserID = otherUser
	if _, err := verifier.FinishAssertion(context.Background(), rp, assertionChallenge, otherCred, auth.AssertionResponse{CredentialJSON: assertionJSON}); !errors.Is(err, auth.ErrPasskeyVerificationFailed) {
		t.Fatalf("expected cross-user rejection, got %v", err)
	}
}

type testCOSEKey struct {
	Kty int    `cbor:"1,keyasint"`
	Alg int    `cbor:"3,keyasint"`
	Crv int    `cbor:"-1,keyasint"`
	X   []byte `cbor:"-2,keyasint"`
	Y   []byte `cbor:"-3,keyasint"`
}

func newTestCredentialKey(t *testing.T) (*ecdsa.PrivateKey, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	x := make([]byte, 32)
	y := make([]byte, 32)
	key.X.FillBytes(x)
	key.Y.FillBytes(y)
	encoded, err := cbor.Marshal(testCOSEKey{Kty: 2, Alg: -7, Crv: 1, X: x, Y: y})
	if err != nil {
		t.Fatalf("encode COSE key: %v", err)
	}
	return key, encoded
}

type testClientData struct {
	Type        string `json:"type"`
	Challenge   string `json:"challenge"`
	Origin      string `json:"origin"`
	CrossOrigin bool   `json:"crossOrigin,omitempty"`
}

type testAttestationObject struct {
	Format   string         `cbor:"fmt"`
	AttStmt  map[string]any `cbor:"attStmt"`
	AuthData []byte         `cbor:"authData"`
}

func buildRegistrationResponse(
	t *testing.T,
	rpID, origin, challenge string,
	credID, coseKey []byte,
	signCount uint32,
) []byte {
	t.Helper()

	clientData, err := json.Marshal(testClientData{Type: "webauthn.create", Challenge: challenge, Origin: origin})
	if err != nil {
		t.Fatalf("marshal client data: %v", err)
	}
	authData := buildAuthenticatorData(rpID, 0x45, signCount)
	authData = append(authData, make([]byte, 16)...) // AAGUID
	authData = binary.BigEndian.AppendUint16(authData, uint16(len(credID)))
	authData = append(authData, credID...)
	authData = append(authData, coseKey...)

	attObj, err := cbor.Marshal(testAttestationObject{Format: "none", AttStmt: map[string]any{}, AuthData: authData})
	if err != nil {
		t.Fatalf("marshal attestation: %v", err)
	}
	return marshalWebAuthnCredential(t, credID, map[string]any{
		"clientDataJSON":    base64.RawURLEncoding.EncodeToString(clientData),
		"attestationObject": base64.RawURLEncoding.EncodeToString(attObj),
		"transports":        []string{"internal"},
	})
}

func buildAssertionResponse(
	t *testing.T,
	rpID, origin, challenge string,
	credID []byte,
	key *ecdsa.PrivateKey,
	userHandle []byte,
	signCount uint32,
) []byte {
	t.Helper()
	clientData, err := json.Marshal(testClientData{Type: "webauthn.get", Challenge: challenge, Origin: origin})
	if err != nil {
		t.Fatalf("marshal client data: %v", err)
	}
	authData := buildAuthenticatorData(rpID, 0x05, signCount)
	clientDataHash := sha256.Sum256(clientData)
	signed := append(append([]byte(nil), authData...), clientDataHash[:]...)
	digest := sha256.Sum256(signed)
	signature, err := ecdsa.SignASN1(rand.Reader, key, digest[:])
	if err != nil {
		t.Fatalf("sign assertion: %v", err)
	}
	return marshalWebAuthnCredential(t, credID, map[string]any{
		"clientDataJSON":    base64.RawURLEncoding.EncodeToString(clientData),
		"authenticatorData": base64.RawURLEncoding.EncodeToString(authData),
		"signature":         base64.RawURLEncoding.EncodeToString(signature),
		"userHandle":        base64.RawURLEncoding.EncodeToString(userHandle),
	})
}

func buildAuthenticatorData(rpID string, flags byte, signCount uint32) []byte {
	rpHash := sha256.Sum256([]byte(rpID))
	out := make([]byte, 0, 37)
	out = append(out, rpHash[:]...)
	out = append(out, flags)
	out = binary.BigEndian.AppendUint32(out, signCount)
	return out
}

func marshalWebAuthnCredential(t *testing.T, credID []byte, response map[string]any) []byte {
	t.Helper()
	encoded := base64.RawURLEncoding.EncodeToString(credID)
	doc, err := json.Marshal(map[string]any{
		"id":       encoded,
		"rawId":    encoded,
		"type":     "public-key",
		"response": response,
	})
	if err != nil {
		t.Fatalf("marshal credential: %v", err)
	}
	return doc
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		t.Fatalf("random bytes: %v", err)
	}
	return buf
}
