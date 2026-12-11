package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/google/uuid"
)

// WebAuthnVerifierConfig configures the production passkey verifier. RPID and
// at least one Origin are required; an invalid configuration keeps passkey
// disabled without failing Hub startup.
type WebAuthnVerifierConfig struct {
	RPID         string
	RPName       string
	Origins      []string
	ChallengeTTL time.Duration
	// Now overrides the clock (tests only).
	Now func() time.Time
}

// WebAuthnVerifier implements PasskeyVerifier using go-webauthn. It performs
// full registration attestation and assertion signature verification against
// the configured Relying Party; challenges are generated here and persisted by
// the caller's PasskeyChallengeStore.
type WebAuthnVerifier struct {
	wa  *webauthn.WebAuthn
	ttl time.Duration
	now func() time.Time
}

var _ PasskeyVerifier = (*WebAuthnVerifier)(nil)

// NewWebAuthnVerifier validates the Relying Party configuration and constructs
// a verifier. Callers should treat an error as "passkey disabled" rather than a
// fatal startup error, because passkey login is an optional feature.
func NewWebAuthnVerifier(cfg WebAuthnVerifierConfig) (*WebAuthnVerifier, error) {
	rpID := strings.TrimSpace(cfg.RPID)
	if rpID == "" {
		return nil, fmt.Errorf("%w: RP ID is required", ErrPasskeyNotConfigured)
	}
	rpName := strings.TrimSpace(cfg.RPName)
	if rpName == "" {
		rpName = "Agent Mesh"
	}
	origins := make([]string, 0, len(cfg.Origins))
	for _, origin := range cfg.Origins {
		trimmed := strings.TrimSpace(origin)
		if trimmed == "" {
			continue
		}
		if err := validatePasskeyOrigin(trimmed); err != nil {
			return nil, err
		}
		origins = append(origins, trimmed)
	}
	if len(origins) == 0 {
		return nil, fmt.Errorf("%w: at least one origin is required", ErrPasskeyNotConfigured)
	}
	ttl := cfg.ChallengeTTL
	if ttl <= 0 {
		ttl = DefaultPasskeyChallengeTTL
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}

	wa, err := webauthn.New(&webauthn.Config{
		RPID:                  rpID,
		RPDisplayName:         rpName,
		RPOrigins:             origins,
		AttestationPreference: protocol.PreferNoAttestation,
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			UserVerification: protocol.VerificationPreferred,
			ResidentKey:      protocol.ResidentKeyRequirementPreferred,
		},
		Timeouts: webauthn.TimeoutsConfig{
			Registration: webauthn.TimeoutConfig{Enforce: true, Timeout: ttl, TimeoutUVD: ttl},
			Login:        webauthn.TimeoutConfig{Enforce: true, Timeout: ttl, TimeoutUVD: ttl},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrPasskeyNotConfigured, err)
	}
	return &WebAuthnVerifier{wa: wa, ttl: ttl, now: now}, nil
}

// BeginRegistration starts a registration ceremony. Existing credentials are
// excluded so the same authenticator cannot silently register twice.
func (v *WebAuthnVerifier) BeginRegistration(
	_ context.Context,
	rp PasskeyRelyingParty,
	user PasskeyUser,
	existing []PasskeyCredential,
) (RegistrationOptions, PasskeyChallenge, error) {
	waUser := newWebAuthnUser(user, existing)
	descriptors := credentialDescriptors(existing)

	creation, _, err := v.wa.BeginRegistration(waUser, webauthn.WithExclusions(descriptors))
	if err != nil {
		return RegistrationOptions{}, PasskeyChallenge{}, fmt.Errorf("%w: %v", ErrPasskeyVerificationFailed, err)
	}
	// The library generated the challenge; keep its bytes so the same value is
	// persisted and later reconstructed for CreateCredential.
	rawChallenge := []byte(creation.Response.Challenge)
	ch := newPasskeyChallenge(ChallengeKindRegistration, rp.ID, &user.ID, rawChallenge, v.ttl, v.now())

	optionsJSON, err := json.Marshal(creation.Response)
	if err != nil {
		return RegistrationOptions{}, PasskeyChallenge{}, fmt.Errorf("auth: marshal registration options: %w", err)
	}
	return RegistrationOptions{
		ChallengeID:        ch.ID,
		Challenge:          base64.RawURLEncoding.EncodeToString(ch.Challenge),
		RP:                 rp,
		User:               user,
		ExcludeCredentials: credentialIDs(existing),
		Timeout:            v.ttl,
		OptionsJSON:        optionsJSON,
	}, ch, nil
}

