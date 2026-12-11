-- Passkey (WebAuthn) challenge and credential queries.
-- Matches migration 00013_passkey_credentials.sql.

-- ============================================================================
-- Single-use challenges
-- ============================================================================

-- name: PasskeyInsertChallenge :exec
INSERT INTO passkey_challenges (
    id, kind, user_id, challenge, rp_id, expires_at, created_at
) VALUES (
    $1, $2, $3, $4, $5, $6, $7
);

-- name: PasskeyPruneExpiredChallenges :exec
DELETE FROM passkey_challenges AS pc
WHERE pc.id IN (
    SELECT p.id FROM passkey_challenges AS p
    WHERE p.expires_at < $1
    LIMIT 1000
);

-- name: PasskeyConsumeChallenge :one
UPDATE passkey_challenges
SET consumed_at = now()
WHERE id = $1
  AND kind = $2
  AND consumed_at IS NULL
  AND expires_at > now()
RETURNING id, kind, user_id, challenge, rp_id, expires_at, created_at;

-- name: PasskeyGetChallengeState :one
SELECT kind, expires_at, consumed_at
FROM passkey_challenges
WHERE id = $1;

-- ============================================================================
-- Credentials
-- ============================================================================

-- name: PasskeyInsertCredential :one
INSERT INTO passkey_credentials (
    id, user_id, credential_id, public_key, attestation_type, aaguid,
    sign_count, transports, backup_eligible, backup_state, label, created_at
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12
)
RETURNING
    id, user_id, credential_id, public_key, attestation_type, aaguid,
    sign_count, transports, backup_eligible, backup_state, label,
    created_at, last_used_at;

-- name: PasskeyListCredentialsByUser :many
SELECT
    id, user_id, credential_id, public_key, attestation_type, aaguid,
    sign_count, transports, backup_eligible, backup_state, label,
    created_at, last_used_at
FROM passkey_credentials
WHERE user_id = $1
ORDER BY created_at DESC, id DESC;

-- name: PasskeyGetCredentialByCredentialID :one
SELECT
    id, user_id, credential_id, public_key, attestation_type, aaguid,
    sign_count, transports, backup_eligible, backup_state, label,
    created_at, last_used_at
FROM passkey_credentials
WHERE user_id = $1 AND credential_id = $2;

-- name: PasskeyGetCredentialForUser :one
SELECT
    id, user_id, credential_id, public_key, attestation_type, aaguid,
    sign_count, transports, backup_eligible, backup_state, label,
    created_at, last_used_at
FROM passkey_credentials
WHERE id = $1 AND user_id = $2;

-- name: PasskeyUpdateCredentialUsage :one
UPDATE passkey_credentials
SET sign_count = $3,
    last_used_at = $4,
    backup_state = $5
WHERE id = $1
  AND user_id = $2
  AND sign_count = $6
RETURNING id;

-- name: PasskeyDeleteCredentialForUser :one
DELETE FROM passkey_credentials
WHERE id = $1 AND user_id = $2
RETURNING id;
