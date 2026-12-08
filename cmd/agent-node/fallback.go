package main

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/devcxl/agent-mesh/internal/node/wgclient"
)

// newControlPlaneHTTPClient builds the Hub RPC client transport. With no fallback URL this keeps
// the historical behaviour (WireGuard or plain HTTP, direct plane first). With a fallback URL the
// client routes through a direct_wg ↔ fallback_wss state machine driven by WireGuard handshake
// health, so a UDP blackhole (DPI/firewall) transparently switches the control plane to the Hub
// public 443/TCP WSS tunnel.
func newControlPlaneHTTPClient(cfg *Config, logger *slog.Logger) (*http.Client, func(), error) {
	directClient, closeDirect, err := newHTTPClient(cfg)
	if err != nil {
		return nil, nil, err
	}
	if strings.TrimSpace(cfg.FallbackURL) == "" {
		return directClient, closeDirect, nil
	}

	tunnel, err := wgclient.NewTunnelTransport(wgclient.TunnelTransportConfig{
		BaseURL:           cfg.FallbackURL,
		Path:              cfg.FallbackPath,
		Token:             cfg.Token,
		WorkspaceID:       cfg.Workspace,
		AllowInsecureHTTP: cfg.FallbackAllowInsecureHTTP,
	})
	if err != nil {
		closeDirect()
		return nil, nil, err
	}

	probes := make([]wgclient.HandshakeProbe, 0, 2)
	if cfg.WGEnabled {
		probes = append(probes, &wgclient.WGCommandHandshakeProbe{InterfaceName: cfg.WGInterfaceName})
	}
	// HTTP health is the universal liveness signal: it works with kernel WireGuard, userspace
	// netstack, and when the `wg` CLI is not installed.
	probes = append(probes, &wgclient.HTTPHandshakeProbe{
		Client: directClient,
		URL:    directHealthURL(cfg),
	})

	controller, err := wgclient.NewFallbackController(wgclient.FallbackConfig{
		Probe:                 &wgclient.ProbeChain{Probes: probes},
		HandshakeTimeout:      cfg.FallbackHandshakeTimeout,
		EvaluateInterval:      cfg.FallbackProbeInterval,
		RecoveryProbeInterval: cfg.FallbackRecoveryInterval,
		FailoverThreshold:     cfg.FallbackFailoverThreshold,
		OnStateChange: func(change wgclient.StateChange) {
			logger.Warn("control plane transport switched",
				"from", string(change.From),
				"to", string(change.To),
				"reason", change.Reason,
			)
		},
	})
	if err != nil {
		_ = tunnel.Close()
		closeDirect()
		return nil, nil, err
	}

	directTransport := directClient.Transport
	if directTransport == nil {
		directTransport = http.DefaultTransport
	}
	roundTripper, err := wgclient.NewFailoverRoundTripper(controller, directTransport, tunnel)
	if err != nil {
		_ = tunnel.Close()
		closeDirect()
		return nil, nil, err
	}
	if err := controller.Start(context.Background()); err != nil {
		_ = controller.Close()
		_ = tunnel.Close()
		closeDirect()
		return nil, nil, err
	}

	client := &http.Client{Timeout: 60 * time.Second, Transport: roundTripper}
	cleanup := func() {
		_ = controller.Close()
		_ = tunnel.Close()
		closeDirect()
	}
	return client, cleanup, nil
}

func directHealthURL(cfg *Config) string {
	base := strings.TrimRight(strings.TrimSpace(cfg.HubURL), "/")
	if base == "" {
		return ""
	}
	return base + "/healthz"
}
