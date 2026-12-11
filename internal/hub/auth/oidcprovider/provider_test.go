package oidcprovider_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
	"github.com/devcxl/agent-mesh/internal/hub/auth/oidcprovider"
)

// oidcTestProvider is a minimal, self-contained OIDC provider backed by an
// httptest server and an RSA test key. It serves discovery + JWKS and can
// return a signed ID token from its token endpoint for code-exchange tests.
type oidcTestProvider struct {
	t      *testing.T
	server *httptest.Server
	key    *rsa.PrivateKey
	kid    string

	issuerOverride string

	mu            sync.Mutex
	tokenStatus   int
	tokenBody     string
	tokenIDToken  string
	lastTokenForm url.Values
	lastClientID  string
}

func newOIDCTestProvider(t *testing.T) *oidcTestProvider {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	p := &oidcTestProvider{t: t, key: key, kid: "test-key-1"}

	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", p.handleDiscovery)
	mux.HandleFunc("/keys", p.handleJWKS)
	mux.HandleFunc("/token", p.handleToken)
	p.server = httptest.NewServer(mux)
	t.Cleanup(p.server.Close)
	return p
}

func (p *oidcTestProvider) issuer() string {
	if p.issuerOverride != "" {
		return p.issuerOverride
	}
	return p.server.URL
}

func (p *oidcTestProvider) config() oidcprovider.OIDCConfig {
	return oidcprovider.OIDCConfig{
		Issuer:       p.issuer(),
		ClientID:     "client-123",
		ClientSecret: "client-secret",
	}
}

