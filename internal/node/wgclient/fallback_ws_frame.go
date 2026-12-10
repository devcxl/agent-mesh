package wgclient

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// tunnelClientConn is a client-side WebSocket connection with request/response correlation.
type tunnelClientConn struct {
	conn      net.Conn
	br        *bufio.Reader
	cfg       TunnelTransportConfig
	writeMu   sync.Mutex
	mu        sync.Mutex
	waiting   map[string]chan *TunnelFrame
	streams   map[string]*clientTunnelStream
	closed    bool
	err       error
	done      chan struct{}
	closeOnce sync.Once
}

func newTunnelClientConn(conn net.Conn, br *bufio.Reader, cfg TunnelTransportConfig) *tunnelClientConn {
	c := &tunnelClientConn{
		conn:    conn,
		br:      br,
		cfg:     cfg,
		waiting: make(map[string]chan *TunnelFrame),
		streams: make(map[string]*clientTunnelStream),
		done:    make(chan struct{}),
	}
	go c.readLoop()
	return c
}

func (c *tunnelClientConn) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *tunnelClientConn) closeErr() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return c.err
	}
	return io.EOF
}

func (c *tunnelClientConn) close() {
	c.closeOnce.Do(func() {
		_ = c.conn.Close()
		c.fail(io.ErrClosedPipe)
	})
}

func (c *tunnelClientConn) fail(err error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	c.err = err
	streams := make([]*clientTunnelStream, 0, len(c.streams))
	for _, st := range c.streams {
		streams = append(streams, st)
	}
	c.streams = make(map[string]*clientTunnelStream)
	close(c.done)
	c.mu.Unlock()
	for _, st := range streams {
		st.close()
	}
	_ = c.conn.Close()
}

func (c *tunnelClientConn) roundTrip(ctx context.Context, frame *TunnelFrame) (*TunnelFrame, error) {
	responseCh := make(chan *TunnelFrame, 1)

	c.mu.Lock()
	if c.closed {
		err := c.err
		c.mu.Unlock()
		if err == nil {
			err = io.ErrClosedPipe
		}
		return nil, err
	}
	if len(c.waiting) >= tunnelFrameLimit {
		c.mu.Unlock()
		return nil, errors.New("wgclient: tunnel has too many in-flight requests")
	}
	c.waiting[frame.ID] = responseCh
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.waiting, frame.ID)
		c.mu.Unlock()
	}()

	payload, err := json.Marshal(frame)
	if err != nil {
		return nil, fmt.Errorf("wgclient: encode tunnel frame: %w", err)
	}
	if err := c.writeMessage(wsOpBinary, payload); err != nil {
		c.fail(err)
		return nil, err
	}

	select {
	case resp := <-responseCh:
		if resp == nil {
			return nil, io.ErrClosedPipe
		}
		return resp, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.done:
		return nil, c.closeErr()
	}
}

func (c *tunnelClientConn) writeMessage(opcode byte, payload []byte) error {
	key := make([]byte, 4)
	if _, err := rand.Read(key); err != nil {
		return fmt.Errorf("wgclient: tunnel mask: %w", err)
	}
	frame := encodeClientFrame(opcode, payload, [4]byte{key[0], key[1], key[2], key[3]})

	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := c.conn.SetWriteDeadline(time.Now().Add(c.cfg.WriteTimeout)); err != nil {
		return err
	}
	if _, err := c.conn.Write(frame); err != nil {
		return fmt.Errorf("wgclient: write tunnel frame: %w", err)
	}
	return nil
}

func (c *tunnelClientConn) readLoop() {
	for {
		if err := c.conn.SetReadDeadline(time.Now().Add(c.cfg.IdleTimeout)); err != nil {
			c.fail(err)
			return
		}
		opcode, payload, err := readWSMessage(c.br, c.cfg.MaxPayloadBytes, func(op byte, control []byte) error {
			if op == wsOpPing {
				return c.writeMessage(wsOpPong, control)
			}
			return nil
		})
		if err != nil {
			c.fail(err)
			return
		}
		switch opcode {
		case wsOpClose:
			c.fail(io.EOF)
			return
		case wsOpBinary:
			var frame TunnelFrame
			if err := json.Unmarshal(payload, &frame); err != nil {
				c.fail(fmt.Errorf("wgclient: decode tunnel frame: %w", err))
				return
			}
			c.mu.Lock()
			st := c.streams[frame.ID]
			ch := c.waiting[frame.ID]
			c.mu.Unlock()
			if st != nil {
				st.push(&frame)
				continue
			}
			if ch != nil {
				select {
				case ch <- &frame:
				default:
				}
			}
		default:
			c.fail(fmt.Errorf("wgclient: unsupported tunnel opcode %#x", opcode))
			return
		}
	}
}

