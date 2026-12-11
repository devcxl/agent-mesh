package main

import (
	"context"
	"fmt"
	"net/http"
	"net/netip"
	"strings"
	"time"

	enrollmentv1 "github.com/devcxl/agent-mesh/gen/proto/enrollment/v1"
	"github.com/devcxl/agent-mesh/internal/node/wgclient"
)

// wgHandshakeTimeout bounds how long --wg-enabled waits for the first WireGuard handshake.
// A package variable so tests can shorten it.
var wgHandshakeTimeout = wgclient.DefaultTunnelHandshakeTimeout

// wgStartupTimeout bounds enrollment + device bring-up + first handshake.
const wgStartupTimeout = 30 * time.Second

// newWireGuardHTTPClient builds a real userspace WireGuard dataplane for Hub RPCs:
// wireguard-go encrypts/decrypts and gVisor netstack terminates TCP, so the node needs no
// root privileges, kernel TUN device or OS WireGuard interface. The returned HTTP client only
// dials through the tunnel; it fails closed when the tunnel cannot be established.
func newWireGuardHTTPClient(cfg *Config) (*http.Client, func(), error) {
	var missing []string
	for _, field := range []struct {
		name  string
		value string
		env   string
	}{
		{"--wg-private-key", cfg.WGPrivateKey, "AGENT_MESH_WG_PRIVATE_KEY"},
		{"--wg-hub-public-key", cfg.WGHubPublicKey, "AGENT_MESH_WG_HUB_PUBLIC_KEY"},
		{"--wg-hub-endpoint", cfg.WGHubEndpoint, "AGENT_MESH_WG_HUB_ENDPOINT"},
		{"--wg-assigned-ip", cfg.WGAssignedIP, "AGENT_MESH_WG_ASSIGNED_IP"},
	} {
		if strings.TrimSpace(field.value) == "" {
			missing = append(missing, field.name+" ("+field.env+")")
		}
	}
	if len(missing) > 0 {
		return nil, nil, fmt.Errorf(
			"agent-node: --wg-enabled requires %s; refusing to start without a real WireGuard tunnel",
			strings.Join(missing, ", "))
	}

	assignedIP, err := netip.ParseAddr(strings.TrimSpace(cfg.WGAssignedIP))
	if err != nil || !assignedIP.Is4() {
		return nil, nil, fmt.Errorf("agent-node: --wg-assigned-ip %q is not a valid mesh IPv4 address", cfg.WGAssignedIP)
	}
	meshCIDR := netip.MustParsePrefix("10.66.0.0/16")
	if raw := strings.TrimSpace(cfg.WGMeshCIDR); raw != "" {
		parsed, parseErr := netip.ParsePrefix(raw)
		if parseErr != nil || !parsed.Addr().Is4() {
			return nil, nil, fmt.Errorf("agent-node: --wg-mesh-cidr %q is not a valid IPv4 CIDR", cfg.WGMeshCIDR)
		}
		meshCIDR = parsed
	}

	nodePublicKey, err := wgclient.PublicKeyFromPrivate(cfg.WGPrivateKey)
	if err != nil {
		return nil, nil, fmt.Errorf("agent-node: --wg-private-key is not a valid WireGuard key: %w", err)
	}
	keyPair := wgclient.KeyPair{PrivateKey: strings.TrimSpace(cfg.WGPrivateKey), PublicKey: nodePublicKey}
	if err := wgclient.ValidatePublicKey(cfg.WGHubPublicKey); err != nil {
		return nil, nil, fmt.Errorf("agent-node: --wg-hub-public-key is not a valid WireGuard key: %w", err)
	}

	transport, err := wgclient.NewUserspaceTransport(wgclient.UserspaceConfig{
		InterfaceName:    cfg.WGInterfaceName,
		LocalIP:          assignedIP,
		MeshCIDR:         meshCIDR,
		MTU:              wgclient.DefaultMTU,
		HandshakeTimeout: wgHandshakeTimeout,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("agent-node: create userspace wireguard device: %w", err)
	}

	client := wgclient.NewClient(wgclient.Config{
		Mode:          wgclient.ModeNetstack,
		InterfaceName: cfg.WGInterfaceName,
		MTU:           wgclient.DefaultMTU,
		KeyPair:       &keyPair,
		Transport:     transport,
	})
	resp := &enrollmentv1.JoinMeshResponse{
		AssignedIp:   strings.TrimSpace(cfg.WGAssignedIP),
		MeshCidr:     meshCIDR.String(),
		HubPublicKey: strings.TrimSpace(cfg.WGHubPublicKey),
		HubEndpoint:  strings.TrimSpace(cfg.WGHubEndpoint),
	}

	startCtx, cancel := context.WithTimeout(context.Background(), wgStartupTimeout)
	defer cancel()
	if err := client.StartWithEnrollment(startCtx, keyPair, resp); err != nil {
		_ = transport.Close()
		return nil, nil, fmt.Errorf(
			"agent-node: establish userspace WireGuard tunnel to %q: %w (check UDP 443 reachability, the Hub public key and the assigned IP)",
			strings.TrimSpace(cfg.WGHubEndpoint), err)
	}

	httpClient, err := client.HTTPClient(60 * time.Second)
	if err != nil {
		_ = client.Close()
		return nil, nil, fmt.Errorf("agent-node: create wireguard HTTP client: %w", err)
	}
	return httpClient, func() { _ = client.Close() }, nil
}