// FinishRegistration verifies the attestation and returns the credential to persist.
func (v *WebAuthnVerifier) FinishRegistration(
	_ context.Context,
	_ PasskeyRelyingParty,
	user PasskeyUser,
	expected PasskeyChallenge,
	att RegistrationAttestation,
) (*PasskeyCredential, error) {
	if len(att.CredentialJSON) == 0 {
		return nil, fmt.Errorf("%w: credential JSON is required", ErrPasskeyVerificationFailed)
	}
	parsed, err := protocol.ParseCredentialCreationResponseBytes(att.CredentialJSON)
	if err != nil {
		return nil, fmt.Errorf("%w: parse attestation: %v", ErrPasskeyVerificationFailed, err)
	}

	session := webauthn.SessionData{
		Challenge:        base64.RawURLEncoding.EncodeToString(expected.Challenge),
		RelyingPartyID:   expected.RPID,
		UserID:           user.ID[:],
		UserVerification: protocol.VerificationPreferred,
		CredParams:       webauthn.CredentialParametersDefault(),
		Expires:          expected.ExpiresAt,
	}
	waUser := newWebAuthnUser(user, nil)
	cred, err := v.wa.CreateCredential(waUser, session, parsed)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrPasskeyVerificationFailed, err)
	}
	return passkeyCredentialFromWebAuthn(user.ID, cred, att.Label), nil
}

// BeginAssertion starts an assertion ceremony for the user's credentials.
func (v *WebAuthnVerifier) BeginAssertion(
	_ context.Context,
	rp PasskeyRelyingParty,
	userID *uuid.UUID,
	allowed []PasskeyCredential,
) (AssertionOptions, PasskeyChallenge, error) {
	if userID == nil || *userID == uuid.Nil {
		return AssertionOptions{}, PasskeyChallenge{}, fmt.Errorf("%w: user is required", ErrPasskeyVerificationFailed)
	}
	ch, _, err := NewPasskeyChallenge(ChallengeKindAssertion, rp.ID, userID, v.ttl, v.now())
	if err != nil {
		return AssertionOptions{}, PasskeyChallenge{}, err
	}

	user := PasskeyUser{ID: *userID}
	waUser := newWebAuthnUser(user, allowed)
	assertion, _, err := v.wa.BeginLogin(
		waUser,
		webauthn.WithAllowedCredentials(credentialDescriptors(allowed)),
		webauthn.WithChallenge(ch.Challenge),
		webauthn.WithUserVerification(protocol.VerificationPreferred),
	)
	if err != nil {
		return AssertionOptions{}, PasskeyChallenge{}, fmt.Errorf("%w: %v", ErrPasskeyVerificationFailed, err)
	}
	optionsJSON, err := json.Marshal(assertion.Response)
	if err != nil {
		return AssertionOptions{}, PasskeyChallenge{}, fmt.Errorf("auth: marshal assertion options: %w", err)
	}
	return AssertionOptions{
		ChallengeID:      ch.ID,
		Challenge:        base64.RawURLEncoding.EncodeToString(ch.Challenge),
		RPID:             ch.RPID,
		AllowCredentials: credentialIDs(allowed),
		UserVerification: string(protocol.VerificationPreferred),
		Timeout:          v.ttl,
		OptionsJSON:      optionsJSON,
	}, ch, nil
}

