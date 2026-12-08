package vault

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/google/uuid"
)

const (
	// EnvVaultKEK is the primary 32-byte AES-256 KEK (hex or base64 encoded).
	EnvVaultKEK = "AGENT_MESH_VAULT_KEK"
	// EnvVaultKEKVersion optionally overrides the primary KEK version label (default "v1").
	EnvVaultKEKVersion = "AGENT_MESH_VAULT_KEK_VERSION"
	// EnvVaultKEKPrevious is an optional previous 32-byte AES-256 KEK used for decryption and rotation.
	EnvVaultKEKPrevious = "AGENT_MESH_VAULT_KEK_PREVIOUS"
	// EnvVaultKEKPreviousVersion optionally overrides the previous KEK version label.
	EnvVaultKEKPreviousVersion = "AGENT_MESH_VAULT_KEK_PREVIOUS_VERSION"

	// KEKSize is the required AES-256 key size in bytes.
	KEKSize = 32
	// GCMNonceSize is the standard 96-bit AES-GCM nonce size in bytes.
	GCMNonceSize = 12
	// CurrentAADVersion is the canonical AAD schema version stored in secrets.aad_version.
	CurrentAADVersion int16 = 1
	// DefaultKeyVersion is the default primary key version label.
	DefaultKeyVersion = "v1"
	maxKeyVersionLen  = 32
)

var (
	ErrMissingKEK          = errors.New("vault: primary KEK is required")
	ErrInvalidKEK          = errors.New("vault: invalid KEK encoding or length (must be 32 bytes)")
	ErrInvalidKeyVersion   = errors.New("vault: invalid key version")
	ErrDuplicateKeyVersion = errors.New("vault: duplicate key version")
	ErrUnknownKeyVersion   = errors.New("vault: unknown key version")
	ErrUnsupportedAAD      = errors.New("vault: unsupported AAD version")
	ErrInvalidAADContext   = errors.New("vault: invalid AAD binding context")
	ErrInvalidCiphertext   = errors.New("vault: invalid ciphertext or nonce")
	ErrDecryptionFailed    = errors.New("vault: AES-256-GCM authentication failed")
)

// KeyMaterial pairs a key_version identifier with a raw 32-byte AES-256 KEK.
type KeyMaterial struct {
	Version string
	Key     []byte
}

// String redacts key bytes so key material is never logged.
func (m KeyMaterial) String() string {
	return fmt.Sprintf("KeyMaterial{Version:%q, Key:[REDACTED]}", m.Version)
}

// GoString redacts key bytes so key material is never logged via %#v.
func (m KeyMaterial) GoString() string {
	return m.String()
}

// EncryptedPayload holds the AES-256-GCM ciphertext and metadata to persist in secrets.
type EncryptedPayload struct {
	Ciphertext []byte
	Nonce      []byte
	KeyVersion string
	AADVersion int16
}

// Keyring manages the primary KEK and optional previous KEK(s) keyed by key_version.
type Keyring struct {
	mu             sync.RWMutex
	primaryVersion string
	ciphers        map[string]cipher.AEAD
	randReader     io.Reader
}

// String redacts all key material.
func (k *Keyring) String() string {
	if k == nil {
		return "vault.Keyring(nil)"
	}
	return fmt.Sprintf("vault.Keyring{primary:%q, versions:%v}", k.PrimaryVersion(), k.Versions())
}

// GoString redacts all key material.
func (k *Keyring) GoString() string {
	return k.String()
}

// NewKeyring builds a Keyring with a primary KEK and optional previous KEKs.
// Raw key slices are copied into AES ciphers and the temporary buffers are cleared.
func NewKeyring(primaryVersion string, primaryKey []byte, previous ...KeyMaterial) (*Keyring, error) {
	if err := validateKeyVersion(primaryVersion); err != nil {
		return nil, err
	}
	primaryAEAD, err := buildGCM(primaryKey)
	if err != nil {
		return nil, err
	}

	ciphers := make(map[string]cipher.AEAD, 1+len(previous))
	ciphers[primaryVersion] = primaryAEAD

	for _, prev := range previous {
		if err := validateKeyVersion(prev.Version); err != nil {
			return nil, err
		}
		if _, exists := ciphers[prev.Version]; exists {
			return nil, fmt.Errorf("%w: %q", ErrDuplicateKeyVersion, prev.Version)
		}
		prevAEAD, err := buildGCM(prev.Key)
		if err != nil {
			return nil, fmt.Errorf("previous key %q: %w", prev.Version, err)
		}
		ciphers[prev.Version] = prevAEAD
	}

	return &Keyring{
		primaryVersion: primaryVersion,
		ciphers:        ciphers,
		randReader:     rand.Reader,
	}, nil
}

