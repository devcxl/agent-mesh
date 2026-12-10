package gateway

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// RFC 6455 opcodes.
const (
	wsOpContinuation byte = 0x0
	wsOpText         byte = 0x1
	wsOpBinary       byte = 0x2
	wsOpClose        byte = 0x8
	wsOpPing         byte = 0x9
	wsOpPong         byte = 0xA
)

const wsAcceptGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// wsCloseProtocolError is the RFC 6455 §7.4.1 protocol error close code.
const wsCloseProtocolError uint16 = 1002

var errNotWebSocketUpgrade = errors.New("gateway: not a websocket upgrade request")

// wsUpgradeError carries an HTTP status to write before hijacking fails.
type wsUpgradeError struct {
	status  int
	message string
}

func (e *wsUpgradeError) Error() string { return e.message }

func isWebSocketUpgrade(r *http.Request) bool {
	if r == nil || r.Method != http.MethodGet {
		return false
	}
	if !headerContainsToken(r.Header, "Connection", "upgrade") {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket")
}

func headerContainsToken(header http.Header, name, token string) bool {
	for _, value := range header.Values(name) {
		for _, part := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

// wsServerConn is a minimal RFC 6455 server-side connection: binary data messages, ping/pong,
// close, and fragmentation. It is deliberately small (no extensions, no compression, no text).
type wsServerConn struct {
	conn       net.Conn
	br         *bufio.Reader
	maxPayload int64
	writeMu    sync.Mutex
	closeOnce  sync.Once
}

// upgradeWebSocket validates the handshake, hijacks the connection, and returns a frame codec.
func upgradeWebSocket(w http.ResponseWriter, r *http.Request, subprotocol string, maxPayload int64) (*wsServerConn, error) {
	if !isWebSocketUpgrade(r) {
		return nil, &wsUpgradeError{status: http.StatusUpgradeRequired, message: "websocket upgrade required"}
	}
	if version := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Version")); version != "13" {
		return nil, &wsUpgradeError{status: http.StatusBadRequest, message: "unsupported Sec-WebSocket-Version"}
	}
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	decoded, err := base64.StdEncoding.DecodeString(key)
	if err != nil || len(decoded) != 16 {
		return nil, &wsUpgradeError{status: http.StatusBadRequest, message: "invalid Sec-WebSocket-Key"}
	}
	if offered := r.Header.Values("Sec-WebSocket-Protocol"); len(offered) > 0 && !protocolOffered(offered, subprotocol) {
		return nil, &wsUpgradeError{status: http.StatusBadRequest, message: "unsupported Sec-WebSocket-Protocol"}
	}

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		return nil, &wsUpgradeError{status: http.StatusInternalServerError, message: "websocket upgrade unsupported"}
	}
	conn, rw, err := hijacker.Hijack()
	if err != nil {
		return nil, fmt.Errorf("gateway: hijack tunnel connection: %w", err)
	}
	_ = conn.SetDeadline(time.Time{})

	var response strings.Builder
	response.WriteString("HTTP/1.1 101 Switching Protocols\r\n")
	response.WriteString("Upgrade: websocket\r\n")
	response.WriteString("Connection: Upgrade\r\n")
	fmt.Fprintf(&response, "Sec-WebSocket-Accept: %s\r\n", computeWSAccept(key))
	if subprotocol != "" {
		fmt.Fprintf(&response, "Sec-WebSocket-Protocol: %s\r\n", subprotocol)
	}
	response.WriteString("\r\n")
	if _, err := conn.Write([]byte(response.String())); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("gateway: write tunnel upgrade response: %w", err)
	}

	return &wsServerConn{
		conn:       conn,
		br:         rw.Reader,
		maxPayload: maxPayload,
	}, nil
}

func protocolOffered(offered []string, want string) bool {
	if want == "" {
		return true
	}
	for _, value := range offered {
		for _, part := range strings.Split(value, ",") {
			if strings.TrimSpace(part) == want {
				return true
			}
		}
	}
	return false
}

func computeWSAccept(key string) string {
	sum := sha1.Sum([]byte(key + wsAcceptGUID))
	return base64.StdEncoding.EncodeToString(sum[:])
}

