package wgclient

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	enrollmentv1 "github.com/devcxl/agent-mesh/gen/proto/enrollment/v1"
	"github.com/devcxl/agent-mesh/gen/proto/enrollment/v1/enrollmentv1connect"
)

const (
	// PersistentKeepaliveSeconds is the canonical WireGuard keepalive interval across NAT/CGNAT.
	PersistentKeepaliveSeconds = 25
	wireGuardKeyLen            = 32
)

var (
	// ErrNotStarted is returned when dataplane operations are invoked before Client is started.
	ErrNotStarted = errors.New("wgclient: client not started")
	// ErrInvalidKey is returned when a WireGuard private or public key fails validation.
	ErrInvalidKey = errors.New("wgclient: invalid wireguard key")
)

// KeyPair holds a base64-encoded Curve25519 WireGuard keypair.
type KeyPair struct {
	PrivateKey string
	PublicKey  string
}

// GenerateKeyPair generates a new X25519 WireGuard keypair using crypto/ecdh.
// Private keys never leave the node.
func GenerateKeyPair() (KeyPair, error) {
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return KeyPair{}, fmt.Errorf("wgclient: generate x25519 keypair: %w", err)
	}
	return KeyPair{
		PrivateKey: base64.StdEncoding.EncodeToString(priv.Bytes()),
		PublicKey:  base64.StdEncoding.EncodeToString(priv.PublicKey().Bytes()),
	}, nil
}

// PublicKeyFromPrivate derives the base64 WireGuard public key from a base64 private key.
func PublicKeyFromPrivate(privateKeyB64 string) (string, error) {
	raw, err := decodeBase64Key(privateKeyB64)
	if err != nil {
		return "", err
	}
	priv, err := ecdh.X25519().NewPrivateKey(raw)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidKey, err)
	}
	return base64.StdEncoding.EncodeToString(priv.PublicKey().Bytes()), nil
}

// ValidatePublicKey reports whether k is a well-formed base64 WireGuard public key.
func ValidatePublicKey(k string) error {
	_, err := decodeBase64Key(k)
	return err
}

// InterfaceConfig describes the local WireGuard interface configuration.
type InterfaceConfig struct {
	PrivateKey string
	Address    netip.Prefix
	MTU        int
	ListenPort int
}

// PeerConfig describes the Hub star relay peer configuration.
type PeerConfig struct {
	PublicKey           string
	PresharedKey        string
	Endpoint            netip.AddrPort
	AllowedIPs          []netip.Prefix
	PersistentKeepalive int
}

func (p PeerConfig) withDefaults() PeerConfig {
	if p.PersistentKeepalive <= 0 {
		p.PersistentKeepalive = PersistentKeepaliveSeconds
	}
	if len(p.AllowedIPs) == 0 {
		p.AllowedIPs = []netip.Prefix{netip.MustParsePrefix("10.66.0.0/16")}
	}
	return p
}

// FormatUAPIConfig formats a WireGuard UAPI `set=1` payload with hex-encoded keys
// and `persistent_keepalive_interval=25`.
func FormatUAPIConfig(iface InterfaceConfig, peer PeerConfig) (string, error) {
	privHex, err := base64ToHexKey(iface.PrivateKey)
	if err != nil {
		return "", fmt.Errorf("wgclient: interface private key: %w", err)
	}
	peer = peer.withDefaults()
	pubHex, err := base64ToHexKey(peer.PublicKey)
	if err != nil {
		return "", fmt.Errorf("wgclient: peer public key: %w", err)
	}
	if !peer.Endpoint.IsValid() {
		return "", errors.New("wgclient: valid peer endpoint is required")
	}

	var b strings.Builder
	b.WriteString("set=1\n")
	fmt.Fprintf(&b, "private_key=%s\n", privHex)
	if iface.ListenPort > 0 {
		fmt.Fprintf(&b, "listen_port=%d\n", iface.ListenPort)
	}
	b.WriteString("replace_peers=true\n")
	fmt.Fprintf(&b, "public_key=%s\n", pubHex)
	if peer.PresharedKey != "" {
		pskHex, err := base64ToHexKey(peer.PresharedKey)
		if err != nil {
			return "", fmt.Errorf("wgclient: peer preshared key: %w", err)
		}
		fmt.Fprintf(&b, "preshared_key=%s\n", pskHex)
	}
	fmt.Fprintf(&b, "endpoint=%s\n", peer.Endpoint.String())
	fmt.Fprintf(&b, "persistent_keepalive_interval=%d\n", peer.PersistentKeepalive)
	b.WriteString("replace_allowed_ips=true\n")
	for _, cidr := range peer.AllowedIPs {
		if !cidr.IsValid() {
			return "", fmt.Errorf("wgclient: invalid allowed_ip %v", cidr)
		}
		fmt.Fprintf(&b, "allowed_ip=%s\n", cidr.String())
	}
	b.WriteString("\n")
	return b.String(), nil
}

