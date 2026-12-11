package oidcprovider_test

import (
	"strings"
	"testing"

	"github.com/devcxl/agent-mesh/internal/hub/auth/oidcprovider"
)

func envGetter(env map[string]string) func(string) string {
	return func(key string) string { return env[key] }
}

func TestLoadOIDCConfigFromEnvDisabled(t *testing.T) {
	cfg, err := oidcprovider.LoadOIDCConfigFromEnv(envGetter(nil))
	if err != nil {
		t.Fatalf("empty env must disable OIDC without error: %v", err)
	}
	if cfg.Enabled() {
		t.Fatalf("empty env produced enabled config: %+v", cfg)
	}
}

func TestLoadOIDCConfigFromEnvFull(t *testing.T) {
	cfg, err := oidcprovider.LoadOIDCConfigFromEnv(envGetter(map[string]string{
		oidcprovider.EnvOIDCIssuer:       "https://id.example.com/realms/corp/",
		oidcprovider.EnvOIDCClientID:     "agent-mesh",
		oidcprovider.EnvOIDCClientSecret: "s3cr3t",
		oidcprovider.EnvOIDCRedirectURL:  "https://hub.example.com/auth/oidc/callback",
		oidcprovider.EnvOIDCScopes:       "openid, email profile",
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
	cfg, err := oidcprovider.LoadOIDCConfigFromEnv(envGetter(map[string]string{
		oidcprovider.EnvOIDCIssuer:           "https://accounts.google.com",
		oidcprovider.EnvOIDCClientID:         "client.apps.googleusercontent.com",
		oidcprovider.EnvOIDCAudience:         "api-audience",
		oidcprovider.EnvOIDCProviderAlias:    "Google",
		oidcprovider.EnvOIDCDisplayName:      "Google Workspace",
		oidcprovider.EnvOIDCScopes:           "openid",
		oidcprovider.EnvOIDCDiscoveryTimeout: "3s",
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
			env:  map[string]string{oidcprovider.EnvOIDCClientSecret: "secret"},
		},
		{
			name: "issuer without client id",
			env:  map[string]string{oidcprovider.EnvOIDCIssuer: "https://id.example.com"},
		},
		{
			name: "client id without issuer",
			env:  map[string]string{oidcprovider.EnvOIDCClientID: "agent-mesh"},
		},
		{
			name: "redirect url without issuer and client id",
			env:  map[string]string{oidcprovider.EnvOIDCRedirectURL: "https://hub.example.com/cb"},
		},
		{
			name: "scopes without issuer and client id",
			env:  map[string]string{oidcprovider.EnvOIDCScopes: "openid"},
		},
		{
			name: "provider alias without issuer and client id",
			env:  map[string]string{oidcprovider.EnvOIDCProviderAlias: "corp"},
		},
		{
			name: "discovery timeout without issuer and client id",
			env:  map[string]string{oidcprovider.EnvOIDCDiscoveryTimeout: "5s"},
		},
		{
			name: "issuer is not absolute",
			env: map[string]string{
				oidcprovider.EnvOIDCIssuer:   "not-a-url",
				oidcprovider.EnvOIDCClientID: "agent-mesh",
			},
		},
		{
			name: "issuer uses an unsupported scheme",
			env: map[string]string{
				oidcprovider.EnvOIDCIssuer:   "ftp://id.example.com",
				oidcprovider.EnvOIDCClientID: "agent-mesh",
			},
		},
		{
			name: "redirect url is not absolute",
			env: map[string]string{
				oidcprovider.EnvOIDCIssuer:      "https://id.example.com",
				oidcprovider.EnvOIDCClientID:    "agent-mesh",
				oidcprovider.EnvOIDCRedirectURL: "/relative/callback",
			},
		},
		{
			name: "invalid discovery timeout",
			env: map[string]string{
				oidcprovider.EnvOIDCIssuer:           "https://id.example.com",
				oidcprovider.EnvOIDCClientID:         "agent-mesh",
				oidcprovider.EnvOIDCDiscoveryTimeout: "soon",
			},
		},
		{
			name: "zero discovery timeout",
			env: map[string]string{
				oidcprovider.EnvOIDCIssuer:           "https://id.example.com",
				oidcprovider.EnvOIDCClientID:         "agent-mesh",
				oidcprovider.EnvOIDCDiscoveryTimeout: "0s",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := oidcprovider.LoadOIDCConfigFromEnv(envGetter(tc.env))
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
	if err := (oidcprovider.OIDCConfig{}).Validate(); err != nil {
		t.Fatalf("zero config must be valid (disabled): %v", err)
	}
	partial := oidcprovider.OIDCConfig{DiscoveryTimeout: 1}
	if err := partial.Validate(); err == nil {
		t.Fatal("partial config must be rejected")
	}
	if err := (oidcprovider.OIDCConfig{Issuer: "https://id.example.com", ClientID: "c"}).Validate(); err != nil {
		t.Fatalf("minimal config rejected: %v", err)
	}
}
