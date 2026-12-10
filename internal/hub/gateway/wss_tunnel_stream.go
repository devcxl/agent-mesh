package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/devcxl/agent-mesh/internal/hub/auth"
)

// Multiplexed tunnel stream frame kinds. A tunnel carries many concurrent
// Connect streaming RPCs (StreamChat, SubscribeSessionStream) over one socket:
//
//	client -> hub: stream_open, stream_data, stream_end, stream_reset
//	hub -> client: stream_headers, stream_data, stream_close, stream_reset
const (
	tunnelKindStreamOpen    = "stream_open"
	tunnelKindStreamData    = "stream_data"
	tunnelKindStreamEnd     = "stream_end"
	tunnelKindStreamClose   = "stream_close"
	tunnelKindStreamHeaders = "stream_headers"
	tunnelKindStreamReset   = "stream_reset"
)

// streamFrameQueue bounds per-stream request chunks buffered ahead of the
// backend reader.
const streamFrameQueue = 64

type tunnelSession struct {
	h        *tunnelHandler
	identity TunnelIdentity
	remote   *http.Request
	ws       *wsServerConn
	ctx      context.Context
	cancel   context.CancelFunc

	mu      sync.Mutex
	streams map[string]*tunnelBackendStream
}

type tunnelBackendStream struct {
	id     string
	cancel context.CancelFunc
	bodyW  *io.PipeWriter
	in     chan TunnelFrame
	done   chan struct{}
}

func newTunnelSession(h *tunnelHandler, identity TunnelIdentity, remote *http.Request, ws *wsServerConn, ctx context.Context, cancel context.CancelFunc) *tunnelSession {
	return &tunnelSession{
		h:        h,
		identity: identity,
		remote:   remote,
		ws:       ws,
		ctx:      ctx,
		cancel:   cancel,
		streams:  make(map[string]*tunnelBackendStream),
	}
}

func (s *tunnelSession) writeFrame(frame *TunnelFrame) error {
	if frame == nil {
		return nil
	}
	data, err := jsonMarshalTunnelFrame(frame)
	if err != nil {
		return err
	}
	return s.ws.WriteMessageDeadline(wsOpBinary, data, s.h.cfg.Now().Add(s.h.cfg.WriteTimeout))
}

// close cancels every stream and tears down the socket (server shutdown).
func (s *tunnelSession) close() {
	s.mu.Lock()
	streams := make([]*tunnelBackendStream, 0, len(s.streams))
	for _, st := range s.streams {
		streams = append(streams, st)
	}
	s.streams = make(map[string]*tunnelBackendStream)
	s.mu.Unlock()
	for _, st := range streams {
		st.cancel()
		_ = st.bodyW.CloseWithError(io.ErrClosedPipe)
	}
	s.cancel()
	_ = s.ws.Close(wsCloseGoingAway, "hub shutting down")
}

func (s *tunnelSession) handleStreamFrame(payload []byte) {
	var frame TunnelFrame
	if err := jsonUnmarshalTunnelFrame(payload, &frame); err != nil {
		return
	}
	switch frame.Kind {
	case tunnelKindStreamOpen:
		s.openStream(frame)
	case tunnelKindStreamData, tunnelKindStreamEnd, tunnelKindStreamReset:
		s.feedStream(frame)
	}
}

func (s *tunnelSession) addStream(st *tunnelBackendStream) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.streams) >= s.h.cfg.MaxConcurrent {
		return false
	}
	s.streams[st.id] = st
	return true
}

func (s *tunnelSession) removeStream(id string) {
	s.mu.Lock()
	st := s.streams[id]
	delete(s.streams, id)
	s.mu.Unlock()
	if st != nil {
		st.cancel()
	}
}

func (s *tunnelSession) getStream(id string) *tunnelBackendStream {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.streams[id]
}

