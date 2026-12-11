package wgclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/device"
	wgnetstack "golang.zx2c4.com/wireguard/tun/netstack"

	enrollmentv1 "github.com/devcxl/agent-mesh/gen/proto/enrollment/v1"
)

func TestUserspaceConfigDefaultsAndValidation(t *testing.T) {
	if _, err := NewUserspaceTransport(UserspaceConfig{}); err == nil {
		t.Fatal("expected missing local IP to be rejected")
	}
	if _, err := NewUserspaceTransport(UserspaceConfig{LocalIP: netip.MustParseAddr("fd00::2")}); err == nil {
		t.Fatal("expected IPv6 local IP to be rejected")
	}

	cfg, err := (UserspaceConfig{
		LocalIP:  netip.MustParseAddr("10.66.0.2"),
		MeshCIDR: netip.MustParsePrefix("10.66.7.0/24"),
	}).withDefaults()
	if err != nil {
		t.Fatalf("withDefaults: %v", err)
	}
	if cfg.MTU != DefaultMTU {
		t.Fatalf("expected default MTU %d, got %d", DefaultMTU, cfg.MTU)
	}
	if cfg.HandshakeTimeout != DefaultTunnelHandshakeTimeout {
		t.Fatalf("unexpected handshake timeout %s", cfg.HandshakeTimeout)
	}
	if want := netip.MustParseAddrPort("10.66.7.1:7443"); cfg.HandshakeProbe != want {
		t.Fatalf("expected default handshake probe %s, got %s", want, cfg.HandshakeProbe)
	}

	if _, err := (UserspaceConfig{LocalIP: netip.MustParseAddr("10.66.0.2"), MeshCIDR: netip.MustParsePrefix("fd00::/64")}).withDefaults(); err == nil {
		t.Fatal("expected IPv6 mesh CIDR to be rejected")
	}
}

func TestUserspaceTransportClosed(t *testing.T) {
	transport, err := NewUserspaceTransport(UserspaceConfig{LocalIP: netip.MustParseAddr("10.66.0.2")})
	if err != nil {
		t.Fatalf("NewUserspaceTransport: %v", err)
	}
	if err := transport.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := transport.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if err := transport.ApplyUAPI(context.Background(), "private_key=00\n"); !errors.Is(err, ErrUserspaceClosed) {
		t.Fatalf("ApplyUAPI after Close: got %v, want ErrUserspaceClosed", err)
	}
	if err := transport.UpdateEndpoint(context.Background(), "", netip.MustParseAddrPort("203.0.113.1:443")); !errors.Is(err, ErrUserspaceClosed) {
		t.Fatalf("UpdateEndpoint after Close: got %v, want ErrUserspaceClosed", err)
	}
	if _, err := transport.Netstack().DialContext(context.Background(), "tcp", "10.66.0.1:7443"); !errors.Is(err, ErrNetstackClosed) {
		t.Fatalf("DialContext after Close: got %v, want ErrNetstackClosed", err)
	}
}

func TestDeviceUAPIConfigStripsSetLine(t *testing.T) {
	in := "set=1\nprivate_key=aa\npublic_key=bb\nendpoint=203.0.113.1:443\n\n"
	out := deviceUAPIConfig(in)
	if strings.Contains(out, "set=1") {
		t.Fatalf("device config must not contain the UAPI socket op line:\n%s", out)
	}
	for _, want := range []string{"private_key=aa", "public_key=bb", "endpoint=203.0.113.1:443"} {
		if !strings.Contains(out, want) {
			t.Fatalf("device config missing %q:\n%s", want, out)
		}
	}
	if got := uapiValue(out, "endpoint"); got != "203.0.113.1:443" {
		t.Fatalf("unexpected parsed endpoint %q", got)
	}
}

