package auth_test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
)

type mockPasskeyVerifier struct {
	beginRegistration  func(context.Context, auth.PasskeyRelyingParty, auth.PasskeyUser, []auth.PasskeyCredential) (auth.RegistrationOptions, auth.PasskeyChallenge, error)
	finishRegistration func(context.Context, auth.PasskeyRelyingParty, auth.PasskeyUser, auth.PasskeyChallenge, auth.RegistrationAttestation) (*auth.PasskeyCredential, error)
	beginAssertion     func(context.Context, auth.PasskeyRelyingParty, *uuid.UUID, []auth.PasskeyCredential) (auth.AssertionOptions, auth.PasskeyChallenge, error)
	finishAssertion    func(context.Context, auth.PasskeyRelyingParty, auth.PasskeyChallenge, auth.PasskeyCredential, auth.AssertionResponse) (uint32, error)
}

func (m *mockPasskeyVerifier) BeginRegistration(ctx context.Context, rp auth.PasskeyRelyingParty, user auth.PasskeyUser, existing []auth.PasskeyCredential) (auth.RegistrationOptions, auth.PasskeyChallenge, error) {
	if m.beginRegistration == nil {
		return auth.RegistrationOptions{}, auth.PasskeyChallenge{}, errors.New("unexpected BeginRegistration")
	}
	return m.beginRegistration(ctx, rp, user, existing)
}

func (m *mockPasskeyVerifier) FinishRegistration(ctx context.Context, rp auth.PasskeyRelyingParty, user auth.PasskeyUser, ch auth.PasskeyChallenge, att auth.RegistrationAttestation) (*auth.PasskeyCredential, error) {
	if m.finishRegistration == nil {
		return nil, errors.New("unexpected FinishRegistration")
	}
	return m.finishRegistration(ctx, rp, user, ch, att)
}

func (m *mockPasskeyVerifier) BeginAssertion(ctx context.Context, rp auth.PasskeyRelyingParty, userID *uuid.UUID, allowed []auth.PasskeyCredential) (auth.AssertionOptions, auth.PasskeyChallenge, error) {
	if m.beginAssertion == nil {
		return auth.AssertionOptions{}, auth.PasskeyChallenge{}, errors.New("unexpected BeginAssertion")
	}
	return m.beginAssertion(ctx, rp, userID, allowed)
}

func (m *mockPasskeyVerifier) FinishAssertion(ctx context.Context, rp auth.PasskeyRelyingParty, ch auth.PasskeyChallenge, cred auth.PasskeyCredential, resp auth.AssertionResponse) (uint32, error) {
	if m.finishAssertion == nil {
		return 0, errors.New("unexpected FinishAssertion")
	}
	return m.finishAssertion(ctx, rp, ch, cred, resp)
}

type fakePasskeyStore struct {
	*auth.InMemoryPasskeyChallengeStore
	mu    sync.Mutex
	creds map[uuid.UUID]auth.PasskeyCredential
	now   func() time.Time
}

func newFakePasskeyStore(now func() time.Time) *fakePasskeyStore {
	return &fakePasskeyStore{
		InMemoryPasskeyChallengeStore: auth.NewInMemoryPasskeyChallengeStore(now),
		creds:                         make(map[uuid.UUID]auth.PasskeyCredential),
		now:                           now,
	}
}

func (s *fakePasskeyStore) ListByUser(_ context.Context, userID uuid.UUID) ([]auth.PasskeyCredential, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []auth.PasskeyCredential
	for _, cred := range s.creds {
		if cred.UserID == userID {
			out = append(out, cred)
		}
	}
	return out, nil
}

func (s *fakePasskeyStore) Insert(_ context.Context, cred auth.PasskeyCredential) (auth.PasskeyCredential, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, existing := range s.creds {
		if string(existing.CredentialID) == string(cred.CredentialID) {
			return auth.PasskeyCredential{}, auth.ErrPasskeyCredentialExists
		}
	}
	if cred.ID == uuid.Nil {
		cred.ID = uuid.New()
	}
	s.creds[cred.ID] = cred
	return cred, nil
}

