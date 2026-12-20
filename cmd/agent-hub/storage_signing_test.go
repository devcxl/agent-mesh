package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/devcxl/agent-mesh/internal/hub/storage"
)

func TestLocalStorageSigningSecretExplicitUnchanged(t *testing.T) {
	cfg := Config{
		JWTSigningKey:        strings.Repeat("j", 32),
		StorageSigningSecret: "explicit-storage-secret",
	}
	if got := string(localStorageSigningSecret(cfg)); got != cfg.StorageSigningSecret {
		t.Fatalf("explicit signing secret changed: %q", got)
	}
}

func TestLocalStorageSigningSecretDerivedFromJWTKey(t *testing.T) {
	jwtKey := strings.Repeat("j", 32)
	cfg := Config{JWTSigningKey: jwtKey}

	derived := localStorageSigningSecret(cfg)
	if len(derived) == 0 {
		t.Fatal("derived signing secret is empty")
	}
	if bytes.Equal(derived, []byte(jwtKey)) {
		t.Fatal("derived signing secret must not equal the raw JWT signing key")
	}
	if !bytes.Equal(derived, localStorageSigningSecret(cfg)) {
		t.Fatal("derived signing secret must be deterministic")
	}

	other := Config{JWTSigningKey: strings.Repeat("k", 32)}
	if bytes.Equal(derived, localStorageSigningSecret(other)) {
		t.Fatal("derived signing secret must depend on the JWT signing key")
	}
}

func TestBuildStorageBackendLocalUsesDerivedSigningSecret(t *testing.T) {
	cfg := Config{
		StorageBackend:      "local",
		StorageLocalDir:     t.TempDir(),
		StorageLocalBaseURL: "http://127.0.0.1:7443",
		JWTSigningKey:       strings.Repeat("j", 32),
	}
	backend, handler, err := buildStorageBackend(cfg)
	if err != nil {
		t.Fatalf("buildStorageBackend: %v", err)
	}
	if backend == nil || handler == nil {
		t.Fatal("local backend/handler must be returned")
	}

	// A backend configured with the raw JWT key must produce a different
	// signature than the derived-key backend used by buildStorageBackend.
	legacy, err := storage.NewLocalBackend(storage.LocalConfig{
		RootDir:       cfg.StorageLocalDir,
		BaseURL:       cfg.StorageLocalBaseURL,
		SigningSecret: []byte(cfg.JWTSigningKey),
	})
	if err != nil {
		t.Fatalf("NewLocalBackend legacy: %v", err)
	}
	got, err := backend.PresignPut(context.Background(), "k/obj.bin", 4, "", "application/octet-stream", time.Minute)
	if err != nil {
		t.Fatalf("PresignPut derived: %v", err)
	}
	old, err := legacy.PresignPut(context.Background(), "k/obj.bin", 4, "", "application/octet-stream", time.Minute)
	if err != nil {
		t.Fatalf("PresignPut legacy: %v", err)
	}
	if got.URL == old.URL {
		t.Fatal("local URL signature still uses the raw JWT signing key")
	}
}
