package notification

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"time"
)

// NewSafeHTTPClient returns the notification HTTP client used in production. It
// refuses to connect to loopback/private/link-local/CGNAT/metadata endpoints so
// an operator-provided webhook or IM URL cannot be used as an SSRF primitive
// against the Hub's own plane (including the WireGuard mesh). Redirects are
// disabled: a public URL must not be able to bounce the request back inward.
func NewSafeHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = defaultHTTPTimeout
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: newSafeTransport(),
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("approval: notification redirects are not allowed")
		},
	}
}

func newSafeTransport() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// A proxy would resolve and connect to the target on our behalf, bypassing
	// the dial-time IP checks below.
	transport.Proxy = nil
	transport.DialContext = safeDialContext
	transport.TLSHandshakeTimeout = defaultHTTPTimeout
	transport.ResponseHeaderTimeout = defaultHTTPTimeout
	return transport
}

// safeDialContext resolves the host, rejects every non-public destination and
// dials the checked IP (never the original hostname) to close DNS-rebinding
// gaps between validation and connection.
func safeDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("approval: invalid dial address %q: %w", addr, err)
	}
	dialer := &net.Dialer{Timeout: defaultHTTPTimeout, KeepAlive: 30 * time.Second}

	if ip, err := netip.ParseAddr(host); err == nil {
		if err := checkEgressIP(ip); err != nil {
			return nil, err
		}
		return dialer.DialContext(ctx, network, addr)
	}

	if host == "" {
		return nil, errors.New("approval: empty dial host")
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("approval: resolve %q: %w", host, err)
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("approval: %q resolved to no addresses", host)
	}
	var lastErr error
	for _, resolved := range ips {
		ip, ok := netip.AddrFromSlice(resolved.IP)
		if !ok {
			continue
		}
		if err := checkEgressIP(ip); err != nil {
			lastErr = err
			continue
		}
		dialAddr := net.JoinHostPort(ip.Unmap().String(), port)
		conn, err := dialer.DialContext(ctx, network, dialAddr)
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = errors.New("approval: no acceptable destination address")
	}
	return nil, lastErr
}

// checkEgressIP rejects any address that is not a public unicast destination.
func checkEgressIP(ip netip.Addr) error {
	ip = ip.Unmap()
	if !ip.IsValid() {
		return errors.New("approval: invalid destination IP")
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return fmt.Errorf("approval: notification destination %s is not a public address", ip)
	}
	// CGNAT (100.64.0.0/10) and the Agent-Mesh WireGuard mesh (10.66.0.0/16)
	// are treated as internal even though they are neither RFC1918 nor
	// link-local. 10.0.0.0/8 is already covered by IsPrivate.
	for _, prefix := range []string{"100.64.0.0/10", "10.66.0.0/16", "169.254.0.0/16", "0.0.0.0/8"} {
		if p, err := netip.ParsePrefix(prefix); err == nil && p.Contains(ip) {
			return fmt.Errorf("approval: notification destination %s is not a public address", ip)
		}
	}
	if ip.Is4() {
		// Cloud metadata services also live on 169.254.169.254 (linked-local)
		// and occasionally on other reserved ranges; reject the whole
		// documentation/reserved space to stay conservative.
		for _, prefix := range []string{"192.0.0.0/24", "198.18.0.0/15", "240.0.0.0/4"} {
			if p, err := netip.ParsePrefix(prefix); err == nil && p.Contains(ip) {
				return fmt.Errorf("approval: notification destination %s is not a public address", ip)
			}
		}
	}
	return nil
}
