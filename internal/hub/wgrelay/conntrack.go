package wgrelay

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os/exec"
	"runtime"
	"strings"
	"sync"
)

var (
	// ErrConntrackUnsupportedOS is returned when flushing conntrack on a non-Linux host.
	ErrConntrackUnsupportedOS = errors.New("wgrelay: conntrack is only supported on linux")
)

// ConntrackFlusher terminates active stateful flows for a revoked WireGuard peer IP.
type ConntrackFlusher interface {
	FlushPeerFlows(ctx context.Context, peerIP netip.Addr) error
}

// ExecConntrackFlusher executes `conntrack -D -s <ip>` and `conntrack -D -d <ip>`.
type ExecConntrackFlusher struct {
	Binary string
}

// FlushPeerFlows deletes source and destination conntrack entries for peerIP.
func (f *ExecConntrackFlusher) FlushPeerFlows(ctx context.Context, peerIP netip.Addr) error {
	if runtime.GOOS != "linux" {
		return ErrConntrackUnsupportedOS
	}
	if !peerIP.IsValid() || !peerIP.Is4() {
		return fmt.Errorf("wgrelay: invalid conntrack peer ip %v", peerIP)
	}
	ipStr := peerIP.Unmap().String()
	bin := f.Binary
	if bin == "" {
		bin = "conntrack"
	}

	for _, flag := range []string{"-s", "-d"} {
		cmd := exec.CommandContext(ctx, bin, "-D", flag, ipStr)
		out, err := cmd.CombinedOutput()
		if err != nil {
			msg := strings.TrimSpace(string(out))
			// conntrack exits non-zero when zero matching entries exist; that is the only
			// benign failure. A missing binary/module ("No such file or directory") must surface,
			// otherwise a revoked peer's long-lived flows silently survive the revocation.
			if strings.Contains(msg, "0 flow entries") {
				continue
			}
			return fmt.Errorf("wgrelay: conntrack -D %s %s: %w (%s)", flag, ipStr, err, msg)
		}
	}
	return nil
}

// MemoryConntrackFlusher records flushed peer IPs for unprivileged unit and integration tests.
type MemoryConntrackFlusher struct {
	mu         sync.RWMutex
	FlushedIPs []netip.Addr
	Err        error
}

// FlushPeerFlows records peerIP or returns configured Err.
func (m *MemoryConntrackFlusher) FlushPeerFlows(_ context.Context, peerIP netip.Addr) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Err != nil {
		return m.Err
	}
	m.FlushedIPs = append(m.FlushedIPs, peerIP.Unmap())
	return nil
}

// Snapshot returns a copy of all flushed peer IPs.
func (m *MemoryConntrackFlusher) Snapshot() []netip.Addr {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]netip.Addr, len(m.FlushedIPs))
	copy(out, m.FlushedIPs)
	return out
}
