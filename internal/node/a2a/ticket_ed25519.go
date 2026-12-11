package a2a

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

const (
	// TicketEd25519PublicKeysEnv lists rotation keys as comma-separated
	// `kid=base64` entries.
	TicketEd25519PublicKeysEnv = "AGENT_MESH_A2A_TICKET_ED25519_PUBLIC_KEYS"
	// TicketEd25519PublicKeyEnv configures a single verification key.
	TicketEd25519PublicKeyEnv = "AGENT_MESH_A2A_TICKET_ED25519_PUBLIC_KEY"
	// TicketEd25519KeyIDEnv is the optional kid for the single-key form.
	TicketEd25519KeyIDEnv = "AGENT_MESH_A2A_TICKET_ED25519_KEY_ID"
	// TicketEd25519DefaultKeyID must match the Hub-side default
	// orchestrator.DefaultDelegationTicketEd25519KeyID.
	TicketEd25519DefaultKeyID = "a2a-ticket-ed25519-v1"
)

// Ed25519Verifier verifies EdDSA (Ed25519) Delegation Tickets issued by the
// Hub. It selects the public key by the JWT `kid` header, so Hub operators can
// rotate signing keys by publishing both old and new kids during a rollout.
type Ed25519Verifier struct {
	keys     map[string]ed25519.PublicKey
	issuer   string
	audience string
	now      func() time.Time
	leeway   time.Duration
}

// Ed25519VerifierOption configures Ed25519Verifier.
type Ed25519VerifierOption func(*Ed25519Verifier)

// WithEd25519VerifierIdentity overrides issuer/audience expectations.
func WithEd25519VerifierIdentity(issuer, audience string) Ed25519VerifierOption {
	return func(v *Ed25519Verifier) {
		if strings.TrimSpace(issuer) != "" {
			v.issuer = issuer
		}
		if strings.TrimSpace(audience) != "" {
			v.audience = audience
		}
	}
}

// WithEd25519VerifierClock overrides time.Now (deterministic tests).
func WithEd25519VerifierClock(now func() time.Time) Ed25519VerifierOption {
	return func(v *Ed25519Verifier) {
		if now != nil {
			v.now = now
		}
	}
}

// WithEd25519VerifierLeeway allows clock skew.
func WithEd25519VerifierLeeway(leeway time.Duration) Ed25519VerifierOption {
	return func(v *Ed25519Verifier) {
		if leeway >= 0 {
			v.leeway = leeway
		}
	}
}

// ParseEd25519PublicKey decodes a base64 Ed25519 public key (32 bytes). Both
// padded and raw standard base64 are accepted.
func ParseEd25519PublicKey(encoded string) (ed25519.PublicKey, error) {
	raw, err := decodeBase64Key(encoded)
	if err != nil {
		return nil, fmt.Errorf("a2a: decode ed25519 public key: %w", err)
	}
	if len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("a2a: ed25519 public key must be %d bytes, got %d", ed25519.PublicKeySize, len(raw))
	}
	return ed25519.PublicKey(append([]byte(nil), raw...)), nil
}

// ParseEd25519PublicKeys parses the rotation form: comma-separated
// `kid=base64` entries. Empty specs, duplicate kids, missing kids, and
// malformed base64 fail closed.
func ParseEd25519PublicKeys(spec string) (map[string]ed25519.PublicKey, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil, errors.New("a2a: ed25519 public key list is empty")
	}
	keys := make(map[string]ed25519.PublicKey)
	for _, entry := range strings.Split(spec, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		kid, encoded, ok := strings.Cut(entry, "=")
		kid = strings.TrimSpace(kid)
		encoded = strings.TrimSpace(encoded)
		if !ok || kid == "" || encoded == "" {
			return nil, fmt.Errorf("a2a: ed25519 public key entry %q must be kid=base64", entry)
		}
		if _, dup := keys[kid]; dup {
			return nil, fmt.Errorf("a2a: duplicate ed25519 public key kid %q", kid)
		}
		key, err := ParseEd25519PublicKey(encoded)
		if err != nil {
			return nil, fmt.Errorf("a2a: ed25519 public key %q: %w", kid, err)
		}
		keys[kid] = key
	}
	if len(keys) == 0 {
		return nil, errors.New("a2a: ed25519 public key list is empty")
	}
	return keys, nil
}

func decodeBase64Key(encoded string) ([]byte, error) {
	encoded = strings.TrimSpace(encoded)
	if encoded == "" {
		return nil, errors.New("empty key")
	}
	if raw, err := base64.StdEncoding.DecodeString(encoded); err == nil {
		return raw, nil
	}
	raw, err := base64.RawStdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, errors.New("invalid standard base64")
	}
	return raw, nil
}

// NewEd25519Verifier constructs a single-key verifier. An empty kid falls back
// to TicketEd25519DefaultKeyID so the Hub default works out of the box.
func NewEd25519Verifier(key ed25519.PublicKey, kid string, opts ...Ed25519VerifierOption) (*Ed25519Verifier, error) {
	kid = strings.TrimSpace(kid)
	if kid == "" {
		kid = TicketEd25519DefaultKeyID
	}
	return NewEd25519VerifierWithKeys(map[string]ed25519.PublicKey{kid: key}, opts...)
}

