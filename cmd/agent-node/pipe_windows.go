//go:build windows

package main

import (
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	pipePrefix             = `\\.\pipe\`
	pipeAccessDuplex       = 0x00000003
	pipeTypeByte           = 0x00000000
	pipeReadmodeByte       = 0x00000000
	pipeWait               = 0x00000000
	pipeUnlimitedInstances = 255
	pipeBufferSize         = 64 * 1024
	errorPipeConnected     = syscall.Errno(535)
)

var (
	kernel32                = syscall.NewLazyDLL("kernel32.dll")
	procCreateNamedPipeW    = kernel32.NewProc("CreateNamedPipeW")
	procConnectNamedPipe    = kernel32.NewProc("ConnectNamedPipe")
	procDisconnectNamedPipe = kernel32.NewProc("DisconnectNamedPipe")
)

func defaultSocketPath() string {
	return pipePrefix + "agent-mesh-node"
}

func listenLocal(path string) (net.Listener, error) {
	path = normalizePipePath(path)
	if path == "" {
		return nil, errors.New("agent-node: named pipe path is required")
	}
	return &pipeListener{path: path, closed: make(chan struct{})}, nil
}

func verifyPeer(net.Conn) error { return nil }

func normalizePipePath(path string) string {
	p := strings.TrimSpace(path)
	if p == "" {
		return ""
	}
	if strings.HasPrefix(strings.ToLower(p), `\\.\pipe\`) {
		return p
	}
	return pipePrefix + strings.TrimLeft(p, `\/`)
}

type pipeListener struct {
	path      string
	closed    chan struct{}
	closeOnce sync.Once
}

func (l *pipeListener) Accept() (net.Conn, error) {
	for {
		select {
		case <-l.closed:
			return nil, net.ErrClosed
		default:
		}
		handle, err := createNamedPipe(l.path)
		if err != nil {
			select {
			case <-l.closed:
				return nil, net.ErrClosed
			case <-time.After(50 * time.Millisecond):
				continue
			}
		}
		if err := connectNamedPipe(handle); err != nil {
			_ = syscall.CloseHandle(handle)
			select {
			case <-l.closed:
				return nil, net.ErrClosed
			case <-time.After(50 * time.Millisecond):
				continue
			}
		}
		select {
		case <-l.closed:
			_ = syscall.CloseHandle(handle)
			return nil, net.ErrClosed
		default:
		}
		return &pipeConn{handle: handle, path: l.path}, nil
	}
}

func (l *pipeListener) Close() error {
	l.closeOnce.Do(func() {
		close(l.closed)
		wakePipe(l.path)
	})
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr(l.path) }

func createNamedPipe(path string) (syscall.Handle, error) {
	namePtr, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	r1, _, callErr := procCreateNamedPipeW.Call(
		uintptr(unsafe.Pointer(namePtr)),
		uintptr(pipeAccessDuplex),
		uintptr(pipeTypeByte|pipeReadmodeByte|pipeWait),
		uintptr(pipeUnlimitedInstances),
		uintptr(pipeBufferSize),
		uintptr(pipeBufferSize),
		0,
		0,
	)
	handle := syscall.Handle(r1)
	if handle == syscall.InvalidHandle {
		return 0, callErr
	}
	return handle, nil
}

func connectNamedPipe(handle syscall.Handle) error {
	r1, _, callErr := procConnectNamedPipe.Call(uintptr(handle), 0)
	if r1 != 0 {
		return nil
	}
	if errors.Is(callErr, errorPipeConnected) {
		return nil
	}
	return callErr
}

func wakePipe(path string) {
	namePtr, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return
	}
	h, err := syscall.CreateFile(namePtr, syscall.GENERIC_READ|syscall.GENERIC_WRITE, 0, nil, syscall.OPEN_EXISTING, 0, 0)
	if err == nil {
		_ = syscall.CloseHandle(h)
	}
}

type pipeAddr string

func (a pipeAddr) Network() string { return "pipe" }
func (a pipeAddr) String() string  { return string(a) }

type pipeConn struct {
	handle syscall.Handle
	path   string
	closed sync.Once
}

func (c *pipeConn) Read(b []byte) (int, error) {
	var done uint32
	err := syscall.ReadFile(c.handle, b, &done, nil)
	if err != nil {
		if errors.Is(err, syscall.ERROR_BROKEN_PIPE) {
			return 0, io.EOF
		}
		return 0, err
	}
	if done == 0 {
		return 0, io.EOF
	}
	return int(done), nil
}

func (c *pipeConn) Write(b []byte) (int, error) {
	total := 0
	for total < len(b) {
		var done uint32
		if err := syscall.WriteFile(c.handle, b[total:], &done, nil); err != nil {
			return total, err
		}
		if done == 0 {
			return total, io.ErrShortWrite
		}
		total += int(done)
	}
	return total, nil
}

func (c *pipeConn) Close() error {
	var err error
	c.closed.Do(func() {
		r1, _, callErr := procDisconnectNamedPipe.Call(uintptr(c.handle))
		if r1 == 0 && callErr != nil && !errors.Is(callErr, syscall.ERROR_BROKEN_PIPE) {
			err = callErr
		}
		if closeErr := syscall.CloseHandle(c.handle); closeErr != nil {
			err = closeErr
		}
	})
	return err
}

func (c *pipeConn) LocalAddr() net.Addr              { return pipeAddr(c.path) }
func (c *pipeConn) RemoteAddr() net.Addr             { return pipeAddr(c.path) }
func (c *pipeConn) SetDeadline(time.Time) error      { return nil }
func (c *pipeConn) SetReadDeadline(time.Time) error  { return nil }
func (c *pipeConn) SetWriteDeadline(time.Time) error { return nil }
