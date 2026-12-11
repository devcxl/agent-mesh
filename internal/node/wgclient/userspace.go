package wgclient

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/device"
	wgnetstack "golang.zx2c4.com/wireguard/tun/netstack"
)

const (
	// DefaultTunnelHandshakeTimeout bounds how long a --wg-enabled node waits for the first
	// WireGuard handshake before failing closed.
	DefaultTunnelHandshakeTimeout = 15 * time.Second

	// handshakeProbeInterval is how often the dataplane injects a probe packet while it
	// waits for the first handshake. The probe only needs to egress the tunnel, so its
	// payload and destination service are irrelevant.
	handshakeProbeInterval = 2 * time.Second
	// handshakePollInterval is how often the device UAPI state is sampled for a handshake.
	handshakePollInterval = 100 * time.Millisecond
	// defaultHandshakeProbePort is the Hub internal RPC port; packets to it are routed into
	// the tunnel (AllowedIPs = mesh CIDR) and provoke the handshake even if it is closed.
	defaultHandshakeProbePort = 7443
)

var (
	// ErrUserspaceClosed is returned when a UserspaceTransport is used after Close.
	ErrUserspaceClosed = errors.New("wgclient: userspace wireguard transport closed")
	// ErrHandshakeFailed is returned when the WireGuard peer never completes a handshake.
	ErrHandshakeFailed = errors.New("wgclient: wireguard handshake failed")
)

// UserspaceConfig configures an unprivileged userspace WireGuard dataplane:
// wireguard-go encrypts/decrypts packets and gVisor's netstack provides the TCP/IP stack,
// so no kernel TUN device, root privileges or OS-level WireGuard interface is required.
type UserspaceConfig struct {
	// InterfaceName is diagnostic only: a userspace device has no OS interface to name.
	InterfaceName string
	// LocalIP is the mesh IPv4 address assigned to this node (JoinMeshResponse.assigned_ip).
	LocalIP netip.Addr
	// MeshCIDR is the overlay network routed to the single Hub peer (default 10.66.0.0/16).
	MeshCIDR netip.Prefix
	// MTU defaults to DefaultMTU (1280).
	MTU int
	// HandshakeTimeout defaults to DefaultTunnelHandshakeTimeout.
	HandshakeTimeout time.Duration
	// HandshakeProbe is an optional mesh address used to inject a packet that triggers the
	// peer handshake. It defaults to the first host of MeshCIDR on the Hub RPC port.
	HandshakeProbe netip.AddrPort
}

func (c UserspaceConfig) withDefaults() (UserspaceConfig, error) {
	c.LocalIP = c.LocalIP.Unmap()
	if !c.LocalIP.IsValid() || !c.LocalIP.Is4() {
		return c, fmt.Errorf("wgclient: userspace wireguard requires a valid IPv4 assigned address (got %q)", c.LocalIP)
	}
	if c.MeshCIDR == (netip.Prefix{}) {
		c.MeshCIDR = netip.MustParsePrefix("10.66.0.0/16")
	}
	meshAddr := c.MeshCIDR.Addr().Unmap()
	if !meshAddr.Is4() || c.MeshCIDR.Bits() < 0 || c.MeshCIDR.Bits() > 32 {
		return c, fmt.Errorf("wgclient: invalid IPv4 mesh CIDR %q", c.MeshCIDR)
	}
	c.MeshCIDR = netip.PrefixFrom(meshAddr, c.MeshCIDR.Bits()).Masked()
	if c.MTU <= 0 {
		c.MTU = DefaultMTU
	}
	if c.HandshakeTimeout <= 0 {
		c.HandshakeTimeout = DefaultTunnelHandshakeTimeout
	}
	if !c.HandshakeProbe.IsValid() {
		hubIP, ok := firstHostAddr(c.MeshCIDR)
		if !ok {
			return c, fmt.Errorf("wgclient: mesh CIDR %q has no assignable host address", c.MeshCIDR)
		}
		c.HandshakeProbe = netip.AddrPortFrom(hubIP, defaultHandshakeProbePort)
	} else if !c.HandshakeProbe.Addr().Is4() || !c.MeshCIDR.Contains(c.HandshakeProbe.Addr()) {
		return c, fmt.Errorf("wgclient: handshake probe %s must be an IPv4 address inside mesh CIDR %s", c.HandshakeProbe, c.MeshCIDR)
	}
	return c, nil
}

