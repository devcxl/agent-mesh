-- ============================================================================
-- 00013: WebAuthn / Passkey credentials and single-use ceremonies
--
-- Two user-private tables:
--   * passkey_credentials persists the authenticator credential record needed
--     to verify future assertions (public key COSE bytes, signature counter)
--     plus non-secret metadata surfaced by ListPasskeys.
--   * passkey_challenges is a short-lived single-use challenge store. A row is
--     consumed with UPDATE ... WHERE consumed_at IS NULL RETURNING so two
--     concurrent Finish calls can never both redeem the same ceremony.
--
-- RLS follows 00008: both tables are FORCE ROW LEVEL SECURITY and scoped to
-- app.current_user_id. Authentication lookups run in app.rls_mode = 'system'
-- (see internal/db.WithSystemTx), which is the only way an unauthenticated
-- BeginPasskeyLogin can create an assertion challenge before a user is known.
--
-- Rows are deleted on rollback/account deletion through the users FK cascade;
-- expired challenges are pruned opportunistically on every insert.
-- ============================================================================

-- +goose Up

CREATE TABLE passkey_credentials (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id          UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    credential_id    BYTEA       NOT NULL UNIQUE,
    public_key       BYTEA       NOT NULL,
    attestation_type VARCHAR(32) NOT NULL DEFAULT 'none',
    aaguid           BYTEA       NOT NULL DEFAULT '\x00000000000000000000000000000000',
    sign_count       BIGINT      NOT NULL DEFAULT 0 CHECK (sign_count >= 0 AND sign_count <= 4294967295),
    transports       TEXT[]      NOT NULL DEFAULT '{}',
    backup_eligible  BOOLEAN     NOT NULL DEFAULT false,
    backup_state     BOOLEAN     NOT NULL DEFAULT false,
    label            VARCHAR(64) NOT NULL DEFAULT '',
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_used_at     TIMESTAMPTZ
);

CREATE INDEX idx_passkey_credentials_user_created
    ON passkey_credentials (user_id, created_at DESC, id DESC);

CREATE TABLE passkey_challenges (
    id          UUID PRIMARY KEY,
    kind        VARCHAR(16) NOT NULL CHECK (kind IN ('registration', 'assertion')),
    user_id     UUID REFERENCES users(id) ON DELETE CASCADE,
    challenge   BYTEA       NOT NULL CHECK (octet_length(challenge) >= 16),
    rp_id       VARCHAR(255) NOT NULL,
    expires_at  TIMESTAMPTZ NOT NULL,
    consumed_at TIMESTAMPTZ,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_passkey_challenges_expiry
    ON passkey_challenges (expires_at);

CREATE INDEX idx_passkey_challenges_user_created
    ON passkey_challenges (user_id, created_at DESC)
    WHERE user_id IS NOT NULL;

ALTER TABLE passkey_credentials ENABLE ROW LEVEL SECURITY;
ALTER TABLE passkey_credentials FORCE ROW LEVEL SECURITY;
CREATE POLICY rls_passkey_credentials_self ON passkey_credentials
    FOR ALL
    USING (app_is_system() OR user_id = app_current_user_id())
    WITH CHECK (app_is_system() OR user_id = app_current_user_id());

ALTER TABLE passkey_challenges ENABLE ROW LEVEL SECURITY;
ALTER TABLE passkey_challenges FORCE ROW LEVEL SECURITY;
CREATE POLICY rls_passkey_challenges_self ON passkey_challenges
    FOR ALL
    USING (app_is_system() OR (user_id IS NOT NULL AND user_id = app_current_user_id()))
    WITH CHECK (app_is_system() OR (user_id IS NOT NULL AND user_id = app_current_user_id()));

-- +goose Down

DROP TABLE IF EXISTS passkey_challenges CASCADE;
DROP TABLE IF EXISTS passkey_credentials CASCADE;