func (s *fakePasskeyStore) GetByCredentialID(_ context.Context, userID uuid.UUID, credentialID []byte) (auth.PasskeyCredential, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, cred := range s.creds {
		if cred.UserID == userID && string(cred.CredentialID) == string(credentialID) {
			return cred, nil
		}
	}
	return auth.PasskeyCredential{}, auth.ErrPasskeyCredentialNotFound
}

func (s *fakePasskeyStore) DeleteForUser(_ context.Context, userID, id uuid.UUID) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cred, ok := s.creds[id]
	if !ok || cred.UserID != userID {
		return false, nil
	}
	delete(s.creds, id)
	return true, nil
}

func (s *fakePasskeyStore) RecordUse(_ context.Context, userID, id uuid.UUID, expected, newCount uint32, usedAt time.Time, backupState bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cred, ok := s.creds[id]
	if !ok || cred.UserID != userID {
		return auth.ErrPasskeyCredentialNotFound
	}
	if cred.SignCount != expected {
		return auth.ErrPasskeySignCountRegression
	}
	cred.SignCount = newCount
	cred.LastUsedAt = &usedAt
	cred.BackupState = backupState
	s.creds[id] = cred
	return nil
}

func passkeyRP() auth.PasskeyRelyingParty {
	return auth.PasskeyRelyingParty{ID: "hub.example.com", DisplayName: "Agent Mesh", AllowedOrigin: "https://hub.example.com"}
}

func passkeyPrincipal(userID uuid.UUID) auth.Principal {
	return auth.Principal{UserID: &userID, IsUser: true}
}

func assertionCredentialJSON(t *testing.T, credentialID []byte) string {
	t.Helper()
	encoded := base64.RawURLEncoding.EncodeToString(credentialID)
	return fmt.Sprintf(`{"id":%q,"rawId":%q,"type":"public-key","response":{}}`, encoded, encoded)
}

func TestPasskeyServiceUnconfiguredAndUnauthenticated(t *testing.T) {
	cfg, err := pgxpool.ParseConfig("postgres://user:pass@127.0.0.1:1/db?sslmode=disable")
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	cfg.MinConns = 0
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("NewWithConfig: %v", err)
	}
	defer pool.Close()

	jwtMgr, err := auth.NewJWTManager([]byte("passkey-unit-test-signing-key-32b"))
	if err != nil {
		t.Fatalf("NewJWTManager: %v", err)
	}
	svc, err := auth.NewService(pool, jwtMgr)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	ctx := context.Background()
	userID := uuid.New()
	pctx := auth.ContextWithPrincipal(ctx, passkeyPrincipal(userID))

	if _, err := svc.BeginPasskeyRegistration(pctx, connect.NewRequest(&authv1.BeginPasskeyRegistrationRequest{})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("unconfigured begin registration: got %v, want FailedPrecondition", err)
	}
	if _, err := svc.BeginPasskeyLogin(ctx, connect.NewRequest(&authv1.BeginPasskeyLoginRequest{Email: "user@example.invalid"})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("unconfigured begin login: got %v, want FailedPrecondition", err)
	}
	if _, err := svc.ListPasskeys(pctx, connect.NewRequest(&authv1.ListPasskeysRequest{})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("unconfigured list: got %v, want FailedPrecondition", err)
	}

	// Authentication is checked before feature configuration.
	if _, err := svc.BeginPasskeyRegistration(ctx, connect.NewRequest(&authv1.BeginPasskeyRegistrationRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("unauthenticated begin registration: got %v, want Unauthenticated", err)
	}
}

