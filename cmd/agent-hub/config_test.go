package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"io/fs"
	"strings"
	"testing"

	sqlfs "github.com/devcxl/agent-mesh/sql"
)

func TestLoadConfigMemoryExtractorDefaults(t *testing.T) {
	t.Setenv("AGENT_MESH_MEMORY_EXTRACTOR", "")
	t.Setenv("AGENT_MESH_MEMORY_MODEL_ID", "")
	t.Setenv("AGENT_MESH_MEMORY_MODEL_CODE", "")
	t.Setenv("AGENT_MESH_MEMORY_PROVIDER", "")

	cfg := LoadConfigFromEnv()
	if cfg.MemoryExtractor != "deterministic" {
		t.Fatalf("default extractor = %q, want deterministic", cfg.MemoryExtractor)
	}
	if cfg.MemoryModelID != "" || cfg.MemoryModelCode != "" || cfg.MemoryProvider != "" {
		t.Fatalf("default memory model refs must be empty: %+v", cfg)
	}
}

func TestLoadConfigMemoryExtractorLLM(t *testing.T) {
	t.Setenv("AGENT_MESH_MEMORY_EXTRACTOR", "LLM")
	t.Setenv("AGENT_MESH_MEMORY_MODEL_ID", "  0190f2a1-1111-7222-8333-444455556666 ")
	t.Setenv("AGENT_MESH_MEMORY_MODEL_CODE", " deepseek-v4.1-flash ")
	t.Setenv("AGENT_MESH_MEMORY_PROVIDER", " opencode ")

	cfg := LoadConfigFromEnv()
	if cfg.MemoryExtractor != "llm" {
		t.Fatalf("extractor = %q, want llm", cfg.MemoryExtractor)
	}
	if cfg.MemoryModelID != "0190f2a1-1111-7222-8333-444455556666" {
		t.Fatalf("model id not trimmed: %q", cfg.MemoryModelID)
	}
	if cfg.MemoryModelCode != "deepseek-v4.1-flash" || cfg.MemoryProvider != "opencode" {
		t.Fatalf("unexpected refs: code=%q provider=%q", cfg.MemoryModelCode, cfg.MemoryProvider)
	}
}

func TestValidateServeA2ATicketKey(t *testing.T) {
	base := Config{
		DatabaseURL:     "postgres://example.invalid/db",
		JWTSigningKey:   strings.Repeat("k", 32),
		StorageBackend:  "local",
		MemoryExtractor: "deterministic",
	}
	// Empty A2A key is allowed and disables issuance.
	if err := base.ValidateServe(); err != nil {
		t.Fatalf("empty A2A key rejected: %v", err)
	}
	base.A2ATicketKey = "short"
	if err := base.ValidateServe(); err == nil {
		t.Fatal("short A2A ticket key must be rejected")
	}
	base.A2ATicketKey = strings.Repeat("a", 32)
	if err := base.ValidateServe(); err != nil {
		t.Fatalf("valid A2A key rejected: %v", err)
	}
}

func TestValidateServeA2AEd25519Key(t *testing.T) {
	base := Config{
		DatabaseURL:     "postgres://example.invalid/db",
		JWTSigningKey:   strings.Repeat("k", 32),
		StorageBackend:  "local",
		MemoryExtractor: "deterministic",
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_ = pub

	base.A2ATicketEd25519PrivateKey = base64.StdEncoding.EncodeToString(priv)
	if err := base.ValidateServe(); err != nil {
		t.Fatalf("valid Ed25519 key rejected: %v", err)
	}

	for _, bad := range []string{
		"not-base64",
		base64.StdEncoding.EncodeToString(priv[:31]),
	} {
		base.A2ATicketEd25519PrivateKey = bad
		if err := base.ValidateServe(); err == nil {
			t.Fatalf("malformed Ed25519 key %q accepted", bad)
		}
	}

	// Ed25519 wins at selection time even when the legacy key is also valid.
	base.A2ATicketEd25519PrivateKey = base64.StdEncoding.EncodeToString(priv)
	base.A2ATicketKey = strings.Repeat("a", 32)
	if err := base.ValidateServe(); err != nil {
		t.Fatalf("dual-key config rejected: %v", err)
	}
}

func TestValidateServeVAPIDPair(t *testing.T) {
	base := Config{
		DatabaseURL:     "postgres://example.invalid/db",
		JWTSigningKey:   strings.Repeat("k", 32),
		StorageBackend:  "local",
		MemoryExtractor: "deterministic",
	}
	if err := base.ValidateServe(); err != nil {
		t.Fatalf("missing VAPID keys must be allowed (Web Push disabled): %v", err)
	}
	base.VAPIDPublicKey = "BH_public_only"
	if err := base.ValidateServe(); err == nil {
		t.Fatal("a public key without a private key must be rejected")
	}
	base.VAPIDPrivateKey = strings.Repeat("a", 32)
	if err := base.ValidateServe(); err != nil {
		t.Fatalf("a configured pair must pass structural validation: %v", err)
	}
}

func TestValidateServeMemoryExtractor(t *testing.T) {
	base := Config{
		DatabaseURL:    "postgres://example.invalid/db",
		JWTSigningKey:  strings.Repeat("k", 32),
		StorageBackend: "local",
	}

	base.MemoryExtractor = "deterministic"
	if err := base.ValidateServe(); err != nil {
		t.Fatalf("deterministic config rejected: %v", err)
	}
	base.MemoryExtractor = "llm"
	if err := base.ValidateServe(); err != nil {
		t.Fatalf("llm config rejected: %v", err)
	}
	base.MemoryExtractor = "gpu-magic"
	if err := base.ValidateServe(); err == nil {
		t.Fatal("unsupported extractor must be rejected")
	}
}

func clearOIDCEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"AGENT_MESH_OIDC_ISSUER",
		"AGENT_MESH_OIDC_CLIENT_ID",
		"AGENT_MESH_OIDC_CLIENT_SECRET",
		"AGENT_MESH_OIDC_AUDIENCE",
		"AGENT_MESH_OIDC_REDIRECT_URL",
		"AGENT_MESH_OIDC_SCOPES",
		"AGENT_MESH_OIDC_PROVIDER_ALIAS",
		"AGENT_MESH_OIDC_DISPLAY_NAME",
		"AGENT_MESH_OIDC_DISCOVERY_TIMEOUT",
	} {
		t.Setenv(key, "")
	}
}

