package wgclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
)

// Mode selects the client WireGuard dataplane mode.
type Mode string

const (
	// ModeTUN attaches a kernel TUN interface (requires OS TUN privileges).
	ModeTUN Mode = "tun"
	// ModeNetstack runs WireGuard in a purely userspace TCP/IP netstack (unprivileged).
	ModeNetstack Mode = "netstack"

	// DefaultMTU is the canonical WireGuard overlay MTU matching hub sysctl/systemd tuning.
	DefaultMTU = 1280
)

var (
	// ErrTUNClosed is returned when reading from or writing to a closed TUN device.
	ErrTUNClosed = errors.New("wgclient: tun device closed")
	// ErrTUNUnsupportedOS is returned when kernel TUN setup is invoked on an unsupported OS.
	ErrTUNUnsupportedOS = errors.New("wgclient: kernel tun setup unsupported on this OS")
)

// TUNConfig configures a TUN interface.
type TUNConfig struct {
	InterfaceName string
	Address       netip.Prefix
	MTU           int
	DNS           []netip.Addr
}

func (c TUNConfig) withDefaults() TUNConfig {
	if c.InterfaceName == "" {
		c.InterfaceName = DefaultInterfaceName()
	}
	if c.MTU <= 0 {
		c.MTU = DefaultMTU
	}
	return c
}

// DefaultInterfaceName returns the platform-conventional WireGuard interface name.
func DefaultInterfaceName() string {
	if runtime.GOOS == "windows" {
		return "AgentMesh"
	}
	return "wg0"
}

// TUNDevice abstracts a kernel or in-memory TUN device.
type TUNDevice interface {
	Name() string
	MTU() int
	Address() netip.Prefix
	Configure(ctx context.Context, cfg TUNConfig) error
	ReadPacket(buf []byte) (int, error)
	WritePacket(buf []byte) (int, error)
	Close() error
}

// OSTUNDevice configures an OS-level TUN device via platform networking tools (`ip` on Linux, `netsh` on Windows).
type OSTUNDevice struct {
	mu     sync.RWMutex
	cfg    TUNConfig
	closed bool
}

// NewOSTUNDevice constructs an OS TUN adapter.
func NewOSTUNDevice(cfg TUNConfig) (*OSTUNDevice, error) {
	cfg = cfg.withDefaults()
	return &OSTUNDevice{cfg: cfg}, nil
}

func (d *OSTUNDevice) Name() string {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.cfg.InterfaceName
}

func (d *OSTUNDevice) MTU() int {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.cfg.MTU
}

func (d *OSTUNDevice) Address() netip.Prefix {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.cfg.Address
}

// Configure applies the interface address and MTU on Linux or Windows.
func (d *OSTUNDevice) Configure(ctx context.Context, cfg TUNConfig) error {
	cfg = cfg.withDefaults()
	if !cfg.Address.IsValid() {
		return errors.New("wgclient: valid TUN address prefix is required")
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return ErrTUNClosed
	}

	switch runtime.GOOS {
	case "linux":
		if err := runCmd(ctx, "ip", "addr", "replace", cfg.Address.String(), "dev", cfg.InterfaceName); err != nil {
			return fmt.Errorf("wgclient: linux ip addr replace: %w", err)
		}
		if err := runCmd(ctx, "ip", "link", "set", "dev", cfg.InterfaceName, "mtu", strconv.Itoa(cfg.MTU), "up"); err != nil {
			return fmt.Errorf("wgclient: linux ip link set: %w", err)
		}
	case "windows":
		mask := prefixMaskString(cfg.Address)
		if err := runCmd(ctx, "netsh", "interface", "ip", "set", "address",
			"name="+cfg.InterfaceName, "static", cfg.Address.Addr().String(), mask); err != nil {
			return fmt.Errorf("wgclient: windows netsh set address: %w", err)
		}
		if err := runCmd(ctx, "netsh", "interface", "ipv4", "set", "subinterface",
			cfg.InterfaceName, fmt.Sprintf("mtu=%d", cfg.MTU), "store=persistent"); err != nil {
			return fmt.Errorf("wgclient: windows netsh set mtu: %w", err)
		}
	default:
		return fmt.Errorf("%w: %s", ErrTUNUnsupportedOS, runtime.GOOS)
	}

	d.cfg = cfg
	return nil
}

