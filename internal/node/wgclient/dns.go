package wgclient

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultDNSRefreshInterval is the WireGuard Hub endpoint DNS re-resolution period.
const DefaultDNSRefreshInterval = 30 * time.Second

// LookupIPFunc resolves a hostname into IP addresses.
type LookupIPFunc func(ctx context.Context, host string) ([]netip.Addr, error)

// EndpointResolver periodically re-resolves a Hub WireGuard endpoint (`host:port`)
// and notifies callers when the resolved IP changes (e.g. DDNS / failover).
type EndpointResolver struct {
	rawEndpoint string
	host        string
	port        uint16
	isLiteralIP bool
	interval    time.Duration
	lookup      LookupIPFunc

	mu      sync.RWMutex
	current netip.AddrPort
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

// NewEndpointResolver parses rawEndpoint (`host:port`) and configures periodic re-resolution.
func NewEndpointResolver(rawEndpoint string, interval time.Duration, lookup LookupIPFunc) (*EndpointResolver, error) {
	rawEndpoint = strings.TrimSpace(rawEndpoint)
	if rawEndpoint == "" {
		return nil, errors.New("wgclient: hub endpoint is required")
	}
	host, portStr, err := net.SplitHostPort(rawEndpoint)
	if err != nil {
		return nil, fmt.Errorf("wgclient: invalid hub endpoint %q: %w", rawEndpoint, err)
	}
	portNum, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil || portNum == 0 {
		return nil, fmt.Errorf("wgclient: invalid hub endpoint port %q", portStr)
	}
	if interval <= 0 {
		interval = DefaultDNSRefreshInterval
	}
	if lookup == nil {
		lookup = defaultLookupIP
	}

	r := &EndpointResolver{
		rawEndpoint: rawEndpoint,
		host:        host,
		port:        uint16(portNum),
		interval:    interval,
		lookup:      lookup,
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		r.isLiteralIP = true
		r.current = netip.AddrPortFrom(ip.Unmap(), r.port)
	}
	return r, nil
}

func defaultLookupIP(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

// Interval returns the configured DNS re-resolution interval.
func (r *EndpointResolver) Interval() time.Duration {
	return r.interval
}

// Current returns the most recently resolved endpoint AddrPort.
func (r *EndpointResolver) Current() netip.AddrPort {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.current
}

// ResolveOnce resolves the endpoint immediately and reports whether the IP:port changed.
func (r *EndpointResolver) ResolveOnce(ctx context.Context) (next netip.AddrPort, changed bool, err error) {
	if r.isLiteralIP {
		r.mu.RLock()
		cur := r.current
		r.mu.RUnlock()
		return cur, false, nil
	}

	addrs, err := r.lookup(ctx, r.host)
	if err != nil {
		return netip.AddrPort{}, false, fmt.Errorf("wgclient: resolve %s: %w", r.host, err)
	}
	picked, ok := pickPreferredAddr(addrs)
	if !ok {
		return netip.AddrPort{}, false, fmt.Errorf("wgclient: no usable IP returned for %s", r.host)
	}
	candidate := netip.AddrPortFrom(picked, r.port)

	r.mu.Lock()
	prev := r.current
	changed = prev.IsValid() && prev != candidate
	r.current = candidate
	r.mu.Unlock()

	return candidate, changed, nil
}

// Start begins periodic DNS re-resolution at r.interval until ctx is cancelled or Stop is called.
func (r *EndpointResolver) Start(ctx context.Context, onChange func(prev, next netip.AddrPort), onErr func(error)) {
	r.Stop()

	loopCtx, cancel := context.WithCancel(ctx)
	r.mu.Lock()
	r.cancel = cancel
	r.mu.Unlock()

	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		ticker := time.NewTicker(r.interval)
		defer ticker.Stop()

		for {
			select {
			case <-loopCtx.Done():
				return
			case <-ticker.C:
				prev := r.Current()
				next, changed, err := r.ResolveOnce(loopCtx)
				if err != nil {
					if onErr != nil && loopCtx.Err() == nil {
						onErr(err)
					}
					continue
				}
				if changed && onChange != nil {
					onChange(prev, next)
				}
			}
		}
	}()
}

// Stop stops the background DNS re-resolver loop and waits for completion.
func (r *EndpointResolver) Stop() {
	r.mu.Lock()
	cancel := r.cancel
	r.cancel = nil
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	r.wg.Wait()
}

func pickPreferredAddr(addrs []netip.Addr) (netip.Addr, bool) {
	var v6 netip.Addr
	for _, a := range addrs {
		if !a.IsValid() {
			continue
		}
		a = a.Unmap()
		if a.Is4() {
			return a, true
		}
		if !v6.IsValid() {
			v6 = a
		}
	}
	if v6.IsValid() {
		return v6, true
	}
	return netip.Addr{}, false
}