func encodeClientFrame(opcode byte, payload []byte, mask [4]byte) []byte {
	headerLen := 2
	length := len(payload)
	switch {
	case length <= 125:
	case length <= 65535:
		headerLen += 2
	default:
		headerLen += 8
	}
	frame := make([]byte, headerLen+4+length)
	frame[0] = 0x80 | opcode // FIN + opcode
	switch {
	case length <= 125:
		frame[1] = 0x80 | byte(length)
	case length <= 65535:
		frame[1] = 0x80 | 126
		binary.BigEndian.PutUint16(frame[2:4], uint16(length))
	default:
		frame[1] = 0x80 | 127
		binary.BigEndian.PutUint64(frame[2:10], uint64(length))
	}
	maskOffset := headerLen
	copy(frame[maskOffset:maskOffset+4], mask[:])
	payloadOffset := maskOffset + 4
	for i := 0; i < length; i++ {
		frame[payloadOffset+i] = payload[i] ^ mask[i%4]
	}
	return frame
}

// readWSMessage reads one complete data message. Control frames interleaved inside a fragmented
// data message are handled inline via onControl and never discard the fragments already read.
// Close frames are returned to the caller so it can terminate the connection. Server-to-client
// frames must be unmasked per RFC 6455 §5.1.
func readWSMessage(br *bufio.Reader, maxPayload int64, onControl func(opcode byte, payload []byte) error) (byte, []byte, error) {
	var (
		messageOpcode byte
		message       []byte
		inMessage     bool
	)
	for {
		opcode, payload, fin, err := readWSFrame(br, maxPayload)
		if err != nil {
			return 0, nil, err
		}
		if opcode >= wsOpClose {
			if !fin {
				return 0, nil, errors.New("wgclient: fragmented control frame")
			}
			if len(payload) > 125 {
				return 0, nil, errors.New("wgclient: control frame too large")
			}
			if opcode == wsOpClose {
				return opcode, payload, nil
			}
			if onControl != nil {
				if err := onControl(opcode, payload); err != nil {
					return 0, nil, err
				}
			}
			continue
		}
		if !inMessage {
			if opcode == wsOpContinuation {
				return 0, nil, errors.New("wgclient: unexpected continuation frame")
			}
			if fin {
				return opcode, payload, nil
			}
			messageOpcode = opcode
			message = append(message, payload...)
			inMessage = true
			continue
		}
		if opcode != wsOpContinuation {
			return 0, nil, errors.New("wgclient: interleaved data frame")
		}
		message = append(message, payload...)
		if int64(len(message)) > maxPayload {
			return 0, nil, errors.New("wgclient: tunnel message exceeds limit")
		}
		if fin {
			return messageOpcode, message, nil
		}
	}
}

func readWSFrame(br *bufio.Reader, maxPayload int64) (byte, []byte, bool, error) {
	var header [2]byte
	if _, err := io.ReadFull(br, header[:]); err != nil {
		return 0, nil, false, err
	}
	fin := header[0]&0x80 != 0
	if header[0]&0x70 != 0 {
		return 0, nil, false, errors.New("wgclient: RSV bits must be zero")
	}
	opcode := header[0] & 0x0F
	masked := header[1]&0x80 != 0
	if masked {
		return 0, nil, false, errors.New("wgclient: server frames must not be masked")
	}
	length := int64(header[1] & 0x7F)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			return 0, nil, false, err
		}
		length = int64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			return 0, nil, false, err
		}
		unsigned := binary.BigEndian.Uint64(ext[:])
		if unsigned > uint64(maxPayload) {
			return 0, nil, false, errors.New("wgclient: tunnel frame exceeds limit")
		}
		length = int64(unsigned)
	}
	if length > maxPayload {
		return 0, nil, false, errors.New("wgclient: tunnel frame exceeds limit")
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(br, payload); err != nil {
		return 0, nil, false, err
	}
	return opcode, payload, fin, nil
}

// hopByHopHeaders are never forwarded through the tunnel.
var hopByHopHeaders = map[string]struct{}{
	"Connection":          {},
	"Proxy-Connection":    {},
	"Keep-Alive":          {},
	"Proxy-Authenticate":  {},
	"Proxy-Authorization": {},
	"Te":                  {},
	"Trailer":             {},
	"Transfer-Encoding":   {},
	"Upgrade":             {},
}

func tunnelHeaders(header http.Header) (map[string][]string, error) {
	if len(header) == 0 {
		return nil, nil
	}
	out := make(map[string][]string, len(header))
	for key, values := range header {
		if !validHeaderName(key) {
			return nil, fmt.Errorf("wgclient: invalid tunnel request header name %q", key)
		}
		if _, skip := hopByHopHeaders[http.CanonicalHeaderKey(key)]; skip {
			continue
		}
		for _, value := range values {
			if strings.ContainsAny(value, "\r\n") {
				return nil, fmt.Errorf("wgclient: invalid tunnel request header value for %q", key)
			}
		}
		out[key] = append([]string(nil), values...)
	}
	return out, nil
}

// validHeaderName accepts RFC 7230 token characters only, rejecting CR/LF and separators.
func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		if !isTokenByte(name[i]) {
			return false
		}
	}
	return true
}

func isTokenByte(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	}
	switch c {
	case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
		return true
	}
	return false
}
