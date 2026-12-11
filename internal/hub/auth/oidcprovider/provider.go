package oidcprovider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
)

// Environment variables understood by [LoadOIDCConfigFromEnv]. OIDC login is
// enabled only when both [EnvOIDCIssuer] and [EnvOIDCClientID] are set; setting
// any other OIDC variable on its own fails Hub startup (fail closed).
const (
	EnvOIDCIssuer           = "AGENT_MESH_OIDC_ISSUER"
	EnvOIDCClientID         = "AGENT_MESH_OIDC_CLIENT_ID"
	EnvOIDCClientSecret     = "AGENT_MESH_OIDC_CLIENT_SECRET"
	EnvOIDCAudience         = "AGENT_MESH_OIDC_AUDIENCE"
	EnvOIDCRedirectURL      = "AGENT_MESH_OIDC_REDIRECT_URL"
	EnvOIDCScopes           = "AGENT_MESH_OIDC_SCOPES"
	EnvOIDCProviderAlias    = "AGENT_MESH_OIDC_PROVIDER_ALIAS"
	EnvOIDCDisplayName      = "AGENT_MESH_OIDC_DISPLAY_NAME"
	EnvOIDCDiscoveryTimeout = "AGENT_MESH_OIDC_DISCOVERY_TIMEOUT"
)

const (
	defaultOIDCDiscoveryTimeout = 10 * time.Second
	defaultOIDCExchangeTimeout  = 15 * time.Second
)

// OIDCConfig holds the runtime configuration for [OIDCProviderVerifier].
//
// An empty config disables OIDC login and preserves the legacy
// auth.ErrOIDCNotConfigured behavior. A partially filled config is rejected by
// [OIDCConfig.Validate] so a misconfigured Hub never starts with OIDC half-on.
type OIDCConfig struct {
	// Issuer is the provider's issuer URL, e.g. https://accounts.google.com.
	Issuer string
	// ClientID is the OIDC client (application) identifier.
	ClientID string
	// ClientSecret is optional for public clients and required by confidential
	// clients performing the authorization-code exchange.
	ClientSecret string
	// Audience overrides the aud claim checked in ID tokens. Defaults to ClientID.
	Audience string
	// RedirectURL is the redirect URI registered with the provider. Required to
	// exchange authorization codes; ID-token-only clients may leave it empty.
	RedirectURL string
	// Scopes requested during the authorization-code flow. Defaults to openid,
	// email, profile and always includes openid.
	Scopes []string
	// ProviderAlias is the value clients may send in LoginOIDCRequest.provider.
	// Defaults to the issuer host. An empty request provider is always accepted.
	ProviderAlias string
	// DisplayName is a human-readable provider label (for future UI use).
	DisplayName string
	// DiscoveryTimeout bounds provider discovery at startup.
	DiscoveryTimeout time.Duration
	// ExchangeTimeout bounds the token-endpoint round trip for authorization codes.
	ExchangeTimeout time.Duration
}

// Enabled reports whether the config describes an enabled OIDC provider.
func (c OIDCConfig) Enabled() bool {
	return strings.TrimSpace(c.Issuer) != "" && strings.TrimSpace(c.ClientID) != ""
}

// Validate rejects partial or malformed OIDC configuration. It performs no
// network I/O; discovery happens in [NewOIDCProviderVerifier].
func (c OIDCConfig) Validate() error {
	issuer := strings.TrimSpace(c.Issuer)
	clientID := strings.TrimSpace(c.ClientID)

	otherSet := strings.TrimSpace(c.ClientSecret) != "" ||
		strings.TrimSpace(c.Audience) != "" ||
		strings.TrimSpace(c.RedirectURL) != "" ||
		len(c.Scopes) > 0 ||
		strings.TrimSpace(c.ProviderAlias) != "" ||
		strings.TrimSpace(c.DisplayName) != "" ||
		c.DiscoveryTimeout != 0 ||
		c.ExchangeTimeout != 0

	if issuer == "" && clientID == "" {
		if otherSet {
			return fmt.Errorf("OIDC is partially configured: %s and %s must both be set", EnvOIDCIssuer, EnvOIDCClientID)
		}
		return nil
	}
	if issuer == "" {
		return fmt.Errorf("OIDC is partially configured: %s is required", EnvOIDCIssuer)
	}
	if clientID == "" {
		return fmt.Errorf("OIDC is partially configured: %s is required", EnvOIDCClientID)
	}
	if err := validateOIDCURL(EnvOIDCIssuer, issuer); err != nil {
		return err
	}
	if raw := strings.TrimSpace(c.RedirectURL); raw != "" {
		if err := validateOIDCURL(EnvOIDCRedirectURL, raw); err != nil {
			return err
		}
	}
	return nil
}

