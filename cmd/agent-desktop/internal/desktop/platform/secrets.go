package platform

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/egoist/mygo"
)

// SecretStore stores small credentials (the Hub access and refresh tokens).
//
// MyGo v0.11.1 ships mygo.Secrets, backed by the macOS Keychain, the Windows
// Credential Manager and libsecret on Linux. When that store is unavailable
// (headless Linux without a Secret Service, a locked keyring that rejects the
// write, or a future MyGo without the API) the concrete implementation falls
// back to a JSON file with mode 0600 below the user's config directory. The
// fallback is documented in cmd/agent-desktop/README.md: it protects against
// other users on the machine, not against a compromised same-user process.
type SecretStore interface {
	Get(key string) ([]byte, error)
	Set(key string, value []byte) error
	Delete(key string) error
}

// ErrSecretNotFound is returned when a key has no stored value.
var ErrSecretNotFound = errors.New("desktop platform: secret not found")

// NewSecretStore returns a store that prefers the OS credential store and
// falls back to a 0600 file at fallbackPath.
func NewSecretStore(fallbackPath string) SecretStore {
	return &fallbackSecretStore{path: fallbackPath}
}

type fallbackSecretStore struct {
	path string
	mu   sync.Mutex
}

func (s *fallbackSecretStore) Get(key string) ([]byte, error) {
	if v, err := mygo.Secrets.Get(key); err == nil {
		return v, nil
	}
	// Any system-store error (unsupported, locked, or no entry) falls back to
	// the file store so that a headless Linux session still keeps its session.
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.readLocked()
	if err != nil {
		return nil, err
	}
	v, ok := m[key]
	if !ok {
		return nil, ErrSecretNotFound
	}
	return []byte(v), nil
}

func (s *fallbackSecretStore) Set(key string, value []byte) error {
	if err := mygo.Secrets.Set(key, value); err == nil {
		// The keychain write succeeded: drop any plaintext copy left behind by
		// an earlier headless run before the OS store became available.
		s.removeFallbackKey(key)
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.readLocked()
	if err != nil {
		if !errors.Is(err, ErrSecretNotFound) {
			return err
		}
		m = map[string]string{}
	}
	m[key] = string(value)
	return s.writeLocked(m)
}

func (s *fallbackSecretStore) Delete(key string) error {
	_ = mygo.Secrets.Delete(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.readLocked()
	if err != nil {
		if errors.Is(err, ErrSecretNotFound) {
			return nil
		}
		return err
	}
	if _, ok := m[key]; !ok {
		return nil
	}
	delete(m, key)
	if len(m) == 0 {
		return s.removeFileLocked()
	}
	return s.writeLocked(m)
}

// removeFallbackKey deletes one key from the plaintext fallback and removes
// the file when it is empty. Errors are best-effort: the keychain already has
// the authoritative value.
func (s *fallbackSecretStore) removeFallbackKey(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.readLocked()
	if err != nil {
		if errors.Is(err, ErrSecretNotFound) {
			return
		}
		return
	}
	if _, ok := m[key]; !ok {
		return
	}
	delete(m, key)
	if len(m) == 0 {
		_ = s.removeFileLocked()
		return
	}
	_ = s.writeLocked(m)
}

func (s *fallbackSecretStore) removeFileLocked() error {
	if s.path == "" {
		return nil
	}
	if err := os.Remove(s.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("desktop platform: remove secret file: %w", err)
	}
	return nil
}

func (s *fallbackSecretStore) readLocked() (map[string]string, error) {
	if s.path == "" {
		return nil, ErrSecretNotFound
	}
	data, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrSecretNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("desktop platform: read secret file: %w", err)
	}
	var m map[string]string
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("desktop platform: parse secret file: %w", err)
	}
	return m, nil
}

func (s *fallbackSecretStore) writeLocked(m map[string]string) error {
	if s.path == "" {
		return errors.New("desktop platform: no secret fallback path configured")
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return fmt.Errorf("desktop platform: create secret dir: %w", err)
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("desktop platform: encode secret file: %w", err)
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("desktop platform: write secret file: %w", err)
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return fmt.Errorf("desktop platform: chmod secret file: %w", err)
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return fmt.Errorf("desktop platform: replace secret file: %w", err)
	}
	return nil
}
