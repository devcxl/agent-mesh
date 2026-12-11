package auth_test

import (
	"strings"
	"testing"

	"github.com/devcxl/agent-mesh/internal/hub/auth"
)

func envGetter(env map[string]string) func(string) string {
	return func(key string) string { return env[key] }
}

func TestLoadOIDCConfigFromEnvDisabled(t *testing.T) {
	cfg, err := auth.LoadOIDCConfigFromEnv(envGetter(nil))
	if err != nil {
		t.Fatalf("empty env must disable OIDC without error: %v", err)
	}
	if cfg.Enabled() {
		t.Fatalf("empty env produced enabled config: %+v", cfg)
	}
}

func TestLoadOIDCConfigFromEnvFull(t *testing.T) {
	cfg, err := auth.LoadOIDCConfigFromEnv(envGetter(map[string]string{
		auth.EnvOIDCIssuer:       "https://id.example.com/realms/corp/",
		auth.EnvOIDCClientID:     "agent-mesh",
		auth.EnvOIDCClientSecret: "s3cr3t",
		auth.EnvOIDCRedirectURL:  "https://hub.example.com/auth/oidc/callback",
		auth.EnvOIDCScopes:       "openid, email profile",
	}))
	if err != nil {
		t.Fatalf("full config rejected: %v", err)
	}
	if !cfg.Enabled() {
		t.Fatal("config should be enabled")
	}
	if cfg.Issuer != "https://id.example.com/realms/corp" {
		t.Fatalf("issuer not normalized: %q", cfg.Issuer)
	}
	if cfg.Audience != "agent-mesh" {
		t.Fatalf("audience should default to client id, got %q", cfg.Audience)
	}
	if cfg.ProviderAlias != "id.example.com" {
		t.Fatalf("provider alias should default to issuer host, got %q", cfg.ProviderAlias)
	}
	if got := strings.Join(cfg.Scopes, " "); got != "openid email profile" {
		t.Fatalf("scopes = %q", got)
	}
	if cfg.DiscoveryTimeout <= 0 {
		t.Fatal("discovery timeout should have a default")
	}
}

func TestLoadOIDCConfigFromEnvOverrides(t *testing.T) {
	cfg, err := auth.LoadOIDCConfigFromEnv(envGetter(map[string]string{
		auth.EnvOIDCIssuer:           "https://accounts.google.com",
		auth.EnvOIDCClientID:         "client.apps.googleusercontent.com",
		auth.EnvOIDCAudience:         "api-audience",
		auth.EnvOIDCProviderAlias:    "Google",
		auth.EnvOIDCDisplayName:      "Google Workspace",
		auth.EnvOIDCScopes:           "openid",
		auth.EnvOIDCDiscoveryTimeout: "3s",
	}))
	if err != nil {
		t.Fatalf("override config rejected: %v", err)
	}
	if cfg.Audience != "api-audience" || cfg.ProviderAlias != "google" || cfg.DisplayName != "Google Workspace" {
		t.Fatalf("overrides not applied: %+v", cfg)
	}
	if cfg.DiscoveryTimeout.String() != "3s" {
		t.Fatalf("discovery timeout = %s", cfg.DiscoveryTimeout)
	}
	if got := strings.Join(cfg.Scopes, " "); got != "openid" {
		t.Fatalf("explicit scopes should be respected, got %q", got)
	}
}

func TestLoadOIDCConfigFromEnvFailClosedMatrix(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
	}{
		{
			name: "client secret without issuer and client id",
			env:  map[string]string{auth.EnvOIDCClientSecret: "secret"},
		},
		{
			name: "issuer without client id",
			env:  map[string]string{auth.EnvOIDCIssuer: "https://id.example.com"},
		},
		{
			name: "client id without issuer",
			env:  map[string]string{auth.EnvOIDCClientID: "agent-mesh"},
		},
		{
			name: "redirect url without issuer and client id",
			env:  map[string]string{auth.EnvOIDCRedirectURL: "https://hub.example.com/cb"},
		},
		{
			name: "scopes without issuer and client id",
			env:  map[string]string{auth.EnvOIDCScopes: "openid"},
		},
		{
			name: "provider alias without issuer and client id",
			env:  map[string]string{auth.EnvOIDCProviderAlias: "corp"},
		},
		{
			name: "discovery timeout without issuer and client id",
			env:  map[string]string{auth.EnvOIDCDiscoveryTimeout: "5s"},
		},
		{
			name: "issuer is not absolute",
			env: map[string]string{
				auth.EnvOIDCIssuer:   "not-a-url",
				auth.EnvOIDCClientID: "agent-mesh",
			},
		},
		{
			name: "issuer uses an unsupported scheme",
			env: map[string]string{
				auth.EnvOIDCIssuer:   "ftp://id.example.com",
				auth.EnvOIDCClientID: "agent-mesh",
			},
		},
		{
			name: "redirect url is not absolute",
			env: map[string]string{
				auth.EnvOIDCIssuer:      "https://id.example.com",
				auth.EnvOIDCClientID:    "agent-mesh",
				auth.EnvOIDCRedirectURL: "/relative/callback",
			},
		},
		{
			name: "invalid discovery timeout",
			env: map[string]string{
				auth.EnvOIDCIssuer:           "https://id.example.com",
				auth.EnvOIDCClientID:         "agent-mesh",
				auth.EnvOIDCDiscoveryTimeout: "soon",
			},
		},
		{
			name: "zero discovery timeout",
			env: map[string]string{
				auth.EnvOIDCIssuer:           "https://id.example.com",
				auth.EnvOIDCClientID:         "agent-mesh",
				auth.EnvOIDCDiscoveryTimeout: "0s",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := auth.LoadOIDCConfigFromEnv(envGetter(tc.env))
			if err == nil {
				t.Fatalf("expected actionable error, got config %+v", cfg)
			}
			if cfg.Enabled() {
				t.Fatalf("failed config must not be enabled: %+v", cfg)
			}
		})
	}
}

func TestOIDCConfigValidate(t *testing.T) {
	if err := (auth.OIDCConfig{}).Validate(); err != nil {
		t.Fatalf("zero config must be valid (disabled): %v", err)
	}
	partial := auth.OIDCConfig{DiscoveryTimeout: 1}
	if err := partial.Validate(); err == nil {
		t.Fatal("partial config must be rejected")
	}
	if err := (auth.OIDCConfig{Issuer: "https://id.example.com", ClientID: "c"}).Validate(); err != nil {
		t.Fatalf("minimal config rejected: %v", err)
	}
}
