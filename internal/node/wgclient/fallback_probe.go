package wgclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// WGCommandHandshakeProbe observes WireGuard handshake liveness through the `wg` CLI
// (`wg show <iface> latest-handshakes`). It avoids a wgctrl/tun dependency and works for both
// kernel WireGuard and wireguard-go userspace interfaces.
type WGCommandHandshakeProbe struct {
	InterfaceName string
	WGBinary      string
	// Exec is injectable for tests; it defaults to exec.CommandContext(...).Output.
	Exec func(ctx context.Context, name string, args ...string) ([]byte, error)
}

// LastHandshake implements HandshakeProbe.
func (p *WGCommandHandshakeProbe) LastHandshake(ctx context.Context) (time.Time, error) {
	iface := strings.TrimSpace(p.InterfaceName)
	if iface == "" {
		iface = DefaultInterfaceName()
	}
	bin := strings.TrimSpace(p.WGBinary)
	if bin == "" {
		bin = "wg"
	}
	execFn := p.Exec
	if execFn == nil {
		execFn = func(ctx context.Context, name string, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, name, args...).Output()
		}
	}
	out, err := execFn(ctx, bin, "show", iface, "latest-handshakes")
	if err != nil {
		return time.Time{}, fmt.Errorf("wgclient: probe wireguard handshake: %w", err)
	}
	var latest int64
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		secs, parseErr := strconv.ParseInt(fields[len(fields)-1], 10, 64)
		if parseErr != nil || secs <= 0 {
			continue
		}
		if secs > latest {
			latest = secs
		}
	}
	if latest == 0 {
		return time.Time{}, nil
	}
	return time.Unix(latest, 0), nil
}

// ProbeChain combines multiple liveness probes, reporting healthy when any probe observes a
// fresh handshake. It lets a node prefer `wg show latest-handshakes` and fall back to an HTTP
// health probe when the `wg` CLI is unavailable.
type ProbeChain struct {
	Probes []HandshakeProbe
}

// LastHandshake implements HandshakeProbe.
func (c *ProbeChain) LastHandshake(ctx context.Context) (time.Time, error) {
	if len(c.Probes) == 0 {
		return time.Time{}, errors.New("wgclient: empty handshake probe chain")
	}
	var (
		newest time.Time
		errs   []error
	)
	for _, probe := range c.Probes {
		if probe == nil {
			continue
		}
		last, err := probe.LastHandshake(ctx)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if last.After(newest) {
			newest = last
		}
	}
	if !newest.IsZero() {
		return newest, nil
	}
	return time.Time{}, errors.Join(errs...)
}

// TriggerHandshake implements HandshakeTrigger by delegating to triggers in the chain.
func (c *ProbeChain) TriggerHandshake(ctx context.Context) error {
	var errs []error
	for _, probe := range c.Probes {
		trigger, ok := probe.(HandshakeTrigger)
		if !ok {
			continue
		}
		if err := trigger.TriggerHandshake(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// HTTPHandshakeProbe treats a successful 2xx response from a hub health endpoint as a fresh
// handshake. It is the fallback liveness signal when the node does not own the WireGuard
// interface (for example when an external agent manages the tunnel).
type HTTPHandshakeProbe struct {
	Client *http.Client
	URL    string
	Now    func() time.Time
}

// LastHandshake implements HandshakeProbe.
func (p *HTTPHandshakeProbe) LastHandshake(ctx context.Context) (time.Time, error) {
	client := p.Client
	if client == nil {
		client = &http.Client{Timeout: DefaultProbeTimeout}
	}
	url := strings.TrimSpace(p.URL)
	if url == "" {
		return time.Time{}, errors.New("wgclient: HTTP handshake probe URL is required")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return time.Time{}, fmt.Errorf("wgclient: build probe request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return time.Time{}, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return time.Time{}, fmt.Errorf("wgclient: probe %s returned status %d", url, resp.StatusCode)
	}
	now := time.Now
	if p.Now != nil {
		now = p.Now
	}
	return now(), nil
}