// TestUserspaceTransportHTTPOverTunnel runs two real wireguard-go devices in one process,
// each with a gVisor netstack, and proves an HTTP request created by the production
// UserspaceTransport traverses the encrypted userspace tunnel. It needs no root or TUN device:
// the only OS sockets are ordinary unprivileged UDP sockets used as the WireGuard transport.
func TestUserspaceTransportHTTPOverTunnel(t *testing.T) {
	serverKP, err := GenerateKeyPair()
	if err != nil {
		t.Fatalf("server keypair: %v", err)
	}
	clientKP, err := GenerateKeyPair()
	if err != nil {
		t.Fatalf("client keypair: %v", err)
	}

	serverIP := netip.MustParseAddr("10.66.0.1")
	clientIP := netip.MustParseAddr("10.66.0.2")
	meshCIDR := netip.MustParsePrefix("10.66.0.0/16")

	serverDev, serverNet := newTunnelTestPeer(t, serverIP, serverKP.PrivateKey, clientKP.PublicKey, []netip.Prefix{netip.PrefixFrom(clientIP, 32)})
	serverPort := tunnelTestListenPort(t, serverDev)
	endpoint := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), serverPort)

	transport, err := NewUserspaceTransport(UserspaceConfig{
		LocalIP:          clientIP,
		MeshCIDR:         meshCIDR,
		MTU:              DefaultMTU,
		HandshakeTimeout: 10 * time.Second,
		HandshakeProbe:   netip.MustParseAddrPort("10.66.0.1:7443"),
	})
	if err != nil {
		t.Fatalf("NewUserspaceTransport: %v", err)
	}
	t.Cleanup(func() { _ = transport.Close() })

	uapi, err := FormatUAPIConfig(
		InterfaceConfig{PrivateKey: clientKP.PrivateKey, Address: netip.PrefixFrom(clientIP, 16), MTU: DefaultMTU},
		PeerConfig{PublicKey: serverKP.PublicKey, Endpoint: endpoint, AllowedIPs: []netip.Prefix{meshCIDR}},
	)
	if err != nil {
		t.Fatalf("FormatUAPIConfig: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := transport.ApplyUAPI(ctx, uapi); err != nil {
		t.Fatalf("ApplyUAPI: %v", err)
	}
	if _, ok := transport.LastHandshake(); !ok {
		t.Fatal("expected a completed WireGuard handshake")
	}

	listener, err := serverNet.ListenTCPAddrPort(netip.MustParseAddrPort("10.66.0.1:8080"))
	if err != nil {
		t.Fatalf("server netstack listen: %v", err)
	}
	var hits int
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	httpServer := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits++
			_, _ = w.Write([]byte("mesh-ok"))
		}),
		Protocols: protocols,
	}
	go func() { _ = httpServer.Serve(listener) }()
	t.Cleanup(func() { _ = httpServer.Close() })

	client := transport.Netstack().HTTPClient(10 * time.Second)
	if body := tunnelTestGET(t, client, "http://10.66.0.1:8080/health"); body != "mesh-ok" {
		t.Fatalf("unexpected tunneled response %q", body)
	}

	// Endpoint re-resolution must update the live device rather than a config copy.
	bogus := netip.MustParseAddrPort("203.0.113.9:51820")
	if err := transport.UpdateEndpoint(ctx, serverKP.PublicKey, bogus); err != nil {
		t.Fatalf("UpdateEndpoint: %v", err)
	}
	ipc, err := transport.dev.IpcGet()
	if err != nil {
		t.Fatalf("IpcGet after endpoint update: %v", err)
	}
	if !strings.Contains(ipc, "endpoint="+bogus.String()) {
		t.Fatalf("live device endpoint was not updated to %s:\n%s", bogus, ipc)
	}
	if err := transport.UpdateEndpoint(ctx, serverKP.PublicKey, endpoint); err != nil {
		t.Fatalf("UpdateEndpoint restore: %v", err)
	}
	if body := tunnelTestGET(t, client, "http://10.66.0.1:8080/health"); body != "mesh-ok" {
		t.Fatalf("unexpected tunneled response after endpoint update %q", body)
	}
	if hits != 2 {
		t.Fatalf("expected 2 tunneled requests, got %d", hits)
	}
}

