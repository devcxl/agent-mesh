package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"syscall"
	"time"
)

var (
	// ErrProxyBlocked indicates a request was rejected by SSRF, internal CIDR, or domain allowlist policy.
	ErrProxyBlocked = errors.New("proxy target blocked by zero-egress allowlist policy")
)

// HostResolver resolves hostnames to IP addresses (injectable for deterministic testing).
type HostResolver interface {
	LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error)
}

var blockedCIDRs = mustParsePrefixes([]string{
	"0.0.0.0/8",
	"10.0.0.0/8",
	"10.66.0.0/16", // WireGuard internal mesh (e.g. 10.66.0.1:7443)
	"100.64.0.0/10",
	"127.0.0.0/8",
	"169.254.0.0/16",
	"172.16.0.0/12",
	"192.0.0.0/24",
	"192.168.0.0/16",
	"224.0.0.0/4",
	"240.0.0.0/4",
	"::/128",
	"::1/128",
	"fc00::/7",
	"fe80::/10",
	"ff00::/8",
})

func mustParsePrefixes(raw []string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(raw))
	for _, s := range raw {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}

// IsBlockedIP reports whether addr belongs to loopback, RFC1918, link-local,
// CGNAT, WireGuard (10.66.0.0/16), multicast, unspecified, or non-global ranges.
func IsBlockedIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.Unmap()
	if addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() ||
		!addr.IsGlobalUnicast() {
		return true
	}
	for _, p := range blockedCIDRs {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// IsBlockedHostname rejects loopback, link-local, and internal metadata hostnames.
func IsBlockedHostname(host string) bool {
	h := normalizeHost(host)
	if h == "" {
		return true
	}
	if h == "localhost" ||
		h == "ip6-localhost" ||
		h == "ip6-loopback" ||
		h == "metadata.google.internal" ||
		strings.HasSuffix(h, ".localhost") ||
		strings.HasSuffix(h, ".local") ||
		strings.HasSuffix(h, ".internal") ||
		strings.HasSuffix(h, ".localdomain") {
		return true
	}
	return false
}

// AllowlistProxy is a controlled host HTTP/CONNECT proxy that enforces explicit
// domain allowlisting and strictly rejects RFC1918, loopback, link-local, CGNAT,
// and WireGuard (10.66.0.0/16) destinations by both hostname and resolved IP.
type AllowlistProxy struct {
	AllowedDomains []string
	Resolver       HostResolver
	DialTimeout    time.Duration
}

// NewAllowlistProxy constructs an AllowlistProxy for the specified explicit domains.
func NewAllowlistProxy(allowedDomains []string) *AllowlistProxy {
	normalized := make([]string, 0, len(allowedDomains))
	for _, d := range allowedDomains {
		nd := normalizeHost(d)
		if nd != "" {
			normalized = append(normalized, nd)
		}
	}
	return &AllowlistProxy{
		AllowedDomains: normalized,
		Resolver:       net.DefaultResolver,
		DialTimeout:    15 * time.Second,
	}
}

// IsHostAllowed checks whether host matches the explicit domain allowlist.
// Raw IP literals and blocked internal hostnames are never permitted.
func (p *AllowlistProxy) IsHostAllowed(host string) bool {
	h := normalizeHost(host)
	if h == "" || IsBlockedHostname(h) {
		return false
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		// Reject all direct IP literals (including private/internal/loopback/WG).
		_ = addr
		return false
	}
	for _, pattern := range p.AllowedDomains {
		if pattern == h {
			return true
		}
		if strings.HasPrefix(pattern, "*.") {
			suffix := pattern[1:] // ".example.com"
			if strings.HasSuffix(h, suffix) && len(h) > len(suffix) {
				return true
			}
		}
	}
	return false
}

// ValidateTarget validates hostPort against blocked hostnames, the explicit
// domain allowlist, and DNS resolution (rejecting any blocked IP).
func (p *AllowlistProxy) ValidateTarget(ctx context.Context, hostPort string, defaultPort string) (netip.Addr, string, error) {
	host, port, err := splitHostOptionalPort(hostPort, defaultPort)
	if err != nil {
		return netip.Addr{}, "", fmt.Errorf("%w: %v", ErrProxyBlocked, err)
	}

	if addr, parseErr := netip.ParseAddr(host); parseErr == nil {
		if IsBlockedIP(addr) {
			return netip.Addr{}, "", fmt.Errorf("%w: blocked IP literal %s", ErrProxyBlocked, addr.Unmap())
		}
		return netip.Addr{}, "", fmt.Errorf("%w: direct IP literal %s is not allowlisted", ErrProxyBlocked, addr.Unmap())
	}

	if !p.IsHostAllowed(host) {
		return netip.Addr{}, "", fmt.Errorf("%w: host %q is not in allowlist", ErrProxyBlocked, host)
	}

	resolver := p.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	ips, err := resolver.LookupIPAddr(ctx, host)
	if err != nil {
		return netip.Addr{}, "", fmt.Errorf("%w: dns lookup failed for %q: %v", ErrProxyBlocked, host, err)
	}
	if len(ips) == 0 {
		return netip.Addr{}, "", fmt.Errorf("%w: no IPs resolved for %q", ErrProxyBlocked, host)
	}

	var firstValid netip.Addr
	for _, ip := range ips {
		addr, ok := netip.AddrFromSlice(ip.IP)
		if !ok {
			return netip.Addr{}, "", fmt.Errorf("%w: invalid resolved IP for %q", ErrProxyBlocked, host)
		}
		addr = addr.Unmap()
		if IsBlockedIP(addr) {
			return netip.Addr{}, "", fmt.Errorf("%w: host %q resolved to blocked IP %s", ErrProxyBlocked, host, addr)
		}
		if !firstValid.IsValid() {
			firstValid = addr
		}
	}

	return firstValid, port, nil
}

func (p *AllowlistProxy) dialValidated(ctx context.Context, targetAddr netip.Addr, port string) (net.Conn, error) {
	timeout := p.DialTimeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	dialer := &net.Dialer{
		Timeout: timeout,
		Control: func(network, address string, c syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil {
				return fmt.Errorf("%w: invalid peer address %q", ErrProxyBlocked, address)
			}
			if IsBlockedIP(ap.Addr()) {
				return fmt.Errorf("%w: dial-time blocked IP %s", ErrProxyBlocked, ap.Addr().Unmap())
			}
			return nil
		},
	}
	return dialer.DialContext(ctx, "tcp", net.JoinHostPort(targetAddr.String(), port))
}

// ServeHTTP handles HTTP forward proxy and HTTPS CONNECT requests.
func (p *AllowlistProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		p.handleConnect(w, r)
		return
	}
	p.handleHTTP(w, r)
}