func (p *oidcTestProvider) handleDiscovery(w http.ResponseWriter, r *http.Request) {
	doc := map[string]any{
		"issuer":                                p.issuer(),
		"authorization_endpoint":                p.server.URL + "/authorize",
		"token_endpoint":                        p.server.URL + "/token",
		"jwks_uri":                              p.server.URL + "/keys",
		"response_types_supported":              []string{"code", "id_token"},
		"subject_types_supported":               []string{"public"},
		"id_token_signing_alg_values_supported": []string{"RS256"},
		"grant_types_supported":                 []string{"authorization_code"},
		"token_endpoint_auth_methods_supported": []string{"client_secret_basic", "client_secret_post"},
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(doc); err != nil {
		p.t.Errorf("encode discovery: %v", err)
	}
}

func (p *oidcTestProvider) handleJWKS(w http.ResponseWriter, r *http.Request) {
	eBytes := big.NewInt(int64(p.key.PublicKey.E)).Bytes()
	jwks := map[string]any{
		"keys": []map[string]any{{
			"kty": "RSA",
			"kid": p.kid,
			"use": "sig",
			"alg": "RS256",
			"n":   base64.RawURLEncoding.EncodeToString(p.key.PublicKey.N.Bytes()),
			"e":   base64.RawURLEncoding.EncodeToString(eBytes),
		}},
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(jwks); err != nil {
		p.t.Errorf("encode jwks: %v", err)
	}
}

func (p *oidcTestProvider) handleToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	p.mu.Lock()
	p.lastTokenForm = r.PostForm
	status := p.tokenStatus
	body := p.tokenBody
	idToken := p.tokenIDToken
	clientID, _, _ := r.BasicAuth()
	if clientID == "" {
		clientID = r.PostForm.Get("client_id")
	}
	p.lastClientID = clientID
	p.mu.Unlock()

	if status != 0 && status != http.StatusOK {
		http.Error(w, "token endpoint failure", status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if body != "" {
		_, _ = w.Write([]byte(body))
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"access_token": "access-token-1",
		"token_type":   "Bearer",
		"expires_in":   3600,
		"id_token":     idToken,
	})
}

func (p *oidcTestProvider) setTokenResponse(idToken string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tokenIDToken = idToken
}

func (p *oidcTestProvider) setTokenFailure(status int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tokenStatus = status
}

func (p *oidcTestProvider) lastForm() url.Values {
	p.mu.Lock()
	defer p.mu.Unlock()
	clone := url.Values{}
	for k, v := range p.lastTokenForm {
		clone[k] = append([]string(nil), v...)
	}
	return clone
}

func (p *oidcTestProvider) lastClient() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lastClientID
}

func (p *oidcTestProvider) baseClaims(audience string) jwt.MapClaims {
	now := time.Now()
	return jwt.MapClaims{
		"iss":            p.issuer(),
		"aud":            audience,
		"sub":            "subject-123",
		"email":          "user@example.com",
		"email_verified": true,
		"name":           "OIDC User",
		"iat":            now.Unix(),
		"exp":            now.Add(time.Hour).Unix(),
	}
}

func (p *oidcTestProvider) sign(claims jwt.MapClaims) string {
	p.t.Helper()
	return signJWT(p.t, p.key, p.kid, claims)
}

func signJWT(t *testing.T, key *rsa.PrivateKey, kid string, claims jwt.MapClaims) string {
	t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	token.Header["kid"] = kid
	signed, err := token.SignedString(key)
	if err != nil {
		t.Fatalf("sign token: %v", err)
	}
	return signed
}

func newVerifier(t *testing.T, cfg oidcprovider.OIDCConfig) *oidcprovider.OIDCProviderVerifier {
	t.Helper()
	v, err := oidcprovider.NewOIDCProviderVerifier(context.Background(), cfg)
	if err != nil {
		t.Fatalf("NewOIDCProviderVerifier: %v", err)
	}
	return v
}

func TestOIDCProviderVerifierValidIDToken(t *testing.T) {
	p := newOIDCTestProvider(t)
	v := newVerifier(t, p.config())

	ident, err := v.Verify(context.Background(), &authv1.LoginOIDCRequest{
		IdToken: p.sign(p.baseClaims("client-123")),
	})
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if ident.Subject != "subject-123" || ident.Email != "user@example.com" || !ident.EmailVerified {
		t.Fatalf("unexpected identity: %+v", ident)
	}
	if ident.Provider == "" || ident.DisplayName != "OIDC User" {
		t.Fatalf("provider/display name not mapped: %+v", ident)
	}
}

func TestOIDCProviderVerifierStringEmailVerified(t *testing.T) {
	p := newOIDCTestProvider(t)
	v := newVerifier(t, p.config())

	for _, value := range []any{"true", "True", "1", "yes"} {
		claims := p.baseClaims("client-123")
		claims["email_verified"] = value
		if _, err := v.Verify(context.Background(), &authv1.LoginOIDCRequest{IdToken: p.sign(claims)}); err != nil {
			t.Fatalf("email_verified=%v should pass: %v", value, err)
		}
	}
}

func TestOIDCProviderVerifierRejections(t *testing.T) {
	p := newOIDCTestProvider(t)

	otherKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate second key: %v", err)
	}

	expired := p.baseClaims("client-123")
	now := time.Now()
	expired["iat"] = now.Add(-2 * time.Hour).Unix()
	expired["exp"] = now.Add(-time.Hour).Unix()

	unverifiedBool := p.baseClaims("client-123")
	unverifiedBool["email_verified"] = false
	unverifiedString := p.baseClaims("client-123")
	unverifiedString["email_verified"] = "false"

	noEmail := p.baseClaims("client-123")
	delete(noEmail, "email")

	emptyEmail := p.baseClaims("client-123")
	emptyEmail["email"] = ""

	noSubject := p.baseClaims("client-123")
	delete(noSubject, "sub")

	wrongIssuer := p.baseClaims("client-123")
	wrongIssuer["iss"] = "https://evil.example.com"

	wrongAudience := p.baseClaims("other-client")

	unknownKid := p.baseClaims("client-123")

	tests := []struct {
		name    string
		build   func() *authv1.LoginOIDCRequest
		wantErr bool
	}{
		{
			name:    "expired",
			build:   func() *authv1.LoginOIDCRequest { return &authv1.LoginOIDCRequest{IdToken: p.sign(expired)} },
			wantErr: true,
		},
		{
			name:    "wrong issuer",
			build:   func() *authv1.LoginOIDCRequest { return &authv1.LoginOIDCRequest{IdToken: p.sign(wrongIssuer)} },
			wantErr: true,
		},
		{
			name:    "wrong audience",
			build:   func() *authv1.LoginOIDCRequest { return &authv1.LoginOIDCRequest{IdToken: p.sign(wrongAudience)} },
			wantErr: true,
		},
		{
			name: "wrong signature",
			build: func() *authv1.LoginOIDCRequest {
				// Same kid as the JWKS entry, but signed by a different key.
				return &authv1.LoginOIDCRequest{IdToken: signJWT(t, otherKey, p.kid, p.baseClaims("client-123"))}
			},
			wantErr: true,
		},
		{
			name: "unknown kid",
			build: func() *authv1.LoginOIDCRequest {
				return &authv1.LoginOIDCRequest{IdToken: signJWT(t, p.key, "missing-kid", unknownKid)}
			},
			wantErr: true,
		},
		{
			name:    "email_verified false bool",
			build:   func() *authv1.LoginOIDCRequest { return &authv1.LoginOIDCRequest{IdToken: p.sign(unverifiedBool)} },
			wantErr: true,
		},
		{
			name:    "email_verified false string",
			build:   func() *authv1.LoginOIDCRequest { return &authv1.LoginOIDCRequest{IdToken: p.sign(unverifiedString)} },
			wantErr: true,
		},
		{
			name:    "missing email",
			build:   func() *authv1.LoginOIDCRequest { return &authv1.LoginOIDCRequest{IdToken: p.sign(noEmail)} },
			wantErr: true,
		},
		{
			name:    "empty email",
			build:   func() *authv1.LoginOIDCRequest { return &authv1.LoginOIDCRequest{IdToken: p.sign(emptyEmail)} },
			wantErr: true,
		},
		{
			name:    "missing subject",
			build:   func() *authv1.LoginOIDCRequest { return &authv1.LoginOIDCRequest{IdToken: p.sign(noSubject)} },
			wantErr: true,
		},
		{
			name:    "no credential",
			build:   func() *authv1.LoginOIDCRequest { return &authv1.LoginOIDCRequest{} },
			wantErr: true,
		},
		{
			name: "ambiguous credentials",
			build: func() *authv1.LoginOIDCRequest {
				return &authv1.LoginOIDCRequest{IdToken: p.sign(p.baseClaims("client-123")), AuthorizationCode: "code"}
			},
			wantErr: true,
		},
		{
			name: "provider alias mismatch",
			build: func() *authv1.LoginOIDCRequest {
				return &authv1.LoginOIDCRequest{Provider: "github", IdToken: p.sign(p.baseClaims("client-123"))}
			},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v := newVerifier(t, p.config())
			_, err := v.Verify(context.Background(), tc.build())
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected verification failure, got nil")
				}
				if !strings.Contains(err.Error(), "oidc") && !strings.Contains(err.Error(), "OIDC") {
					t.Fatalf("error should be wrapped as OIDC verification failure: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected verification failure: %v", err)
			}
		})
	}
}

