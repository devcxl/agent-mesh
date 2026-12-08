package main

import (
	"errors"
	"net"
)

// peerCred describes the local OS peer of a local-transport connection.
type peerCred struct {
	PID int
	UID int
	GID int
}

// ListenLocal creates the OS-specific local service listener and wraps it with
// peer credential verification where the platform supports it.
func ListenLocal(path string) (net.Listener, error) {
	l, err := listenLocal(path)
	if err != nil {
		return nil, err
	}
	return &peerCheckedListener{Listener: l}, nil
}

type peerCheckedListener struct {
	net.Listener
}

func (l *peerCheckedListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if err := verifyPeer(conn); err != nil {
			_ = conn.Close()
			continue
		}
		return conn, nil
	}
}

var errPeerRejected = errors.New("agent-node: local peer credential rejected")
