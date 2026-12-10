package a2a

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

const (
	// TicketIssuer is the JWT issuer written by the Hub.
	TicketIssuer = "agent-mesh-hub"
	// TicketAudience is the JWT audience expected by agent nodes.
	TicketAudience = "agent-mesh-a2a-node"
	// TicketEnvToken is the environment variable used for in-memory git
	// credential injection. It is never written to disk.
	TicketEnvToken = "AGENT_MESH_A2A_GIT_TOKEN"
	// HeartbeatInterval is the A2A heartbeat cadence (60s lease).
	HeartbeatInterval = 20 * time.Second
	// DefaultLeaseTTL is the delegation lease duration.
	DefaultLeaseTTL = 60 * time.Second
)

var (
	// ErrTicketInvalid is returned when a Delegation Ticket fails verification.
	ErrTicketInvalid = errors.New("a2a: delegation ticket invalid")
	// ErrTicketExpired is returned when a Delegation Ticket has expired.
	ErrTicketExpired = errors.New("a2a: delegation ticket expired")
	// ErrTicketAudience is returned when a ticket targets another audience.
	ErrTicketAudience = errors.New("a2a: delegation ticket audience mismatch")
	// ErrTicketTarget is returned when a ticket targets another device or workspace.
	ErrTicketTarget = errors.New("a2a: delegation ticket target mismatch")
)

// TicketClaims mirrors the Hub-issued Delegation Ticket JWT payload.
type TicketClaims struct {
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

// TicketVerifier verifies inbound Delegation Tickets.
type TicketVerifier interface {
	Verify(token string) (*TicketClaims, error)
}

// HMACVerifier verifies HS256 Delegation Tickets issued by the Hub.
type HMACVerifier struct {
	keys     map[string][]byte
	issuer   string
	audience string
	now      func() time.Time
	leeway   time.Duration
}

// HMACVerifierOption configures HMACVerifier.
type HMACVerifierOption func(*HMACVerifier)

// WithHMACVerifierIdentity overrides issuer/audience expectations.
func WithHMACVerifierIdentity(issuer, audience string) HMACVerifierOption {
	return func(v *HMACVerifier) {
		if strings.TrimSpace(issuer) != "" {
			v.issuer = issuer
		}
		if strings.TrimSpace(audience) != "" {
			v.audience = audience
		}
	}
}

// WithHMACVerifierClock overrides time.Now (deterministic tests).
func WithHMACVerifierClock(now func() time.Time) HMACVerifierOption {
	return func(v *HMACVerifier) {
		if now != nil {
			v.now = now
		}
	}
}

// WithHMACVerifierLeeway allows clock skew.
func WithHMACVerifierLeeway(leeway time.Duration) HMACVerifierOption {
	return func(v *HMACVerifier) {
		if leeway >= 0 {
			v.leeway = leeway
		}
	}
}

// NewHMACVerifier constructs a verifier with a single default key.
func NewHMACVerifier(key []byte, opts ...HMACVerifierOption) (*HMACVerifier, error) {
	if len(key) == 0 {
		return nil, errors.New("a2a: ticket verification key must not be empty")
	}
	return NewHMACVerifierWithKeys(map[string][]byte{"default": key}, opts...)
}

// NewHMACVerifierWithKeys constructs a verifier that supports key rotation.
func NewHMACVerifierWithKeys(keys map[string][]byte, opts ...HMACVerifierOption) (*HMACVerifier, error) {
	if len(keys) == 0 {
		return nil, errors.New("a2a: at least one ticket verification key is required")
	}
	copied := make(map[string][]byte, len(keys))
	for kid, key := range keys {
		if len(key) == 0 {
			return nil, fmt.Errorf("a2a: key %q is empty", kid)
		}
		copied[kid] = append([]byte(nil), key...)
	}
	v := &HMACVerifier{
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

// Verify validates signature, issuer, audience and expiry.
func (v *HMACVerifier) Verify(token string) (*TicketClaims, error) {
	if strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("%w: empty token", ErrTicketInvalid)
	}
	claims := &TicketClaims{}
	parsed, err := jwt.ParseWithClaims(token, claims, func(t *jwt.Token) (any, error) {
		// Delegation tickets are HS256-only. Reject "none" and every other
		// algorithm family before any key material is selected.
		if t.Method.Alg() != jwt.SigningMethodHS256.Alg() {
			return nil, fmt.Errorf("unexpected signing method %v", t.Method.Alg())
		}
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method %v", t.Method.Alg())
		}
		kid, _ := t.Header["kid"].(string)
		if kid != "" {
			key, ok := v.keys[kid]
			if !ok || len(key) == 0 {
				return nil, fmt.Errorf("unknown kid %q", kid)
			}
			return key, nil
		}
		// A ticket without a kid is only valid when an explicit non-empty
		// "default" key is configured. Never fall back to nil/empty key bytes:
		// golang-jwt accepts an empty HMAC key, which would let anyone forge
		// tickets against rotation-only configurations.
		key, ok := v.keys["default"]
		if !ok || len(key) == 0 {
			return nil, errors.New("ticket has no kid and no default verification key is configured")
		}
		return key, nil
	},
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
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
	switch {
	case strings.TrimSpace(claims.DelegationID) == "":
		return nil, fmt.Errorf("%w: delegation_id missing", ErrTicketInvalid)
	case strings.TrimSpace(claims.WorkspaceID) == "":
		return nil, fmt.Errorf("%w: workspace_id missing", ErrTicketInvalid)
	case strings.TrimSpace(claims.TargetDeviceID) == "":
		return nil, fmt.Errorf("%w: target_device_id missing", ErrTicketInvalid)
	case strings.TrimSpace(claims.ID) == "":
		return nil, fmt.Errorf("%w: jti missing", ErrTicketInvalid)
	case claims.ExpiresAt == nil:
		return nil, fmt.Errorf("%w: exp missing", ErrTicketInvalid)
	}
	if _, err := uuid.Parse(strings.TrimSpace(claims.DelegationID)); err != nil {
		return nil, fmt.Errorf("%w: delegation_id must be a UUID", ErrTicketInvalid)
	}
	if _, err := uuid.Parse(strings.TrimSpace(claims.ID)); err != nil {
		return nil, fmt.Errorf("%w: jti must be a UUID", ErrTicketInvalid)
	}
	if _, err := uuid.Parse(strings.TrimSpace(claims.WorkspaceID)); err != nil {
		return nil, fmt.Errorf("%w: workspace_id must be a UUID", ErrTicketInvalid)
	}
	if _, err := uuid.Parse(strings.TrimSpace(claims.TargetDeviceID)); err != nil {
		return nil, fmt.Errorf("%w: target_device_id must be a UUID", ErrTicketInvalid)
	}
	return claims, nil
}
