package wgclient

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"time"
)

var (
	// ErrNetstackClosed is returned when operations are attempted on a closed Netstack.
	ErrNetstackClosed = errors.New("wgclient: netstack closed")
)

// DialContextFunc dials a virtual or OS network connection.
type DialContextFunc func(ctx context.Context, network, address string) (net.Conn, error)

// Netstack abstracts a userspace TCP/IP stack (such as gvisor netstack over wireguard-go)
// so node clients can run unprivileged without a kernel TUN interface.
type Netstack interface {
	LocalAddr() netip.Addr
	DialContext(ctx context.Context, network, address string) (net.Conn, error)
	ListenTCP(addr netip.AddrPort) (net.Listener, error)
	HTTPClient(timeout time.Duration) *http.Client
	Close() error
}

// UserspaceNetstack wraps a userspace dialer/listener implementation bound to a mesh IP.
type UserspaceNetstack struct {
	mu      sync.RWMutex
	localIP netip.Addr
	dialFn  DialContextFunc
	closed  bool
}

// NewUserspaceNetstack constructs a UserspaceNetstack bound to localIP.
// If dialFn is nil, it falls back to a standard net.Dialer, which reaches the host network
// directly and therefore is NOT a WireGuard tunnel. Production callers must inject a dialer
// backed by wireguard-go/gVisor (or use ModeTUN); leaving dialFn nil is suitable only for tests.
func NewUserspaceNetstack(localIP netip.Addr, dialFn DialContextFunc) *UserspaceNetstack {
	if dialFn == nil {
		d := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 25 * time.Second}
		dialFn = d.DialContext
	}
	return &UserspaceNetstack{
		localIP: localIP.Unmap(),
		dialFn:  dialFn,
	}
}

func (u *UserspaceNetstack) LocalAddr() netip.Addr {
	u.mu.RLock()
	defer u.mu.RUnlock()
	return u.localIP
}

func (u *UserspaceNetstack) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	u.mu.RLock()
	closed := u.closed
	dialFn := u.dialFn
	u.mu.RUnlock()
	if closed {
		return nil, ErrNetstackClosed
	}
	return dialFn(ctx, network, address)
}

func (u *UserspaceNetstack) ListenTCP(addr netip.AddrPort) (net.Listener, error) {
	u.mu.RLock()
	closed := u.closed
	u.mu.RUnlock()
	if closed {
		return nil, ErrNetstackClosed
	}
	return net.Listen("tcp", addr.String())
}

// HTTPClient returns an *http.Client whose Transport routes all connections through DialContext.
func (u *UserspaceNetstack) HTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	tr := &http.Transport{
		DialContext:           u.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
	}
}

func (u *UserspaceNetstack) Close() error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.closed = true
	return nil
}

// MemoryNetstack provides an in-memory userspace netstack backed by net.Pipe
// for unprivileged end-to-end HTTP/ConnectRPC tests without kernel interfaces or OS sockets.
type MemoryNetstack struct {
	mu        sync.RWMutex
	localIP   netip.Addr
	listeners map[string]*pipeListener
	closed    bool
}

// NewMemoryNetstack creates an in-memory userspace netstack bound to localIP.
func NewMemoryNetstack(localIP netip.Addr) *MemoryNetstack {
	return &MemoryNetstack{
		localIP:   localIP.Unmap(),
		listeners: make(map[string]*pipeListener),
	}
}

func (m *MemoryNetstack) LocalAddr() netip.Addr {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.localIP
}

func (m *MemoryNetstack) ListenTCP(addr netip.AddrPort) (net.Listener, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, ErrNetstackClosed
	}
	key := addr.String()
	if _, exists := m.listeners[key]; exists {
		return nil, fmt.Errorf("wgclient: address %s already in use", key)
	}
	ln := newPipeListener(pipeAddr{network: "tcp", addr: key}, func() {
		m.mu.Lock()
		delete(m.listeners, key)
		m.mu.Unlock()
	})
	m.listeners[key] = ln
	return ln, nil
}

func (m *MemoryNetstack) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if network != "" && network != "tcp" && network != "tcp4" {
		return nil, fmt.Errorf("wgclient: unsupported netstack network %q", network)
	}
	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return nil, ErrNetstackClosed
	}
	ln, ok := m.listeners[address]
	m.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("wgclient: connection refused: %s", address)
	}
	clientConn, serverConn := net.Pipe()
	if err := ln.enqueue(ctx, serverConn); err != nil {
		_ = clientConn.Close()
		_ = serverConn.Close()
		return nil, err
	}
	return clientConn, nil
}

func (m *MemoryNetstack) HTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DialContext: m.DialContext,
		},
	}
}

func (m *MemoryNetstack) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	lns := make([]*pipeListener, 0, len(m.listeners))
	for _, ln := range m.listeners {
		lns = append(lns, ln)
	}
	m.listeners = make(map[string]*pipeListener)
	m.mu.Unlock()

	for _, ln := range lns {
		_ = ln.Close()
	}
	return nil
}

type pipeAddr struct {
	network string
	addr    string
}

func (a pipeAddr) Network() string { return a.network }
func (a pipeAddr) String() string  { return a.addr }

type pipeListener struct {
	addr    net.Addr
	conns   chan net.Conn
	done    chan struct{}
	once    sync.Once
	onClose func()
}

func newPipeListener(addr net.Addr, onClose func()) *pipeListener {
	return &pipeListener{
		addr:    addr,
		conns:   make(chan net.Conn, 16),
		done:    make(chan struct{}),
		onClose: onClose,
	}
}

func (l *pipeListener) enqueue(ctx context.Context, c net.Conn) error {
	select {
	case <-l.done:
		return ErrNetstackClosed
	case <-ctx.Done():
		return ctx.Err()
	case l.conns <- c:
		return nil
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case <-l.done:
		return nil, net.ErrClosed
	case c := <-l.conns:
		return c, nil
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() {
		close(l.done)
		if l.onClose != nil {
			l.onClose()
		}
	})
	return nil
}

func (l *pipeListener) Addr() net.Addr {
	return l.addr
}
