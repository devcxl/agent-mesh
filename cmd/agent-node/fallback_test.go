package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
	"github.com/devcxl/agent-mesh/internal/hub/gateway"
	"github.com/devcxl/agent-mesh/internal/node/wgclient"
)

type fixedTunnelAuth struct {
	identity  gateway.TunnelIdentity
	lastToken atomic.Value
}

func (f *fixedTunnelAuth) AuthenticateTunnel(_ context.Context, req gateway.TunnelAuthRequest) (gateway.TunnelIdentity, error) {
	f.lastToken.Store(req.Token)
	return f.identity, nil
}

func TestLoadConfigFallbackOptions(t *testing.T) {
	t.Setenv("AGENT_MESH_FALLBACK_URL", "https://hub.example.com")
	t.Setenv("AGENT_MESH_FALLBACK_HANDSHAKE_TIMEOUT", "")
	cfg, err := LoadConfig([]string{
		"--fallback-url=https://hub.example.com",
		"--fallback-path=/v1/node/tunnel",
		"--fallback-handshake-timeout=45s",
		"--fallback-probe-interval=2s",
		"--fallback-recovery-interval=1m",
		"--fallback-failover-threshold=3",
	}, io.Discard)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.FallbackURL != "https://hub.example.com" {
		t.Fatalf("fallback url not parsed: %q", cfg.FallbackURL)
	}
	if cfg.FallbackPath != wgclient.TunnelDefaultPath {
		t.Fatalf("fallback path = %q", cfg.FallbackPath)
	}
	if cfg.FallbackHandshakeTimeout != 45*time.Second || cfg.FallbackProbeInterval != 2*time.Second ||
		cfg.FallbackRecoveryInterval != time.Minute || cfg.FallbackFailoverThreshold != 3 {
		t.Fatalf("fallback durations not parsed: %+v", cfg)
	}
	if err := cfg.validateFallback(); err != nil {
		t.Fatalf("validateFallback: %v", err)
	}
}

func TestValidateFallbackPolicy(t *testing.T) {
	base := Config{FallbackPath: "/v1/node/tunnel", FallbackHandshakeTimeout: time.Second, FallbackProbeInterval: time.Second, FallbackRecoveryInterval: time.Second, FallbackFailoverThreshold: 1}

	insecure := base
	insecure.FallbackURL = "http://hub.example.com"
	if err := insecure.validateFallback(); err == nil {
		t.Fatal("plaintext fallback must be rejected without the explicit test flag")
	}
	insecure.FallbackAllowInsecureHTTP = true
	if err := insecure.validateFallback(); err != nil {
		t.Fatalf("explicit insecure fallback should validate: %v", err)
	}

	badScheme := base
	badScheme.FallbackURL = "ftp://hub.example.com"
	if err := badScheme.validateFallback(); err == nil {
		t.Fatal("unsupported scheme must be rejected")
	}

	badPath := base
	badPath.FallbackURL = "https://hub.example.com"
	badPath.FallbackPath = "v1/tunnel"
	if err := badPath.validateFallback(); err == nil {
		t.Fatal("relative fallback path must be rejected")
	}

	if err := base.validateFallback(); err != nil {
		t.Fatalf("disabled fallback must validate: %v", err)
	}
}

func TestControlPlaneDirectOnlyClient(t *testing.T) {
	// The production direct control plane is the Hub's cleartext h2c internal
	// listener; plain HTTP/1.1 would not support bidi StreamChat.
	health := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	health.Config.Protocols = protocols
	health.Start()
	defer health.Close()

	cfg := &Config{HubURL: health.URL, Token: "device-jwt", Workspace: uuid.NewString()}
	client, cleanup, err := newControlPlaneHTTPClient(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newControlPlaneHTTPClient: %v", err)
	}
	defer cleanup()

	resp, err := client.Get(health.URL + "/healthz")
	if err != nil {
		t.Fatalf("direct request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unexpected status %d", resp.StatusCode)
	}
}

func TestControlPlaneFailoverToWSSTunnel(t *testing.T) {
	workspaceID := uuid.New()
	deviceID := uuid.New()
	var backendCalls int32

	backend := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&backendCalls, 1)
		scope, ok := auth.ScopeFromContext(r.Context())
		if !ok || scope.DeviceID == nil || *scope.DeviceID != deviceID || scope.WorkspaceID == nil || *scope.WorkspaceID != workspaceID {
			http.Error(w, "missing device scope", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	})

	authenticator := &fixedTunnelAuth{identity: gateway.TunnelIdentity{
		DeviceID:   deviceID,
		AccessMode: gateway.TunnelAccessExecute,
		Scope:      db.Scope{DeviceID: &deviceID, WorkspaceID: &workspaceID},
	}}
	handler, err := gateway.NewTunnelHandler(gateway.TunnelConfig{
		Backend:       backend,
		Authenticator: authenticator,
	})
	if err != nil {
		t.Fatalf("NewTunnelHandler: %v", err)
	}
	publicPlane := httptest.NewServer(handler)
	defer publicPlane.Close()

	cfg := &Config{
		// Port 1 is reliably closed, simulating a UDP/DPI-blackholed WireGuard plane.
		HubURL:                    "http://127.0.0.1:1",
		Token:                     "device-jwt",
		Workspace:                 workspaceID.String(),
		FallbackURL:               publicPlane.URL,
		FallbackPath:              wgclient.TunnelDefaultPath,
		FallbackAllowInsecureHTTP: true,
		FallbackHandshakeTimeout:  30 * time.Second,
		FallbackProbeInterval:     time.Hour, // keep the background loop out of the way
		FallbackRecoveryInterval:  time.Hour,
		FallbackFailoverThreshold: 2,
	}
	client, cleanup, err := newControlPlaneHTTPClient(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newControlPlaneHTTPClient: %v", err)
	}
	defer cleanup()

	target := cfg.HubURL + "/hub.v1.HubControlService/SessionHeartbeat"
	successAt := 0
	for attempt := 1; attempt <= 4; attempt++ {
		resp, err := client.Get(target)
		if err != nil {
			continue
		}
		status := resp.StatusCode
		resp.Body.Close()
		if status != http.StatusOK {
			t.Fatalf("attempt %d: unexpected status %d", attempt, status)
		}
		successAt = attempt
		break
	}
	if successAt == 0 {
		t.Fatal("control plane never recovered through the fallback tunnel")
	}
	if successAt > 3 {
		t.Fatalf("failover took too many attempts (%d)", successAt)
	}
	if got := atomic.LoadInt32(&backendCalls); got != 1 {
		t.Fatalf("expected one backend call via tunnel, got %d", got)
	}
	if token, _ := authenticator.lastToken.Load().(string); token != "device-jwt" {
		t.Fatalf("device token must be presented on the tunnel upgrade, got %q", token)
	}
}

func TestNewStreamingHTTPClientDropsTotalTimeout(t *testing.T) {
	unary := &http.Client{Timeout: 60 * time.Second}
	streaming := newStreamingHTTPClient(unary)
	if streaming.Timeout != 0 {
		t.Fatalf("streaming client Timeout = %s, want 0", streaming.Timeout)
	}
	if streaming == unary {
		t.Fatal("streaming client must be a copy, not the unary client")
	}
	if streaming.Transport != unary.Transport {
		t.Fatal("streaming client must share the unary transport")
	}
}
