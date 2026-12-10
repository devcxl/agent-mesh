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

// newStreamingHTTPClient derives an HTTP client for long-lived Connect streams
// (StreamChat, SubscribeSessionStream). It shares the unary client's transport
// but drops its total Timeout: net/http applies Client.Timeout to the entire
// response body read, which would cut every long-running stream. Per-RPC
// contexts still bound each call.
func newStreamingHTTPClient(unary *http.Client) *http.Client {
	if unary == nil {
		return &http.Client{}
	}
	return &http.Client{
		Transport:     unary.Transport,
		CheckRedirect: unary.CheckRedirect,
		Jar:           unary.Jar,
	}
}

// newHandshakeProbe returns a WireGuard handshake probe when the node owns a
// WireGuard interface, and nil otherwise. The local service must not report a
// handshake it cannot observe: with no WireGuard plane, /v1/status leaves
// wg_handshake_at empty rather than substituting a synthetic timestamp.
func newHandshakeProbe(cfg *Config) wgclient.HandshakeProbe {
	if !cfg.WGEnabled {
		return nil
	}
	return &wgclient.WGCommandHandshakeProbe{InterfaceName: cfg.WGInterfaceName}
}

// handshakeProbeInterval bounds how often the local service refreshes the
// handshake timestamp reported through /v1/status.
const handshakeProbeInterval = 10 * time.Second

// startWGHandshakeReporter samples probe in the background and records the most
// recent handshake in store. Probe errors are debug-level noise: an unreachable
// `wg` CLI keeps the last known handshake rather than reporting a fake one.
func startWGHandshakeReporter(ctx context.Context, probe wgclient.HandshakeProbe, store *statusStore, logger *slog.Logger) func() {
	if probe == nil || store == nil {
		return func() {}
	}
	reportCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		sample := func() {
			probeCtx, probeCancel := context.WithTimeout(reportCtx, 5*time.Second)
			defer probeCancel()
			last, err := probe.LastHandshake(probeCtx)
			if err != nil {
				logger.Debug("wireguard handshake probe failed", "err", err)
				return
			}
			store.SetWGHandshakeAt(last)
		}
		sample()
		ticker := time.NewTicker(handshakeProbeInterval)
		defer ticker.Stop()
		for {
			select {
			case <-reportCtx.Done():
				return
			case <-ticker.C:
				sample()
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}
