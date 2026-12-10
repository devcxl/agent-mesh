// Package auth implements authentication. The passkey types below are a
// planned WebAuthn extension: no RPC currently wires them, and the proto
// contract intentionally does not expose passkey login yet. They are retained
// as a bounded, tested contract so the future implementation cannot introduce
// an unbounded challenge cache or replayable ceremonies.
package auth

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
)

var (
	// ErrPasskeyChallengeNotFound is returned when a WebAuthn challenge is missing or already consumed.
	ErrPasskeyChallengeNotFound = errors.New("auth: passkey challenge not found or already used")
	// ErrPasskeyChallengeExpired is returned when a WebAuthn challenge has exceeded its TTL.
	ErrPasskeyChallengeExpired = errors.New("auth: passkey challenge expired")
	// ErrPasskeyVerificationFailed is returned when registration or assertion verification fails.
	ErrPasskeyVerificationFailed = errors.New("auth: passkey verification failed")
)

// ChallengeKind distinguishes WebAuthn registration ceremonies from authentication ceremonies.
type ChallengeKind string

const (
	ChallengeKindRegistration ChallengeKind = "registration"
	ChallengeKindAssertion    ChallengeKind = "assertion"

	DefaultPasskeyChallengeTTL = 5 * time.Minute
	// MaxPasskeyChallenges bounds the in-memory challenge map. Expired entries
	// are pruned on every Put; live entries are evicted oldest-first if a burst
	// exceeds the cap, so a hostile client cannot grow memory without bound.
	MaxPasskeyChallenges = 10000
)

// PasskeyRelyingParty defines WebAuthn Relying Party configuration.
type PasskeyRelyingParty struct {
	ID            string
	DisplayName   string
	AllowedOrigin string
}

// PasskeyUser represents the WebAuthn user handle bound to a credential.
type PasskeyUser struct {
	ID          uuid.UUID
	Email       string
	DisplayName string
}

// PasskeyCredential captures the persisted WebAuthn credential metadata and public key.
type PasskeyCredential struct {
	ID              uuid.UUID
	UserID          uuid.UUID
	CredentialID    []byte
	PublicKeyCOSE   []byte
	AttestationType string
	SignCount       uint32
	AAGUID          []byte
	Transports      []string
	BackupEligible  bool
	BackupState     bool
	Label           string
	CreatedAt       time.Time
	LastUsedAt      *time.Time
}

// PasskeyChallenge represents an issued single-use WebAuthn challenge.
type PasskeyChallenge struct {
	ID        uuid.UUID
	Kind      ChallengeKind
	UserID    *uuid.UUID
	Challenge []byte
	RPID      string
	ExpiresAt time.Time
	CreatedAt time.Time
}

// RegistrationOptions is returned to a client initiating passkey registration.
type RegistrationOptions struct {
	ChallengeID        uuid.UUID
	Challenge          string
	RP                 PasskeyRelyingParty
	User               PasskeyUser
	ExcludeCredentials [][]byte
	Timeout            time.Duration
}

// RegistrationAttestation carries the client's WebAuthn attestation response.
type RegistrationAttestation struct {
	ChallengeID       uuid.UUID
	CredentialID      []byte
	ClientDataJSON    []byte
	AttestationObject []byte
	Transports        []string
	Label             string
}

// AssertionOptions is returned to a client initiating passkey login.
type AssertionOptions struct {
	ChallengeID      uuid.UUID
	Challenge        string
	RPID             string
	AllowCredentials [][]byte
	UserVerification string
	Timeout          time.Duration
}

// AssertionResponse carries the client's WebAuthn assertion response.
type AssertionResponse struct {
	ChallengeID       uuid.UUID
	CredentialID      []byte
	UserHandle        []byte
	ClientDataJSON    []byte
	AuthenticatorData []byte
	Signature         []byte
}

// PasskeyChallengeStore manages single-use WebAuthn challenges with TTL expiry.
type PasskeyChallengeStore interface {
	Put(ctx context.Context, ch PasskeyChallenge) error
	Consume(ctx context.Context, challengeID uuid.UUID, kind ChallengeKind) (PasskeyChallenge, error)
}

