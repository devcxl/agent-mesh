package auth

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/devcxl/agent-mesh/internal/db"
)

// DBPasskeyStore persists single-use WebAuthn challenges and verified
// credentials in PostgreSQL. It implements both PasskeyChallengeStore and
// PasskeyCredentialStore and always runs in app.rls_mode = 'system' because the
// challenge lookup happens before a caller is authenticated (passkey login)
// or outside a workspace-scoped RPC (credential management). Every query still
// filters by user_id so a bug in the caller cannot cross accounts.
type DBPasskeyStore struct {
	pool *pgxpool.Pool
	now  func() time.Time
}

// NewDBPasskeyStore constructs a DBPasskeyStore.
func NewDBPasskeyStore(pool *pgxpool.Pool) *DBPasskeyStore {
	return &DBPasskeyStore{pool: pool, now: time.Now}
}

var (
	_ PasskeyChallengeStore  = (*DBPasskeyStore)(nil)
	_ PasskeyCredentialStore = (*DBPasskeyStore)(nil)
)

// Put stores a challenge and opportunistically deletes expired rows. The prune
// is bounded by the expiry index and keeps the table from accumulating abandoned
// ceremonies without a separate background job.
func (s *DBPasskeyStore) Put(ctx context.Context, ch PasskeyChallenge) error {
	if ch.ID == uuid.Nil || len(ch.Challenge) == 0 {
		return fmt.Errorf("%w: challenge ID and bytes are required", ErrPasskeyVerificationFailed)
	}
	now := s.now().UTC()
	return db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		q := db.New(tx)
		if err := q.PasskeyPruneExpiredChallenges(ctx, timestamptz(now)); err != nil {
			return err
		}
		return q.PasskeyInsertChallenge(ctx, db.PasskeyInsertChallengeParams{
			ID:        pgUUID(ch.ID),
			Kind:      string(ch.Kind),
			UserID:    pgUUIDPtr(ch.UserID),
			Challenge: ch.Challenge,
			RpID:      ch.RPID,
			ExpiresAt: timestamptz(ch.ExpiresAt),
			CreatedAt: timestamptz(ch.CreatedAt),
		})
	})
}

// Consume atomically redeems a challenge. The UPDATE ... WHERE consumed_at IS
// NULL is the single-use gate: only one caller can transition the row, so a
// replayed ceremony fails even under concurrent Finish calls.
func (s *DBPasskeyStore) Consume(ctx context.Context, challengeID uuid.UUID, kind ChallengeKind) (PasskeyChallenge, error) {
	var out PasskeyChallenge
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		q := db.New(tx)
		row, err := q.PasskeyConsumeChallenge(ctx, db.PasskeyConsumeChallengeParams{
			ID:   pgUUID(challengeID),
			Kind: string(kind),
		})
		if err == nil {
			out = PasskeyChallenge{
				ID:        uuidFromPG(row.ID),
				Kind:      ChallengeKind(row.Kind),
				UserID:    uuidPtrFromPG(row.UserID),
				Challenge: row.Challenge,
				RPID:      row.RpID,
				ExpiresAt: row.ExpiresAt.Time,
				CreatedAt: row.CreatedAt.Time,
			}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		// The UPDATE matched nothing. Inspect the row once to return a precise
		// cause; every branch is still a failed ceremony to the caller.
		state, stateErr := q.PasskeyGetChallengeState(ctx, pgUUID(challengeID))
		if errors.Is(stateErr, pgx.ErrNoRows) {
			return ErrPasskeyChallengeNotFound
		}
		if stateErr != nil {
			return stateErr
		}
		if state.Kind != string(kind) {
			return fmt.Errorf("%w: challenge kind mismatch", ErrPasskeyVerificationFailed)
		}
		if state.ConsumedAt.Valid {
			return ErrPasskeyChallengeNotFound
		}
		if !state.ExpiresAt.Valid || !state.ExpiresAt.Time.After(s.now()) {
			return ErrPasskeyChallengeExpired
		}
		return ErrPasskeyChallengeNotFound
	})
	if err != nil {
		return PasskeyChallenge{}, err
	}
	return out, nil
}

// ListByUser returns every credential owned by userID, newest first.
func (s *DBPasskeyStore) ListByUser(ctx context.Context, userID uuid.UUID) ([]PasskeyCredential, error) {
	var out []PasskeyCredential
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := db.New(tx).PasskeyListCredentialsByUser(ctx, pgUUID(userID))
		if err != nil {
			return err
		}
		out = make([]PasskeyCredential, 0, len(rows))
		for _, row := range rows {
			cred, err := passkeyCredentialFromDB(row)
			if err != nil {
				return err
			}
			out = append(out, cred)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Insert persists a verified credential. A globally unique credential_id means
// duplicate registration (including another user's authenticator) is rejected.
func (s *DBPasskeyStore) Insert(ctx context.Context, cred PasskeyCredential) (PasskeyCredential, error) {
	signCount := int64(cred.SignCount)
	aaguid := cred.AAGUID
	if len(aaguid) == 0 {
		aaguid = make([]byte, 16)
	}
	transports := cred.Transports
	if transports == nil {
		transports = []string{}
	}
	var out PasskeyCredential
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		row, err := db.New(tx).PasskeyInsertCredential(ctx, db.PasskeyInsertCredentialParams{
			ID:              pgUUID(cred.ID),
			UserID:          pgUUID(cred.UserID),
			CredentialID:    cred.CredentialID,
			PublicKey:       cred.PublicKeyCOSE,
			AttestationType: cred.AttestationType,
			Aaguid:          aaguid,
			SignCount:       signCount,
			Transports:      transports,
			BackupEligible:  cred.BackupEligible,
			BackupState:     cred.BackupState,
			Label:           cred.Label,
			CreatedAt:       timestamptz(cred.CreatedAt),
		})
		if err != nil {
			if isUniqueViolation(err, "passkey_credentials_credential_id_key") {
				return ErrPasskeyCredentialExists
			}
			return err
		}
		out, err = passkeyCredentialFromDB(row)
		return err
	})
	if err != nil {
		return PasskeyCredential{}, err
	}
	return out, nil
}

