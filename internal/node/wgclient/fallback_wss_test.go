package wgclient

import (
	"bufio"
	"bytes"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeTunnelServer implements the Hub side of the tunnel protocol for client tests. It is
// intentionally independent from internal/hub/gateway's production codec so the client is
// exercised against a second implementation.
type fakeTunnelServer struct {
	t            *testing.T
	requireToken string
	pingFirst    bool
	respond      func(frame TunnelFrame) TunnelFrame
}

func (s *fakeTunnelServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.requireToken != "" {
		if r.Header.Get("Authorization") != "Bearer "+s.requireToken {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	}
	if !isTestUpgrade(r) {
		http.Error(w, "upgrade required", http.StatusUpgradeRequired)
		return
	}
	key := r.Header.Get("Sec-WebSocket-Key")
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "no hijacker", http.StatusInternalServerError)
		return
	}
	conn, rw, err := hijacker.Hijack()
	if err != nil {
		s.t.Errorf("hijack: %v", err)
		return
	}
	defer conn.Close()
	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	accept := base64.StdEncoding.EncodeToString(sum[:])
	fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\nSec-WebSocket-Protocol: %s\r\n\r\n", accept, TunnelSubprotocol)
	if err := rw.Flush(); err != nil {
		return
	}
	for {
		opcode, payload, err := readTestClientFrame(rw.Reader)
		if err != nil {
			return
		}
		switch opcode {
		case wsOpClose:
			return
		case wsOpPong:
			continue
		case wsOpBinary:
		default:
			s.t.Errorf("unexpected client opcode %#x", opcode)
			return
		}
		var frame TunnelFrame
		if err := json.Unmarshal(payload, &frame); err != nil {
			s.t.Errorf("decode client frame: %v", err)
			return
		}
		if s.pingFirst {
			if err := writeTestServerFrame(conn, wsOpPing, []byte("hb")); err != nil {
				return
			}
			// Drain frames until the client's pong arrives.
			for {
				op, p, err := readTestClientFrame(rw.Reader)
				if err != nil {
					return
				}
				if op == wsOpPong {
					break
				}
				if op == wsOpBinary && len(p) > 0 {
					// A pipelined request; keep it for the response below.
				}
			}
		}
		response := s.respond(frame)
		data, err := json.Marshal(response)
		if err != nil {
			s.t.Errorf("encode response: %v", err)
			return
		}
		if err := writeTestServerFrame(conn, wsOpBinary, data); err != nil {
			return
		}
	}
}

func isTestUpgrade(r *http.Request) bool {
	return r.Method == http.MethodGet &&
		strings.EqualFold(r.Header.Get("Upgrade"), "websocket") &&
		r.Header.Get("Sec-WebSocket-Key") != ""
}

func readTestClientFrame(br *bufio.Reader) (byte, []byte, error) {
	var header [2]byte
	if _, err := io.ReadFull(br, header[:]); err != nil {
		return 0, nil, err
	}
	opcode := header[0] & 0x0F
	if header[1]&0x80 == 0 {
		return 0, nil, errors.New("client frame not masked")
	}
	length := int64(header[1] & 0x7F)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			return 0, nil, err
		}
		length = int64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			return 0, nil, err
		}
		length = int64(binary.BigEndian.Uint64(ext[:]))
	}
	var mask [4]byte
	if _, err := io.ReadFull(br, mask[:]); err != nil {
		return 0, nil, err
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(br, payload); err != nil {
		return 0, nil, err
	}
	for i := range payload {
		payload[i] ^= mask[i%4]
	}
	return opcode, payload, nil
}

func writeTestServerFrame(w io.Writer, opcode byte, payload []byte) error {
	header := []byte{0x80 | opcode}
	switch {
	case len(payload) <= 125:
		header = append(header, byte(len(payload)))
	case len(payload) <= 65535:
		var ext [2]byte
		binary.BigEndian.PutUint16(ext[:], uint16(len(payload)))
		header = append(header, 126, ext[0], ext[1])
	default:
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(len(payload)))
		header = append(header, 127)
		header = append(header, ext[:]...)
	}
	if _, err := w.Write(header); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