// ReadMessage reads one complete binary/text message, or one control frame. Control frames are
// returned individually. Data messages are reassembled across continuation frames.
func (c *wsServerConn) ReadMessage() (byte, []byte, error) {
	var (
		messageOpcode byte
		message       []byte
		inMessage     bool
	)
	for {
		opcode, payload, fin, err := c.readFrame()
		if err != nil {
			return 0, nil, err
		}
		if opcode >= wsOpClose {
			if !fin {
				return 0, nil, errors.New("gateway: fragmented control frame")
			}
			if len(payload) > 125 {
				return 0, nil, errors.New("gateway: control frame too large")
			}
			return opcode, payload, nil
		}
		if !inMessage {
			if opcode == wsOpContinuation {
				return 0, nil, errors.New("gateway: unexpected continuation frame")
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
			return 0, nil, errors.New("gateway: interleaved data frame")
		}
		message = append(message, payload...)
		if int64(len(message)) > c.maxPayload {
			return 0, nil, errors.New("gateway: tunnel message exceeds limit")
		}
		if fin {
			return messageOpcode, message, nil
		}
	}
}

func (c *wsServerConn) readFrame() (byte, []byte, bool, error) {
	var header [2]byte
	if _, err := io.ReadFull(c.br, header[:]); err != nil {
		return 0, nil, false, err
	}
	fin := header[0]&0x80 != 0
	if header[0]&0x70 != 0 {
		return 0, nil, false, errors.New("gateway: RSV bits must be zero")
	}
	opcode := header[0] & 0x0F
	if header[1]&0x80 == 0 {
		return 0, nil, false, errors.New("gateway: client frames must be masked")
	}
	length := int64(header[1] & 0x7F)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return 0, nil, false, err
		}
		length = int64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return 0, nil, false, err
		}
		unsigned := binary.BigEndian.Uint64(ext[:])
		if unsigned > uint64(c.maxPayload) {
			return 0, nil, false, errors.New("gateway: tunnel frame exceeds limit")
		}
		length = int64(unsigned)
	}
	if length < 0 || length > c.maxPayload {
		return 0, nil, false, errors.New("gateway: tunnel frame exceeds limit")
	}
	var mask [4]byte
	if _, err := io.ReadFull(c.br, mask[:]); err != nil {
		return 0, nil, false, err
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(c.br, payload); err != nil {
		return 0, nil, false, err
	}
	for i := range payload {
		payload[i] ^= mask[i%4]
	}
	return opcode, payload, fin, nil
}

// WriteMessage writes an unmasked, unfragmented server frame.
func (c *wsServerConn) WriteMessage(opcode byte, payload []byte) error {
	return c.writeFrame(opcode, payload, time.Time{})
}

// WriteMessageDeadline writes a frame with the deadline applied under the write lock, so a
// concurrent ping/pong cannot race the deadline against an in-flight data write.
func (c *wsServerConn) WriteMessageDeadline(opcode byte, payload []byte, deadline time.Time) error {
	return c.writeFrame(opcode, payload, deadline)
}

func (c *wsServerConn) writeFrame(opcode byte, payload []byte, deadline time.Time) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if !deadline.IsZero() {
		if err := c.conn.SetWriteDeadline(deadline); err != nil {
			return err
		}
	}
	return writeServerFrame(c.conn, opcode, payload)
}

// WriteControl writes a control frame (ping/pong/close); payload must be <= 125 bytes.
func (c *wsServerConn) WriteControl(opcode byte, payload []byte) error {
	return c.WriteControlDeadline(opcode, payload, time.Time{})
}

// WriteControlDeadline writes a control frame with a deadline under the write lock.
func (c *wsServerConn) WriteControlDeadline(opcode byte, payload []byte, deadline time.Time) error {
	if len(payload) > 125 {
		payload = payload[:125]
	}
	return c.writeFrame(opcode, payload, deadline)
}

// Close performs the closing handshake and closes the underlying connection.
func (c *wsServerConn) Close(code uint16, reason string) error {
	if len(reason) > 123 {
		reason = reason[:123]
	}
	payload := make([]byte, 2+len(reason))
	binary.BigEndian.PutUint16(payload, code)
	copy(payload[2:], reason)
	var err error
	c.closeOnce.Do(func() {
		_ = c.WriteControl(wsOpClose, payload)
		err = c.conn.Close()
	})
	return err
}

// SetReadDeadline applies a read deadline (used for heartbeat enforcement).
func (c *wsServerConn) SetReadDeadline(deadline time.Time) error {
	return c.conn.SetReadDeadline(deadline)
}

// SetWriteDeadline applies a write deadline.
func (c *wsServerConn) SetWriteDeadline(deadline time.Time) error {
	return c.conn.SetWriteDeadline(deadline)
}

// RemoteAddr exposes the peer address for logging.
func (c *wsServerConn) RemoteAddr() net.Addr { return c.conn.RemoteAddr() }

func writeServerFrame(w io.Writer, opcode byte, payload []byte) error {
	headerLen := 2
	length := len(payload)
	switch {
	case length <= 125:
	case length <= 65535:
		headerLen += 2
	default:
		headerLen += 8
	}
	frame := make([]byte, headerLen+length)
	frame[0] = 0x80 | opcode
	switch {
	case length <= 125:
		frame[1] = byte(length)
	case length <= 65535:
		frame[1] = 126
		binary.BigEndian.PutUint16(frame[2:4], uint16(length))
	default:
		frame[1] = 127
		binary.BigEndian.PutUint64(frame[2:10], uint64(length))
	}
	copy(frame[headerLen:], payload)
	_, err := w.Write(frame)
	return err
}
