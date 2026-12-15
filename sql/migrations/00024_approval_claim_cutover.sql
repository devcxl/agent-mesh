-- ============================================================================
-- 00024: Approval execution claim cutover boundary + scope integrity
--
-- Migration 00023 introduced Hub-authoritative execution claims but a legacy
-- (pre-cutover / old-node) approval has no claim row, indistinguishable from a
-- new-protocol approval whose execution never started. This migration adds the
-- `authorized` claim state, which a claim-protocol-capable node creates
-- atomically with its approval batch. New-node recovery/execution requires the
-- durable claim row as proof the approval was created under the claim
-- protocol; legacy approvals are never backfilled and fail closed with a
-- deterministic non-executing result requiring manual reconciliation.
--
-- It also adds same-domain composite foreign keys so a claim row cannot cross
-- workspace/session/approval/block boundaries (negative SQL tests cover each).
-- No new tables or policies are added; the existing RLS grants on
-- approval_execution_claims continue to apply.
-- ============================================================================

-- +goose Up

ALTER TABLE approval_execution_claims
    DROP CONSTRAINT IF EXISTS approval_execution_claims_status_check;
ALTER TABLE approval_execution_claims
    ADD CONSTRAINT approval_execution_claims_status_check
    CHECK (status IN ('authorized', 'claimed', 'completed'));

ALTER TABLE approval_execution_claims
    DROP CONSTRAINT IF EXISTS chk_approval_execution_claim_completion;
ALTER TABLE approval_execution_claims
    ADD CONSTRAINT chk_approval_execution_claim_completion CHECK (
        (status IN ('authorized', 'claimed') AND result IS NULL AND completed_at IS NULL)
        OR
        (status = 'completed' AND result IS NOT NULL AND completed_at IS NOT NULL)
    );

-- Composite FK targets. Each parent already has a unique id; these add the
-- same-domain second key used by the claim's composite foreign keys.
ALTER TABLE tool_approvals
    ADD CONSTRAINT uq_tool_approvals_id_session UNIQUE (id, session_id),
    ADD CONSTRAINT uq_tool_approvals_id_block UNIQUE (id, message_block_id);

ALTER TABLE approval_execution_claims
    ADD CONSTRAINT fk_approval_execution_claims_session_scope
        FOREIGN KEY (session_id, workspace_id) REFERENCES sessions (id, workspace_id)
        ON DELETE CASCADE ON UPDATE RESTRICT,
    ADD CONSTRAINT fk_approval_execution_claims_approval_session
        FOREIGN KEY (approval_id, session_id) REFERENCES tool_approvals (id, session_id)
        ON DELETE CASCADE ON UPDATE RESTRICT,
    ADD CONSTRAINT fk_approval_execution_claims_approval_block
        FOREIGN KEY (approval_id, message_block_id) REFERENCES tool_approvals (id, message_block_id)
        ON DELETE CASCADE ON UPDATE RESTRICT,
    ADD CONSTRAINT fk_approval_execution_claims_block_scope
        FOREIGN KEY (message_block_id, session_id) REFERENCES message_blocks (id, session_id)
        ON DELETE CASCADE ON UPDATE RESTRICT;

CREATE INDEX idx_approval_execution_claims_session_status
    ON approval_execution_claims (session_id, status);

-- +goose Down

-- `authorized` claims are the pre-cutover boundary proof created atomically
-- with a claim-protocol approval batch. They cannot be represented by the
-- 00023 schema (which only allows claimed/completed) and silently rewriting
-- them would destroy execution authority evidence, so refuse a downgrade
-- loudly while any authorized row exists.
-- +goose StatementBegin
DO $$
DECLARE
    authorized_count BIGINT;
BEGIN
    IF to_regclass('public.approval_execution_claims') IS NOT NULL THEN
        SELECT count(*) INTO authorized_count
        FROM approval_execution_claims
        WHERE status = 'authorized';
        IF authorized_count > 0 THEN
            RAISE EXCEPTION '00024 down refused: % authorized approval execution claim row(s) exist; resolve/reconcile or delete those approvals before downgrading to schema v23', authorized_count;
        END IF;
    END IF;
END $$;
-- +goose StatementEnd

DROP INDEX IF EXISTS idx_approval_execution_claims_session_status;

ALTER TABLE approval_execution_claims
    DROP CONSTRAINT IF EXISTS fk_approval_execution_claims_block_scope,
    DROP CONSTRAINT IF EXISTS fk_approval_execution_claims_approval_block,
    DROP CONSTRAINT IF EXISTS fk_approval_execution_claims_approval_session,
    DROP CONSTRAINT IF EXISTS fk_approval_execution_claims_session_scope;

ALTER TABLE tool_approvals
    DROP CONSTRAINT IF EXISTS uq_tool_approvals_id_block,
    DROP CONSTRAINT IF EXISTS uq_tool_approvals_id_session;

ALTER TABLE approval_execution_claims
    DROP CONSTRAINT IF EXISTS chk_approval_execution_claim_completion;
ALTER TABLE approval_execution_claims
    ADD CONSTRAINT chk_approval_execution_claim_completion CHECK (
        (status = 'claimed' AND result IS NULL AND completed_at IS NULL)
        OR
        (status = 'completed' AND result IS NOT NULL AND completed_at IS NOT NULL)
    );

ALTER TABLE approval_execution_claims
    DROP CONSTRAINT IF EXISTS approval_execution_claims_status_check;
ALTER TABLE approval_execution_claims
    ADD CONSTRAINT approval_execution_claims_status_check
    CHECK (status IN ('claimed', 'completed'));