func newTestTunnelTransport(t *testing.T, srv *httptest.Server, token string, mutate func(*TunnelTransportConfig)) *TunnelTransport {
	t.Helper()
	cfg := TunnelTransportConfig{
		BaseURL:           srv.URL,
		Token:             token,
		AllowInsecureHTTP: true,
		RequestTimeout:    10 * time.Second,
		HandshakeTimeout:  5 * time.Second,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	transport, err := NewTunnelTransport(cfg)
	if err != nil {
		t.Fatalf("NewTunnelTransport: %v", err)
	}
	t.Cleanup(func() { _ = transport.Close() })
	return transport
}

func TestTunnelTransportRoundTripAndConcurrency(t *testing.T) {
	srv := &fakeTunnelServer{
		t:            t,
		requireToken: "device-jwt",
		pingFirst:    true,
		respond: func(frame TunnelFrame) TunnelFrame {
			if frame.Kind != "request" || frame.ID == "" {
				t.Errorf("unexpected client frame: %+v", frame)
			}
			return TunnelFrame{
				Kind:    "response",
				ID:      frame.ID,
				Status:  http.StatusOK,
				Headers: map[string][]string{"Content-Type": {"application/json"}},
				Body:    append([]byte(frame.Method+":"+frame.Path+":"), frame.Body...),
			}
		},
	}
	server := httptest.NewServer(srv)
	defer server.Close()

	transport := newTestTunnelTransport(t, server, "device-jwt", nil)
	client := &http.Client{Transport: transport, Timeout: 10 * time.Second}

	req, err := http.NewRequest(http.MethodPost, server.URL+TunnelDefaultPath+"/hub.v1.HubControlService/SessionFinish", bytes.NewReader([]byte("hello")))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Workspace-Id", "22222222-2222-4222-8222-222222222222")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	want := "POST:" + TunnelDefaultPath + "/hub.v1.HubControlService/SessionFinish:hello"
	if resp.StatusCode != http.StatusOK || string(body) != want {
		t.Fatalf("unexpected response %d %q, want %q", resp.StatusCode, body, want)
	}

	// Concurrent requests need a server that does not interleave pings.
	concurrentSrv := &fakeTunnelServer{
		t: t,
		respond: func(frame TunnelFrame) TunnelFrame {
			return TunnelFrame{Kind: "response", ID: frame.ID, Status: http.StatusOK, Body: frame.Body}
		},
	}
	concurrentServer := httptest.NewServer(concurrentSrv)
	defer concurrentServer.Close()
	concurrentTransport := newTestTunnelTransport(t, concurrentServer, "device-jwt", nil)
	client = &http.Client{Transport: concurrentTransport, Timeout: 10 * time.Second}

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			payload := fmt.Sprintf("payload-%d", i)
			req, err := http.NewRequest(http.MethodPost, concurrentServer.URL+"/hub.v1.HubControlService/PushMessageBlocks", strings.NewReader(payload))
			if err != nil {
				errs <- err
				return
			}
			resp, err := client.Do(req)
			if err != nil {
				errs <- err
				return
			}
			defer resp.Body.Close()
			got, _ := io.ReadAll(resp.Body)
			if !strings.HasSuffix(string(got), payload) {
				errs <- fmt.Errorf("request %d received %q", i, got)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestTunnelTransportHandshakeAuthFailure(t *testing.T) {
	srv := &fakeTunnelServer{
		t:            t,
		requireToken: "expected",
		respond: func(frame TunnelFrame) TunnelFrame {
			return TunnelFrame{Kind: "response", ID: frame.ID, Status: 200}
		},
	}
	server := httptest.NewServer(srv)
	defer server.Close()

	transport := newTestTunnelTransport(t, server, "wrong", nil)
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	_, err := client.Get(server.URL + "/hub.v1.HubControlService/SessionHeartbeat")
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected 401 upgrade rejection, got %v", err)
	}
}

func TestTunnelTransportEnvelopeErrorAndOversize(t *testing.T) {
	srv := &fakeTunnelServer{
		t: t,
		respond: func(frame TunnelFrame) TunnelFrame {
			return TunnelFrame{Kind: "error", ID: frame.ID, Status: 403, Error: "device access_mode read_only"}
		},
	}
	server := httptest.NewServer(srv)
	defer server.Close()

	transport := newTestTunnelTransport(t, server, "", nil)
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	_, err := client.Get(server.URL + "/hub.v1.HubControlService/SessionFinish")
	if err == nil || !strings.Contains(err.Error(), "device access_mode read_only") {
		t.Fatalf("expected envelope error to surface, got %v", err)
	}

	small := newTestTunnelTransport(t, server, "", func(cfg *TunnelTransportConfig) {
		cfg.MaxPayloadBytes = 16
	})
	smallClient := &http.Client{Transport: small, Timeout: 5 * time.Second}
	_, err = smallClient.Post(server.URL+"/hub.v1.HubControlService/PushMessageBlocks", "application/json", strings.NewReader(strings.Repeat("x", 64)))
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected oversize request rejection, got %v", err)
	}
}

func TestReadWSMessageRejectsMaskedServerFrames(t *testing.T) {
	var buf bytes.Buffer
	key := [4]byte{1, 2, 3, 4}
	buf.Write(encodeClientFrame(wsOpBinary, []byte("masked"), key))
	br := bufio.NewReader(&buf)
	if _, _, err := readWSMessage(br, 1024); err == nil {
		t.Fatal("server frames must not be masked")
	}
}

func TestReadWSMessageAssemblesFragments(t *testing.T) {
	var buf bytes.Buffer
	// First fragment: FIN=0, opcode=binary.
	buf.Write([]byte{wsOpBinary, 3})
	buf.WriteString("abc")
	// Continuation with FIN=1.
	buf.Write([]byte{0x80 | wsOpContinuation, 3})
	buf.WriteString("def")

	opcode, payload, err := readWSMessage(bufio.NewReader(&buf), 1024)
	if err != nil {
		t.Fatalf("readWSMessage: %v", err)
	}
	if opcode != wsOpBinary || string(payload) != "abcdef" {
		t.Fatalf("unexpected assembled message %#x %q", opcode, payload)
	}
}