func validateOIDCURL(name, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return fmt.Errorf("%s must be an absolute http(s) URL, got %q", name, raw)
	}
	return nil
}

// Normalize fills defaults and canonicalizes the config. It must only be called
// after Validate succeeds.
func (c OIDCConfig) Normalize() OIDCConfig {
	c.Issuer = strings.TrimRight(strings.TrimSpace(c.Issuer), "/")
	c.ClientID = strings.TrimSpace(c.ClientID)
	c.ClientSecret = strings.TrimSpace(c.ClientSecret)
	c.Audience = strings.TrimSpace(c.Audience)
	c.RedirectURL = strings.TrimSpace(c.RedirectURL)
	c.ProviderAlias = strings.ToLower(strings.TrimSpace(c.ProviderAlias))
	c.DisplayName = strings.TrimSpace(c.DisplayName)
	if c.Audience == "" {
		c.Audience = c.ClientID
	}
	if c.DiscoveryTimeout <= 0 {
		c.DiscoveryTimeout = defaultOIDCDiscoveryTimeout
	}
	if c.ExchangeTimeout <= 0 {
		c.ExchangeTimeout = defaultOIDCExchangeTimeout
	}
	c.Scopes = normalizeOIDCScopes(c.Scopes)
	if c.ProviderAlias == "" {
		if u, err := url.Parse(c.Issuer); err == nil && u.Hostname() != "" {
			c.ProviderAlias = strings.ToLower(u.Hostname())
		}
	}
	if c.DisplayName == "" {
		c.DisplayName = c.ProviderAlias
	}
	return c
}

// LoadOIDCConfigFromEnv parses and validates OIDC configuration. It returns a
// zero config when no OIDC variable is set. Any partially configured provider
// returns an actionable error so the caller can fail Hub startup.
func LoadOIDCConfigFromEnv(getenv func(string) string) (OIDCConfig, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	cfg := OIDCConfig{
		Issuer:        strings.TrimSpace(getenv(EnvOIDCIssuer)),
		ClientID:      strings.TrimSpace(getenv(EnvOIDCClientID)),
		ClientSecret:  strings.TrimSpace(getenv(EnvOIDCClientSecret)),
		Audience:      strings.TrimSpace(getenv(EnvOIDCAudience)),
		RedirectURL:   strings.TrimSpace(getenv(EnvOIDCRedirectURL)),
		ProviderAlias: strings.TrimSpace(getenv(EnvOIDCProviderAlias)),
		DisplayName:   strings.TrimSpace(getenv(EnvOIDCDisplayName)),
		Scopes:        splitOIDCList(getenv(EnvOIDCScopes)),
	}
	if raw := strings.TrimSpace(getenv(EnvOIDCDiscoveryTimeout)); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			return OIDCConfig{}, fmt.Errorf("%s must be a positive duration, got %q", EnvOIDCDiscoveryTimeout, raw)
		}
		cfg.DiscoveryTimeout = d
	}
	if err := cfg.Validate(); err != nil {
		return OIDCConfig{}, err
	}
	if !cfg.Enabled() {
		return OIDCConfig{}, nil
	}
	return cfg.Normalize(), nil
}