func TestStartWithEnrollmentRejectsInvalidMaterial(t *testing.T) {
	kp, good := testJoinResponse(t)
	cases := []struct {
		name   string
		mutate func(*enrollmentv1.JoinMeshResponse)
		want   string
	}{
		{"assigned ip empty", func(r *enrollmentv1.JoinMeshResponse) { r.AssignedIp = "" }, "assigned_ip"},
		{"assigned ip v6", func(r *enrollmentv1.JoinMeshResponse) { r.AssignedIp = "fd00::2" }, "assigned_ip"},
		{"mesh cidr invalid", func(r *enrollmentv1.JoinMeshResponse) { r.MeshCidr = "not-a-cidr" }, "mesh_cidr"},
		{"hub public key invalid", func(r *enrollmentv1.JoinMeshResponse) { r.HubPublicKey = "invalid" }, "public key"},
		{"hub endpoint invalid", func(r *enrollmentv1.JoinMeshResponse) { r.HubEndpoint = "no-port" }, "hub endpoint"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := &enrollmentv1.JoinMeshResponse{
				AssignedIp:   good.GetAssignedIp(),
				MeshCidr:     good.GetMeshCidr(),
				HubPublicKey: good.GetHubPublicKey(),
				HubEndpoint:  good.GetHubEndpoint(),
			}
			tc.mutate(resp)

			client := NewClient(Config{
				Mode:               ModeNetstack,
				LookupIP:           fixedLookup(netip.MustParseAddr("203.0.113.1")),
				Transport:          &MemoryTransportApplier{},
				AllowTestTransport: true,
				NetstackFactory: func(ip netip.Addr) (Netstack, error) {
					return NewMemoryNetstack(ip), nil
				},
			})
			err := client.StartWithEnrollment(context.Background(), *kp, resp)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func fixedLookup(addr netip.Addr) LookupIPFunc {
	return func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{addr}, nil
	}
}

func newTunnelTestPeer(t *testing.T, ip netip.Addr, privateKey, peerPublicKey string, allowed []netip.Prefix) (*device.Device, *wgnetstack.Net) {
	t.Helper()
	tunDev, tnet, err := wgnetstack.CreateNetTUN([]netip.Addr{ip}, nil, DefaultMTU)
	if err != nil {
		t.Fatalf("CreateNetTUN: %v", err)
	}
	dev := device.NewDevice(tunDev, conn.NewDefaultBind(), &device.Logger{
		Verbosef: device.DiscardLogf,
		Errorf:   device.DiscardLogf,
	})
	t.Cleanup(dev.Close)

	privHex, err := base64ToHexKey(privateKey)
	if err != nil {
		t.Fatalf("private key: %v", err)
	}
	pubHex, err := base64ToHexKey(peerPublicKey)
	if err != nil {
		t.Fatalf("peer public key: %v", err)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "private_key=%s\nreplace_peers=true\npublic_key=%s\nreplace_allowed_ips=true\n", privHex, pubHex)
	for _, prefix := range allowed {
		fmt.Fprintf(&b, "allowed_ip=%s\n", prefix.String())
	}
	b.WriteString("\n")
	if err := dev.IpcSet(b.String()); err != nil {
		t.Fatalf("server IpcSet: %v", err)
	}
	if err := dev.Up(); err != nil {
		t.Fatalf("server Up: %v", err)
	}
	return dev, tnet
}

func tunnelTestListenPort(t *testing.T, dev *device.Device) uint16 {
	t.Helper()
	ipc, err := dev.IpcGet()
	if err != nil {
		t.Fatalf("IpcGet: %v", err)
	}
	for _, line := range strings.Split(ipc, "\n") {
		value, ok := strings.CutPrefix(line, "listen_port=")
		if !ok {
			continue
		}
		port, parseErr := strconv.ParseUint(strings.TrimSpace(value), 10, 16)
		if parseErr != nil || port == 0 {
			t.Fatalf("invalid listen_port %q", value)
		}
		return uint16(port)
	}
	t.Fatal("server device reported no listen_port")
	return 0
}

func tunnelTestGET(t *testing.T, client *http.Client, url string) string {
	t.Helper()
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("GET %s over tunnel: %v", url, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read tunneled response: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unexpected tunneled status %d: %s", resp.StatusCode, body)
	}
	return string(body)
}