// FormatINIConfig formats a `wg-quick` compatible INI configuration with `PersistentKeepalive = 25`
// and `MTU = 1280`.
func FormatINIConfig(iface InterfaceConfig, peer PeerConfig) (string, error) {
	if _, err := decodeBase64Key(iface.PrivateKey); err != nil {
		return "", fmt.Errorf("wgclient: interface private key: %w", err)
	}
	peer = peer.withDefaults()
	if _, err := decodeBase64Key(peer.PublicKey); err != nil {
		return "", fmt.Errorf("wgclient: peer public key: %w", err)
	}
	if !peer.Endpoint.IsValid() {
		return "", errors.New("wgclient: valid peer endpoint is required")
	}
	mtu := iface.MTU
	if mtu <= 0 {
		mtu = DefaultMTU
	}

	allowed := make([]string, 0, len(peer.AllowedIPs))
	for _, cidr := range peer.AllowedIPs {
		if !cidr.IsValid() {
			return "", fmt.Errorf("wgclient: invalid allowed_ip %v", cidr)
		}
		allowed = append(allowed, cidr.String())
	}

	var b strings.Builder
	b.WriteString("[Interface]\n")
	fmt.Fprintf(&b, "PrivateKey = %s\n", iface.PrivateKey)
	if iface.Address.IsValid() {
		fmt.Fprintf(&b, "Address = %s\n", iface.Address.String())
	}
	fmt.Fprintf(&b, "MTU = %d\n", mtu)
	if iface.ListenPort > 0 {
		fmt.Fprintf(&b, "ListenPort = %d\n", iface.ListenPort)
	}
	b.WriteString("\n[Peer]\n")
	fmt.Fprintf(&b, "PublicKey = %s\n", peer.PublicKey)
	if peer.PresharedKey != "" {
		fmt.Fprintf(&b, "PresharedKey = %s\n", peer.PresharedKey)
	}
	fmt.Fprintf(&b, "Endpoint = %s\n", peer.Endpoint.String())
	fmt.Fprintf(&b, "AllowedIPs = %s\n", strings.Join(allowed, ", "))
	fmt.Fprintf(&b, "PersistentKeepalive = %d\n", peer.PersistentKeepalive)
	return b.String(), nil
}

// TransportApplier applies WireGuard UAPI configurations and dynamic endpoint updates.
type TransportApplier interface {
	ApplyUAPI(ctx context.Context, uapiPayload string) error
	UpdateEndpoint(ctx context.Context, peerPublicKey string, endpoint netip.AddrPort) error
}

// NetstackProvider is implemented by transports that own a packet-tunnel netstack, such as
// UserspaceTransport (wireguard-go + gVisor). When present, Client uses this netstack instead
// of constructing one, so Hub RPC traffic is guaranteed to traverse the configured tunnel.
type NetstackProvider interface {
	Netstack() Netstack
}

// UAPITransportApplier applies UAPI configs via `/var/run/wireguard/<iface>.sock` on Linux
// or falls back to `wg set` CLI.
type UAPITransportApplier struct {
	InterfaceName string
	SocketDir     string
	WGBinary      string
}

func (a *UAPITransportApplier) ifaceName() string {
	if a.InterfaceName == "" {
		return DefaultInterfaceName()
	}
	return a.InterfaceName
}

func (a *UAPITransportApplier) socketPath() string {
	dir := a.SocketDir
	if dir == "" {
		dir = "/var/run/wireguard"
	}
	return filepath.Join(dir, a.ifaceName()+".sock")
}

func (a *UAPITransportApplier) hasUAPISocket() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	info, err := os.Stat(a.socketPath())
	return err == nil && info.Mode()&os.ModeSocket != 0
}

func (a *UAPITransportApplier) ApplyUAPI(ctx context.Context, uapiPayload string) error {
	if runtime.GOOS != "linux" {
		return fmt.Errorf("wgclient: OS wireguard UAPI only supported on linux (got %s); use UserspaceTransport", runtime.GOOS)
	}
	if a.hasUAPISocket() {
		return a.sendSocket(ctx, uapiPayload)
	}
	return errors.New("wgclient: wireguard UAPI socket not found; ensure wireguard-go or kernel interface is initialized")
}