// NewEd25519VerifierWithKeys constructs a verifier that supports key rotation.
func NewEd25519VerifierWithKeys(keys map[string]ed25519.PublicKey, opts ...Ed25519VerifierOption) (*Ed25519Verifier, error) {
	if len(keys) == 0 {
		return nil, errors.New("a2a: at least one ed25519 ticket verification key is required")
	}
	copied := make(map[string]ed25519.PublicKey, len(keys))
	for kid, key := range keys {
		kid = strings.TrimSpace(kid)
		if kid == "" {
			return nil, errors.New("a2a: ed25519 key id must not be empty")
		}
		if len(key) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("a2a: ed25519 key %q must be %d bytes", kid, ed25519.PublicKeySize)
		}
		copied[kid] = append(ed25519.PublicKey(nil), key...)
	}
	v := &Ed25519Verifier{
		keys:     copied,
		issuer:   TicketIssuer,
		audience: TicketAudience,
		now:      time.Now,
		leeway:   0,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(v)
		}
	}
	return v, nil
}

// Verify validates the EdDSA signature, kid, issuer, audience and expiry.
func (v *Ed25519Verifier) Verify(token string) (*TicketClaims, error) {
	if strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("%w: empty token", ErrTicketInvalid)
	}
	claims := &TicketClaims{}
	parsed, err := jwt.ParseWithClaims(token, claims, func(t *jwt.Token) (any, error) {
		// Delegation tickets are EdDSA-only on this path. Reject "none", HMAC
		// and every other family before selecting any key material.
		if t.Method.Alg() != jwt.SigningMethodEdDSA.Alg() {
			return nil, fmt.Errorf("unexpected signing method %v", t.Method.Alg())
		}
		if _, ok := t.Method.(*jwt.SigningMethodEd25519); !ok {
			return nil, fmt.Errorf("unexpected signing method %v", t.Method.Alg())
		}
		kid, _ := t.Header["kid"].(string)
		kid = strings.TrimSpace(kid)
		if kid == "" {
			return nil, errors.New("ticket has no kid")
		}
		key, ok := v.keys[kid]
		if !ok || len(key) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("unknown kid %q", kid)
		}
		return key, nil
	},
		jwt.WithValidMethods([]string{jwt.SigningMethodEdDSA.Alg()}),
		jwt.WithIssuer(v.issuer),
		jwt.WithAudience(v.audience),
		jwt.WithExpirationRequired(),
		jwt.WithLeeway(v.leeway),
		jwt.WithTimeFunc(v.now),
	)
	if err != nil {
		if errors.Is(err, jwt.ErrTokenExpired) {
			return nil, fmt.Errorf("%w: %v", ErrTicketExpired, err)
		}
		if errors.Is(err, jwt.ErrTokenInvalidAudience) {
			return nil, fmt.Errorf("%w: %v", ErrTicketAudience, err)
		}
		return nil, fmt.Errorf("%w: %v", ErrTicketInvalid, err)
	}
	if !parsed.Valid {
		return nil, fmt.Errorf("%w: token not valid", ErrTicketInvalid)
	}
	if err := validateVerifiedTicketClaims(claims); err != nil {
		return nil, err
	}
	return claims, nil
}

// validateVerifiedTicketClaims applies the shared post-signature claim checks
// used by every verifier implementation.
func validateVerifiedTicketClaims(claims *TicketClaims) error {
	switch {
	case strings.TrimSpace(claims.DelegationID) == "":
		return fmt.Errorf("%w: delegation_id missing", ErrTicketInvalid)
	case strings.TrimSpace(claims.WorkspaceID) == "":
		return fmt.Errorf("%w: workspace_id missing", ErrTicketInvalid)
	case strings.TrimSpace(claims.TargetDeviceID) == "":
		return fmt.Errorf("%w: target_device_id missing", ErrTicketInvalid)
	case strings.TrimSpace(claims.ID) == "":
		return fmt.Errorf("%w: jti missing", ErrTicketInvalid)
	case claims.ExpiresAt == nil:
		return fmt.Errorf("%w: exp missing", ErrTicketInvalid)
	case strings.TrimSpace(claims.Subject) == "":
		return fmt.Errorf("%w: subject missing", ErrTicketInvalid)
	}
	if claims.Subject != claims.DelegationID {
		return fmt.Errorf("%w: subject must equal delegation_id", ErrTicketInvalid)
	}
	if _, err := uuid.Parse(strings.TrimSpace(claims.DelegationID)); err != nil {
		return fmt.Errorf("%w: delegation_id must be a UUID", ErrTicketInvalid)
	}
	if _, err := uuid.Parse(strings.TrimSpace(claims.ID)); err != nil {
		return fmt.Errorf("%w: jti must be a UUID", ErrTicketInvalid)
	}
	if _, err := uuid.Parse(strings.TrimSpace(claims.WorkspaceID)); err != nil {
		return fmt.Errorf("%w: workspace_id must be a UUID", ErrTicketInvalid)
	}
	if _, err := uuid.Parse(strings.TrimSpace(claims.TargetDeviceID)); err != nil {
		return fmt.Errorf("%w: target_device_id must be a UUID", ErrTicketInvalid)
	}
	return nil
}
