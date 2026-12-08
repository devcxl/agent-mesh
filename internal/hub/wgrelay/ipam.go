package wgrelay

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"

	"github.com/jackc/pgx/v5"
)

const (
	// MeshCIDR is the canonical WireGuard star relay overlay network.
	MeshCIDR = "10.66.0.0/16"
	// HubMeshIP is the fixed Hub address inside the WireGuard overlay.
	HubMeshIP = "10.66.0.1"
	// ipamAdvisoryLockKey is used with pg_advisory_xact_lock to serialize IP allocation.
	ipamAdvisoryLockKey = "agent_mesh_wg_ipam"
)

var (
	// ErrIPPoolExhausted is returned when all usable addresses in 10.66.0.2..10.66.255.254 are taken.
	ErrIPPoolExhausted = errors.New("wgrelay: mesh IP pool exhausted")
	// ErrInvalidMeshIP is returned when an IP is outside 10.66.0.2..10.66.255.254 or reserved.
	ErrInvalidMeshIP = errors.New("wgrelay: invalid or reserved mesh IP")

	meshPrefix       = netip.MustParsePrefix(MeshCIDR)
	networkAddr      = netip.MustParseAddr("10.66.0.0")
	hubAddr          = netip.MustParseAddr(HubMeshIP)
	broadcastAddr    = netip.MustParseAddr("10.66.255.255")
	firstAllocatable = netip.MustParseAddr("10.66.0.2")
	lastAllocatable  = netip.MustParseAddr("10.66.255.254")
)

// IPAM allocates host /32 addresses within 10.66.0.2..10.66.255.254.
type IPAM struct {
	prefix    netip.Prefix
	hubIP     netip.Addr
	firstHost uint32
	lastHost  uint32
}

// NewIPAM constructs the default 10.66.0.0/16 star mesh IP allocator.
func NewIPAM() *IPAM {
	return &IPAM{
		prefix:    meshPrefix,
		hubIP:     hubAddr,
		firstHost: ipv4ToUint32(firstAllocatable),
		lastHost:  ipv4ToUint32(lastAllocatable),
	}
}

// AcquireLock acquires a PostgreSQL transaction-scoped advisory lock for IPAM allocation.
func (m *IPAM) AcquireLock(ctx context.Context, tx pgx.Tx) error {
	if tx == nil {
		return errors.New("wgrelay: nil tx for IPAM advisory lock")
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, ipamAdvisoryLockKey); err != nil {
		return fmt.Errorf("wgrelay: acquire ipam advisory lock: %w", err)
	}
	return nil
}

// IsReserved reports whether addr is a reserved address (.0.0, .0.1, .255.255) in the mesh.
func (m *IPAM) IsReserved(addr netip.Addr) bool {
	if !addr.IsValid() || !addr.Is4() {
		return true
	}
	addr = addr.Unmap()
	return addr == networkAddr || addr == hubAddr || addr == broadcastAddr
}

// IsValidPeerIP reports whether addr is a valid allocatable peer IP in 10.66.0.2..10.66.255.254.
func (m *IPAM) IsValidPeerIP(addr netip.Addr) bool {
	if !addr.IsValid() || !addr.Is4() {
		return false
	}
	addr = addr.Unmap()
	if !m.prefix.Contains(addr) || m.IsReserved(addr) {
		return false
	}
	v := ipv4ToUint32(addr)
	return v >= m.firstHost && v <= m.lastHost
}

// AllocateNext returns the lowest unused IP in 10.66.0.2..10.66.255.254,
// skipping reserved addresses (.0.0, .0.1, .255.255) and any already allocated IPs.
func (m *IPAM) AllocateNext(used []netip.Addr) (netip.Addr, error) {
	occupied := make(map[uint32]struct{}, len(used)+3)
	occupied[ipv4ToUint32(networkAddr)] = struct{}{}
	occupied[ipv4ToUint32(hubAddr)] = struct{}{}
	occupied[ipv4ToUint32(broadcastAddr)] = struct{}{}

	for _, u := range used {
		if !u.IsValid() || !u.Is4() {
			continue
		}
		u = u.Unmap()
		if m.prefix.Contains(u) {
			occupied[ipv4ToUint32(u)] = struct{}{}
		}
	}

	for candidate := m.firstHost; candidate <= m.lastHost; candidate++ {
		if _, taken := occupied[candidate]; taken {
			continue
		}
		addr := uint32ToIPv4(candidate)
		if m.IsValidPeerIP(addr) {
			return addr, nil
		}
	}

	return netip.Addr{}, ErrIPPoolExhausted
}

// AllocateNextFromPrefixes extracts host IPv4 addresses from PostgreSQL INET prefixes
// and returns the next available peer IP.
func (m *IPAM) AllocateNextFromPrefixes(used []netip.Prefix) (netip.Addr, error) {
	addrs := make([]netip.Addr, 0, len(used))
	for _, p := range used {
		if p.IsValid() {
			addrs = append(addrs, p.Addr().Unmap())
		}
	}
	return m.AllocateNext(addrs)
}

// HostPrefix formats addr as a /32 netip.Prefix matching PostgreSQL INET storage.
func HostPrefix(addr netip.Addr) (netip.Prefix, error) {
	if !addr.IsValid() || !addr.Is4() {
		return netip.Prefix{}, ErrInvalidMeshIP
	}
	return netip.PrefixFrom(addr.Unmap(), 32), nil
}

func ipv4ToUint32(addr netip.Addr) uint32 {
	b := addr.Unmap().As4()
	return binary.BigEndian.Uint32(b[:])
}

func uint32ToIPv4(v uint32) netip.Addr {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], v)
	return netip.AddrFrom4(b)
}