func (d *OSTUNDevice) ReadPacket(_ []byte) (int, error) {
	d.mu.RLock()
	closed := d.closed
	d.mu.RUnlock()
	if closed {
		return 0, ErrTUNClosed
	}
	return 0, io.EOF
}

func (d *OSTUNDevice) WritePacket(buf []byte) (int, error) {
	d.mu.RLock()
	closed := d.closed
	d.mu.RUnlock()
	if closed {
		return 0, ErrTUNClosed
	}
	return len(buf), nil
}

func (d *OSTUNDevice) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closed = true
	return nil
}

func runCmd(ctx context.Context, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %w (%s)", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func prefixMaskString(p netip.Prefix) string {
	bits := p.Bits()
	if bits < 0 {
		bits = 32
	}
	if bits > 32 {
		bits = 32
	}
	var m uint32
	if bits > 0 {
		m = ^uint32(0) << (32 - bits)
	}
	return fmt.Sprintf("%d.%d.%d.%d", byte(m>>24), byte(m>>16), byte(m>>8), byte(m))
}

// MemoryTUNDevice is an unprivileged in-memory TUNDevice for tests and dry runs.
type MemoryTUNDevice struct {
	mu         sync.RWMutex
	cfg        TUNConfig
	closed     bool
	inbound    chan []byte
	outbound   chan []byte
	Configured []TUNConfig
}

// NewMemoryTUNDevice creates an in-memory TUN device with buffered packet queues.
func NewMemoryTUNDevice(cfg TUNConfig) *MemoryTUNDevice {
	cfg = cfg.withDefaults()
	return &MemoryTUNDevice{
		cfg:      cfg,
		inbound:  make(chan []byte, 64),
		outbound: make(chan []byte, 64),
	}
}

func (m *MemoryTUNDevice) Name() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cfg.InterfaceName
}

func (m *MemoryTUNDevice) MTU() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cfg.MTU
}

func (m *MemoryTUNDevice) Address() netip.Prefix {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cfg.Address
}

func (m *MemoryTUNDevice) Configure(_ context.Context, cfg TUNConfig) error {
	cfg = cfg.withDefaults()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrTUNClosed
	}
	m.cfg = cfg
	m.Configured = append(m.Configured, cfg)
	return nil
}

// EnqueueInbound injects a packet for ReadPacket consumers in tests.
func (m *MemoryTUNDevice) EnqueueInbound(pkt []byte) error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.closed {
		return ErrTUNClosed
	}
	cp := append([]byte(nil), pkt...)
	select {
	case m.inbound <- cp:
		return nil
	default:
		return errors.New("wgclient: memory tun inbound buffer full")
	}
}

func (m *MemoryTUNDevice) ReadPacket(buf []byte) (int, error) {
	pkt, ok := <-m.inbound
	if !ok {
		return 0, ErrTUNClosed
	}
	n := copy(buf, pkt)
	return n, nil
}

func (m *MemoryTUNDevice) WritePacket(buf []byte) (int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.closed {
		return 0, ErrTUNClosed
	}
	cp := append([]byte(nil), buf...)
	select {
	case m.outbound <- cp:
		return len(buf), nil
	default:
		return 0, errors.New("wgclient: memory tun outbound buffer full")
	}
}

// DrainOutbound pops a written packet from the outbound test queue if available.
func (m *MemoryTUNDevice) DrainOutbound() ([]byte, bool) {
	select {
	case pkt := <-m.outbound:
		return pkt, true
	default:
		return nil, false
	}
}

func (m *MemoryTUNDevice) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil
	}
	m.closed = true
	close(m.inbound)
	return nil
}
