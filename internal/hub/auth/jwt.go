package auth

import (
	"errors"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

const (
	// AccessTokenTTL is the fixed 15-minute lifetime of user access JWTs.
	AccessTokenTTL = 15 * time.Minute
	// DefaultDeviceTokenTTL is the default lifetime of WireGuard device session JWTs.
	DefaultDeviceTokenTTL = 30 * 24 * time.Hour
	// DefaultRefreshTokenTTL is the default lifetime of opaque refresh tokens.
	DefaultRefreshTokenTTL = 30 * 24 * time.Hour

	TokenTypeAccess = "access"
	TokenTypeDevice = "device"

	defaultIssuer = "agent-mesh-hub"
)

var (
	ErrInvalidSigningKey = errors.New("auth: JWT signing key must not be empty")
	ErrInvalidToken      = errors.New("auth: invalid or expired JWT")
	ErrWrongTokenType    = errors.New("auth: unexpected JWT token type")
)

// AccessTokenClaims holds the verified claims of a user access JWT.
type AccessTokenClaims struct {
	UserID             uuid.UUID  `json:"-"`
	DeviceID           *uuid.UUID `json:"-"`
	RawDeviceID        string     `json:"did,omitempty"`
	UserTokenVersion   int32      `json:"u_ver"`
	DeviceTokenVersion int32      `json:"d_ver,omitempty"`
	Type               string     `json:"typ"`
	jwt.RegisteredClaims
}

// DeviceTokenClaims holds the verified claims of a WireGuard node session JWT.
type DeviceTokenClaims struct {
	DeviceID           uuid.UUID `json:"-"`
	RawDeviceID        string    `json:"did"`
	DeviceTokenVersion int32     `json:"d_ver"`
	Type               string    `json:"typ"`
	jwt.RegisteredClaims
}

// JWTOption customizes JWTManager construction.
type JWTOption func(*JWTManager)

// WithIssuer overrides the JWT `iss` claim (defaults to "agent-mesh-hub").
func WithIssuer(issuer string) JWTOption {
	return func(m *JWTManager) {
		if issuer != "" {
			m.issuer = issuer
		}
	}
}

// WithAccessTTL overrides the access token TTL (defaults to 15m).
func WithAccessTTL(ttl time.Duration) JWTOption {
	return func(m *JWTManager) {
		if ttl > 0 {
			m.accessTTL = ttl
		}
	}
}

// WithDeviceTTL overrides the device token TTL (defaults to 30d).
func WithDeviceTTL(ttl time.Duration) JWTOption {
	return func(m *JWTManager) {
		if ttl > 0 {
			m.deviceTTL = ttl
		}
	}
}

// WithClock overrides the clock used for token issuance and verification.
func WithClock(now func() time.Time) JWTOption {
	return func(m *JWTManager) {
		if now != nil {
			m.now = now
		}
	}
}

// JWTManager issues and verifies HS256 access and device JWTs.
type JWTManager struct {
	signingKey []byte
	issuer     string
	accessTTL  time.Duration
	deviceTTL  time.Duration
	now        func() time.Time
}

// NewJWTManager constructs a JWTManager with a copy of signingKey.
func NewJWTManager(signingKey []byte, opts ...JWTOption) (*JWTManager, error) {
	if len(signingKey) == 0 {
		return nil, ErrInvalidSigningKey
	}
	keyCopy := make([]byte, len(signingKey))
	copy(keyCopy, signingKey)

	m := &JWTManager{
		signingKey: keyCopy,
		issuer:     defaultIssuer,
		accessTTL:  AccessTokenTTL,
		deviceTTL:  DefaultDeviceTokenTTL,
		now:        time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	return m, nil
}

// IssueAccessToken signs a 15-minute access JWT with sub, optional did, u_ver, d_ver, and typ="access".
func (m *JWTManager) IssueAccessToken(
	userID uuid.UUID,
	deviceID *uuid.UUID,
	userTokenVersion int32,
	deviceTokenVersion int32,
) (string, time.Time, error) {
	if userID == uuid.Nil {
		return "", time.Time{}, fmt.Errorf("%w: user_id must not be nil", ErrInvalidToken)
	}
	if userTokenVersion < 1 {
		return "", time.Time{}, fmt.Errorf("%w: user token_version must be >= 1", ErrInvalidToken)
	}
	var rawDID string
	if deviceID != nil {
		if *deviceID == uuid.Nil {
			return "", time.Time{}, fmt.Errorf("%w: device_id must not be nil", ErrInvalidToken)
		}
		if deviceTokenVersion < 1 {
			return "", time.Time{}, fmt.Errorf("%w: device auth_token_version must be >= 1", ErrInvalidToken)
		}
		rawDID = deviceID.String()
	}

	now := m.now().UTC()
	exp := now.Add(m.accessTTL)
	claims := AccessTokenClaims{
		RawDeviceID:        rawDID,
		UserTokenVersion:   userTokenVersion,
		DeviceTokenVersion: deviceTokenVersion,
		Type:               TokenTypeAccess,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    m.issuer,
			Subject:   userID.String(),
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(exp),
			ID:        uuid.NewString(),
		},
	}

	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, err := tok.SignedString(m.signingKey)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("auth: sign access token: %w", err)
	}
	return signed, exp, nil
}