// UserspaceTransport is a real TransportApplier backed by a wireguard-go device and a
// gVisor netstack. It never falls back to the host network for Hub RPC traffic: the HTTP
// client handed to callers dials through the encrypted userspace tunnel.
type UserspaceTransport struct {
	cfg     UserspaceConfig
	dev     *device.Device
	tnet    *wgnetstack.Net
	ns      *tunnelNetstack
	peerEP  string
	handshk atomic.Int64 // unix nanoseconds of the last observed handshake

	mu     sync.Mutex
	closed bool
}

var (
	_ TransportApplier           = (*UserspaceTransport)(nil)
	_ NetstackProvider           = (*UserspaceTransport)(nil)
	_ interface{ Close() error } = (*UserspaceTransport)(nil)
)

// NewUserspaceTransport creates a wireguard-go device with an embedded gVisor netstack.
// The device is inert until ApplyUAPI configures the private key and Hub peer.
func NewUserspaceTransport(cfg UserspaceConfig) (*UserspaceTransport, error) {
	cfg, err := cfg.withDefaults()
	if err != nil {
		return nil, err
	}

	tunDev, tnet, err := wgnetstack.CreateNetTUN([]netip.Addr{cfg.LocalIP}, nil, cfg.MTU)
	if err != nil {
		return nil, fmt.Errorf("wgclient: create userspace netstack: %w", err)
	}

	// Discard wireguard-go's diagnostics: device logs must never risk leaking key material.
	logger := &device.Logger{Verbosef: device.DiscardLogf, Errorf: device.DiscardLogf}
	dev := device.NewDevice(tunDev, conn.NewDefaultBind(), logger)
	if dev == nil {
		_ = tunDev.Close()
		return nil, errors.New("wgclient: create wireguard device")
	}

	return &UserspaceTransport{
		cfg:  cfg,
		dev:  dev,
		tnet: tnet,
		ns: &tunnelNetstack{
			localIP: cfg.LocalIP,
			tnet:    tnet,
		},
	}, nil
}

// Netstack returns the gVisor-backed netstack that carries traffic over the tunnel.
func (t *UserspaceTransport) Netstack() Netstack {
	return t.ns
}

// InterfaceName reports the configured (diagnostic) interface name.
func (t *UserspaceTransport) InterfaceName() string {
	return t.cfg.InterfaceName
}

// ApplyUAPI applies the WireGuard UAPI payload to the userspace device, brings it up and
// blocks until the Hub peer completes a handshake. It fails closed: a node that cannot
// establish the tunnel must not silently fall back to the host network.
func (t *UserspaceTransport) ApplyUAPI(ctx context.Context, uapiPayload string) error {
	dev, err := t.device()
	if err != nil {
		return err
	}
	conf := deviceUAPIConfig(uapiPayload)
	if strings.TrimSpace(conf) == "" {
		return errors.New("wgclient: empty wireguard uapi configuration")
	}

	peerEP := uapiValue(conf, "endpoint")
	if err := dev.IpcSet(conf); err != nil {
		return fmt.Errorf("wgclient: apply wireguard device configuration: %w", err)
	}
	if err := dev.Up(); err != nil {
		return fmt.Errorf("wgclient: bring wireguard device up: %w", err)
	}
	t.mu.Lock()
	t.peerEP = peerEP
	t.mu.Unlock()

	if err := t.waitForHandshake(ctx); err != nil {
		if peerEP != "" {
			return fmt.Errorf("%w (hub endpoint %s): %v", ErrHandshakeFailed, peerEP, err)
		}
		return fmt.Errorf("%w: %v", ErrHandshakeFailed, err)
	}
	return nil
}

