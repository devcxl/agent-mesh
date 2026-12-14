-- ============================================================================
-- 00022: Durable approval waiter leases
--
-- A healthy node waiting for human approval intentionally releases its worktree
-- lease. Work discovery could not distinguish that live waiter from a node that
-- crashed mid-approval, so a resident daemon treated its own waiting session as
-- orphaned work and starved every other session.
--
-- While a node is blocked in ApprovalService.Wait it sends a short-TTL waiter
-- heartbeat through SessionHeartbeat(approval_batch_id). The Hub upserts one
-- row per session with an expiry; the daemon refreshes it every few seconds.
-- WaitForWork excludes sessions with an unexpired waiter row, so a crash is
-- recovered as soon as the short TTL lapses while a live waiter is never handed
-- out as duplicate work. The existing worktree-lease exclusion still applies
-- to any other live lease conflict.
--
-- RLS: workspace-scoped reads (system/read/write) and execute-grant writes,
-- matching the other per-workspace tables. Writes only happen from the
-- device-scoped SessionHeartbeat RPC.
-- ============================================================================

-- +goose Up

CREATE TABLE approval_waiters (
    session_id        UUID PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    workspace_id      UUID        NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    device_id         UUID        NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    approval_batch_id UUID,
    expires_at        TIMESTAMPTZ NOT NULL,
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_approval_waiters_expiry
    ON approval_waiters (expires_at);

ALTER TABLE approval_waiters ENABLE ROW LEVEL SECURITY;
ALTER TABLE approval_waiters FORCE ROW LEVEL SECURITY;

CREATE POLICY rls_approval_waiters_select ON approval_waiters
    FOR SELECT USING (app_is_system() OR app_can_read_workspace(workspace_id));

CREATE POLICY rls_approval_waiters_insert ON approval_waiters
    FOR INSERT WITH CHECK (app_is_system() OR app_can_write_workspace(workspace_id));

CREATE POLICY rls_approval_waiters_update ON approval_waiters
    FOR UPDATE
    USING (app_is_system() OR app_can_write_workspace(workspace_id))
    WITH CHECK (app_is_system() OR app_can_write_workspace(workspace_id));

CREATE POLICY rls_approval_waiters_delete ON approval_waiters
    FOR DELETE USING (app_is_system() OR app_can_write_workspace(workspace_id));

-- Production databases that provisioned agent_mesh_app before this migration
-- need DML on the new table. Grant it when the role already exists; fresh
-- environments grant ALL TABLES after migrations as documented.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'agent_mesh_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON approval_waiters TO agent_mesh_app;
    END IF;
END $$;
-- +goose StatementEnd

-- +goose Down

DROP TABLE IF EXISTS approval_waiters;
