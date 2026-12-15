//go:build linux || darwin

package main

import (
	"context"
	"net"
	"net/http"
	"time"
)

func newLocalHTTPClient(socketPath string, timeout time.Duration) *http.Client {
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socketPath)
		},
		DisableKeepAlives: true,
	}
	return &http.Client{Timeout: timeout, Transport: transport}
}