func TestOIDCProviderVerifierProviderAlias(t *testing.T) {
	p := newOIDCTestProvider(t)
	cfg := p.config()
	cfg.ProviderAlias = "Corp"

	v := newVerifier(t, cfg)
	token := p.sign(p.baseClaims("client-123"))

	// Empty alias is accepted.
	if _, err := v.Verify(context.Background(), &authv1.LoginOIDCRequest{IdToken: token}); err != nil {
		t.Fatalf("empty provider should be accepted: %v", err)
	}
	// Matching alias (case-insensitive) is accepted and namespaced.
	ident, err := v.Verify(context.Background(), &authv1.LoginOIDCRequest{Provider: "corp", IdToken: token})
	if err != nil {
		t.Fatalf("matching alias should be accepted: %v", err)
	}
	if ident.Provider != "corp" {
		t.Fatalf("provider = %q, want corp", ident.Provider)
	}
	// Mismatch is rejected.
	if _, err := v.Verify(context.Background(), &authv1.LoginOIDCRequest{Provider: "other", IdToken: token}); err == nil {
		t.Fatal("mismatched provider alias must be rejected")
	}
}

func TestOIDCProviderVerifierAuthorizationCodeExchange(t *testing.T) {
	p := newOIDCTestProvider(t)
	p.setTokenResponse(p.sign(p.baseClaims("client-123")))

	cfg := p.config() // RedirectURL intentionally empty: taken from the request.
	v := newVerifier(t, cfg)

	ident, err := v.Verify(context.Background(), &authv1.LoginOIDCRequest{
		AuthorizationCode: "auth-code-1",
		RedirectUri:       "https://hub.example.com/auth/oidc/callback",
	})
	if err != nil {
		t.Fatalf("code exchange Verify: %v", err)
	}
	if ident.Subject != "subject-123" {
		t.Fatalf("unexpected identity: %+v", ident)
	}

	form := p.lastForm()
	if got := form.Get("code"); got != "auth-code-1" {
		t.Fatalf("token endpoint code = %q, want auth-code-1", got)
	}
	if got := form.Get("grant_type"); got != "authorization_code" {
		t.Fatalf("grant_type = %q", got)
	}
	if got := form.Get("redirect_uri"); got != "https://hub.example.com/auth/oidc/callback" {
		t.Fatalf("redirect_uri = %q", got)
	}
	if got := p.lastClient(); got != "client-123" {
		t.Fatalf("client_id = %q", got)
	}
}

