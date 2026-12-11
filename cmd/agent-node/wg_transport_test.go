package main

import (
	"strings"
	"testing"
	"time"

	"github.com/devcxl/agent-mesh/internal/node/wgclient"
)

func TestNewHTTPClientWithoutWireGuardUsesPlainClient(t *testing.T) {
	client, closeFn, err := newHTTPClient(&Config{WGEnabled: false})
	if err != nil {
		t.Fatalf("newHTTPClient: %v", err)
	}
	defer closeFn()
	if client == nil || client.Transport != nil {
		t.Fatalf("expected a plain default HTTP client, got %+v", client)
	}
}

func TestNewHTTPClientWGEnabledFailsClosedWithoutMaterial(t *testing.T) {
	kp, err := wgclient.GenerateKeyPair()
	if err != nil {
		t.Fatalf("keypair: %v", err)
	}
	hubKP, err := wgclient.GenerateKeyPair()
	if err != nil {
		t.Fatalf("hub keypair: %v", err)
	}

	base := func() *Config {
		return &Config{
			WGEnabled:      true,
			WGPrivateKey:   kp.PrivateKey,
			WGHubPublicKey: hubKP.PublicKey,
			WGHubEndpoint:  "203.0.113.10:443",
			WGAssignedIP:   "10.66.0.2",
			WGMeshCIDR:     "10.66.0.0/16",
		}
	}

	cases := []struct {
		name   string
		env    string
		mutate func(*Config)
	}{
		{"private key", "AGENT_MESH_WG_PRIVATE_KEY", func(c *Config) { c.WGPrivateKey = "" }},
		{"hub public key", "AGENT_MESH_WG_HUB_PUBLIC_KEY", func(c *Config) { c.WGHubPublicKey = "" }},
		{"hub endpoint", "AGENT_MESH_WG_HUB_ENDPOINT", func(c *Config) { c.WGHubEndpoint = "" }},
		{"assigned ip", "AGENT_MESH_WG_ASSIGNED_IP", func(c *Config) { c.WGAssignedIP = "" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base()
			tc.mutate(cfg)
			client, closeFn, err := newHTTPClient(cfg)
			if err == nil {
				if closeFn != nil {
					closeFn()
				}
				t.Fatalf("expected --wg-enabled without %s to fail closed", tc.name)
			}
			if client != nil || closeFn != nil {
				t.Fatal("expected no HTTP client on fail-closed path")
			}
			if !strings.Contains(err.Error(), tc.env) {
				t.Fatalf("expected actionable error mentioning %s, got %v", tc.env, err)
			}
		})
	}
}

func TestNewHTTPClientWGEnabledRejectsInvalidMaterial(t *testing.T) {
	kp, err := wgclient.GenerateKeyPair()
	if err != nil {
		t.Fatalf("keypair: %v", err)
	}
	hubKP, err := wgclient.GenerateKeyPair()
	if err != nil {
		t.Fatalf("hub keypair: %v", err)
	}

	cases := []struct {
		name string
		cfg  *Config
		want string
	}{
		{"invalid private key", &Config{
			WGEnabled: true, WGPrivateKey: "not-a-key", WGHubPublicKey: hubKP.PublicKey,
			WGHubEndpoint: "203.0.113.10:443", WGAssignedIP: "10.66.0.2",
		}, "wg-private-key"},
		{"invalid hub public key", &Config{
			WGEnabled: true, WGPrivateKey: kp.PrivateKey, WGHubPublicKey: "not-a-key",
			WGHubEndpoint: "203.0.113.10:443", WGAssignedIP: "10.66.0.2",
		}, "wg-hub-public-key"},
		{"invalid assigned ip", &Config{
			WGEnabled: true, WGPrivateKey: kp.PrivateKey, WGHubPublicKey: hubKP.PublicKey,
			WGHubEndpoint: "203.0.113.10:443", WGAssignedIP: "not-an-ip",
		}, "wg-assigned-ip"},
		{"invalid mesh cidr", &Config{
			WGEnabled: true, WGPrivateKey: kp.PrivateKey, WGHubPublicKey: hubKP.PublicKey,
			WGHubEndpoint: "203.0.113.10:443", WGAssignedIP: "10.66.0.2", WGMeshCIDR: "10.66.0.0/99",
		}, "wg-mesh-cidr"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := newHTTPClient(tc.cfg)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error mentioning %q, got %v", tc.want, err)
			}
		})
	}
}

func TestNewHTTPClientWGEnabledFailsClosedWhenHandshakeNeverCompletes(t *testing.T) {
	kp, err := wgclient.GenerateKeyPair()
	if err != nil {
		t.Fatalf("keypair: %v", err)
	}
	hubKP, err := wgclient.GenerateKeyPair()
	if err != nil {
		t.Fatalf("hub keypair: %v", err)
	}

	prev := wgHandshakeTimeout
	wgHandshakeTimeout = 750 * time.Millisecond
	t.Cleanup(func() { wgHandshakeTimeout = prev })

	cfg := &Config{
		WGEnabled:      true,
		WGPrivateKey:   kp.PrivateKey,
		WGHubPublicKey: hubKP.PublicKey,
		// Nothing listens on UDP/1, so the device never completes a handshake.
		WGHubEndpoint: "127.0.0.1:1",
		WGAssignedIP:  "10.66.0.2",
		WGMeshCIDR:    "10.66.0.0/16",
	}
	start := time.Now()
	client, closeFn, err := newHTTPClient(cfg)
	if err == nil {
		if closeFn != nil {
			closeFn()
		}
		t.Fatal("expected --wg-enabled to fail closed when no handshake completes")
	}
	if client != nil || closeFn != nil {
		t.Fatal("expected no HTTP client when the tunnel is not established")
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("handshake failure took too long: %s", elapsed)
	}
	if !strings.Contains(err.Error(), "handshake") {
		t.Fatalf("expected handshake failure context, got %v", err)
	}
	// Never echo key material in startup errors.
	if strings.Contains(err.Error(), kp.PrivateKey) {
		t.Fatalf("startup error leaked the private key: %v", err)
	}
}
