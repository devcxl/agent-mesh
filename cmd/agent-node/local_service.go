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
)

// StatusSnapshot is the local service status payload. It never contains secrets.
type StatusSnapshot struct {
	SessionID    string    `json:"session_id"`
	WorktreeID   string    `json:"worktree_id"`
	WorkspaceID  string    `json:"workspace_id"`
	LeaseOwnerID string    `json:"lease_owner_id"`
	FencingToken int64     `json:"fencing_token"`
	State        string    `json:"state"`
	StartedAt    time.Time `json:"started_at"`
	LastError    string    `json:"last_error,omitempty"`
	Protocol     string    `json:"protocol_version"`
}

type statusStore struct {
	mu sync.Mutex
	s  StatusSnapshot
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

func (s *statusStore) Snapshot() StatusSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.s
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
	store    *statusStore
	srv      *http.Server
	once     sync.Once
}

func newLocalService(listener net.Listener, token string, store *statusStore) *localService {
	s := &localService{listener: listener, token: token, store: store}
	mux := http.NewServeMux()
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
		writeJSON(w, http.StatusOK, store.Snapshot())
	})
	s.srv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	return s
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
		if closeErr := s.listener.Close(); closeErr != nil && !errors.Is(closeErr, net.ErrClosed) {
			err = closeErr
		}
	})
	return err
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
