//go:build windows

package nodeclient

import (
	"context"
	"net"
	"net/http"
	"os"
	"time"
)

// newTransport dials the Windows named pipe by opening it as a file. Go's
// os.OpenFile accepts \\.\pipe\... and returns a handle that reads and writes
// like a stream; the wrapper below adapts it to net.Conn for http.Transport.
func newTransport(pipePath string) *http.Transport {
	return &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialPipe(ctx, pipePath)
		},
		DisableKeepAlives: true,
	}
}

func dialPipe(ctx context.Context, path string) (net.Conn, error) {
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
		ch <- result{conn: &pipeConn{f: f, path: path}}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case r := <-ch:
		return r.conn, r.err
	}
}

type pipeConn struct {
	f    *os.File
	path string
}

func (c *pipeConn) Read(b []byte) (int, error)  { return c.f.Read(b) }
func (c *pipeConn) Write(b []byte) (int, error) { return c.f.Write(b) }
func (c *pipeConn) Close() error                { return c.f.Close() }

type pipeAddr string

func (a pipeAddr) Network() string { return "pipe" }
func (a pipeAddr) String() string  { return string(a) }

func (c *pipeConn) LocalAddr() net.Addr  { return pipeAddr(c.path) }
func (c *pipeConn) RemoteAddr() net.Addr { return pipeAddr(c.path) }

// Deadlines are not honored on named pipes by os.File. A request timeout still
// applies because the HTTP client gives up and closes the connection.
func (c *pipeConn) SetDeadline(time.Time) error      { return nil }
func (c *pipeConn) SetReadDeadline(time.Time) error  { return nil }
func (c *pipeConn) SetWriteDeadline(time.Time) error { return nil }

func checkTokenMode(os.FileMode) error { return nil }