func TestOIDCProviderVerifierCodeExchangeFailures(t *testing.T) {
	t.Run("token endpoint error", func(t *testing.T) {
		p := newOIDCTestProvider(t)
		p.setTokenFailure(http.StatusInternalServerError)
		v := newVerifier(t, p.config())
		_, err := v.Verify(context.Background(), &authv1.LoginOIDCRequest{
			AuthorizationCode: "auth-code-1",
			RedirectUri:       "https://hub.example.com/callback",
		})
		if err == nil {
			t.Fatal("expected token endpoint failure")
		}
	})

	t.Run("missing id_token", func(t *testing.T) {
		p := newOIDCTestProvider(t)
		p.setTokenResponse("")
		v := newVerifier(t, p.config())
		_, err := v.Verify(context.Background(), &authv1.LoginOIDCRequest{
			AuthorizationCode: "auth-code-1",
			RedirectUri:       "https://hub.example.com/callback",
		})
		if err == nil {
			t.Fatal("expected missing id_token failure")
		}
	})

	t.Run("missing redirect uri", func(t *testing.T) {
		p := newOIDCTestProvider(t)
		v := newVerifier(t, p.config())
		_, err := v.Verify(context.Background(), &authv1.LoginOIDCRequest{AuthorizationCode: "auth-code-1"})
		if err == nil {
			t.Fatal("expected missing redirect_uri failure")
		}
	})

	t.Run("redirect uri mismatch with configured value", func(t *testing.T) {
		p := newOIDCTestProvider(t)
		cfg := p.config()
		cfg.RedirectURL = "https://hub.example.com/callback"
		v := newVerifier(t, cfg)
		_, err := v.Verify(context.Background(), &authv1.LoginOIDCRequest{
			AuthorizationCode: "auth-code-1",
			RedirectUri:       "https://evil.example.com/callback",
		})
		if err == nil {
			t.Fatal("expected redirect_uri mismatch failure")
		}
	})
}

func TestNewOIDCProviderVerifierRejectsMissingConfig(t *testing.T) {
	if _, err := oidcprovider.NewOIDCProviderVerifier(context.Background(), oidcprovider.OIDCConfig{}); err == nil {
		t.Fatal("empty config must be rejected")
	}
	if _, err := oidcprovider.NewOIDCProviderVerifier(context.Background(), oidcprovider.OIDCConfig{Issuer: "https://issuer.example.com"}); err == nil {
		t.Fatal("missing client id must be rejected")
	}
}

func TestNewOIDCProviderVerifierDiscoveryFailure(t *testing.T) {
	p := newOIDCTestProvider(t)
	cfg := p.config()
	cfg.Issuer = p.server.URL + "/does-not-exist"
	if _, err := oidcprovider.NewOIDCProviderVerifier(context.Background(), cfg); err == nil {
		t.Fatal("discovery against a non-provider endpoint must fail closed")
	}
}

func TestLoginOIDCDoesNotLinkUnverifiedOrExistingEmail(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	ctx := context.Background()

	email := "collision-" + uuid.NewString() + "@example.invalid"
	existingID := uuid.New()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			`INSERT INTO users (id, email, display_name, system_role) VALUES ($1, $2, 'Existing', 'member')`,
			existingID, email,
		)
		return err
	}); err != nil {
		t.Fatalf("seed existing local user: %v", err)
	}
	t.Cleanup(func() {
		_ = db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `DELETE FROM users WHERE id = $1`, existingID)
			return err
		})
	})

	jwtMgr, err := auth.NewJWTManager([]byte("oidc-linking-jwt-signing-key-32b"))
	if err != nil {
		t.Fatalf("NewJWTManager: %v", err)
	}
	verifier := &auth.StaticOIDCVerifier{Identities: map[string]auth.OIDCIdentity{
		"oidc:link-token": {
			Provider:      "oidc",
			Subject:       "subject-" + uuid.NewString(),
			Email:         email,
			EmailVerified: true,
		},
	}}
	svc, err := auth.NewService(appPool, jwtMgr, auth.WithOIDCVerifier(verifier))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	_, err = svc.LoginOIDC(ctx, connect.NewRequest(&authv1.LoginOIDCRequest{
		Provider: "oidc",
		IdToken:  "link-token",
	}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("OIDC login with an existing local email got %v, want CodeFailedPrecondition", err)
	}
}
