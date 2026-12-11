package auth_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
)

func TestDBPasskeyStoreChallengeLifecycle(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	ctx := context.Background()
	store := auth.NewDBPasskeyStore(appPool)

	userID := seedPasskeyUser(t, sysPool, "challenge-"+uuid.NewString()+"@example.invalid", "active")
	ch, _, err := auth.NewPasskeyChallenge(auth.ChallengeKindRegistration, "hub.example.com", &userID, time.Minute, time.Now())
	if err != nil {
		t.Fatalf("NewPasskeyChallenge: %v", err)
	}
	if err := store.Put(ctx, ch); err != nil {
		t.Fatalf("Put: %v", err)
	}
	got, err := store.Consume(ctx, ch.ID, auth.ChallengeKindRegistration)
	if err != nil {
		t.Fatalf("Consume: %v", err)
	}
	if got.ID != ch.ID || got.UserID == nil || *got.UserID != userID || string(got.Challenge) != string(ch.Challenge) {
		t.Fatalf("unexpected consumed challenge: %+v", got)
	}
	if _, err := store.Consume(ctx, ch.ID, auth.ChallengeKindRegistration); !errors.Is(err, auth.ErrPasskeyChallengeNotFound) {
		t.Fatalf("expected single-use replay to fail, got %v", err)
	}

	// Wrong kind must not consume the challenge.
	other, _, _ := auth.NewPasskeyChallenge(auth.ChallengeKindRegistration, "hub.example.com", &userID, time.Minute, time.Now())
	if err := store.Put(ctx, other); err != nil {
		t.Fatalf("Put wrong-kind fixture: %v", err)
	}
	if _, err := store.Consume(ctx, other.ID, auth.ChallengeKindAssertion); !errors.Is(err, auth.ErrPasskeyVerificationFailed) {
		t.Fatalf("expected kind mismatch, got %v", err)
	}
	if _, err := store.Consume(ctx, other.ID, auth.ChallengeKindRegistration); err != nil {
		t.Fatalf("kind mismatch must leave challenge unused: %v", err)
	}

	// Expired challenge is rejected and remains unredeemed.
	expired, _, _ := auth.NewPasskeyChallenge(auth.ChallengeKindAssertion, "hub.example.com", &userID, time.Millisecond, time.Now().Add(-time.Minute))
	if err := store.Put(ctx, expired); err != nil {
		t.Fatalf("Put expired fixture: %v", err)
	}
	if _, err := store.Consume(ctx, expired.ID, auth.ChallengeKindAssertion); !errors.Is(err, auth.ErrPasskeyChallengeExpired) {
		t.Fatalf("expected expired challenge, got %v", err)
	}

	// Unknown challenge is not found.
	if _, err := store.Consume(ctx, uuid.New(), auth.ChallengeKindAssertion); !errors.Is(err, auth.ErrPasskeyChallengeNotFound) {
		t.Fatalf("expected not found, got %v", err)
	}
}

func TestDBPasskeyStoreCredentialCRUDAndScoping(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	ctx := context.Background()
	store := auth.NewDBPasskeyStore(appPool)

	alice := seedPasskeyUser(t, sysPool, "alice-pk-"+uuid.NewString()+"@example.invalid", "active")
	bob := seedPasskeyUser(t, sysPool, "bob-pk-"+uuid.NewString()+"@example.invalid", "active")

	cred := auth.PasskeyCredential{
		ID:              uuid.New(),
		UserID:          alice,
		CredentialID:    []byte("credential-" + uuid.NewString()),
		PublicKeyCOSE:   []byte{0x01, 0x02, 0x03},
		AttestationType: "none",
		AAGUID:          make([]byte, 16),
		SignCount:       0,
		Transports:      []string{"internal", "hybrid"},
		BackupEligible:  true,
		BackupState:     false,
		Label:           "Laptop",
		CreatedAt:       time.Now().UTC().Truncate(time.Microsecond),
	}
	stored, err := store.Insert(ctx, cred)
	if err != nil {
		t.Fatalf("Insert: %v", err)
	}
	if stored.ID != cred.ID || stored.Label != "Laptop" || len(stored.Transports) != 2 {
		t.Fatalf("unexpected stored credential: %+v", stored)
	}

	// Duplicate credential IDs are rejected regardless of owner.
	dup := cred
	dup.ID = uuid.New()
	dup.UserID = bob
	if _, err := store.Insert(ctx, dup); !errors.Is(err, auth.ErrPasskeyCredentialExists) {
		t.Fatalf("expected duplicate credential rejection, got %v", err)
	}

	list, err := store.ListByUser(ctx, alice)
	if err != nil || len(list) != 1 || list[0].ID != cred.ID {
		t.Fatalf("ListByUser: %v %+v", err, list)
	}
	if list, err := store.ListByUser(ctx, bob); err != nil || len(list) != 0 {
		t.Fatalf("cross-user list leaked credentials: %v %+v", err, list)
	}

	if _, err := store.GetByCredentialID(ctx, alice, cred.CredentialID); err != nil {
		t.Fatalf("GetByCredentialID: %v", err)
	}

	// Bob cannot delete Alice's credential and Alice cannot advance a stale counter.
	if deleted, err := store.DeleteForUser(ctx, bob, cred.ID); err != nil || deleted {
		t.Fatalf("cross-user delete: deleted=%v err=%v", deleted, err)
	}
	if _, err := store.GetByCredentialID(ctx, bob, cred.CredentialID); !errors.Is(err, auth.ErrPasskeyCredentialNotFound) {
		t.Fatalf("cross-user credential lookup must not resolve: %v", err)
	}
	if err := store.RecordUse(ctx, alice, cred.ID, 9, 5, time.Now(), false); !errors.Is(err, auth.ErrPasskeySignCountRegression) {
		t.Fatalf("expected sign-count regression, got %v", err)
	}
	if err := store.RecordUse(ctx, alice, cred.ID, 0, 1, time.Now().UTC(), true); err != nil {
		t.Fatalf("RecordUse: %v", err)
	}
	updated, err := store.GetByCredentialID(ctx, alice, cred.CredentialID)
	if err != nil {
		t.Fatalf("Get after use: %v", err)
	}
	if updated.SignCount != 1 || updated.LastUsedAt == nil || !updated.BackupState {
		t.Fatalf("usage not persisted: %+v", updated)
	}

	if deleted, err := store.DeleteForUser(ctx, alice, cred.ID); err != nil || !deleted {
		t.Fatalf("delete own credential: deleted=%v err=%v", deleted, err)
	}
	if _, err := store.GetByCredentialID(ctx, alice, cred.CredentialID); !errors.Is(err, auth.ErrPasskeyCredentialNotFound) {
		t.Fatalf("expected credential gone, got %v", err)
	}
}

func seedPasskeyUser(t *testing.T, sysPool *pgxpool.Pool, email, status string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	ctx := context.Background()
	if _, err := sysPool.Exec(ctx, `
		INSERT INTO users (id, email, display_name, system_role, status, auth_provider)
		VALUES ($1, $2, $3, 'member', $4, 'local')`,
		id, email, "Passkey Fixture", status,
	); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = sysPool.Exec(cleanCtx, `DELETE FROM users WHERE id = $1`, id)
	})
	return id
}