// UpdateEndpoint moves the live Hub peer to a newly resolved endpoint (DDNS/failover).
func (t *UserspaceTransport) UpdateEndpoint(ctx context.Context, peerPublicKey string, endpoint netip.AddrPort) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	dev, err := t.device()
	if err != nil {
		return err
	}
	if !endpoint.IsValid() || endpoint.Port() == 0 {
		return fmt.Errorf("wgclient: invalid wireguard peer endpoint %q", endpoint)
	}
	pubHex, err := base64ToHexKey(peerPublicKey)
	if err != nil {
		return fmt.Errorf("wgclient: update wireguard peer endpoint: %w", err)
	}
	// update_only=true keeps a stale public key from silently creating a new peer.
	payload := fmt.Sprintf("public_key=%s\nupdate_only=true\nendpoint=%s\n\n", pubHex, endpoint.String())
	if err := dev.IpcSet(payload); err != nil {
		return fmt.Errorf("wgclient: update wireguard peer endpoint: %w", err)
	}
	return nil
}

// LastHandshake reports the most recent successfully observed Hub handshake.
func (t *UserspaceTransport) LastHandshake() (time.Time, bool) {
	nano := t.handshk.Load()
	if nano <= 0 {
		return time.Time{}, false
	}
	return time.Unix(0, nano), true
}

// Close stops the WireGuard device and the embedded netstack. It is idempotent.
func (t *UserspaceTransport) Close() error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil
	}
	t.closed = true
	dev := t.dev
	t.mu.Unlock()

	if t.ns != nil {
		_ = t.ns.Close()
	}
	if dev != nil {
		// device.Close closes the channel TUN, stops all routine goroutines and waits for them.
		dev.Close()
	}
	return nil
}

func (t *UserspaceTransport) device() (*device.Device, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil, ErrUserspaceClosed
	}
	if t.dev == nil {
		return nil, ErrUserspaceClosed
	}
	return t.dev, nil
}

func (t *UserspaceTransport) waitForHandshake(ctx context.Context) error {
	if t.handshakeEstablished() {
		return nil
	}
	timeout := t.cfg.HandshakeTimeout
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	var probes sync.WaitGroup
	defer probes.Wait() // runs after cancel, so the probe loop has always stopped
	defer cancel()
	probes.Add(1)
	go func() {
		defer probes.Done()
		t.probeUntilHandshake(waitCtx)
	}()

	ticker := time.NewTicker(handshakePollInterval)
	defer ticker.Stop()
	for {
		if t.handshakeEstablished() {
			return nil
		}
		if ipc, err := t.dev.IpcGet(); err == nil && uapiHasHandshake(ipc) {
			t.markHandshake()
			return nil
		}
		select {
		case <-waitCtx.Done():
			if t.handshakeEstablished() {
				return nil
			}
			if errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf(
					"no handshake within %s; verify the Hub is reachable on UDP 443 at the configured endpoint, "+
						"that --wg-hub-public-key matches the Hub and that --wg-private-key is the node key",
					timeout)
			}
			return fmt.Errorf("handshake wait canceled: %w", waitCtx.Err())
		case <-ticker.C:
		}
	}
}

func (t *UserspaceTransport) handshakeEstablished() bool {
	if t.handshk.Load() > 0 {
		return true
	}
	ipc, err := t.dev.IpcGet()
	if err != nil {
		return false
	}
	if uapiHasHandshake(ipc) {
		t.markHandshake()
		return true
	}
	return false
}

func (t *UserspaceTransport) markHandshake() {
	t.handshk.Store(time.Now().UnixNano())
}

// probeUntilHandshake injects packets into the tunnel until ctx is done. The injected
// packet makes wireguard-go initiate the handshake even if persistent keepalive is off.
func (t *UserspaceTransport) probeUntilHandshake(ctx context.Context) {
	t.probeTunnel()
	ticker := time.NewTicker(handshakeProbeInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			t.probeTunnel()
		}
	}
}

func (t *UserspaceTransport) probeTunnel() {
	// A UDP "connection" through gVisor netstack emits a single IP packet; the routed packet
	// is what triggers the WireGuard handshake. It never leaves the tunnel endpoint.
	udpConn, err := t.tnet.DialUDPAddrPort(netip.AddrPort{}, t.cfg.HandshakeProbe)
	if err != nil {
		return
	}
	_, _ = udpConn.Write([]byte{0})
	_ = udpConn.Close()
}

// tunnelNetstack adapts gVisor's netstack to the Netstack interface.
type tunnelNetstack struct {
	localIP netip.Addr
	tnet    *wgnetstack.Net

	mu     sync.RWMutex
	closed bool
}