// LoadKeyringFromEnv loads the primary KEK from AGENT_MESH_VAULT_KEK and optional
// previous KEK from AGENT_MESH_VAULT_KEK_PREVIOUS.
func LoadKeyringFromEnv() (*Keyring, error) {
	rawPrimary := strings.TrimSpace(os.Getenv(EnvVaultKEK))
	if rawPrimary == "" {
		return nil, fmt.Errorf("%w: %s is unset", ErrMissingKEK, EnvVaultKEK)
	}
	primaryKey, err := DecodeKEK(rawPrimary)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", EnvVaultKEK, err)
	}
	defer clear(primaryKey)

	primaryVersion := strings.TrimSpace(os.Getenv(EnvVaultKEKVersion))
	if primaryVersion == "" {
		primaryVersion = DefaultKeyVersion
	}

	var prevEntries []KeyMaterial
	if rawPrev := strings.TrimSpace(os.Getenv(EnvVaultKEKPrevious)); rawPrev != "" {
		prevKey, err := DecodeKEK(rawPrev)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", EnvVaultKEKPrevious, err)
		}
		defer clear(prevKey)

		prevVersion := strings.TrimSpace(os.Getenv(EnvVaultKEKPreviousVersion))
		if prevVersion == "" {
			prevVersion = inferPreviousVersion(primaryVersion)
		}
		prevEntries = append(prevEntries, KeyMaterial{
			Version: prevVersion,
			Key:     prevKey,
		})
	}

	return NewKeyring(primaryVersion, primaryKey, prevEntries...)
}

func inferPreviousVersion(primaryVersion string) string {
	if strings.HasPrefix(primaryVersion, "v") {
		if n, err := strconv.Atoi(strings.TrimPrefix(primaryVersion, "v")); err == nil && n > 1 {
			return fmt.Sprintf("v%d", n-1)
		}
	}
	if primaryVersion == "v0" {
		return "prev"
	}
	return "v0"
}

// DecodeKEK decodes a 32-byte key from hex or base64 (standard, URL, raw, padded).
func DecodeKEK(raw string) ([]byte, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, ErrInvalidKEK
	}

	if len(s) == KEKSize*2 {
		if b, err := hex.DecodeString(s); err == nil && len(b) == KEKSize {
			return b, nil
		}
	}

	encodings := []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	}
	for _, enc := range encodings {
		b, err := enc.DecodeString(s)
		if err == nil {
			if len(b) == KEKSize {
				return b, nil
			}
			clear(b)
		}
	}

	return nil, ErrInvalidKEK
}

func validateKeyVersion(version string) error {
	if version == "" || len(version) > maxKeyVersionLen || strings.TrimSpace(version) != version {
		return fmt.Errorf("%w: %q", ErrInvalidKeyVersion, version)
	}
	return nil
}

func buildGCM(key []byte) (cipher.AEAD, error) {
	if len(key) != KEKSize {
		return nil, fmt.Errorf("%w: got %d bytes", ErrInvalidKEK, len(key))
	}
	keyCopy := make([]byte, KEKSize)
	copy(keyCopy, key)
	defer clear(keyCopy)

	block, err := aes.NewCipher(keyCopy)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if gcm.NonceSize() != GCMNonceSize {
		return nil, fmt.Errorf("vault: unexpected GCM nonce size %d", gcm.NonceSize())
	}
	return gcm, nil
}

// PrimaryVersion returns the active key_version used for new encryptions.
func (k *Keyring) PrimaryVersion() string {
	k.mu.RLock()
	defer k.mu.RUnlock()
	return k.primaryVersion
}

// HasVersion reports whether version is registered in the keyring.
func (k *Keyring) HasVersion(version string) bool {
	k.mu.RLock()
	defer k.mu.RUnlock()
	_, ok := k.ciphers[version]
	return ok
}

