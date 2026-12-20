package gateway

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

func newStreamTestSession(t *testing.T, cfg TunnelConfig, backend http.Handler) (*tunnelSession, <-chan TunnelFrame) {
	t.Helper()
	if backend == nil {
		backend = http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	}
	cfg.Backend = backend
	cfg.Authenticator = &fakeTunnelAuthenticator{}
	handler, err := NewTunnelHandler(cfg)
	if err != nil {
		t.Fatalf("NewTunnelHandler: %v", err)
	}
	serverConn, clientConn := net.Pipe()
	t.Cleanup(func() {
		_ = serverConn.Close()
		_ = clientConn.Close()
	})
	ctx, cancel := context.WithCancel(context.Background())
	identity, _ := newDeviceIdentity(TunnelAccessExecute, uuid.New())
	session := newTunnelSession(handler.(*tunnelHandler), identity, &http.Request{RemoteAddr: "127.0.0.1:1"}, &wsServerConn{conn: serverConn}, ctx, cancel)
	t.Cleanup(func() {
		cancel()
		session.mu.Lock()
		for _, st := range session.streams {
			if st.cancel != nil {
				st.cancel()
			}
			st.stop()
		}
		session.mu.Unlock()
	})
	frames := make(chan TunnelFrame, 32)
	go func() {
		defer close(frames)
		br := bufio.NewReader(clientConn)
		for {
			op, payload, err := readTestServerFrame(br)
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
	return session, frames
}

func readTestServerFrame(br *bufio.Reader) (byte, []byte, error) {
	var header [2]byte
	if _, err := io.ReadFull(br, header[:]); err != nil {
		return 0, nil, err
	}
	opcode := header[0] & 0x0F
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
	payload := make([]byte, length)
	if _, err := io.ReadFull(br, payload); err != nil {
		return 0, nil, err
	}
	return opcode, payload, nil
}

func waitTunnelFrame(t *testing.T, frames <-chan TunnelFrame, match func(TunnelFrame) bool) TunnelFrame {
	t.Helper()
	timeout := time.After(2 * time.Second)
	for {
		select {
		case frame, ok := <-frames:
			if !ok {
				t.Fatal("tunnel frame channel closed before expected frame")
			}
			if match(frame) {
				return frame
			}
		case <-timeout:
			t.Fatal("timed out waiting for tunnel frame")
		}
	}
}

func TestTunnelSessionRejectsDuplicateStreamID(t *testing.T) {
	started := make(chan struct{}, 2)
	backend := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-r.Context().Done()
	})
	session, frames := newStreamTestSession(t, TunnelConfig{MaxConcurrent: 4}, backend)

	open := TunnelFrame{
		Kind:   tunnelKindStreamOpen,
		ID:     "dup",
		Method: http.MethodGet,
		Path:   "/hub.v1.HubControlService/SessionHeartbeat",
	}
	session.openStream(open)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("first stream did not reach backend")
	}
	first := session.getStream("dup")
	if first == nil {
		t.Fatal("first stream not registered")
	}

	session.openStream(open)
	// A direct addStream with the same id must fail as well.
	second := &tunnelBackendStream{
		id:     "dup",
		cancel: func() {},
		bodyW:  nil,
		in:     make(chan TunnelFrame, 1),
		done:   make(chan struct{}),
	}
	if err := session.addStream(second); !errors.Is(err, errStreamDuplicate) {
		t.Fatalf("addStream duplicate error = %v, want errStreamDuplicate", err)
	}

	frame := waitTunnelFrame(t, frames, func(f TunnelFrame) bool {
		return f.Kind == "error" && f.ID == "dup"
	})
	if frame.Status != http.StatusConflict {
		t.Fatalf("duplicate stream error status = %d, want %d", frame.Status, http.StatusConflict)
	}
	if got := session.getStream("dup"); got != first {
		t.Fatalf("duplicate stream replaced the active stream: %p != %p", got, first)
	}
}

func TestTunnelSessionRemoveStreamOnlyRemovesOwnInstance(t *testing.T) {
	session, _ := newStreamTestSession(t, TunnelConfig{}, nil)

	var oldCanceled, newCanceled bool
	oldStream := &tunnelBackendStream{
		id:     "same",
		cancel: func() { oldCanceled = true },
		in:     make(chan TunnelFrame, 1),
		done:   make(chan struct{}),
	}
	newStream := &tunnelBackendStream{
		id:     "same",
		cancel: func() { newCanceled = true },
		in:     make(chan TunnelFrame, 1),
		done:   make(chan struct{}),
	}
	if err := session.addStream(oldStream); err != nil {
		t.Fatalf("addStream old: %v", err)
	}
	// Simulate the map holding a newer stream instance with the same id.
	session.mu.Lock()
	session.streams["same"] = newStream
	session.mu.Unlock()

	session.removeStream(oldStream)
	if !oldCanceled {
		t.Fatal("old stream was not canceled")
	}
	if newCanceled {
		t.Fatal("removing the old stream canceled the new stream")
	}
	if got := session.getStream("same"); got != newStream {
		t.Fatalf("removeStream deleted the new stream: got %p want %p", got, newStream)
	}
	select {
	case <-newStream.done:
		t.Fatal("removing the old stream stopped the new stream")
	default:
	}
}

func TestTunnelSessionStreamRequestByteLimit(t *testing.T) {
	const limit = 16
	var (
		mu       sync.Mutex
		bodyErr  error
		finished = make(chan struct{})
	)
	backend := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(finished)
		_, err := io.ReadAll(r.Body)
		mu.Lock()
		bodyErr = err
		mu.Unlock()
	})
	session, frames := newStreamTestSession(t, TunnelConfig{MaxPayloadBytes: limit, MaxConcurrent: 4}, backend)

	session.openStream(TunnelFrame{
		Kind:   tunnelKindStreamOpen,
		ID:     "limit",
		Method: http.MethodPost,
		Path:   "/hub.v1.HubControlService/SessionFinish",
	})
	if session.getStream("limit") == nil {
		t.Fatal("stream not registered")
	}
	// Each chunk is below MaxPayloadBytes, but the cumulative body exceeds it.
	session.feedStream(TunnelFrame{Kind: tunnelKindStreamData, ID: "limit", Body: []byte(strings.Repeat("a", 10))})
	session.feedStream(TunnelFrame{Kind: tunnelKindStreamData, ID: "limit", Body: []byte(strings.Repeat("b", 10))})

	reset := waitTunnelFrame(t, frames, func(f TunnelFrame) bool {
		return f.Kind == tunnelKindStreamReset && f.ID == "limit"
	})
	if reset.Status != http.StatusRequestEntityTooLarge {
		t.Fatalf("reset status = %d, want %d", reset.Status, http.StatusRequestEntityTooLarge)
	}
	if !strings.Contains(reset.Error, "exceeds") {
		t.Fatalf("reset error = %q, want limit error", reset.Error)
	}
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("backend request body was not closed after oversize stream")
	}
	mu.Lock()
	gotErr := bodyErr
	mu.Unlock()
	if gotErr == nil || !strings.Contains(gotErr.Error(), "exceeds") {
		t.Fatalf("backend body read error = %v, want limit error", gotErr)
	}
	if got := session.getStream("limit"); got != nil {
		t.Fatalf("oversize stream still registered: %p", got)
	}
}