func (s *tunnelSession) openStream(frame TunnelFrame) {
	if strings.TrimSpace(frame.ID) == "" {
		_ = s.writeFrame(errorFrame(frame.ID, http.StatusBadRequest, "stream id is required"))
		return
	}
	path, rawQuery, err := TunnelRequestPath(frame.Path)
	if err != nil {
		_ = s.writeFrame(errorFrame(frame.ID, http.StatusBadRequest, err.Error()))
		return
	}
	if !s.h.pathAllowed(path) {
		_ = s.writeFrame(errorFrame(frame.ID, http.StatusForbidden, "procedure is not available over the wss tunnel"))
		return
	}
	if err := EvaluateTunnelAccess(s.identity.AccessMode, frame.Method, path); err != nil {
		var accessErr *TunnelAccessError
		if errors.As(err, &accessErr) {
			_ = s.writeFrame(errorFrame(frame.ID, accessErr.Status, accessErr.Reason))
			return
		}
		_ = s.writeFrame(errorFrame(frame.ID, http.StatusForbidden, "access denied"))
		return
	}
	headers := http.Header{}
	for key, values := range frame.Headers {
		if !validHeader(key, values) {
			_ = s.writeFrame(errorFrame(frame.ID, http.StatusBadRequest, "invalid request header"))
			return
		}
		headers[http.CanonicalHeaderKey(key)] = append([]string(nil), values...)
	}
	if hdrWS := strings.TrimSpace(headers.Get(auth.HeaderWorkspaceID)); hdrWS != "" {
		if s.identity.Scope.WorkspaceID == nil || !strings.EqualFold(hdrWS, s.identity.Scope.WorkspaceID.String()) {
			_ = s.writeFrame(errorFrame(frame.ID, http.StatusForbidden, "workspace_id does not match authenticated scope"))
			return
		}
	}
	headers.Del(auth.HeaderAuthorization)
	headers.Del(auth.HeaderDeviceToken)

	pipeR, pipeW := io.Pipe()
	streamCtx, cancel := context.WithCancel(s.ctx)
	st := &tunnelBackendStream{
		id:     frame.ID,
		cancel: cancel,
		bodyW:  pipeW,
		in:     make(chan TunnelFrame, streamFrameQueue),
		done:   make(chan struct{}),
	}
	if !s.addStream(st) {
		cancel()
		_ = pipeW.CloseWithError(errors.New("tunnel stream limit reached"))
		_ = pipeR.Close()
		_ = s.writeFrame(errorFrame(frame.ID, http.StatusTooManyRequests, "too many concurrent streams"))
		return
	}
	go st.pumpBody(pipeR, pipeW)

	principal := auth.Principal{
		DeviceID:         &s.identity.DeviceID,
		WorkspaceID:      s.identity.Scope.WorkspaceID,
		DeviceAccessMode: s.identity.AccessMode,
		IsDevice:         true,
	}
	reqCtx := auth.ContextWithPrincipal(streamCtx, principal)
	req := &http.Request{
		Method:           frame.Method,
		URL:              &url.URL{Path: path, RawQuery: rawQuery},
		Proto:            "HTTP/1.1",
		ProtoMajor:       1,
		ProtoMinor:       1,
		Header:           headers,
		Body:             pipeR,
		ContentLength:    -1,
		TransferEncoding: []string{"chunked"},
		Host:             "tunnel.agent-mesh.internal",
		RemoteAddr:       s.remote.RemoteAddr,
		RequestURI:       frame.Path,
	}
	req = req.WithContext(reqCtx)

	writer := &tunnelStreamWriter{session: s, id: frame.ID, header: http.Header{}}
	go func() {
		defer s.removeStream(frame.ID)
		defer cancel()
		defer func() { _ = pipeW.Close() }()
		defer func() {
			if recovered := recover(); recovered != nil {
				s.h.cfg.Logger.Error("wss tunnel stream panic", "panic", fmt.Sprint(recovered), "path", path)
				writer.reset(http.StatusInternalServerError, "stream handler panicked")
			}
		}()
		s.h.cfg.Backend.ServeHTTP(writer, req)
		writer.finish()
	}()
}

func (s *tunnelSession) feedStream(frame TunnelFrame) {
	st := s.getStream(frame.ID)
	if st == nil {
		return
	}
	if int64(len(frame.Body)) > s.h.cfg.MaxPayloadBytes {
		st.cancel()
		_ = st.bodyW.CloseWithError(errors.New("tunnel stream chunk exceeds limit"))
		return
	}
	select {
	case st.in <- frame:
	case <-s.ctx.Done():
	case <-st.done:
	}
}

func (st *tunnelBackendStream) pumpBody(pipeR *io.PipeReader, pipeW *io.PipeWriter) {
	defer close(st.done)
	defer func() { _ = pipeR.Close() }()
	for frame := range st.in {
		switch frame.Kind {
		case tunnelKindStreamData:
			if len(frame.Body) == 0 {
				continue
			}
			if _, err := pipeW.Write(frame.Body); err != nil {
				_ = pipeR.CloseWithError(err)
				return
			}
		case tunnelKindStreamEnd:
			_ = pipeW.Close()
			return
		case tunnelKindStreamReset:
			_ = pipeW.CloseWithError(errors.New("tunnel stream reset by peer"))
			return
		}
	}
	_ = pipeW.Close()
}

// tunnelStreamWriter adapts the backend http.ResponseWriter onto multiplexed
// frames: headers once, then data chunks, then stream_close.
type tunnelStreamWriter struct {
	session *tunnelSession
	id      string
	header  http.Header
	status  int
	started bool
	mu      sync.Mutex
}

func (w *tunnelStreamWriter) Header() http.Header { return w.header }

func (w *tunnelStreamWriter) WriteHeader(status int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.started {
		return
	}
	w.started = true
	w.status = status
	_ = w.session.writeFrame(&TunnelFrame{
		Kind:    tunnelKindStreamHeaders,
		ID:      w.id,
		Status:  status,
		Headers: filterTunnelHeaders(w.header),
	})
}

func (w *tunnelStreamWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.started {
		w.started = true
		w.status = http.StatusOK
		_ = w.session.writeFrame(&TunnelFrame{
			Kind:    tunnelKindStreamHeaders,
			ID:      w.id,
			Status:  http.StatusOK,
			Headers: filterTunnelHeaders(w.header),
		})
	}
	if len(p) == 0 {
		return 0, nil
	}
	chunk := append([]byte(nil), p...)
	if err := w.session.writeFrame(&TunnelFrame{Kind: tunnelKindStreamData, ID: w.id, Body: chunk}); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (w *tunnelStreamWriter) Flush() {}

func (w *tunnelStreamWriter) finish() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.started {
		w.started = true
		w.status = http.StatusOK
		_ = w.session.writeFrame(&TunnelFrame{
			Kind:    tunnelKindStreamHeaders,
			ID:      w.id,
			Status:  http.StatusOK,
			Headers: filterTunnelHeaders(w.header),
		})
	}
	_ = w.session.writeFrame(&TunnelFrame{Kind: tunnelKindStreamClose, ID: w.id, Status: w.status})
}

func (w *tunnelStreamWriter) reset(status int, message string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	_ = w.session.writeFrame(&TunnelFrame{Kind: tunnelKindStreamReset, ID: w.id, Status: status, Error: message})
}

func jsonMarshalTunnelFrame(frame *TunnelFrame) ([]byte, error) {
	return json.Marshal(frame)
}

func jsonUnmarshalTunnelFrame(payload []byte, frame *TunnelFrame) error {
	return json.Unmarshal(payload, frame)
}