// VerifyAccessToken validates signature, expiration, issuer, and typ="access".
func (m *JWTManager) VerifyAccessToken(tokenString string) (AccessTokenClaims, error) {
	var claims AccessTokenClaims
	if tokenString == "" {
		return claims, ErrInvalidToken
	}

	parsed, err := jwt.ParseWithClaims(
		tokenString,
		&claims,
		func(t *jwt.Token) (any, error) {
			if t.Method != jwt.SigningMethodHS256 {
				return nil, fmt.Errorf("%w: unexpected signing method %v", ErrInvalidToken, t.Header["alg"])
			}
			return m.signingKey, nil
		},
		jwt.WithTimeFunc(m.now),
		jwt.WithIssuer(m.issuer),
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
	)
	if err != nil || !parsed.Valid {
		if err != nil {
			return AccessTokenClaims{}, fmt.Errorf("%w: %v", ErrInvalidToken, err)
		}
		return AccessTokenClaims{}, ErrInvalidToken
	}

	if claims.Type != TokenTypeAccess {
		return AccessTokenClaims{}, fmt.Errorf("%w: got %q, want %q", ErrWrongTokenType, claims.Type, TokenTypeAccess)
	}

	uid, err := uuid.Parse(claims.Subject)
	if err != nil || uid == uuid.Nil {
		return AccessTokenClaims{}, fmt.Errorf("%w: invalid sub claim", ErrInvalidToken)
	}
	claims.UserID = uid

	if claims.UserTokenVersion < 1 {
		return AccessTokenClaims{}, fmt.Errorf("%w: invalid u_ver claim", ErrInvalidToken)
	}

	if claims.RawDeviceID != "" {
		did, err := uuid.Parse(claims.RawDeviceID)
		if err != nil || did == uuid.Nil {
			return AccessTokenClaims{}, fmt.Errorf("%w: invalid did claim", ErrInvalidToken)
		}
		if claims.DeviceTokenVersion < 1 {
			return AccessTokenClaims{}, fmt.Errorf("%w: invalid d_ver claim", ErrInvalidToken)
		}
		claims.DeviceID = &did
	}

	return claims, nil
}

// IssueDeviceToken signs a WireGuard device session JWT with did, d_ver, and typ="device".
// Signature matches #11's DeviceTokenIssuer interface.
func (m *JWTManager) IssueDeviceToken(deviceID uuid.UUID, authTokenVersion int32) (string, error) {
	if deviceID == uuid.Nil {
		return "", fmt.Errorf("%w: device_id must not be nil", ErrInvalidToken)
	}
	if authTokenVersion < 1 {
		return "", fmt.Errorf("%w: auth_token_version must be >= 1", ErrInvalidToken)
	}

	now := m.now().UTC()
	exp := now.Add(m.deviceTTL)
	didStr := deviceID.String()
	claims := DeviceTokenClaims{
		RawDeviceID:        didStr,
		DeviceTokenVersion: authTokenVersion,
		Type:               TokenTypeDevice,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    m.issuer,
			Subject:   didStr,
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(exp),
			ID:        uuid.NewString(),
		},
	}

	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, err := tok.SignedString(m.signingKey)
	if err != nil {
		return "", fmt.Errorf("auth: sign device token: %w", err)
	}
	return signed, nil
}

// VerifyDeviceToken validates signature, expiration, issuer, and typ="device".
func (m *JWTManager) VerifyDeviceToken(tokenString string) (DeviceTokenClaims, error) {
	var claims DeviceTokenClaims
	if tokenString == "" {
		return claims, ErrInvalidToken
	}

	parsed, err := jwt.ParseWithClaims(
		tokenString,
		&claims,
		func(t *jwt.Token) (any, error) {
			if t.Method != jwt.SigningMethodHS256 {
				return nil, fmt.Errorf("%w: unexpected signing method %v", ErrInvalidToken, t.Header["alg"])
			}
			return m.signingKey, nil
		},
		jwt.WithTimeFunc(m.now),
		jwt.WithIssuer(m.issuer),
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
	)
	if err != nil || !parsed.Valid {
		if err != nil {
			return DeviceTokenClaims{}, fmt.Errorf("%w: %v", ErrInvalidToken, err)
		}
		return DeviceTokenClaims{}, ErrInvalidToken
	}

	if claims.Type != TokenTypeDevice {
		return DeviceTokenClaims{}, fmt.Errorf("%w: got %q, want %q", ErrWrongTokenType, claims.Type, TokenTypeDevice)
	}

	did, err := uuid.Parse(claims.RawDeviceID)
	if err != nil || did == uuid.Nil {
		return DeviceTokenClaims{}, fmt.Errorf("%w: invalid did claim", ErrInvalidToken)
	}
	if claims.DeviceTokenVersion < 1 {
		return DeviceTokenClaims{}, fmt.Errorf("%w: invalid d_ver claim", ErrInvalidToken)
	}
	claims.DeviceID = did
	return claims, nil
}