func TestValidateServeOIDCFailClosed(t *testing.T) {
	clearOIDCEnv(t)
	base := Config{
		DatabaseURL:    "postgres://example.invalid/db",
		JWTSigningKey:  strings.Repeat("k", 32),
		StorageBackend: "local",
	}
	if err := base.ValidateServe(); err != nil {
		t.Fatalf("no OIDC config must be allowed (disabled): %v", err)
	}

	// A lone client secret must fail startup with an actionable error.
	t.Setenv("AGENT_MESH_OIDC_CLIENT_SECRET", "secret")
	cfg := LoadConfigFromEnv()
	if err := cfg.ValidateServe(); err == nil {
		t.Fatal("partial OIDC config must fail ValidateServe")
	}
}

func TestLoadConfigOIDCEnabled(t *testing.T) {
	clearOIDCEnv(t)
	t.Setenv("AGENT_MESH_OIDC_ISSUER", "https://id.example.com")
	t.Setenv("AGENT_MESH_OIDC_CLIENT_ID", "agent-mesh")
	t.Setenv("AGENT_MESH_OIDC_REDIRECT_URL", "https://hub.example.com/auth/oidc/callback")
	t.Setenv("DATABASE_URL", "postgres://example.invalid/db")
	t.Setenv("AGENT_MESH_JWT_SIGNING_KEY", strings.Repeat("k", 32))

	cfg := LoadConfigFromEnv()
	if !cfg.OIDC.Enabled() {
		t.Fatalf("OIDC should be enabled: %+v", cfg.OIDC)
	}
	if cfg.OIDC.Audience != "agent-mesh" {
		t.Fatalf("audience default = %q", cfg.OIDC.Audience)
	}
	if err := cfg.ValidateServe(); err != nil {
		t.Fatalf("valid OIDC config rejected: %v", err)
	}
}

func TestResolveLocalStorageBaseURL(t *testing.T) {
	cases := []struct {
		name    string
		cfg     Config
		want    string
		wantErr bool
	}{
		{
			name: "explicit base url wins",
			cfg: Config{
				StorageLocalBaseURL: "https://files.example.com/",
				HubJoinURL:          "https://hub.example.com",
				PublicAddr:          ":443",
			},
			want: "https://files.example.com",
		},
		{
			name: "falls back to hub join url",
			cfg: Config{
				HubJoinURL: "https://hub.example.com/",
				PublicAddr: ":443",
			},
			want: "https://hub.example.com",
		},
		{
			name: "falls back to acme domain on wildcard addr",
			cfg: Config{
				ACMEDomains: []string{"hub.example.com"},
				PublicAddr:  "0.0.0.0:443",
			},
			want: "https://hub.example.com",
		},
		{
			name: "rejects wildcard public addr without explicit base or domain",
			cfg: Config{
				PublicAddr: ":443",
			},
			wantErr: true,
		},
		{
			name: "uses explicit localhost public addr",
			cfg: Config{
				PublicAddr:              "127.0.0.1:8443",
				AllowInsecurePublicHTTP: true,
			},
			want: "http://127.0.0.1:8443",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveLocalStorageBaseURL(tc.cfg)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestLoadConfigRecordsParseWarningsAndLogLevel(t *testing.T) {
	t.Setenv("AGENT_MESH_WG_ENABLED", "definitely-not-bool")
	t.Setenv("AGENT_MESH_SHUTDOWN_TIMEOUT", "30")
	t.Setenv("AGENT_MESH_LOG_LEVEL", "DEBUG")
	t.Setenv("AGENT_MESH_AUTO_MIGRATE", "true")

	cfg := LoadConfigFromEnv()
	if cfg.WGEnabled {
		t.Fatal("malformed boolean should fall back to false")
	}
	if len(cfg.ParseWarnings) < 2 {
		t.Fatalf("expected parse warnings for malformed env vars, got %v", cfg.ParseWarnings)
	}
	if !cfg.AutoMigrate || cfg.LogLevel != "debug" {
		t.Fatalf("unexpected runtime flags: autoMigrate=%v logLevel=%q", cfg.AutoMigrate, cfg.LogLevel)
	}
	if _, err := parseSlogLevel(cfg.LogLevel); err != nil {
		t.Fatalf("parseSlogLevel(%q): %v", cfg.LogLevel, err)
	}
	if _, err := parseSlogLevel("verbose"); err == nil {
		t.Fatal("expected unsupported log level error")
	}
}

func TestEmbeddedMigrationsPresent(t *testing.T) {
	entries, err := fs.ReadDir(sqlfs.Migrations, "migrations")
	if err != nil {
		t.Fatalf("read embedded migrations: %v", err)
	}
	if len(entries) < 20 {
		t.Fatalf("expected embedded migrations, got %d", len(entries))
	}
}
