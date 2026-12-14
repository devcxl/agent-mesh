//go:build linux || darwin

package main

import (
	"net"
	"time"
)

// socketIsLive reports whether an existing Unix socket has a live listener.
// Startup uses this before removing a stale socket so a second node can never
// steal the socket path from a live daemon.
func socketIsLive(path string) bool {
	conn, err := net.DialTimeout("unix", path, 250*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}