// PasskeyVerifier abstracts cryptographic WebAuthn attestation and assertion verification.
type PasskeyVerifier interface {
	BeginRegistration(ctx context.Context, rp PasskeyRelyingParty, user PasskeyUser, existing []PasskeyCredential) (RegistrationOptions, PasskeyChallenge, error)
	FinishRegistration(ctx context.Context, rp PasskeyRelyingParty, user PasskeyUser, expected PasskeyChallenge, att RegistrationAttestation) (*PasskeyCredential, error)
	BeginAssertion(ctx context.Context, rp PasskeyRelyingParty, userID *uuid.UUID, allowed []PasskeyCredential) (AssertionOptions, PasskeyChallenge, error)
	FinishAssertion(ctx context.Context, rp PasskeyRelyingParty, expected PasskeyChallenge, cred PasskeyCredential, resp AssertionResponse) (newSignCount uint32, err error)
}

// InMemoryPasskeyChallengeStore is a concurrency-safe single-use challenge store with lazy pruning.
type InMemoryPasskeyChallengeStore struct {
	mu         sync.Mutex
	challenges map[uuid.UUID]PasskeyChallenge
	now        func() time.Time
}

// NewInMemoryPasskeyChallengeStore constructs an InMemoryPasskeyChallengeStore.
func NewInMemoryPasskeyChallengeStore(now func() time.Time) *InMemoryPasskeyChallengeStore {
	if now == nil {
		now = time.Now
	}
	return &InMemoryPasskeyChallengeStore{
		challenges: make(map[uuid.UUID]PasskeyChallenge),
		now:        now,
	}
}

// Put stores a challenge after pruning expired entries.
func (s *InMemoryPasskeyChallengeStore) Put(_ context.Context, ch PasskeyChallenge) error {
	if ch.ID == uuid.Nil || len(ch.Challenge) == 0 {
		return fmt.Errorf("%w: challenge ID and bytes are required", ErrPasskeyVerificationFailed)
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	for id, existing := range s.challenges {
		if !existing.ExpiresAt.After(now) {
			delete(s.challenges, id)
		}
	}
	if len(s.challenges) >= MaxPasskeyChallenges {
		// Deterministic oldest-first eviction keeps the cache bounded even when
		// every live challenge is still within its TTL.
		var oldestID uuid.UUID
		var oldest time.Time
		for id, existing := range s.challenges {
			if oldestID == uuid.Nil || existing.CreatedAt.Before(oldest) {
				oldestID, oldest = id, existing.CreatedAt
			}
		}
		if oldestID != uuid.Nil {
			delete(s.challenges, oldestID)
		}
	}
	s.challenges[ch.ID] = ch
	return nil
}

// Consume atomically removes and validates a single-use challenge.
func (s *InMemoryPasskeyChallengeStore) Consume(_ context.Context, challengeID uuid.UUID, kind ChallengeKind) (PasskeyChallenge, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	ch, ok := s.challenges[challengeID]
	if !ok {
		return PasskeyChallenge{}, ErrPasskeyChallengeNotFound
	}
	delete(s.challenges, challengeID)

	if ch.Kind != kind {
		return PasskeyChallenge{}, fmt.Errorf("%w: challenge kind mismatch", ErrPasskeyVerificationFailed)
	}
	if !ch.ExpiresAt.After(s.now()) {
		return PasskeyChallenge{}, ErrPasskeyChallengeExpired
	}
	return ch, nil
}

// NewPasskeyChallenge generates a cryptographically random 32-byte WebAuthn challenge.
func NewPasskeyChallenge(kind ChallengeKind, rpID string, userID *uuid.UUID, ttl time.Duration, now time.Time) (PasskeyChallenge, string, error) {
	if ttl <= 0 {
		ttl = DefaultPasskeyChallengeTTL
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return PasskeyChallenge{}, "", fmt.Errorf("auth: generate passkey challenge: %w", err)
	}
	ch := PasskeyChallenge{
		ID:        uuid.New(),
		Kind:      kind,
		UserID:    userID,
		Challenge: raw,
		RPID:      rpID,
		ExpiresAt: now.Add(ttl),
		CreatedAt: now,
	}
	return ch, base64.RawURLEncoding.EncodeToString(raw), nil
}
