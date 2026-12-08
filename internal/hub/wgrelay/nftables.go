package wgrelay

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os/exec"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/google/uuid"
)

const (
	// NFTablesTableName is the dedicated inet table owned by agent-mesh.
	NFTablesTableName = "agent_mesh"
	// DefaultWGInterface is the default WireGuard interface name on the Hub.
	DefaultWGInterface = "wg0"
	// DefaultHubInternalPort is the ConnectRPC internal port bound to 10.66.0.1.
	DefaultHubInternalPort = 7443
)

var (
	// ErrNFTablesUnsupportedOS is returned when applying nftables rules on a non-Linux OS.
	ErrNFTablesUnsupportedOS = errors.New("wgrelay: nftables is only supported on linux")
)

// ACLEndpoint represents a registered endpoint on a WireGuard peer device.
type ACLEndpoint struct {
	Port        int32
	Protocol    string // grpc, https, http, wss
	ServiceType string // agent_runtime, mcp_server, local_llm, shell_daemon
}

// ACLPeer describes an active mesh device and its registered endpoints and workspaces.
type ACLPeer struct {
	DeviceID     uuid.UUID
	WGIP         netip.Addr
	ACLRole      string // owner_device, worker_node, mobile_client, readonly_client
	Status       string // online, offline, busy, revoked
	WorkspaceIDs []uuid.UUID
	Endpoints    []ACLEndpoint
}

// ACLConfig configures nftables ruleset generation.
type ACLConfig struct {
	InterfaceName   string
	HubIP           netip.Addr
	HubInternalPort int
	BlockedPorts    []int
}

// DefaultACLConfig returns the canonical Hub nftables configuration.
func DefaultACLConfig() ACLConfig {
	return ACLConfig{
		InterfaceName:   DefaultWGInterface,
		HubIP:           hubAddr,
		HubInternalPort: DefaultHubInternalPort,
		BlockedPorts:    []int{22, 5432, 2112, 9090, 9100},
	}
}

func (c ACLConfig) withDefaults() ACLConfig {
	if c.InterfaceName == "" {
		c.InterfaceName = DefaultWGInterface
	}
	if !c.HubIP.IsValid() {
		c.HubIP = hubAddr
	}
	if c.HubInternalPort <= 0 || c.HubInternalPort > 65535 {
		c.HubInternalPort = DefaultHubInternalPort
	}
	if len(c.BlockedPorts) == 0 {
		c.BlockedPorts = []int{22, 5432, 2112, 9090, 9100}
	}
	return c
}

// CanRoleAccessService reports whether an acl_role is permitted to initiate connections
// to a registered device_endpoint service_type across the WireGuard relay.
func CanRoleAccessService(aclRole, serviceType string) bool {
	switch aclRole {
	case "owner_device":
		switch serviceType {
		case "agent_runtime", "mcp_server", "local_llm", "shell_daemon":
			return true
		default:
			return false
		}
	case "worker_node":
		switch serviceType {
		case "agent_runtime", "mcp_server", "local_llm":
			return true
		default:
			return false
		}
	case "mobile_client", "readonly_client":
		// Mobile and readonly clients only communicate with the Hub control plane (10.66.0.1:7443)
		// and are denied direct peer-to-peer forwarding.
		return false
	default:
		return false
	}
}

func sharesWorkspace(a, b []uuid.UUID) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	for _, wa := range a {
		if slices.Contains(b, wa) {
			return true
		}
	}
	return false
}