func (n *tunnelNetstack) LocalAddr() netip.Addr {
	return n.localIP
}

func (n *tunnelNetstack) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	n.mu.RLock()
	closed := n.closed
	tnet := n.tnet
	n.mu.RUnlock()
	if closed {
		return nil, ErrNetstackClosed
	}
	tunnelNetwork, err := tunnelDialNetwork(network)
	if err != nil {
		return nil, err
	}
	target, err := tunnelDialAddress(ctx, address)
	if err != nil {
		return nil, err
	}
	return tnet.DialContext(ctx, tunnelNetwork, target)
}

func (n *tunnelNetstack) ListenTCP(addr netip.AddrPort) (net.Listener, error) {
	n.mu.RLock()
	closed := n.closed
	tnet := n.tnet
	n.mu.RUnlock()
	if closed {
		return nil, ErrNetstackClosed
	}
	return tnet.ListenTCPAddrPort(addr)
}

func (n *tunnelNetstack) HTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	// The Hub control plane is served with cleartext HTTP/2 (h2c) on the
	// WireGuard internal plane. Connect bidi streams such as StreamChat require
	// HTTP/2, and Go's default transport only negotiates it over TLS.
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	tr := &http.Transport{
		DialContext:           n.DialContext,
		ForceAttemptHTTP2:     true,
		Protocols:             protocols,
		MaxIdleConns:          32,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &http.Client{Timeout: timeout, Transport: tr}
}

func (n *tunnelNetstack) Close() error {
	n.mu.Lock()
	n.closed = true
	n.mu.Unlock()
	return nil
}

func tunnelDialNetwork(network string) (string, error) {
	if network == "" {
		return "tcp", nil
	}
	switch network {
	case "tcp", "tcp4", "udp", "udp4":
		return network, nil
	default:
		return "", fmt.Errorf("wgclient: unsupported tunnel network %q", network)
	}
}

// tunnelDialAddress resolves a hostname with the host resolver (allowed: resolution only)
// and returns an IP:port dial target. All packets still traverse the WireGuard tunnel.
func tunnelDialAddress(ctx context.Context, address string) (string, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return "", fmt.Errorf("wgclient: invalid tunnel dial address %q: %w", address, err)
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return address, nil
	}
	addrs, lookupErr := net.DefaultResolver.LookupNetIP(ctx, "ip4", host)
	if lookupErr != nil {
		return "", fmt.Errorf("wgclient: resolve %q for tunnel dial: %w", host, lookupErr)
	}
	if len(addrs) == 0 {
		return "", fmt.Errorf("wgclient: no IPv4 address for %q", host)
	}
	return net.JoinHostPort(addrs[0].Unmap().String(), port), nil
}

// deviceUAPIConfig converts a UAPI socket payload into a Device.IpcSet payload:
// IpcSet takes the bare key/value body, while the UAPI socket protocol expects the
// leading `set=1` operation line.
func deviceUAPIConfig(payload string) string {
	lines := strings.Split(payload, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.TrimSpace(line) == "set=1" {
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

func uapiValue(conf, key string) string {
	prefix := key + "="
	for _, line := range strings.Split(conf, "\n") {
		if value, ok := strings.CutPrefix(line, prefix); ok {
			return value
		}
	}
	return ""
}

func uapiHasHandshake(ipc string) bool {
	for _, line := range strings.Split(ipc, "\n") {
		value, ok := strings.CutPrefix(line, "last_handshake_time_sec=")
		if !ok {
			continue
		}
		secs, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		if err == nil && secs > 0 {
			return true
		}
	}
	return false
}

// firstHostAddr returns the first assignable host in a prefix (network address + 1).
func firstHostAddr(prefix netip.Prefix) (netip.Addr, bool) {
	if !prefix.IsValid() || !prefix.Addr().Is4() {
		return netip.Addr{}, false
	}
	addr := prefix.Masked().Addr()
	for i := 0; i < 4; i++ {
		addr = addr.Next()
		if !addr.IsValid() {
			return netip.Addr{}, false
		}
		if prefix.Contains(addr) {
			return addr, true
		}
	}
	return netip.Addr{}, false
}