func (a *UAPITransportApplier) UpdateEndpoint(ctx context.Context, peerPublicKey string, endpoint netip.AddrPort) error {
	if runtime.GOOS != "linux" {
		return fmt.Errorf("wgclient: OS wireguard endpoint update only supported on linux (got %s)", runtime.GOOS)
	}
	if a.hasUAPISocket() {
		pubHex, err := base64ToHexKey(peerPublicKey)
		if err != nil {
			return err
		}
		payload := fmt.Sprintf("set=1\npublic_key=%s\nendpoint=%s\n\n", pubHex, endpoint.String())
		return a.sendSocket(ctx, payload)
	}
	bin := a.WGBinary
	if bin == "" {
		bin = "wg"
	}
	return runCmd(ctx, bin, "set", a.ifaceName(), "peer", peerPublicKey, "endpoint", endpoint.String())
}

func (a *UAPITransportApplier) sendSocket(ctx context.Context, payload string) error {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", a.socketPath())
	if err != nil {
		return fmt.Errorf("wgclient: dial uapi %s: %w", a.socketPath(), err)
	}
	defer conn.Close()

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if _, err := conn.Write([]byte(payload)); err != nil {
		return fmt.Errorf("wgclient: write uapi: %w", err)
	}

	var resp bytes.Buffer
	scanner := bufio.NewScanner(conn)
	for scanner.Scan() {
		line := scanner.Text()
		resp.WriteString(line)
		resp.WriteByte('\n')
		if line == "" {
			break
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("wgclient: read uapi: %w", err)
	}
	for _, line := range strings.Split(resp.String(), "\n") {
		if val, ok := strings.CutPrefix(line, "errno="); ok {
			if code, parseErr := strconv.Atoi(strings.TrimSpace(val)); parseErr == nil && code != 0 {
				return fmt.Errorf("wgclient: uapi errno=%d", code)
			}
		}
	}
	return nil
}

// MemoryTransportApplier records WireGuard UAPI updates in memory for unprivileged tests.
// It never configures a kernel interface or userspace WireGuard device, so StartWithEnrollment
// rejects it unless Config.AllowTestTransport is set: a production --wg-enabled node must not
// silently run without a real tunnel.
type MemoryTransportApplier struct {
	mu              sync.RWMutex
	AppliedPayloads []string
	EndpointUpdates []netip.AddrPort
	Err             error
}

func (m *MemoryTransportApplier) ApplyUAPI(_ context.Context, uapiPayload string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Err != nil {
		return m.Err
	}
	m.AppliedPayloads = append(m.AppliedPayloads, uapiPayload)
	return nil
}

func (m *MemoryTransportApplier) UpdateEndpoint(_ context.Context, _ string, endpoint netip.AddrPort) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Err != nil {
		return m.Err
	}
	m.EndpointUpdates = append(m.EndpointUpdates, endpoint)
	return nil
}

// SnapshotUpdates returns a copy of recorded endpoint updates.
func (m *MemoryTransportApplier) SnapshotUpdates() []netip.AddrPort {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]netip.AddrPort, len(m.EndpointUpdates))
	copy(out, m.EndpointUpdates)
	return out
}

// Config configures a node WireGuard client.
type Config struct {
	Mode                Mode
	InterfaceName       string
	MTU                 int
	ListenPort          int
	PersistentKeepalive int
	DNSRefreshInterval  time.Duration
	KeyPair             *KeyPair
	LookupIP            LookupIPFunc
	Transport           TransportApplier
	// AllowTestTransport opts into MemoryTransportApplier, which only records UAPI payloads and
	// does not create a WireGuard tunnel. Tests set it; production --wg-enabled must not.
	AllowTestTransport bool
	TUNFactory         func(cfg TUNConfig) (TUNDevice, error)
	NetstackFactory    func(localIP netip.Addr) (Netstack, error)
	OnEndpointError    func(error)
}