func TestPasskeyServiceValidatesChallengesAndOwnership(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	ctx := context.Background()
	alice := seedPasskeyUser(t, sysPool, "pk-alice-"+uuid.NewString()+"@example.invalid", "active")
	bob := seedPasskeyUser(t, sysPool, "pk-bob-"+uuid.NewString()+"@example.invalid", "active")
	now := time.Now()
	store := newFakePasskeyStore(func() time.Time { return now })
	verifier := &mockPasskeyVerifier{
		beginRegistration: func(_ context.Context, _ auth.PasskeyRelyingParty, user auth.PasskeyUser, _ []auth.PasskeyCredential) (auth.RegistrationOptions, auth.PasskeyChallenge, error) {
			ch, _, err := auth.NewPasskeyChallenge(auth.ChallengeKindRegistration, "hub.example.com", &user.ID, 5*time.Minute, now)
			return auth.RegistrationOptions{ChallengeID: ch.ID, OptionsJSON: []byte(`{"publicKey":{}}`)}, ch, err
		},
		beginAssertion: func(_ context.Context, _ auth.PasskeyRelyingParty, userID *uuid.UUID, _ []auth.PasskeyCredential) (auth.AssertionOptions, auth.PasskeyChallenge, error) {
			ch, _, err := auth.NewPasskeyChallenge(auth.ChallengeKindAssertion, "hub.example.com", userID, 5*time.Minute, now)
			return auth.AssertionOptions{ChallengeID: ch.ID, OptionsJSON: []byte(`{"publicKey":{}}`)}, ch, err
		},
	}
	jwtMgr, _ := auth.NewJWTManager([]byte("passkey-integration-signing-key-32b"))
	svc, err := auth.NewService(appPool, jwtMgr, auth.WithPasskey(verifier, store, passkeyRP()))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	actx := auth.ContextWithPrincipal(ctx, passkeyPrincipal(alice))

	// Unknown challenge.
	if _, err := svc.FinishPasskeyRegistration(actx, connect.NewRequest(&authv1.FinishPasskeyRegistrationRequest{
		ChallengeId:    uuid.NewString(),
		CredentialJson: `{"rawId":"YWJj"}`,
	})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("unknown challenge: got %v, want Unauthenticated", err)
	}
	// Malformed challenge ID.
	if _, err := svc.FinishPasskeyRegistration(actx, connect.NewRequest(&authv1.FinishPasskeyRegistrationRequest{
		ChallengeId:    "not-a-uuid",
		CredentialJson: `{"rawId":"YWJj"}`,
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("bad challenge id: got %v, want InvalidArgument", err)
	}
	// Oversized label.
	if _, err := svc.BeginPasskeyRegistration(actx, connect.NewRequest(&authv1.BeginPasskeyRegistrationRequest{
		Label: strings.Repeat("x", 65),
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("long label: got %v, want InvalidArgument", err)
	}
	// Expired challenge.
	expiredID := uuid.New()
	if err := store.Put(ctx, auth.PasskeyChallenge{
		ID:        expiredID,
		Kind:      auth.ChallengeKindRegistration,
		UserID:    &alice,
		Challenge: []byte("expired-challenge-bytes"),
		RPID:      "hub.example.com",
		ExpiresAt: now.Add(-time.Minute),
		CreatedAt: now.Add(-2 * time.Minute),
	}); err != nil {
		t.Fatalf("Put expired: %v", err)
	}
	if _, err := svc.FinishPasskeyRegistration(actx, connect.NewRequest(&authv1.FinishPasskeyRegistrationRequest{
		ChallengeId:    expiredID.String(),
		CredentialJson: `{"rawId":"YWJj"}`,
	})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("expired challenge: got %v, want Unauthenticated", err)
	}

	// Another user's challenge cannot be redeemed.
	ch, _, _ := auth.NewPasskeyChallenge(auth.ChallengeKindRegistration, "hub.example.com", &bob, 5*time.Minute, now)
	_ = store.Put(ctx, ch)
	if _, err := svc.FinishPasskeyRegistration(actx, connect.NewRequest(&authv1.FinishPasskeyRegistrationRequest{
		ChallengeId:    ch.ID.String(),
		CredentialJson: `{"rawId":"YWJj"}`,
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("cross-user challenge: got %v, want PermissionDenied", err)
	}

	// Deleting another user's passkey is a NotFound, never a cross-account delete.
	cred, err := store.Insert(ctx, auth.PasskeyCredential{
		ID:           uuid.New(),
		UserID:       alice,
		CredentialID: []byte("alice-cred"),
		Label:        "Alice",
		CreatedAt:    now,
	})
	if err != nil {
		t.Fatalf("seed credential: %v", err)
	}
	bctx := auth.ContextWithPrincipal(ctx, passkeyPrincipal(bob))
	if _, err := svc.DeletePasskey(bctx, connect.NewRequest(&authv1.DeletePasskeyRequest{PasskeyId: cred.ID.String()})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("cross-user delete: got %v, want NotFound", err)
	}
	list, err := svc.ListPasskeys(actx, connect.NewRequest(&authv1.ListPasskeysRequest{}))
	if err != nil || len(list.Msg.GetCredentials()) != 1 {
		t.Fatalf("ListPasskeys: %v %+v", err, list)
	}
	list, err = svc.ListPasskeys(bctx, connect.NewRequest(&authv1.ListPasskeysRequest{}))
	if err != nil || len(list.Msg.GetCredentials()) != 0 {
		t.Fatalf("cross-user ListPasskeys leaked: %v %+v", err, list)
	}
}

func TestPasskeyServiceRegistrationAndLoginSuccess(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	ctx := context.Background()
	email := "pk-login-" + uuid.NewString() + "@example.invalid"
	userID := seedPasskeyUser(t, sysPool, email, "active")
	credentialID := []byte("cred-" + uuid.NewString())
	fingerprint := "pk-device-" + uuid.NewString()
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = sysPool.Exec(cleanCtx, `DELETE FROM devices WHERE device_fingerprint = $1`, fingerprint)
	})

	now := time.Now()
	store := newFakePasskeyStore(func() time.Time { return now })
	verifier := &mockPasskeyVerifier{
		beginRegistration: func(_ context.Context, _ auth.PasskeyRelyingParty, user auth.PasskeyUser, _ []auth.PasskeyCredential) (auth.RegistrationOptions, auth.PasskeyChallenge, error) {
			ch, _, err := auth.NewPasskeyChallenge(auth.ChallengeKindRegistration, "hub.example.com", &user.ID, 5*time.Minute, now)
			return auth.RegistrationOptions{ChallengeID: ch.ID, OptionsJSON: []byte(`{"rp":{"id":"hub.example.com"}}`)}, ch, err
		},
		finishRegistration: func(_ context.Context, _ auth.PasskeyRelyingParty, user auth.PasskeyUser, _ auth.PasskeyChallenge, att auth.RegistrationAttestation) (*auth.PasskeyCredential, error) {
			return &auth.PasskeyCredential{
				ID:              uuid.New(),
				UserID:          user.ID,
				CredentialID:    credentialID,
				PublicKeyCOSE:   []byte{1, 2, 3},
				AttestationType: "none",
				AAGUID:          make([]byte, 16),
				Label:           att.Label,
				CreatedAt:       now,
			}, nil
		},
		beginAssertion: func(_ context.Context, _ auth.PasskeyRelyingParty, uid *uuid.UUID, allowed []auth.PasskeyCredential) (auth.AssertionOptions, auth.PasskeyChallenge, error) {
			if len(allowed) != 1 {
				return auth.AssertionOptions{}, auth.PasskeyChallenge{}, fmt.Errorf("expected one offered credential, got %d", len(allowed))
			}
			ch, _, err := auth.NewPasskeyChallenge(auth.ChallengeKindAssertion, "hub.example.com", uid, 5*time.Minute, now)
			return auth.AssertionOptions{ChallengeID: ch.ID, OptionsJSON: []byte(`{"publicKey":{}}`)}, ch, err
		},
		finishAssertion: func(_ context.Context, _ auth.PasskeyRelyingParty, _ auth.PasskeyChallenge, _ auth.PasskeyCredential, _ auth.AssertionResponse) (uint32, error) {
			return 1, nil
		},
	}
	jwtMgr, _ := auth.NewJWTManager([]byte("passkey-success-signing-key-32byte"))
	svc, err := auth.NewService(appPool, jwtMgr, auth.WithPasskey(verifier, store, passkeyRP()))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	actx := auth.ContextWithPrincipal(ctx, passkeyPrincipal(userID))

	begin, err := svc.BeginPasskeyRegistration(actx, connect.NewRequest(&authv1.BeginPasskeyRegistrationRequest{Label: "Laptop"}))
	if err != nil {
		t.Fatalf("BeginPasskeyRegistration: %v", err)
	}
	finish, err := svc.FinishPasskeyRegistration(actx, connect.NewRequest(&authv1.FinishPasskeyRegistrationRequest{
		ChallengeId:    begin.Msg.GetChallengeId(),
		CredentialJson: `{"rawId":"YWJj","type":"public-key"}`,
		Label:          "Laptop",
	}))
	if err != nil {
		t.Fatalf("FinishPasskeyRegistration: %v", err)
	}
	if finish.Msg.GetCredential().GetLabel() != "Laptop" || finish.Msg.GetCredential().GetCredentialId() == "" {
		t.Fatalf("unexpected credential metadata: %+v", finish.Msg.GetCredential())
	}

	// Replaying the same credential ID from a fresh challenge is a duplicate.
	begin2, _ := svc.BeginPasskeyRegistration(actx, connect.NewRequest(&authv1.BeginPasskeyRegistrationRequest{Label: "Duplicate"}))
	if _, err := svc.FinishPasskeyRegistration(actx, connect.NewRequest(&authv1.FinishPasskeyRegistrationRequest{
		ChallengeId:    begin2.Msg.GetChallengeId(),
		CredentialJson: `{"rawId":"YWJj","type":"public-key"}`,
	})); connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Fatalf("duplicate credential: got %v, want AlreadyExists", err)
	}

	loginBegin, err := svc.BeginPasskeyLogin(ctx, connect.NewRequest(&authv1.BeginPasskeyLoginRequest{Email: email}))
	if err != nil {
		t.Fatalf("BeginPasskeyLogin: %v", err)
	}
	loginFinish, err := svc.FinishPasskeyLogin(ctx, connect.NewRequest(&authv1.FinishPasskeyLoginRequest{
		ChallengeId:       loginBegin.Msg.GetChallengeId(),
		CredentialJson:    assertionCredentialJSON(t, credentialID),
		DeviceFingerprint: fingerprint,
	}))
	if err != nil {
		t.Fatalf("FinishPasskeyLogin: %v", err)
	}
	if loginFinish.Msg.GetAccessToken() == "" || loginFinish.Msg.GetRefreshToken() == "" {
		t.Fatal("expected access and refresh tokens")
	}
	claims, err := jwtMgr.VerifyAccessToken(loginFinish.Msg.GetAccessToken())
	if err != nil {
		t.Fatalf("VerifyAccessToken: %v", err)
	}
	if claims.UserID != userID || claims.DeviceID == nil {
		t.Fatalf("unexpected access claims: %+v", claims)
	}
	var ownerID uuid.UUID
	if err := sysPool.QueryRow(ctx, `SELECT owner_user_id FROM devices WHERE device_fingerprint = $1`, fingerprint).Scan(&ownerID); err != nil {
		t.Fatalf("device not bound: %v", err)
	}
	if ownerID != userID {
		t.Fatalf("device owned by %s, want %s", ownerID, userID)
	}

	// Challenge replay is rejected.
	if _, err := svc.FinishPasskeyLogin(ctx, connect.NewRequest(&authv1.FinishPasskeyLoginRequest{
		ChallengeId:       loginBegin.Msg.GetChallengeId(),
		CredentialJson:    assertionCredentialJSON(t, credentialID),
		DeviceFingerprint: fingerprint,
	})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("replayed login challenge: got %v, want Unauthenticated", err)
	}

	// Counter regression is surfaced as a permission error before tokens are issued.
	verifier.finishAssertion = func(_ context.Context, _ auth.PasskeyRelyingParty, _ auth.PasskeyChallenge, _ auth.PasskeyCredential, _ auth.AssertionResponse) (uint32, error) {
		return 0, auth.ErrPasskeySignCountRegression
	}
	regBegin, _ := svc.BeginPasskeyLogin(ctx, connect.NewRequest(&authv1.BeginPasskeyLoginRequest{Email: email}))
	if _, err := svc.FinishPasskeyLogin(ctx, connect.NewRequest(&authv1.FinishPasskeyLoginRequest{
		ChallengeId:       regBegin.Msg.GetChallengeId(),
		CredentialJson:    assertionCredentialJSON(t, credentialID),
		DeviceFingerprint: fingerprint,
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("sign-count regression: got %v, want PermissionDenied", err)
	}

	// Cross-account device fingerprint binding is rejected.
	otherFingerprint := "pk-other-" + uuid.NewString()
	otherUser := seedPasskeyUser(t, sysPool, "pk-other-"+uuid.NewString()+"@example.invalid", "active")
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = sysPool.Exec(cleanCtx, `DELETE FROM devices WHERE device_fingerprint = $1`, otherFingerprint)
	})
	if _, err := sysPool.Exec(ctx, `
		INSERT INTO devices (id, device_fingerprint, name, device_type, acl_role, owner_user_id, status)
		VALUES ($1, $2, 'other', 'web', 'readonly_client', $3, 'online')`,
		uuid.New(), otherFingerprint, otherUser); err != nil {
		t.Fatalf("seed foreign device: %v", err)
	}
	verifier.finishAssertion = func(_ context.Context, _ auth.PasskeyRelyingParty, _ auth.PasskeyChallenge, _ auth.PasskeyCredential, _ auth.AssertionResponse) (uint32, error) {
		return 1, nil
	}
	crossBegin, _ := svc.BeginPasskeyLogin(ctx, connect.NewRequest(&authv1.BeginPasskeyLoginRequest{Email: email}))
	if _, err := svc.FinishPasskeyLogin(ctx, connect.NewRequest(&authv1.FinishPasskeyLoginRequest{
		ChallengeId:       crossBegin.Msg.GetChallengeId(),
		CredentialJson:    assertionCredentialJSON(t, credentialID),
		DeviceFingerprint: otherFingerprint,
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("foreign device fingerprint: got %v, want PermissionDenied", err)
	}
}

func TestPasskeyServiceRejectsDisabledUser(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	ctx := context.Background()
	email := "pk-disabled-" + uuid.NewString() + "@example.invalid"
	userID := seedPasskeyUser(t, sysPool, email, "disabled")
	now := time.Now()
	store := newFakePasskeyStore(func() time.Time { return now })
	verifier := &mockPasskeyVerifier{
		beginAssertion: func(_ context.Context, _ auth.PasskeyRelyingParty, uid *uuid.UUID, _ []auth.PasskeyCredential) (auth.AssertionOptions, auth.PasskeyChallenge, error) {
			ch, _, err := auth.NewPasskeyChallenge(auth.ChallengeKindAssertion, "hub.example.com", uid, 5*time.Minute, now)
			return auth.AssertionOptions{}, ch, err
		},
	}
	jwtMgr, _ := auth.NewJWTManager([]byte("passkey-disabled-signing-key-32byte"))
	svc, err := auth.NewService(appPool, jwtMgr, auth.WithPasskey(verifier, store, passkeyRP()))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	if _, err := svc.BeginPasskeyLogin(ctx, connect.NewRequest(&authv1.BeginPasskeyLoginRequest{Email: email})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("disabled user begin login: got %v, want generic Unauthenticated", err)
	}
	actx := auth.ContextWithPrincipal(ctx, passkeyPrincipal(userID))
	if _, err := svc.BeginPasskeyRegistration(actx, connect.NewRequest(&authv1.BeginPasskeyRegistrationRequest{})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("disabled user begin registration: got %v, want PermissionDenied", err)
	}
}
