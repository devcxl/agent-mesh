package orchestrator

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	// DelegationTicketIssuer is the JWT issuer written by the Hub.
	DelegationTicketIssuer = "agent-mesh-hub"
	// DelegationTicketAudience is the JWT audience expected by agent nodes.
	DelegationTicketAudience = "agent-mesh-a2a-node"
	// DelegationTicketEnvToken is the environment variable used by nodes to
	// inject git credentials in-memory (never written to disk).
	DelegationTicketEnvToken = "AGENT_MESH_A2A_GIT_TOKEN"
)

// DelegationTicketClaims is the short-lived JWT payload carried by A2A requests.
// The node-side verifier mirrors these JSON field names.
type DelegationTicketClaims struct {
	jwt.RegisteredClaims
	WorkspaceID     string   `json:"workspace_id"`
	DelegationID    string   `json:"delegation_id"`
	ParentSessionID string   `json:"parent_session_id"`
	SourceDeviceID  string   `json:"source_device_id"`
	TargetDeviceID  string   `json:"target_device_id"`
	TargetAgentID   string   `json:"target_agent_id"`
	BudgetLimitUSD  string   `json:"budget_limit_usd"`
	CallChain       []string `json:"call_chain"`
	DelegationDepth int32    `json:"delegation_depth"`
}

// TicketIssuer issues and verifies Delegation Ticket JWTs. Implementations are
// injected so the Hub can rotate signing material without touching call sites.
type TicketIssuer interface {
	Issue(claims DelegationTicketClaims, ttl time.Duration) (token string, expiresAt time.Time, err error)
	Verify(token string) (*DelegationTicketClaims, error)
	KeyID() string
}

// HMACTicketIssuer signs tickets with a symmetric HS256 key.
type HMACTicketIssuer struct {
	key      []byte
	keyID    string
	issuer   string
	audience string
	now      func() time.Time
	leeway   time.Duration
}

// HMACTicketIssuerOption configures HMACTicketIssuer.
type HMACTicketIssuerOption func(*HMACTicketIssuer)

// WithHMACTicketIssuerIdentity overrides the default issuer/audience values.
func WithHMACTicketIssuerIdentity(issuer, audience string) HMACTicketIssuerOption {
	return func(i *HMACTicketIssuer) {
		if strings.TrimSpace(issuer) != "" {
			i.issuer = issuer
		}
		if strings.TrimSpace(audience) != "" {
			i.audience = audience
		}
	}
}

// WithHMACTicketIssuerClock overrides time.Now (deterministic tests).
func WithHMACTicketIssuerClock(now func() time.Time) HMACTicketIssuerOption {
	return func(i *HMACTicketIssuer) {
		if now != nil {
			i.now = now
		}
	}
}

// WithHMACTicketIssuerLeeway allows small clock skew when verifying.
func WithHMACTicketIssuerLeeway(leeway time.Duration) HMACTicketIssuerOption {
	return func(i *HMACTicketIssuer) {
		if leeway >= 0 {
			i.leeway = leeway
		}
	}
}

// NewHMACTicketIssuer constructs an HS256 ticket issuer. keyID may be empty.
func NewHMACTicketIssuer(key []byte, keyID string, opts ...HMACTicketIssuerOption) (*HMACTicketIssuer, error) {
	if len(key) == 0 {
		return nil, errors.New("orchestrator: delegation ticket key must not be empty")
	}
	i := &HMACTicketIssuer{
		key:      append([]byte(nil), key...),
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
func (i *HMACTicketIssuer) KeyID() string { return i.keyID }

// Issue signs claims and returns the encoded token and absolute expiry.
func (i *HMACTicketIssuer) Issue(claims DelegationTicketClaims, ttl time.Duration) (string, time.Time, error) {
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

	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	if i.keyID != "" {
		tok.Header["kid"] = i.keyID
	}
	signed, err := tok.SignedString(i.key)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("orchestrator: sign delegation ticket: %w", err)
	}
	return signed, expiresAt, nil
}

// Verify validates signature, issuer, audience and expiry.
func (i *HMACTicketIssuer) Verify(token string) (*DelegationTicketClaims, error) {
	if strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("%w: empty token", ErrDelegationTicketInvalid)
	}
	claims := &DelegationTicketClaims{}
	parsed, err := jwt.ParseWithClaims(token, claims, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method %v", t.Method.Alg())
		}
		if i.keyID != "" {
			if kid, _ := t.Header["kid"].(string); kid != "" && kid != i.keyID {
				return nil, fmt.Errorf("unknown kid %q", kid)
			}
		}
		return i.key, nil
	},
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

func validateTicketClaims(c *DelegationTicketClaims) error {
	switch {
	case strings.TrimSpace(c.DelegationID) == "":
		return fmt.Errorf("%w: delegation_id missing", ErrDelegationTicketInvalid)
	case strings.TrimSpace(c.WorkspaceID) == "":
		return fmt.Errorf("%w: workspace_id missing", ErrDelegationTicketInvalid)
	case strings.TrimSpace(c.TargetDeviceID) == "":
		return fmt.Errorf("%w: target_device_id missing", ErrDelegationTicketInvalid)
	case strings.TrimSpace(c.ID) == "":
		return fmt.Errorf("%w: jti missing", ErrDelegationTicketInvalid)
	case c.ExpiresAt == nil:
		return fmt.Errorf("%w: exp missing", ErrDelegationTicketInvalid)
	}
	return nil
}