func (c Config) withDefaults() Config {
	if c.Mode == "" {
		c.Mode = ModeNetstack
	}
	if c.InterfaceName == "" {
		c.InterfaceName = DefaultInterfaceName()
	}
	if c.MTU <= 0 {
		c.MTU = DefaultMTU
	}
	if c.PersistentKeepalive <= 0 {
		c.PersistentKeepalive = PersistentKeepaliveSeconds
	}
	if c.DNSRefreshInterval <= 0 {
		c.DNSRefreshInterval = DefaultDNSRefreshInterval
	}
	if c.Transport == nil {
		c.Transport = &UAPITransportApplier{InterfaceName: c.InterfaceName}
	}
	if c.TUNFactory == nil {
		c.TUNFactory = func(cfg TUNConfig) (TUNDevice, error) {
			return NewOSTUNDevice(cfg)
		}
	}
	if c.NetstackFactory == nil {
		// No host-network fallback: a production --wg-enabled node must supply a real tunnel
		// (UserspaceTransport implements NetstackProvider). Tests may inject a factory.
		c.NetstackFactory = func(netip.Addr) (Netstack, error) {
			return nil, errors.New("wgclient: no userspace netstack configured; use UserspaceTransport or inject NetstackFactory")
		}
	}
	return c
}

// Client manages node WireGuard enrollment, dual-mode dataplane (TUN or userspace netstack),
// PersistentKeepalive=25 UAPI/INI configuration, and 30s Hub DNS re-resolution.
type Client struct {
	cfg Config

	mu         sync.RWMutex
	started    bool
	closed     bool
	keyPair    KeyPair
	ifaceCfg   InterfaceConfig
	peerCfg    PeerConfig
	uapiConfig string
	iniConfig  string
	tun        TUNDevice
	netstack   Netstack
	resolver   *EndpointResolver
}

// NewClient constructs a dual-mode WireGuard node client.
func NewClient(cfg Config) *Client {
	return &Client{
		cfg: cfg.withDefaults(),
	}
}

// EnrollAndStart generates a local Curve25519 keypair (if absent), calls EnrollmentService.JoinMesh,
// and brings up the configured TUN or userspace netstack dataplane.
func (c *Client) EnrollAndStart(
	ctx context.Context,
	enrollClient enrollmentv1connect.EnrollmentServiceClient,
	req *enrollmentv1.JoinMeshRequest,
) (*enrollmentv1.JoinMeshResponse, error) {
	if enrollClient == nil {
		return nil, errors.New("wgclient: enrollment client is required")
	}
	if req == nil {
		return nil, errors.New("wgclient: join request is required")
	}

	var kp KeyPair
	if c.cfg.KeyPair != nil && c.cfg.KeyPair.PrivateKey != "" {
		kp = *c.cfg.KeyPair
		if kp.PublicKey == "" {
			pub, err := PublicKeyFromPrivate(kp.PrivateKey)
			if err != nil {
				return nil, err
			}
			kp.PublicKey = pub
		}
	} else {
		var err error
		kp, err = GenerateKeyPair()
		if err != nil {
			return nil, err
		}
	}

	reqClone := &enrollmentv1.JoinMeshRequest{
		Token:                req.GetToken(),
		DeviceFingerprint:    req.GetDeviceFingerprint(),
		Name:                 req.GetName(),
		DeviceType:           req.GetDeviceType(),
		WgPublicKey:          kp.PublicKey,
		OsInfoJson:           req.GetOsInfoJson(),
		CapabilitiesJson:     req.GetCapabilitiesJson(),
		ProtocolVersion:      req.GetProtocolVersion(),
		SupportedBuiltinKeys: append([]string(nil), req.GetSupportedBuiltinKeys()...),
	}

	resp, err := enrollClient.JoinMesh(ctx, connect.NewRequest(reqClone))
	if err != nil {
		return nil, fmt.Errorf("wgclient: join mesh: %w", err)
	}
	if err := c.StartWithEnrollment(ctx, kp, resp.Msg); err != nil {
		return nil, err
	}
	return resp.Msg, nil
}

