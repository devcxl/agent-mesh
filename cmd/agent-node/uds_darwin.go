//go:build darwin

package main

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"
)

const (
	solLocal      = 0x0000
	localPeerCred = 0x0001
	xucredNGroups = 16
)

// xucred mirrors struct xucred from <sys/ucred.h> (the subset we read).
type xucred struct {
	Version uint32
	UID     uint32
	NGroups int16
	Groups  [xucredNGroups]uint32
}

func defaultSocketPath() string {
	if dir, err := os.UserCacheDir(); err == nil && dir != "" {
		return filepath.Join(dir, "agent-node", "agent-node.sock")
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("agent-node-%d.sock", os.Getuid()))
}

func listenLocal(path string) (net.Listener, error) {
	if path == "" {
		return nil, fmt.Errorf("agent-node: socket path is required")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("agent-node: create socket dir: %w", err)
	}
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("agent-node: %s exists and is not a socket", path)
		}
		if socketIsLive(path) {
			return nil, fmt.Errorf("agent-node: %s is already served by a live process", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("agent-node: remove stale socket: %w", err)
		}
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("agent-node: listen unix %s: %w", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = l.Close()
		return nil, fmt.Errorf("agent-node: chmod socket 0600: %w", err)
	}
	return l, nil
}

func verifyPeer(conn net.Conn) error {
	cred, err := peerCredFor(conn)
	if err != nil {
		return err
	}
	if cred.UID != os.Getuid() {
		return fmt.Errorf("%w: uid=%d", errPeerRejected, cred.UID)
	}
	return nil
}

func peerCredFor(conn net.Conn) (peerCred, error) {
	unixConn, ok := conn.(*net.UnixConn)
	if !ok {
		return peerCred{}, errPeerRejected
	}
	raw, err := unixConn.SyscallConn()
	if err != nil {
		return peerCred{}, err
	}
	var (
		cred    xucred
		sockErr error
	)
	cred.Version = 0
	credLen := uint32(unsafe.Sizeof(cred))
	if err := raw.Control(func(fd uintptr) {
		_, _, errno := syscall.Syscall6(
			syscall.SYS_GETSOCKOPT,
			fd,
			uintptr(solLocal),
			uintptr(localPeerCred),
			uintptr(unsafe.Pointer(&cred)),
			uintptr(unsafe.Pointer(&credLen)),
			0,
		)
		if errno != 0 {
			sockErr = errno
		}
	}); err != nil {
		return peerCred{}, err
	}
	if sockErr != nil {
		return peerCred{}, sockErr
	}
	return peerCred{UID: int(cred.UID)}, nil
}
