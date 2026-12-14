package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/devcxl/agent-mesh/internal/node/worktreerestore"
)

// StatusSnapshot is the local service status payload. It never contains secrets.
//
// Protocol and ProtocolVersion carry the same value. "protocol" is the
// canonical key added by #50; "protocol_version" is kept so older desktop
// builds that predate it keep working.
type StatusSnapshot struct {
	NodeID          string    `json:"node_id,omitempty"`
	Version         string    `json:"version"`
	Protocol        string    `json:"protocol"`
	ProtocolVersion string    `json:"protocol_version"`
	SessionID       string    `json:"session_id"`
	WorktreeID      string    `json:"worktree_id"`
	WorkspaceID     string    `json:"workspace_id"`
	LeaseOwnerID    string    `json:"lease_owner_id"`
	LeaseSessionID  string    `json:"lease_session_id,omitempty"`
	FencingToken    int64     `json:"fencing_token"`
	State           string    `json:"state"`
	StartedAt       time.Time `json:"started_at"`
	UptimeSeconds   int64     `json:"uptime_seconds"`
	// WGHandshakeAt is the last observed WireGuard handshake (RFC3339). It is
	// omitted when the node has no WireGuard plane or cannot observe one; it is
	// never filled with a synthetic "now" to look healthy.
	WGHandshakeAt string `json:"wg_handshake_at,omitempty"`
	LastError     string `json:"last_error,omitempty"`
}

type statusStore struct {
	mu          sync.Mutex
	s           StatusSnapshot
	now         func() time.Time
	handshakeAt time.Time
}

func newStatusStore(s StatusSnapshot, now func() time.Time) *statusStore {
	if now == nil {
		now = time.Now
	}
	if s.StartedAt.IsZero() {
		s.StartedAt = now().UTC()
	}
	return &statusStore{s: s, now: now}
}

func (s *statusStore) SetState(state string, err error) {
	s.mu.Lock()
	s.s.State = state
	if err != nil {
		s.s.LastError = err.Error()
	}
	s.mu.Unlock()
}

func (s *statusStore) SetFencing(token int64) {
	s.mu.Lock()
	s.s.FencingToken = token
	s.mu.Unlock()
}

// SetWGHandshakeAt records the most recent successful WireGuard handshake. A
// zero time is ignored so a transient probe failure does not erase the last
// known-good handshake.
func (s *statusStore) SetWGHandshakeAt(t time.Time) {
	if t.IsZero() {
		return
	}
	s.mu.Lock()
	s.handshakeAt = t
	s.mu.Unlock()
}

func (s *statusStore) Snapshot() StatusSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.s
	out.UptimeSeconds = int64(s.now().Sub(s.s.StartedAt).Seconds())
	if out.UptimeSeconds < 0 {
		out.UptimeSeconds = 0
	}
	if !s.handshakeAt.IsZero() {
		out.WGHandshakeAt = s.handshakeAt.UTC().Format(time.RFC3339)
	}
	return out
}

// generateBearerToken returns a 256-bit random local-service token.
func generateBearerToken() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw[:]), nil
}

func writeTokenFile(path, token string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	_ = os.Remove(path)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(token + "\n"); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

type localService struct {
	listener net.Listener
	token    string
	snapshot func() any
	restores *worktreeRestoreService
	mux      *http.ServeMux
	srv      *http.Server
	once     sync.Once
}

// newLocalService serves the single-session status shape used by one-shot and
// follow mode.
func newLocalService(listener net.Listener, token string, store *statusStore) *localService {
	return newLocalServiceWithSnapshot(listener, token, func() any { return store.Snapshot() })
}

// newLocalServiceWithSnapshot serves an arbitrary status payload. The resident
// daemon uses it to expose aggregate state plus a per-session list while keeping
// /healthz and the bearer-token contract identical.
func newLocalServiceWithSnapshot(listener net.Listener, token string, snapshot func() any) *localService {
	if snapshot == nil {
		snapshot = func() any { return map[string]string{"status": "ok"} }
	}
	s := &localService{listener: listener, token: token, snapshot: snapshot}
	mux := http.NewServeMux()
	s.mux = mux
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("/v1/status", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !s.authorized(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		writeJSON(w, http.StatusOK, s.snapshot())
	})
	s.srv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      worktreerestore.RestoreHTTPTimeout + 30*time.Second,
		IdleTimeout:       60 * time.Second,
	}
	return s
}

// SetRestoreService attaches the worktree restore service before Start.
func (s *localService) SetRestoreService(rs *worktreeRestoreService) {
	s.restores = rs
	if s.mux != nil {
		worktreerestore.RegisterHandlers(s.mux, s.token, rs)
	}
}

func (s *localService) authorized(r *http.Request) bool {
	const prefix = "Bearer "
	header := r.Header.Get("Authorization")
	if len(header) <= len(prefix) || header[:len(prefix)] != prefix {
		return false
	}
	got := header[len(prefix):]
	return subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) == 1
}

func (s *localService) Start() {
	go func() {
		_ = s.srv.Serve(s.listener)
	}()
}

func (s *localService) Close() error {
	var err error
	s.once.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err = s.srv.Shutdown(ctx)
		if s.listener != nil {
			if closeErr := s.listener.Close(); closeErr != nil && !errors.Is(closeErr, net.ErrClosed) {
				err = closeErr
			}
		}
	})
	return err
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