// StartWithEnrollment starts the WireGuard client dataplane and 30s DNS re-resolver
// using an existing keypair and JoinMeshResponse.
func (c *Client) StartWithEnrollment(ctx context.Context, kp KeyPair, resp *enrollmentv1.JoinMeshResponse) error {
	if resp == nil {
		return errors.New("wgclient: join response is required")
	}
	c.mu.RLock()
	closed := c.closed
	c.mu.RUnlock()
	if closed {
		return errors.New("wgclient: client closed")
	}
	if _, isMemory := c.cfg.Transport.(*MemoryTransportApplier); isMemory && !c.cfg.AllowTestTransport {
		return errors.New("wgclient: memory transport does not establish a WireGuard tunnel; configure a real UAPI/TUN transport (tests must set AllowTestTransport)")
	}
	assignedIP, err := netip.ParseAddr(strings.TrimSpace(resp.GetAssignedIp()))
	if err != nil || !assignedIP.Is4() {
		return fmt.Errorf("wgclient: invalid assigned_ip %q", resp.GetAssignedIp())
	}
	meshCIDRStr := strings.TrimSpace(resp.GetMeshCidr())
	if meshCIDRStr == "" {
		meshCIDRStr = "10.66.0.0/16"
	}
	meshCIDR, err := netip.ParsePrefix(meshCIDRStr)
	if err != nil {
		return fmt.Errorf("wgclient: invalid mesh_cidr %q: %w", meshCIDRStr, err)
	}
	ifacePrefix := netip.PrefixFrom(assignedIP.Unmap(), meshCIDR.Bits())

	resolver, err := NewEndpointResolver(resp.GetHubEndpoint(), c.cfg.DNSRefreshInterval, c.cfg.LookupIP)
	if err != nil {
		return err
	}
	resolvedEndpoint, _, err := resolver.ResolveOnce(ctx)
	if err != nil {
		return err
	}

	ifaceCfg := InterfaceConfig{
		PrivateKey: kp.PrivateKey,
		Address:    ifacePrefix,
		MTU:        c.cfg.MTU,
		ListenPort: c.cfg.ListenPort,
	}
	peerCfg := PeerConfig{
		PublicKey:           resp.GetHubPublicKey(),
		Endpoint:            resolvedEndpoint,
		AllowedIPs:          []netip.Prefix{meshCIDR},
		PersistentKeepalive: c.cfg.PersistentKeepalive,
	}

	uapiStr, err := FormatUAPIConfig(ifaceCfg, peerCfg)
	if err != nil {
		return err
	}
	iniStr, err := FormatINIConfig(ifaceCfg, peerCfg)
	if err != nil {
		return err
	}

	if err := c.cfg.Transport.ApplyUAPI(ctx, uapiStr); err != nil {
		return fmt.Errorf("wgclient: apply uapi config: %w", err)
	}

	var (
		tunDev TUNDevice
		ns     Netstack
	)
	switch c.cfg.Mode {
	case ModeTUN:
		tunCfg := TUNConfig{
			InterfaceName: c.cfg.InterfaceName,
			Address:       ifacePrefix,
			MTU:           c.cfg.MTU,
		}
		tunDev, err = c.cfg.TUNFactory(tunCfg)
		if err != nil {
			return fmt.Errorf("wgclient: create tun device: %w", err)
		}
		if err := tunDev.Configure(ctx, tunCfg); err != nil {
			_ = tunDev.Close()
			return fmt.Errorf("wgclient: configure tun device: %w", err)
		}
	case ModeNetstack:
		// A transport that owns its netstack (UserspaceTransport) is authoritative: its
		// packet path is the WireGuard tunnel. Never substitute a host-network stack.
		if provider, ok := c.cfg.Transport.(NetstackProvider); ok {
			ns = provider.Netstack()
		}
		if ns == nil {
			ns, err = c.cfg.NetstackFactory(assignedIP.Unmap())
			if err != nil {
				return fmt.Errorf("wgclient: create netstack: %w", err)
			}
		}
		if ns == nil {
			return errors.New("wgclient: netstack mode requires a WireGuard-backed netstack")
		}
	default:
		return fmt.Errorf("wgclient: unsupported mode %q", c.cfg.Mode)
	}

	c.mu.Lock()
	if c.started {
		c.mu.Unlock()
		if tunDev != nil {
			_ = tunDev.Close()
		}
		if ns != nil {
			_ = ns.Close()
		}
		return errors.New("wgclient: client already started")
	}
	c.started = true
	c.keyPair = kp
	c.ifaceCfg = ifaceCfg
	c.peerCfg = peerCfg
	c.uapiConfig = uapiStr
	c.iniConfig = iniStr
	c.tun = tunDev
	c.netstack = ns
	c.resolver = resolver
	c.mu.Unlock()

	// The resolver outlives the enrollment call: callers commonly pass a short startup context
	// with `defer cancel()`, which must not stop background DNS re-resolution. Close stops it.
	resolver.Start(context.WithoutCancel(ctx), func(_, next netip.AddrPort) {
		c.handleEndpointChange(next)
	}, c.cfg.OnEndpointError)

	return nil
}

