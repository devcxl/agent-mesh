package orchestrator

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	// DelegationTicketEd25519PrivateKeyEnv is the environment variable holding
	// the base64-encoded Ed25519 private key used to sign Delegation Tickets.
	// Accepted encodings are standard base64 (padded or raw/unpadded) of either
	// a 32-byte seed or a 64-byte private key (seed || public key).
	DelegationTicketEd25519PrivateKeyEnv = "AGENT_MESH_A2A_TICKET_ED25519_PRIVATE_KEY"
	// DelegationTicketEd25519KeyIDEnv is the optional key id embedded in the JWT
	// `kid` header. Nodes select verification keys by this value during rotation.
	DelegationTicketEd25519KeyIDEnv = "AGENT_MESH_A2A_TICKET_ED25519_KEY_ID"
	// DefaultDelegationTicketEd25519KeyID is the stable kid used when the
	// operator does not configure one explicitly. It must stay in sync with the
	// node-side default in internal/node/a2a.
	DefaultDelegationTicketEd25519KeyID = "a2a-ticket-ed25519-v1"
)

// Ed25519TicketIssuer signs Delegation Tickets with an asymmetric EdDSA
// (Ed25519) key so worker nodes only need the public key. It implements the
// same TicketIssuer contract and claim/header semantics as HMACTicketIssuer.
type Ed25519TicketIssuer struct {
	key      ed25519.PrivateKey
	keyID    string
	issuer   string
	audience string
	now      func() time.Time
	leeway   time.Duration
}

// Ed25519TicketIssuerOption configures Ed25519TicketIssuer.
type Ed25519TicketIssuerOption func(*Ed25519TicketIssuer)

// WithEd25519TicketIssuerIdentity overrides the default issuer/audience values.
func WithEd25519TicketIssuerIdentity(issuer, audience string) Ed25519TicketIssuerOption {
	return func(i *Ed25519TicketIssuer) {
		if strings.TrimSpace(issuer) != "" {
			i.issuer = issuer
		}
		if strings.TrimSpace(audience) != "" {
			i.audience = audience
		}
	}
}

// WithEd25519TicketIssuerClock overrides time.Now (deterministic tests).
func WithEd25519TicketIssuerClock(now func() time.Time) Ed25519TicketIssuerOption {
	return func(i *Ed25519TicketIssuer) {
		if now != nil {
			i.now = now
		}
	}
}

// WithEd25519TicketIssuerLeeway allows small clock skew when verifying.
func WithEd25519TicketIssuerLeeway(leeway time.Duration) Ed25519TicketIssuerOption {
	return func(i *Ed25519TicketIssuer) {
		if leeway >= 0 {
			i.leeway = leeway
		}
	}
}

// ParseEd25519TicketPrivateKey decodes and validates a delegation ticket
// signing key from its environment representation. It accepts standard base64
// (padded or raw) of a 32-byte seed or a 64-byte private key. A 64-byte key is
// accepted only when its embedded public half matches the derived seed, so a
// truncated or corrupted key fails closed at startup.
func ParseEd25519TicketPrivateKey(encoded string) (ed25519.PrivateKey, error) {
	raw, err := decodeBase64Key(encoded)
	if err != nil {
		return nil, fmt.Errorf("orchestrator: decode ed25519 ticket private key: %w", err)
	}
	switch len(raw) {
	case ed25519.SeedSize:
		return ed25519.NewKeyFromSeed(raw), nil
	case ed25519.PrivateKeySize:
		derived := ed25519.NewKeyFromSeed(raw[:ed25519.SeedSize])
		if !derived.Equal(ed25519.PrivateKey(raw)) {
			return nil, errors.New("orchestrator: ed25519 ticket private key public half does not match seed")
		}
		return ed25519.PrivateKey(append([]byte(nil), raw...)), nil
	default:
		return nil, fmt.Errorf("orchestrator: ed25519 ticket private key must be %d-byte seed or %d-byte private key, got %d bytes",
			ed25519.SeedSize, ed25519.PrivateKeySize, len(raw))
	}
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

// NewEd25519TicketIssuer constructs an EdDSA ticket issuer. An empty keyID
// falls back to DefaultDelegationTicketEd25519KeyID.
func NewEd25519TicketIssuer(key ed25519.PrivateKey, keyID string, opts ...Ed25519TicketIssuerOption) (*Ed25519TicketIssuer, error) {
	if len(key) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("orchestrator: ed25519 ticket private key must be %d bytes, got %d", ed25519.PrivateKeySize, len(key))
	}
	keyID = strings.TrimSpace(keyID)
	if keyID == "" {
		keyID = DefaultDelegationTicketEd25519KeyID
	}
	i := &Ed25519TicketIssuer{
		key:      append(ed25519.PrivateKey(nil), key...),
		keyID:    keyID,
		issuer:   DelegationTicketIssuer,
		audience: DelegationTicketAudience,
		now:      time.Now,
		leeway:   0,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(i)
		}
	}
	return i, nil
}

