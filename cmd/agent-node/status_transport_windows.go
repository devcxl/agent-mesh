//go:build windows

package main

import (
	"context"
	"net"
	"net/http"
	"os"
	"time"
)

func newLocalHTTPClient(socketPath string, timeout time.Duration) *http.Client {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialNamedPipe(ctx, socketPath)
		},
		DisableKeepAlives: true,
	}
	return &http.Client{Timeout: timeout, Transport: transport}
}

func dialNamedPipe(ctx context.Context, path string) (net.Conn, error) {
	type result struct {
		conn net.Conn
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			ch <- result{err: err}
			return
		}
		ch <- result{conn: &namedPipeConn{f: f, path: path}}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case r := <-ch:
		return r.conn, r.err
	}
}

type namedPipeConn struct {
	f    *os.File
	path string
}

func (c *namedPipeConn) Read(b []byte) (int, error)  { return c.f.Read(b) }
func (c *namedPipeConn) Write(b []byte) (int, error) { return c.f.Write(b) }
func (c *namedPipeConn) Close() error                { return c.f.Close() }

type namedPipeAddr string

func (a namedPipeAddr) Network() string { return "pipe" }
func (a namedPipeAddr) String() string  { return string(a) }

func (c *namedPipeConn) LocalAddr() net.Addr              { return namedPipeAddr(c.path) }
func (c *namedPipeConn) RemoteAddr() net.Addr             { return namedPipeAddr(c.path) }
func (c *namedPipeConn) SetDeadline(time.Time) error      { return nil }
func (c *namedPipeConn) SetReadDeadline(time.Time) error  { return nil }
func (c *namedPipeConn) SetWriteDeadline(time.Time) error { return nil }