func (c *Client) handleEndpointChange(next netip.AddrPort) {
	c.mu.Lock()
	if !c.started {
		c.mu.Unlock()
		return
	}
	c.peerCfg.Endpoint = next
	if uapi, err := FormatUAPIConfig(c.ifaceCfg, c.peerCfg); err == nil {
		c.uapiConfig = uapi
	}
	if ini, err := FormatINIConfig(c.ifaceCfg, c.peerCfg); err == nil {
		c.iniConfig = ini
	}
	pubKey := c.peerCfg.PublicKey
	c.mu.Unlock()

	updateCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.cfg.Transport.UpdateEndpoint(updateCtx, pubKey, next); err != nil && c.cfg.OnEndpointError != nil {
		c.cfg.OnEndpointError(err)
	}
}

// Mode returns the configured dataplane mode (ModeTUN or ModeNetstack).
func (c *Client) Mode() Mode {
	return c.cfg.Mode
}

// CurrentEndpoint returns the active resolved Hub WireGuard endpoint.
func (c *Client) CurrentEndpoint() netip.AddrPort {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.peerCfg.Endpoint
}

// CurrentUAPIConfig returns the latest formatted WireGuard UAPI payload.
func (c *Client) CurrentUAPIConfig() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.uapiConfig
}

// CurrentINIConfig returns the latest formatted wg-quick INI configuration.
func (c *Client) CurrentINIConfig() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.iniConfig
}

// TUN returns the active TUNDevice when running in ModeTUN, or nil otherwise.
func (c *Client) TUN() TUNDevice {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.tun
}

// Netstack returns the active Netstack when running in ModeNetstack, or nil otherwise.
func (c *Client) Netstack() Netstack {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.netstack
}

// DialContext dials over the userspace tunnel netstack in ModeNetstack. In ModeTUN the host
// OS routes packets through the kernel WireGuard interface, so the standard dialer is used.
func (c *Client) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	c.mu.RLock()
	started := c.started
	ns := c.netstack
	c.mu.RUnlock()
	if !started {
		return nil, ErrNotStarted
	}
	if ns != nil {
		return ns.DialContext(ctx, network, address)
	}
	d := &net.Dialer{Timeout: 10 * time.Second}
	return d.DialContext(ctx, network, address)
}

// HTTPClient returns an *http.Client routed through the active WireGuard dataplane.
func (c *Client) HTTPClient(timeout time.Duration) (*http.Client, error) {
	c.mu.RLock()
	started := c.started
	ns := c.netstack
	c.mu.RUnlock()
	if !started {
		return nil, ErrNotStarted
	}
	if ns != nil {
		return ns.HTTPClient(timeout), nil
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	// The Hub control plane is served over the WireGuard internal plane with
	// cleartext HTTP/2 (h2c). Connect bidi streams such as StreamChat require
	// HTTP/2, and Go's default transport only negotiates it over TLS.
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		base = &http.Transport{}
	}
	tr := base.Clone()
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	tr.Protocols = protocols
	return &http.Client{Timeout: timeout, Transport: tr}, nil
}

// Close stops the DNS re-resolver and tears down the active TUN/Netstack dataplane and the
// WireGuard transport that owns it. It is idempotent.
func (c *Client) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.started = false
	res := c.resolver
	tunDev := c.tun
	ns := c.netstack
	c.resolver = nil
	c.tun = nil
	c.netstack = nil
	c.mu.Unlock()

	if res != nil {
		res.Stop()
	}
	var errs []error
	if tunDev != nil {
		if err := tunDev.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if ns != nil {
		if err := ns.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	// The transport may own the WireGuard device (UserspaceTransport); stopping it last
	// terminates the device routines and the embedded netstack.
	if closer, ok := c.cfg.Transport.(io.Closer); ok {
		if err := closer.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func decodeBase64Key(k string) ([]byte, error) {
	k = strings.TrimSpace(k)
	if k == "" {
		return nil, ErrInvalidKey
	}
	raw, err := base64.StdEncoding.DecodeString(k)
	if err != nil || len(raw) != wireGuardKeyLen {
		return nil, ErrInvalidKey
	}
	allZero := true
	for _, b := range raw {
		if b != 0 {
			allZero = false
			break
		}
	}
	if allZero {
		return nil, ErrInvalidKey
	}
	return raw, nil
}

func base64ToHexKey(k string) (string, error) {
	raw, err := decodeBase64Key(k)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

// CheckExecAvailable verifies if `wg` CLI is installed (diagnostic helper).
func CheckExecAvailable() bool {
	_, err := exec.LookPath("wg")
	return err == nil
}