// FinishAssertion verifies the assertion signature and returns the counter that
// must be persisted.
func (v *WebAuthnVerifier) FinishAssertion(
	_ context.Context,
	_ PasskeyRelyingParty,
	expected PasskeyChallenge,
	cred PasskeyCredential,
	resp AssertionResponse,
) (uint32, error) {
	if len(resp.CredentialJSON) == 0 {
		return 0, fmt.Errorf("%w: credential JSON is required", ErrPasskeyVerificationFailed)
	}
	if expected.UserID == nil || *expected.UserID != cred.UserID {
		// The credential must belong to the user the challenge was issued for.
		return 0, fmt.Errorf("%w: credential does not belong to the challenged user", ErrPasskeyVerificationFailed)
	}
	parsed, err := protocol.ParseCredentialRequestResponseBytes(resp.CredentialJSON)
	if err != nil {
		return 0, fmt.Errorf("%w: parse assertion: %v", ErrPasskeyVerificationFailed, err)
	}
	if !stringEqualBytes(parsed.RawID, cred.CredentialID) {
		return 0, fmt.Errorf("%w: assertion credential ID mismatch", ErrPasskeyVerificationFailed)
	}

	user := PasskeyUser{ID: cred.UserID}
	waUser := newWebAuthnUser(user, []PasskeyCredential{cred})
	session := webauthn.SessionData{
		Challenge:            base64.RawURLEncoding.EncodeToString(expected.Challenge),
		RelyingPartyID:       expected.RPID,
		UserID:               cred.UserID[:],
		AllowedCredentialIDs: [][]byte{cred.CredentialID},
		UserVerification:     protocol.VerificationPreferred,
		Expires:              expected.ExpiresAt,
	}
	updated, err := v.wa.ValidateLogin(waUser, session, parsed)
	if err != nil {
		return 0, fmt.Errorf("%w: %v", ErrPasskeyVerificationFailed, err)
	}

	newCount := parsed.Response.AuthenticatorData.Counter
	// A non-zero counter must strictly advance. Zero means the authenticator
	// does not implement a counter, which the spec allows, so keep the stored
	// value instead of treating it as a cloned authenticator.
	if newCount != 0 && newCount <= cred.SignCount {
		return 0, fmt.Errorf("%w: %d after %d", ErrPasskeySignCountRegression, newCount, cred.SignCount)
	}
	if newCount == 0 {
		return cred.SignCount, nil
	}
	return updated.Authenticator.SignCount, nil
}

// validatePasskeyOrigin enforces the browser security model: WebAuthn requires
// a secure context. Plain HTTP is only accepted for loopback development.
func validatePasskeyOrigin(origin string) error {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return fmt.Errorf("%w: origin %q is not a valid URL", ErrPasskeyNotConfigured, origin)
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		host := u.Hostname()
		if host == "localhost" || host == "127.0.0.1" || host == "::1" {
			return nil
		}
		return fmt.Errorf("%w: origin %q must use https (http is only allowed for loopback)", ErrPasskeyNotConfigured, origin)
	default:
		return fmt.Errorf("%w: origin %q must use https", ErrPasskeyNotConfigured, origin)
	}
}

func newPasskeyChallenge(
	kind ChallengeKind,
	rpID string,
	userID *uuid.UUID,
	challenge []byte,
	ttl time.Duration,
	now time.Time,
) PasskeyChallenge {
	if ttl <= 0 {
		ttl = DefaultPasskeyChallengeTTL
	}
	return PasskeyChallenge{
		ID:        uuid.New(),
		Kind:      kind,
		UserID:    userID,
		Challenge: challenge,
		RPID:      rpID,
		ExpiresAt: now.Add(ttl),
		CreatedAt: now,
	}
}