// GetByCredentialID returns a credential by its WebAuthn ID, scoped to userID.
func (s *DBPasskeyStore) GetByCredentialID(ctx context.Context, userID uuid.UUID, credentialID []byte) (PasskeyCredential, error) {
	var out PasskeyCredential
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		row, err := db.New(tx).PasskeyGetCredentialByCredentialID(ctx, db.PasskeyGetCredentialByCredentialIDParams{
			UserID:       pgUUID(userID),
			CredentialID: credentialID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrPasskeyCredentialNotFound
		}
		if err != nil {
			return err
		}
		out, err = passkeyCredentialFromDB(row)
		return err
	})
	if err != nil {
		return PasskeyCredential{}, err
	}
	return out, nil
}

// DeleteForUser removes a credential only when it belongs to userID.
func (s *DBPasskeyStore) DeleteForUser(ctx context.Context, userID, id uuid.UUID) (bool, error) {
	deleted := false
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := db.New(tx).PasskeyDeleteCredentialForUser(ctx, db.PasskeyDeleteCredentialForUserParams{
			ID:     pgUUID(id),
			UserID: pgUUID(userID),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		deleted = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return deleted, nil
}

// RecordUse updates the signature counter and last_used_at. The conditional
// sign_count predicate fences out a ceremony that verified against a stale
// record while a concurrent login advanced the counter.
func (s *DBPasskeyStore) RecordUse(
	ctx context.Context,
	userID, id uuid.UUID,
	expectedSignCount, newSignCount uint32,
	usedAt time.Time,
	backupState bool,
) error {
	newCount := int64(newSignCount)
	expected := int64(expectedSignCount)
	return db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := db.New(tx).PasskeyUpdateCredentialUsage(ctx, db.PasskeyUpdateCredentialUsageParams{
			ID:        pgUUID(id),
			UserID:    pgUUID(userID),
			SignCount: newCount,
			LastUsedAt: pgtype.Timestamptz{
				Time:  usedAt.UTC(),
				Valid: true,
			},
			BackupState: backupState,
			SignCount_2: expected,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrPasskeySignCountRegression
		}
		return err
	})
}

func passkeyCredentialFromDB(row db.PasskeyCredential) (PasskeyCredential, error) {
	if row.SignCount < 0 || row.SignCount > math.MaxUint32 {
		return PasskeyCredential{}, fmt.Errorf("auth: stored passkey sign_count %d is out of range", row.SignCount)
	}
	cred := PasskeyCredential{
		ID:              uuidFromPG(row.ID),
		UserID:          uuidFromPG(row.UserID),
		CredentialID:    row.CredentialID,
		PublicKeyCOSE:   row.PublicKey,
		AttestationType: row.AttestationType,
		SignCount:       uint32(row.SignCount),
		AAGUID:          row.Aaguid,
		Transports:      row.Transports,
		BackupEligible:  row.BackupEligible,
		BackupState:     row.BackupState,
		Label:           row.Label,
		CreatedAt:       row.CreatedAt.Time,
	}
	if row.LastUsedAt.Valid {
		lastUsed := row.LastUsedAt.Time
		cred.LastUsedAt = &lastUsed
	}
	return cred, nil
}

func isUniqueViolation(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" {
		return false
	}
	return constraint == "" || pgErr.ConstraintName == constraint
}

func pgUUID(id uuid.UUID) pgtype.UUID {
	return pgtype.UUID{Bytes: id, Valid: true}
}

func pgUUIDPtr(id *uuid.UUID) pgtype.UUID {
	if id == nil || *id == uuid.Nil {
		return pgtype.UUID{}
	}
	return pgtype.UUID{Bytes: *id, Valid: true}
}

func uuidFromPG(id pgtype.UUID) uuid.UUID {
	if !id.Valid {
		return uuid.Nil
	}
	return uuid.UUID(id.Bytes)
}

func uuidPtrFromPG(id pgtype.UUID) *uuid.UUID {
	if !id.Valid {
		return nil
	}
	v := uuid.UUID(id.Bytes)
	return &v
}

func timestamptz(t time.Time) pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: t.UTC(), Valid: true}
}