// Versions returns all registered key versions sorted lexicographically.
func (k *Keyring) Versions() []string {
	k.mu.RLock()
	defer k.mu.RUnlock()
	out := make([]string, 0, len(k.ciphers))
	for v := range k.ciphers {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// PreviousVersions returns all non-primary key versions sorted lexicographically.
func (k *Keyring) PreviousVersions() []string {
	k.mu.RLock()
	defer k.mu.RUnlock()
	out := make([]string, 0, len(k.ciphers))
	for v := range k.ciphers {
		if v != k.primaryVersion {
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out
}

// BuildAAD constructs the canonical AAD binding a ciphertext to its row identity and metadata.
// For aad_version = 1: "v1|<id>|<workspaceID or global>|<name>|<secret_type>".
func BuildAAD(aadVersion int16, id uuid.UUID, workspaceID *uuid.UUID, name, secretType string) ([]byte, error) {
	if aadVersion != CurrentAADVersion {
		return nil, fmt.Errorf("%w: %d", ErrUnsupportedAAD, aadVersion)
	}
	if id == uuid.Nil {
		return nil, fmt.Errorf("%w: secret id must not be nil", ErrInvalidAADContext)
	}
	if name == "" {
		return nil, fmt.Errorf("%w: secret name must not be empty", ErrInvalidAADContext)
	}
	if secretType == "" {
		return nil, fmt.Errorf("%w: secret_type must not be empty", ErrInvalidAADContext)
	}

	wsOrGlobal := "global"
	if workspaceID != nil {
		if *workspaceID == uuid.Nil {
			return nil, fmt.Errorf("%w: workspace_id must not be nil UUID", ErrInvalidAADContext)
		}
		wsOrGlobal = workspaceID.String()
	}

	return []byte(fmt.Sprintf("v1|%s|%s|%s|%s", id.String(), wsOrGlobal, name, secretType)), nil
}

// Encrypt encrypts plaintext under the primary KEK with canonical AAD v1 and a fresh 12-byte nonce.
func (k *Keyring) Encrypt(id uuid.UUID, workspaceID *uuid.UUID, name, secretType string, plaintext []byte) (EncryptedPayload, error) {
	return k.EncryptWithVersion(k.PrimaryVersion(), id, workspaceID, name, secretType, plaintext)
}

// EncryptWithVersion encrypts plaintext under a specific registered keyVersion.
func (k *Keyring) EncryptWithVersion(keyVersion string, id uuid.UUID, workspaceID *uuid.UUID, name, secretType string, plaintext []byte) (EncryptedPayload, error) {
	if k == nil {
		return EncryptedPayload{}, ErrMissingKEK
	}
	k.mu.RLock()
	gcm, ok := k.ciphers[keyVersion]
	reader := k.randReader
	k.mu.RUnlock()
	if !ok {
		return EncryptedPayload{}, fmt.Errorf("%w: %q", ErrUnknownKeyVersion, keyVersion)
	}
	if reader == nil {
		reader = rand.Reader
	}

	aad, err := BuildAAD(CurrentAADVersion, id, workspaceID, name, secretType)
	if err != nil {
		return EncryptedPayload{}, err
	}

	nonce := make([]byte, GCMNonceSize)
	if _, err := io.ReadFull(reader, nonce); err != nil {
		return EncryptedPayload{}, fmt.Errorf("vault: generate nonce: %w", err)
	}

	ciphertext := gcm.Seal(nil, nonce, plaintext, aad)
	return EncryptedPayload{
		Ciphertext: ciphertext,
		Nonce:      nonce,
		KeyVersion: keyVersion,
		AADVersion: CurrentAADVersion,
	}, nil
}

// Decrypt authenticates and decrypts ciphertext using the specified keyVersion and canonical AAD.
func (k *Keyring) Decrypt(keyVersion string, aadVersion int16, id uuid.UUID, workspaceID *uuid.UUID, name, secretType string, ciphertext, nonce []byte) ([]byte, error) {
	if k == nil {
		return nil, ErrMissingKEK
	}
	k.mu.RLock()
	gcm, ok := k.ciphers[keyVersion]
	k.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownKeyVersion, keyVersion)
	}
	if len(nonce) != GCMNonceSize || len(ciphertext) < gcm.Overhead() {
		return nil, ErrInvalidCiphertext
	}

	aad, err := BuildAAD(aadVersion, id, workspaceID, name, secretType)
	if err != nil {
		return nil, err
	}

	plaintext, err := gcm.Open(nil, nonce, ciphertext, aad)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrDecryptionFailed, err)
	}
	return plaintext, nil
}
