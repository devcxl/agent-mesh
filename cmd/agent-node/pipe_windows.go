//go:build windows

package main

import (
	"errors"
	"fmt"
	"net"
	"strings"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

const (
	pipePrefix     = `\\.\pipe\`
	pipeBufferSize = 64 * 1024
)

func defaultSocketPath() string {
	return pipePrefix + "agent-mesh-node"
}

// listenLocal creates a named-pipe listener with:
//   - a protected DACL that only grants the node's own user SID access,
//   - PIPE_REJECT_REMOTE_CLIENTS (set by go-winio), and
//   - overlapped/asynchronous I/O per connection.
//
// go-winio creates one listening pipe and hands out per-instance overlapped
// connections, so the old accept-loop that re-created the pipe for every client
// is gone. Other local users and remote SMB clients cannot open the pipe.
func listenLocal(path string) (net.Listener, error) {
	path = normalizePipePath(path)
	if path == "" {
		return nil, errors.New("agent-node: named pipe path is required")
	}
	sddl, err := pipeSecurityDescriptor()
	if err != nil {
		return nil, err
	}
	listener, err := winio.ListenPipe(path, &winio.PipeConfig{
		SecurityDescriptor: sddl,
		MessageMode:        false,
		InputBufferSize:    pipeBufferSize,
		OutputBufferSize:   pipeBufferSize,
	})
	if err != nil {
		return nil, fmt.Errorf("agent-node: listen named pipe %s: %w", path, err)
	}
	return listener, nil
}

// pipeSecurityDescriptor builds a protected DACL that grants only the current
// process user SID GENERIC_ALL access. No Everyone/Users/Authenticated Users ACE
// is present, so a different local account cannot connect.
func pipeSecurityDescriptor() (string, error) {
	sid, err := currentUserSID()
	if err != nil {
		return "", err
	}
	return "D:P(A;;GA;;;" + sid + ")", nil
}

func currentUserSID() (string, error) {
	token, err := windows.OpenCurrentProcessToken()
	if err != nil {
		return "", fmt.Errorf("agent-node: open process token: %w", err)
	}
	defer func() { _ = token.Close() }()
	user, err := token.GetTokenUser()
	if err != nil {
		return "", fmt.Errorf("agent-node: read token user: %w", err)
	}
	if user.User.Sid == nil {
		return "", errors.New("agent-node: process token has no user SID")
	}
	return user.User.Sid.String(), nil
}

// verifyPeer rejects a connection whose client token belongs to a different user
// than the node. The pipe DACL already enforces this; the explicit check is
// defense in depth and catches misconfigured inherited DACLs.
func verifyPeer(conn net.Conn) error {
	want, err := currentUserSID()
	if err != nil {
		return err
	}
	got, err := peerUserSID(conn)
	if err != nil {
		return err
	}
	if !strings.EqualFold(got, want) {
		return fmt.Errorf("%w: sid=%s", errPeerRejected, got)
	}
	return nil
}

// fdConn is implemented by go-winio pipe connections (Fd is promoted from the
// embedded win32File).
type fdConn interface {
	Fd() uintptr
}

func peerUserSID(conn net.Conn) (string, error) {
	fc, ok := conn.(fdConn)
	if !ok {
		return "", errPeerRejected
	}
	var pid uint32
	if err := windows.GetNamedPipeClientProcessId(windows.Handle(fc.Fd()), &pid); err != nil {
		return "", fmt.Errorf("agent-node: named pipe client pid: %w", err)
	}
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return "", fmt.Errorf("agent-node: open pipe client pid %d: %w", pid, err)
	}
	defer func() { _ = windows.CloseHandle(process) }()
	var token windows.Token
	if err := windows.OpenProcessToken(process, windows.TOKEN_QUERY, &token); err != nil {
		return "", fmt.Errorf("agent-node: open pipe client token: %w", err)
	}
	defer func() { _ = token.Close() }()
	user, err := token.GetTokenUser()
	if err != nil {
		return "", fmt.Errorf("agent-node: read pipe client token user: %w", err)
	}
	if user.User.Sid == nil {
		return "", errPeerRejected
	}
	return user.User.Sid.String(), nil
}

func normalizePipePath(path string) string {
	p := strings.TrimSpace(path)
	if p == "" {
		return ""
	}
	if strings.HasPrefix(strings.ToLower(p), pipePrefix) {
		return p
	}
	return pipePrefix + strings.TrimLeft(p, `\/`)
}
