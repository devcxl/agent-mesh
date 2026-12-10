package hubclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Tokens are the credentials returned by LoginLocal/RefreshToken.
//
// DeviceID is the Hub device UUID assigned to this install (GetMe's
// current_device_id). It is empty for tokens issued by a Hub that predates the
// field or when GetMe failed after login; refresh then omits device_id.
type Tokens struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	ExpiresAt    time.Time `json:"expires_at"`
	UserID       string    `json:"user_id,omitempty"`
	UserName     string    `json:"user_name,omitempty"`
	DeviceID     string    `json:"device_id,omitempty"`
}

// Valid reports whether the access token is usable at now with the given skew.
func (t Tokens) Valid(now time.Time, skew time.Duration) bool {
	if t.AccessToken == "" {
		return false
	}
	if t.ExpiresAt.IsZero() {
		return true
	}
	return now.Add(skew).Before(t.ExpiresAt)
}

// TokenStore persists the current tokens. Implementations must be safe for
// concurrent use.
type TokenStore interface {
	Load(ctx context.Context) (Tokens, error)
	Save(ctx context.Context, tokens Tokens) error
	Clear(ctx context.Context) error
}

// ErrNoTokens is returned by a store when nothing was saved yet.
var ErrNoTokens = errors.New("hubclient: no stored tokens")

// MemoryTokenStore is a non-persistent store for tests and for users who run
// the desktop app without a credential store.
type MemoryTokenStore struct {
	mu     sync.Mutex
	tokens Tokens
	set    bool
}

// Load implements TokenStore.
func (m *MemoryTokenStore) Load(context.Context) (Tokens, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.set {
		return Tokens{}, ErrNoTokens
	}
	return m.tokens, nil
}

// Save implements TokenStore.
func (m *MemoryTokenStore) Save(_ context.Context, tokens Tokens) error {
	m.mu.Lock()
	m.tokens, m.set = tokens, true
	m.mu.Unlock()
	return nil
}

// Clear implements TokenStore.
func (m *MemoryTokenStore) Clear(context.Context) error {
	m.mu.Lock()
	m.tokens, m.set = Tokens{}, false
	m.mu.Unlock()
	return nil
}

// Secret is the minimal secret backend a JSONTokenStore needs. platform's
// SecretStore satisfies it without hubclient importing MyGo.
type Secret interface {
	Get(key string) ([]byte, error)
	Set(key string, value []byte) error
	Delete(key string) error
}

// JSONTokenStore stores the tokens as JSON in a secret backend under key.
// The platform secret store keeps them in the OS keychain, or in its
// documented 0600 fallback file.
type JSONTokenStore struct {
	Secret Secret
	Key    string
}

const defaultTokenKey = "hub-tokens"

// NewJSONTokenStore builds a token store around sec.
func NewJSONTokenStore(sec Secret) *JSONTokenStore {
	return &JSONTokenStore{Secret: sec, Key: defaultTokenKey}
}

// Load implements TokenStore.
func (s *JSONTokenStore) Load(context.Context) (Tokens, error) {
	if s == nil || s.Secret == nil {
		return Tokens{}, ErrNoTokens
	}
	raw, err := s.Secret.Get(s.Key)
	if err != nil {
		return Tokens{}, ErrNoTokens
	}
	var t Tokens
	if err := json.Unmarshal(raw, &t); err != nil {
		return Tokens{}, fmt.Errorf("hubclient: decode stored tokens: %w", err)
	}
	if t.AccessToken == "" && t.RefreshToken == "" {
		return Tokens{}, ErrNoTokens
	}
	return t, nil
}

// Save implements TokenStore.
func (s *JSONTokenStore) Save(_ context.Context, tokens Tokens) error {
	if s == nil || s.Secret == nil {
		return errors.New("hubclient: no secret backend for tokens")
	}
	raw, err := json.Marshal(tokens)
	if err != nil {
		return fmt.Errorf("hubclient: encode tokens: %w", err)
	}
	if err := s.Secret.Set(s.Key, raw); err != nil {
		return fmt.Errorf("hubclient: store tokens: %w", err)
	}
	return nil
}

// Clear implements TokenStore.
func (s *JSONTokenStore) Clear(context.Context) error {
	if s == nil || s.Secret == nil {
		return nil
	}
	return s.Secret.Delete(s.Key)
}