func (p *AllowlistProxy) handleConnect(w http.ResponseWriter, r *http.Request) {
	targetIP, port, err := p.ValidateTarget(r.Context(), r.Host, "443")
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}

	upstream, err := p.dialValidated(r.Context(), targetIP, port)
	if err != nil {
		if errors.Is(err, ErrProxyBlocked) {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		_ = upstream.Close()
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return
	}
	clientConn, _, err := hijacker.Hijack()
	if err != nil {
		_ = upstream.Close()
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}

	_, _ = clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))

	go func() {
		defer upstream.Close()
		defer clientConn.Close()
		_, _ = io.Copy(upstream, clientConn)
	}()
	go func() {
		defer upstream.Close()
		defer clientConn.Close()
		_, _ = io.Copy(clientConn, upstream)
	}()
}

func (p *AllowlistProxy) handleHTTP(w http.ResponseWriter, r *http.Request) {
	if !r.URL.IsAbs() {
		http.Error(w, "absolute proxy URL required", http.StatusBadRequest)
		return
	}
	if r.URL.Scheme != "http" && r.URL.Scheme != "https" {
		http.Error(w, "unsupported scheme", http.StatusForbidden)
		return
	}

	defaultPort := "80"
	if r.URL.Scheme == "https" {
		defaultPort = "443"
	}
	targetIP, port, err := p.ValidateTarget(r.Context(), r.URL.Host, defaultPort)
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}

	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return p.dialValidated(ctx, targetIP, port)
		},
	}
	defer transport.CloseIdleConnections()

	outReq := r.Clone(r.Context())
	outReq.RequestURI = ""
	outReq.Header.Del("Proxy-Connection")
	outReq.Header.Del("Proxy-Authenticate")
	outReq.Header.Del("Proxy-Authorization")

	resp, err := transport.RoundTrip(outReq)
	if err != nil {
		if errors.Is(err, ErrProxyBlocked) {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	for k, vals := range resp.Header {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func normalizeHost(h string) string {
	h = strings.TrimSpace(strings.ToLower(h))
	h = strings.TrimSuffix(h, ".")
	h = strings.TrimPrefix(h, "[")
	h = strings.TrimSuffix(h, "]")
	return h
}

func splitHostOptionalPort(hostPort, defaultPort string) (string, string, error) {
	if hostPort == "" {
		return "", "", errors.New("empty host")
	}
	if strings.Contains(hostPort, ":") {
		// Handle bare IPv6 without brackets if present.
		if addr, err := netip.ParseAddr(hostPort); err == nil {
			return addr.String(), defaultPort, nil
		}
		h, p, err := net.SplitHostPort(hostPort)
		if err != nil {
			return "", "", err
		}
		if p == "" {
			p = defaultPort
		}
		return normalizeHost(h), p, nil
	}
	return normalizeHost(hostPort), defaultPort, nil
}
