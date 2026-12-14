-- ============================================================================
-- 00023: Hub-authoritative approved tool execution claims
--
-- A node local journal cannot distinguish a first execution from a lost-state
-- replay after the node state directory is deleted or moved. The Hub therefore
-- owns one durable at-most-once claim per approval, keyed by approval id and
-- bound to the exact execution identity (session, block, tool call, tool name,
-- canonical redacted-argument fingerprint). The assigned executing device must
-- create the Hub claim before invoking an approved tool, and persist completion
-- plus its bounded result before pushing a tool_result block. An in-flight
-- claim left by a crash is ambiguous and fails closed without replay.
--
-- RLS matches the other per-workspace tables: workspace-scoped reads and
-- writes for system/user roles, with service-level device/fencing checks. The
-- production application role receives DML only when it already exists.
-- ============================================================================

-- +goose Up

CREATE TABLE approval_execution_claims (
    approval_id           UUID PRIMARY KEY REFERENCES tool_approvals(id) ON DELETE CASCADE,
    workspace_id          UUID         NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    session_id            UUID         NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    device_id             UUID         NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    message_block_id      UUID         NOT NULL REFERENCES message_blocks(id) ON DELETE CASCADE,
    tool_call_id          VARCHAR(128) NOT NULL CHECK (length(btrim(tool_call_id)) > 0),
    tool_name             VARCHAR(128) NOT NULL CHECK (length(btrim(tool_name)) > 0),
    arguments_fingerprint VARCHAR(64)  NOT NULL CHECK (arguments_fingerprint ~ '^[0-9a-f]{64}$'),
    status                VARCHAR(16)  NOT NULL DEFAULT 'claimed' CHECK (status IN ('claimed', 'completed')),
    result                JSONB,
    created_at            TIMESTAMPTZ  NOT NULL DEFAULT now(),
    updated_at            TIMESTAMPTZ  NOT NULL DEFAULT now(),
    completed_at          TIMESTAMPTZ,
    CONSTRAINT chk_approval_execution_claim_completion CHECK (
        (status = 'claimed' AND result IS NULL AND completed_at IS NULL)
        OR
        (status = 'completed' AND result IS NOT NULL AND completed_at IS NOT NULL)
    )
);

CREATE INDEX idx_approval_execution_claims_session
    ON approval_execution_claims (session_id);

ALTER TABLE approval_execution_claims ENABLE ROW LEVEL SECURITY;
ALTER TABLE approval_execution_claims FORCE ROW LEVEL SECURITY;

CREATE POLICY rls_approval_execution_claims_select ON approval_execution_claims
    FOR SELECT USING (app_is_system() OR app_can_read_workspace(workspace_id));

CREATE POLICY rls_approval_execution_claims_insert ON approval_execution_claims
    FOR INSERT WITH CHECK (app_is_system() OR app_can_write_workspace(workspace_id));

CREATE POLICY rls_approval_execution_claims_update ON approval_execution_claims
    FOR UPDATE
    USING (app_is_system() OR app_can_write_workspace(workspace_id))
    WITH CHECK (app_is_system() OR app_can_write_workspace(workspace_id));

CREATE POLICY rls_approval_execution_claims_delete ON approval_execution_claims
    FOR DELETE USING (app_is_system() OR app_can_write_workspace(workspace_id));

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'agent_mesh_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON approval_execution_claims TO agent_mesh_app;
    END IF;
END $$;
-- +goose StatementEnd

-- +goose Down

DROP TABLE IF EXISTS approval_execution_claims;
