package wgclient

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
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
	upgrades     atomic.Int32
	respond      func(frame TunnelFrame) TunnelFrame
}

func (s *fakeTunnelServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.upgrades.Add(1)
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
	if _, _, err := readWSMessage(br, 1024, nil); err == nil {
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

	opcode, payload, err := readWSMessage(bufio.NewReader(&buf), 1024, nil)
	if err != nil {
		t.Fatalf("readWSMessage: %v", err)
	}
	if opcode != wsOpBinary || string(payload) != "abcdef" {
		t.Fatalf("unexpected assembled message %#x %q", opcode, payload)
	}
}

func TestReadWSMessageHandlesPingInsideFragments(t *testing.T) {
	var buf bytes.Buffer
	buf.Write([]byte{wsOpBinary, 3})
	buf.WriteString("abc")
	buf.Write([]byte{0x80 | wsOpPing, 2})
	buf.WriteString("hb")
	buf.Write([]byte{0x80 | wsOpContinuation, 3})
	buf.WriteString("def")

	var pings []string
	opcode, payload, err := readWSMessage(bufio.NewReader(&buf), 1024, func(op byte, control []byte) error {
		if op == wsOpPing {
			pings = append(pings, string(control))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("readWSMessage: %v", err)
	}
	if opcode != wsOpBinary || string(payload) != "abcdef" {
		t.Fatalf("interleaved ping lost fragments: %#x %q", opcode, payload)
	}
	if len(pings) != 1 || pings[0] != "hb" {
		t.Fatalf("expected one pong-worthy ping, got %v", pings)
	}
}

func TestTunnelHeadersRejectsCRLFAndInvalidNames(t *testing.T) {
	if _, err := tunnelHeaders(http.Header{"X-Valid": {"ok"}}); err != nil {
		t.Fatalf("valid header rejected: %v", err)
	}
	if _, err := tunnelHeaders(http.Header{"X-Test": {"value\r\nX-Evil: 1"}}); err == nil {
		t.Fatal("expected CRLF header value to be rejected")
	}
	if _, err := tunnelHeaders(http.Header{"Bad Name": {"value"}}); err == nil {
		t.Fatal("expected invalid header name to be rejected")
	}
}

type trackingReadCloser struct {
	io.Reader
	closed atomic.Bool
}

func (b *trackingReadCloser) Close() error {
	b.closed.Store(true)
	return nil
}

func TestTunnelTransportClosesRequestBody(t *testing.T) {
	srv := &fakeTunnelServer{
		t: t,
		respond: func(frame TunnelFrame) TunnelFrame {
			return TunnelFrame{Kind: "response", ID: frame.ID, Status: http.StatusOK}
		},
	}
	server := httptest.NewServer(srv)
	defer server.Close()

	transport := newTestTunnelTransport(t, server, "", nil)
	body := &trackingReadCloser{Reader: strings.NewReader("payload")}
	req, err := http.NewRequest(http.MethodPost, server.URL+"/x", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Body = body
	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	resp.Body.Close()
	if !body.closed.Load() {
		t.Fatal("RoundTrip must close the request body")
	}
}

func TestTunnelTransportCallTimeoutDoesNotDropSharedConn(t *testing.T) {
	srv := &fakeTunnelServer{
		t: t,
		respond: func(frame TunnelFrame) TunnelFrame {
			if strings.Contains(frame.Path, "/slow") {
				time.Sleep(80 * time.Millisecond)
			}
			return TunnelFrame{Kind: "response", ID: frame.ID, Status: http.StatusOK, Body: []byte("ok")}
		},
	}
	server := httptest.NewServer(srv)
	defer server.Close()

	transport := newTestTunnelTransport(t, server, "", nil)
	client := &http.Client{Transport: transport, Timeout: 2 * time.Second}

	slowCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	slowReq, err := http.NewRequestWithContext(slowCtx, http.MethodGet, server.URL+"/slow", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Do(slowReq); err == nil {
		t.Fatal("expected the slow request to time out")
	} else if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context deadline, got %v", err)
	}

	fastReq, err := http.NewRequest(http.MethodGet, server.URL+"/fast", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(fastReq)
	if err != nil {
		t.Fatalf("fast request must reuse the healthy connection: %v", err)
	}
	resp.Body.Close()
	if got := srv.upgrades.Load(); got != 1 {
		t.Fatalf("per-call timeout forced %d tunnel upgrades, want 1", got)
	}
}

func newTestPipeTunnelConn(t *testing.T) (*tunnelClientConn, <-chan TunnelFrame) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() {
		_ = serverConn.Close()
	})
	cfg := (TunnelTransportConfig{}).withDefaults()
	conn := newTunnelClientConn(clientConn, bufio.NewReader(clientConn), cfg)
	t.Cleanup(func() { conn.close() })

	frames := make(chan TunnelFrame, 16)
	go func() {
		defer close(frames)
		br := bufio.NewReader(serverConn)
		for {
			op, payload, err := readTestClientFrame(br)
			if err != nil {
				return
			}
			if op != wsOpBinary {
				continue
			}
			var frame TunnelFrame
			if err := json.Unmarshal(payload, &frame); err != nil {
				return
			}
			frames <- frame
		}
	}()
	return conn, frames
}

func waitClientTunnelFrame(t *testing.T, frames <-chan TunnelFrame, match func(TunnelFrame) bool) TunnelFrame {
	t.Helper()
	timeout := time.After(2 * time.Second)
	for {
		select {
		case frame, ok := <-frames:
			if !ok {
				t.Fatal("client tunnel frame channel closed before expected frame")
			}
			if match(frame) {
				return frame
			}
		case <-timeout:
			t.Fatal("timed out waiting for client tunnel frame")
		}
	}
}

func TestTunnelStreamBodyReadCancellationResetsAndUnregistersStream(t *testing.T) {
	conn, frames := newTestPipeTunnelConn(t)
	st := newClientTunnelStream(conn, "cancel-read")
	if err := conn.registerStream(st); err != nil {
		t.Fatalf("registerStream: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	body := &tunnelStreamBody{ctx: ctx, conn: conn, stream: st}
	if _, err := body.Read(make([]byte, 8)); !errors.Is(err, context.Canceled) {
		t.Fatalf("Read error = %v, want context.Canceled", err)
	}
	frame := waitClientTunnelFrame(t, frames, func(f TunnelFrame) bool {
		return f.Kind == tunnelKindStreamReset && f.ID == "cancel-read"
	})
	if frame.Error == "" {
		t.Fatal("reset frame must include cancellation error")
	}
	conn.mu.Lock()
	_, stillRegistered := conn.streams["cancel-read"]
	conn.mu.Unlock()
	if stillRegistered {
		t.Fatal("canceled stream body remained registered")
	}
}

func TestTunnelStreamPumpRequestCancellationResetsAndUnregistersStream(t *testing.T) {
	conn, frames := newTestPipeTunnelConn(t)
	st := newClientTunnelStream(conn, "cancel-pump")
	if err := conn.registerStream(st); err != nil {
		t.Fatalf("registerStream: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	st.pumpRequest(ctx, io.NopCloser(strings.NewReader("payload")))
	waitClientTunnelFrame(t, frames, func(f TunnelFrame) bool {
		return f.Kind == tunnelKindStreamReset && f.ID == "cancel-pump"
	})
	conn.mu.Lock()
	_, stillRegistered := conn.streams["cancel-pump"]
	conn.mu.Unlock()
	if stillRegistered {
		t.Fatal("canceled pumpRequest stream remained registered")
	}
}

func TestTunnelTransportCloseDoesNotBlockOnDial(t *testing.T) {
	dialStarted := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	transport, err := NewTunnelTransport(TunnelTransportConfig{
		BaseURL:           "https://hub.example.invalid",
		HandshakeTimeout:  5 * time.Second,
		AllowInsecureHTTP: true,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			startOnce.Do(func() { close(dialStarted) })
			<-release
			return nil, errors.New("dial released")
		},
	})
	if err != nil {
		t.Fatalf("NewTunnelTransport: %v", err)
	}
	req, err := http.NewRequest(http.MethodGet, "https://hub.example.invalid/test", nil)
	if err != nil {
		t.Fatal(err)
	}
	roundTripDone := make(chan error, 1)
	go func() {
		_, err := transport.RoundTrip(req)
		roundTripDone <- err
	}()
	select {
	case <-dialStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("dial did not start")
	}

	closeDone := make(chan error, 1)
	go func() { closeDone <- transport.Close() }()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("Close blocked while a dial was in progress")
	}
	close(release)
	select {
	case err := <-roundTripDone:
		if err == nil {
			t.Fatal("RoundTrip must fail after Close")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RoundTrip did not return after dial released")
	}
}

func TestTunnelTransportConcurrentRequestsShareSingleDial(t *testing.T) {
	dialStarted := make(chan struct{})
	release := make(chan struct{})
	var (
		dials    atomic.Int32
		startOne sync.Once
	)
	transport, err := NewTunnelTransport(TunnelTransportConfig{
		BaseURL:           "https://hub.example.invalid",
		HandshakeTimeout:  5 * time.Second,
		AllowInsecureHTTP: true,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			dials.Add(1)
			startOne.Do(func() { close(dialStarted) })
			<-release
			return nil, errors.New("dial failed")
		},
	})
	if err != nil {
		t.Fatalf("NewTunnelTransport: %v", err)
	}
	t.Cleanup(func() { _ = transport.Close() })

	run := func() error {
		req, err := http.NewRequest(http.MethodGet, "https://hub.example.invalid/test", nil)
		if err != nil {
			return err
		}
		_, err = transport.RoundTrip(req)
		return err
	}
	results := make(chan error, 2)
	go func() { results <- run() }()
	select {
	case <-dialStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("first dial did not start")
	}
	go func() { results <- run() }()
	// Give the second caller time to observe the in-flight dial and wait on it.
	time.Sleep(50 * time.Millisecond)
	close(release)
	for i := 0; i < 2; i++ {
		select {
		case err := <-results:
			if err == nil || !strings.Contains(err.Error(), "dial failed") {
				t.Fatalf("request error = %v, want shared dial failure", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("concurrent request did not complete")
		}
	}
	if got := dials.Load(); got != 1 {
		t.Fatalf("concurrent requests performed %d dials, want 1", got)
	}
}