// BuildNFTablesRuleset builds a deterministic, atomic nftables script for `table inet agent_mesh`.
// It never emits `flush ruleset` so existing host firewall rules remain intact.
func BuildNFTablesRuleset(cfg ACLConfig, peers []ACLPeer) (string, error) {
	cfg = cfg.withDefaults()
	if strings.ContainsAny(cfg.InterfaceName, " \t\r\n\";{}") {
		return "", fmt.Errorf("wgrelay: invalid interface name %q", cfg.InterfaceName)
	}

	ports := append([]int(nil), cfg.BlockedPorts...)
	sort.Ints(ports)
	portStrs := make([]string, 0, len(ports))
	seenPort := make(map[int]struct{}, len(ports))
	for _, p := range ports {
		if p <= 0 || p > 65535 {
			return "", fmt.Errorf("wgrelay: invalid blocked port %d", p)
		}
		if _, dup := seenPort[p]; dup {
			continue
		}
		seenPort[p] = struct{}{}
		portStrs = append(portStrs, strconv.Itoa(p))
	}
	blockedSet := strings.Join(portStrs, ", ")

	// Normalize and sort active peers deterministically.
	active := make([]ACLPeer, 0, len(peers))
	for _, p := range peers {
		if p.Status == "revoked" || !p.WGIP.IsValid() || !p.WGIP.Is4() {
			continue
		}
		ip := p.WGIP.Unmap()
		if !meshPrefix.Contains(ip) || ip == networkAddr || ip == hubAddr || ip == broadcastAddr {
			continue
		}
		cp := ACLPeer{
			DeviceID:     p.DeviceID,
			WGIP:         ip,
			ACLRole:      p.ACLRole,
			Status:       p.Status,
			WorkspaceIDs: append([]uuid.UUID(nil), p.WorkspaceIDs...),
			Endpoints:    append([]ACLEndpoint(nil), p.Endpoints...),
		}
		sort.Slice(cp.Endpoints, func(i, j int) bool {
			if cp.Endpoints[i].Port != cp.Endpoints[j].Port {
				return cp.Endpoints[i].Port < cp.Endpoints[j].Port
			}
			return cp.Endpoints[i].ServiceType < cp.Endpoints[j].ServiceType
		})
		active = append(active, cp)
	}
	sort.Slice(active, func(i, j int) bool {
		return ipv4ToUint32(active[i].WGIP) < ipv4ToUint32(active[j].WGIP)
	})

	var b strings.Builder
	fmt.Fprintf(&b, "add table inet %s\n", NFTablesTableName)
	fmt.Fprintf(&b, "flush table inet %s\n\n", NFTablesTableName)
	fmt.Fprintf(&b, "table inet %s {\n", NFTablesTableName)

	// INPUT chain: protect Hub host services from WireGuard peers while permitting 10.66.0.1:7443.
	b.WriteString("    chain input {\n")
	b.WriteString("        type filter hook input priority filter; policy accept;\n")
	fmt.Fprintf(&b, "        iifname %q ct state established,related accept\n", cfg.InterfaceName)
	fmt.Fprintf(&b, "        iifname %q ip daddr %s tcp dport %d accept\n", cfg.InterfaceName, cfg.HubIP.String(), cfg.HubInternalPort)
	fmt.Fprintf(&b, "        iifname %q tcp dport { %s } drop\n", cfg.InterfaceName, blockedSet)
	fmt.Fprintf(&b, "        iifname %q udp dport { %s } drop\n", cfg.InterfaceName, blockedSet)
	fmt.Fprintf(&b, "        iifname %q drop\n", cfg.InterfaceName)
	b.WriteString("    }\n\n")

	// FORWARD chain: default drop across WG peers; allow only registered device_endpoints per acl_role & workspace.
	b.WriteString("    chain forward {\n")
	b.WriteString("        type filter hook forward priority filter; policy drop;\n")
	fmt.Fprintf(&b, "        iifname != %q oifname != %q accept\n", cfg.InterfaceName, cfg.InterfaceName)
	fmt.Fprintf(&b, "        iifname %q oifname %q ct state established,related accept\n", cfg.InterfaceName, cfg.InterfaceName)

	type forwardRuleKey struct {
		srcIP netip.Addr
		dstIP netip.Addr
		port  int32
	}
	emitted := make(map[forwardRuleKey]struct{})

	for _, src := range active {
		for _, dst := range active {
			if src.DeviceID == dst.DeviceID && src.WGIP == dst.WGIP {
				continue
			}
			if !sharesWorkspace(src.WorkspaceIDs, dst.WorkspaceIDs) {
				continue
			}
			for _, ep := range dst.Endpoints {
				if ep.Port <= 0 || ep.Port > 65535 {
					continue
				}
				if !CanRoleAccessService(src.ACLRole, ep.ServiceType) {
					continue
				}
				key := forwardRuleKey{srcIP: src.WGIP, dstIP: dst.WGIP, port: ep.Port}
				if _, seen := emitted[key]; seen {
					continue
				}
				emitted[key] = struct{}{}
				fmt.Fprintf(
					&b,
					"        iifname %q oifname %q ip saddr %s ip daddr %s tcp dport %d accept comment \"role:%s svc:%s\"\n",
					cfg.InterfaceName,
					cfg.InterfaceName,
					src.WGIP.String(),
					dst.WGIP.String(),
					ep.Port,
					src.ACLRole,
					ep.ServiceType,
				)
			}
		}
	}

	b.WriteString("    }\n")
	b.WriteString("}\n")
	return b.String(), nil
}

// NFTablesApplier applies a complete `table inet agent_mesh` nftables ruleset.
type NFTablesApplier interface {
	ApplyRuleset(ctx context.Context, ruleset string) error
}

// ExecNFTablesApplier invokes `nft -f -` on Linux hosts.
type ExecNFTablesApplier struct {
	Binary string
}

// ApplyRuleset applies ruleset via `nft -f -`.
func (a *ExecNFTablesApplier) ApplyRuleset(ctx context.Context, ruleset string) error {
	if runtime.GOOS != "linux" {
		return ErrNFTablesUnsupportedOS
	}
	bin := a.Binary
	if bin == "" {
		bin = "nft"
	}
	cmd := exec.CommandContext(ctx, bin, "-f", "-")
	cmd.Stdin = strings.NewReader(ruleset)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("wgrelay: nft -f -: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// MemoryNFTablesApplier records applied nftables scripts in memory for unprivileged tests.
type MemoryNFTablesApplier struct {
	mu       sync.RWMutex
	Rulesets []string
	Err      error
}

// ApplyRuleset records ruleset or returns configured Err.
func (m *MemoryNFTablesApplier) ApplyRuleset(_ context.Context, ruleset string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Err != nil {
		return m.Err
	}
	m.Rulesets = append(m.Rulesets, ruleset)
	return nil
}

// Latest returns the most recently applied ruleset, or empty string if none.
func (m *MemoryNFTablesApplier) Latest() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if len(m.Rulesets) == 0 {
		return ""
	}
	return m.Rulesets[len(m.Rulesets)-1]
}