func splitOIDCList(raw string) []string {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n'
	})
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if v := strings.TrimSpace(f); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func normalizeOIDCScopes(in []string) []string {
	seen := make(map[string]struct{}, len(in)+1)
	out := make([]string, 0, len(in)+1)
	add := func(s string) {
		s = strings.ToLower(strings.TrimSpace(s))
		if s == "" {
			return
		}
		if _, ok := seen[s]; ok {
			return
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	if len(in) == 0 {
		return []string{oidc.ScopeOpenID, "email", "profile"}
	}
	add(oidc.ScopeOpenID)
	for _, s := range in {
		add(s)
	}
	return out
}

// OIDCProviderVerifier verifies real OIDC ID tokens and authorization codes
// against a discovered provider. It validates issuer, audience, expiry and
// signature via go-oidc; the remote key set transparently refreshes rotated
// JWKS keys.
type OIDCProviderVerifier struct {
	cfg      OIDCConfig
	verifier *oidc.IDTokenVerifier
	oauth2   oauth2.Config
}

var _ auth.OIDCVerifier = (*OIDCProviderVerifier)(nil)

// NewOIDCProviderVerifier discovers the provider (bounded by
// OIDCConfig.DiscoveryTimeout) and builds a verifier. It fails closed on any
// discovery error so the Hub does not start with a broken OIDC endpoint.
func NewOIDCProviderVerifier(ctx context.Context, cfg OIDCConfig) (*OIDCProviderVerifier, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if !cfg.Enabled() {
		return nil, fmt.Errorf("%w: %s and %s are required", auth.ErrOIDCNotConfigured, EnvOIDCIssuer, EnvOIDCClientID)
	}
	cfg = cfg.Normalize()
	if ctx == nil {
		ctx = context.Background()
	}

	discoveryCtx, cancel := context.WithTimeout(ctx, cfg.DiscoveryTimeout)
	defer cancel()
	provider, err := oidc.NewProvider(discoveryCtx, cfg.Issuer)
	if err != nil {
		return nil, fmt.Errorf("%w: discover issuer %q: %v", auth.ErrOIDCVerificationFailed, cfg.Issuer, err)
	}

	return &OIDCProviderVerifier{
		cfg:      cfg,
		verifier: provider.Verifier(&oidc.Config{ClientID: cfg.Audience}),
		oauth2: oauth2.Config{
			ClientID:     cfg.ClientID,
			ClientSecret: cfg.ClientSecret,
			Endpoint:     provider.Endpoint(),
			RedirectURL:  cfg.RedirectURL,
			Scopes:       cfg.Scopes,
		},
	}, nil
}

// ProviderAlias returns the configured provider alias used to namespace
// external subjects.
func (v *OIDCProviderVerifier) ProviderAlias() string {
	return v.cfg.ProviderAlias
}

// Verify implements auth.OIDCVerifier. It accepts exactly one credential: either a
// raw ID token or an authorization code to exchange at the token endpoint.
func (v *OIDCProviderVerifier) Verify(ctx context.Context, req *authv1.LoginOIDCRequest) (*auth.OIDCIdentity, error) {
	if req == nil {
		return nil, fmt.Errorf("%w: nil request", auth.ErrOIDCVerificationFailed)
	}
	if err := v.checkProvider(req.GetProvider()); err != nil {
		return nil, err
	}

	rawIDToken := strings.TrimSpace(req.GetIdToken())
	code := strings.TrimSpace(req.GetAuthorizationCode())
	switch {
	case rawIDToken != "" && code != "":
		return nil, fmt.Errorf("%w: provide either id_token or authorization_code, not both", auth.ErrOIDCVerificationFailed)
	case rawIDToken == "" && code == "":
		return nil, fmt.Errorf("%w: id_token or authorization_code is required", auth.ErrOIDCVerificationFailed)
	case code != "":
		exchanged, err := v.exchangeCode(ctx, req)
		if err != nil {
			return nil, err
		}
		rawIDToken = exchanged
	}

	if ctx == nil {
		ctx = context.Background()
	}
	idToken, err := v.verifier.Verify(ctx, rawIDToken)
	if err != nil {
		// go-oidc errors never contain the raw token; they describe the failed
		// invariant (issuer, audience, expiry, signature, nonce).
		return nil, fmt.Errorf("%w: id token rejected: %v", auth.ErrOIDCVerificationFailed, err)
	}
	return v.identityFromToken(idToken)
}

func (v *OIDCProviderVerifier) checkProvider(requested string) error {
	requested = strings.ToLower(strings.TrimSpace(requested))
	if requested == "" {
		return nil
	}
	if requested != v.cfg.ProviderAlias {
		return fmt.Errorf("%w: unknown OIDC provider %q (expected %q)", auth.ErrOIDCVerificationFailed, requested, v.cfg.ProviderAlias)
	}
	return nil
}

func (v *OIDCProviderVerifier) exchangeCode(ctx context.Context, req *authv1.LoginOIDCRequest) (string, error) {
	redirectURI := strings.TrimSpace(req.GetRedirectUri())
	if v.cfg.RedirectURL != "" {
		if redirectURI != "" && redirectURI != v.cfg.RedirectURL {
			return "", fmt.Errorf("%w: redirect_uri does not match the configured %s", auth.ErrOIDCVerificationFailed, EnvOIDCRedirectURL)
		}
		redirectURI = v.cfg.RedirectURL
	}
	if redirectURI == "" {
		return "", fmt.Errorf("%w: redirect_uri is required for authorization-code login (set %s)", auth.ErrOIDCVerificationFailed, EnvOIDCRedirectURL)
	}

	if ctx == nil {
		ctx = context.Background()
	}
	exchangeCtx, cancel := context.WithTimeout(ctx, v.cfg.ExchangeTimeout)
	defer cancel()

	oauthCfg := v.oauth2
	oauthCfg.RedirectURL = redirectURI
	token, err := oauthCfg.Exchange(exchangeCtx, req.GetAuthorizationCode())
	if err != nil {
		return "", fmt.Errorf("%w: authorization code exchange failed: %v", auth.ErrOIDCVerificationFailed, err)
	}
	rawIDToken, _ := token.Extra("id_token").(string)
	if strings.TrimSpace(rawIDToken) == "" {
		return "", fmt.Errorf("%w: token endpoint did not return an id_token", auth.ErrOIDCVerificationFailed)
	}
	return rawIDToken, nil
}

func (v *OIDCProviderVerifier) identityFromToken(idToken *oidc.IDToken) (*auth.OIDCIdentity, error) {
	var claims oidcClaims
	if err := idToken.Claims(&claims); err != nil {
		return nil, fmt.Errorf("%w: decode claims: %v", auth.ErrOIDCVerificationFailed, err)
	}

	subject := strings.TrimSpace(idToken.Subject)
	if subject == "" {
		subject = strings.TrimSpace(claims.Subject)
	}
	if subject == "" {
		return nil, fmt.Errorf("%w: id token subject is empty", auth.ErrOIDCVerificationFailed)
	}

	email := normalizeEmail(claims.Email)
	if email == "" {
		return nil, fmt.Errorf("%w: id token email claim is required", auth.ErrOIDCVerificationFailed)
	}
	if !bool(claims.EmailVerified) {
		return nil, fmt.Errorf("%w: id token email is not verified", auth.ErrOIDCVerificationFailed)
	}

	displayName := strings.TrimSpace(claims.Name)
	if displayName == "" {
		displayName = strings.TrimSpace(claims.PreferredUsername)
	}
	if displayName == "" {
		displayName = email
	}

	return &auth.OIDCIdentity{
		Provider:      v.cfg.ProviderAlias,
		Subject:       subject,
		Email:         email,
		EmailVerified: true,
		DisplayName:   displayName,
	}, nil
}

// oidcClaims is the subset of ID-token claims the Hub maps onto local users.
type oidcClaims struct {
	Subject           string   `json:"sub"`
	Email             string   `json:"email"`
	EmailVerified     flexBool `json:"email_verified"`
	Name              string   `json:"name"`
	PreferredUsername string   `json:"preferred_username"`
}

// flexBool accepts the JSON bool form as well as the string forms ("true",
// "1", "yes") that some providers emit for email_verified.
type flexBool bool

func (b *flexBool) UnmarshalJSON(data []byte) error {
	raw := strings.TrimSpace(string(data))
	switch raw {
	case "true", "1":
		*b = true
		return nil
	case "false", "0", "null":
		*b = false
		return nil
	}
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "true", "1", "yes":
			*b = true
			return nil
		case "false", "0", "no", "":
			*b = false
			return nil
		}
	}
	return fmt.Errorf("unsupported email_verified value %s", raw)
}

func normalizeEmail(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}