// KeyID returns the key identifier embedded in the JWT header.
func (i *Ed25519TicketIssuer) KeyID() string { return i.keyID }

// Issue signs claims with EdDSA and returns the encoded token and expiry.
func (i *Ed25519TicketIssuer) Issue(claims DelegationTicketClaims, ttl time.Duration) (string, time.Time, error) {
	if ttl <= 0 {
		ttl = DefaultDelegationTicketTTL
	}
	now := i.now().UTC()
	expiresAt := now.Add(ttl)
	claims.Issuer = i.issuer
	claims.Audience = jwt.ClaimStrings{i.audience}
	if claims.Subject == "" {
		claims.Subject = claims.DelegationID
	}
	if claims.ID == "" {
		return "", time.Time{}, fmt.Errorf("%w: ticket jti is required", ErrDelegationTicketInvalid)
	}
	claims.IssuedAt = jwt.NewNumericDate(now)
	claims.NotBefore = jwt.NewNumericDate(now)
	claims.ExpiresAt = jwt.NewNumericDate(expiresAt)

	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	tok.Header["kid"] = i.keyID
	signed, err := tok.SignedString(i.key)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("orchestrator: sign delegation ticket: %w", err)
	}
	return signed, expiresAt, nil
}

// Verify validates signature, key id, issuer, audience and expiry. It accepts
// EdDSA only, mirroring the node-side verifier.
func (i *Ed25519TicketIssuer) Verify(token string) (*DelegationTicketClaims, error) {
	if strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("%w: empty token", ErrDelegationTicketInvalid)
	}
	claims := &DelegationTicketClaims{}
	parsed, err := jwt.ParseWithClaims(token, claims, func(t *jwt.Token) (any, error) {
		if t.Method.Alg() != jwt.SigningMethodEdDSA.Alg() {
			return nil, fmt.Errorf("unexpected signing method %v", t.Method.Alg())
		}
		if _, ok := t.Method.(*jwt.SigningMethodEd25519); !ok {
			return nil, fmt.Errorf("unexpected signing method %v", t.Method.Alg())
		}
		kid, _ := t.Header["kid"].(string)
		if kid == "" {
			return nil, errors.New("ticket has no kid")
		}
		if kid != i.keyID {
			return nil, fmt.Errorf("unknown kid %q", kid)
		}
		return i.key.Public(), nil
	},
		jwt.WithValidMethods([]string{jwt.SigningMethodEdDSA.Alg()}),
		jwt.WithIssuer(i.issuer),
		jwt.WithAudience(i.audience),
		jwt.WithExpirationRequired(),
		jwt.WithLeeway(i.leeway),
		jwt.WithTimeFunc(i.now),
	)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrDelegationTicketInvalid, err)
	}
	if !parsed.Valid {
		return nil, fmt.Errorf("%w: token not valid", ErrDelegationTicketInvalid)
	}
	if err := validateTicketClaims(claims); err != nil {
		return nil, err
	}
	return claims, nil
}