func passkeyCredentialFromWebAuthn(userID uuid.UUID, cred *webauthn.Credential, label string) *PasskeyCredential {
	attestationType := strings.TrimSpace(cred.AttestationType)
	if attestationType == "" {
		attestationType = "none"
	}
	transports := make([]string, 0, len(cred.Transport))
	for _, transport := range cred.Transport {
		transports = append(transports, string(transport))
	}
	return &PasskeyCredential{
		ID:              uuid.New(),
		UserID:          userID,
		CredentialID:    cred.ID,
		PublicKeyCOSE:   cred.PublicKey,
		AttestationType: attestationType,
		SignCount:       cred.Authenticator.SignCount,
		AAGUID:          cred.Authenticator.AAGUID,
		Transports:      transports,
		BackupEligible:  cred.Flags.BackupEligible,
		BackupState:     cred.Flags.BackupState,
		Label:           label,
		CreatedAt:       time.Now().UTC(),
	}
}

func credentialDescriptors(creds []PasskeyCredential) []protocol.CredentialDescriptor {
	out := make([]protocol.CredentialDescriptor, 0, len(creds))
	for _, cred := range creds {
		transports := make([]protocol.AuthenticatorTransport, 0, len(cred.Transports))
		for _, transport := range cred.Transports {
			transports = append(transports, protocol.AuthenticatorTransport(transport))
		}
		out = append(out, protocol.CredentialDescriptor{
			Type:         protocol.PublicKeyCredentialType,
			CredentialID: cred.CredentialID,
			Transport:    transports,
		})
	}
	return out
}

func credentialIDs(creds []PasskeyCredential) [][]byte {
	out := make([][]byte, 0, len(creds))
	for _, cred := range creds {
		out = append(out, cred.CredentialID)
	}
	return out
}

type passkeyWebAuthnUser struct {
	idBytes    []byte
	name       string
	display    string
	credential []webauthn.Credential
}

func newWebAuthnUser(user PasskeyUser, creds []PasskeyCredential) *passkeyWebAuthnUser {
	id := user.ID
	name := strings.TrimSpace(user.Email)
	if name == "" {
		name = user.ID.String()
	}
	display := strings.TrimSpace(user.DisplayName)
	if display == "" {
		display = name
	}
	waCreds := make([]webauthn.Credential, 0, len(creds))
	for _, cred := range creds {
		waCreds = append(waCreds, webauthn.Credential{
			ID:              cred.CredentialID,
			PublicKey:       cred.PublicKeyCOSE,
			AttestationType: cred.AttestationType,
			Transport:       transportsToProtocol(cred.Transports),
			Flags: webauthn.CredentialFlags{
				BackupEligible: cred.BackupEligible,
				BackupState:    cred.BackupState,
			},
			Authenticator: webauthn.Authenticator{
				AAGUID:    cred.AAGUID,
				SignCount: cred.SignCount,
			},
		})
	}
	return &passkeyWebAuthnUser{
		idBytes:    append([]byte(nil), id[:]...),
		name:       name,
		display:    display,
		credential: waCreds,
	}
}

func (u *passkeyWebAuthnUser) WebAuthnID() []byte          { return u.idBytes }
func (u *passkeyWebAuthnUser) WebAuthnName() string        { return u.name }
func (u *passkeyWebAuthnUser) WebAuthnDisplayName() string { return u.display }
func (u *passkeyWebAuthnUser) WebAuthnCredentials() []webauthn.Credential {
	return u.credential
}

func transportsToProtocol(transports []string) []protocol.AuthenticatorTransport {
	out := make([]protocol.AuthenticatorTransport, 0, len(transports))
	for _, transport := range transports {
		out = append(out, protocol.AuthenticatorTransport(transport))
	}
	return out
}

func stringEqualBytes(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	var diff byte
	for i := range a {
		diff |= a[i] ^ b[i]
	}
	return diff == 0
}
