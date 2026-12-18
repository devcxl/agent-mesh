-- ============================================================================
-- 00025: Workspace-Scoped Model Catalog & Global Idempotency Keys
--
-- Allows workspaces to own private model_providers and models alongside global
-- platform presets (workspace_id IS NULL), matching agents/tools/secrets:
--   - model_providers / models gain nullable workspace_id + RLS policies
--   - model_providers unique constraint moves to (workspace_id, name) with
--     UNIQUE NULLS NOT DISTINCT so each workspace (and global) namespaces names
--   - workspace providers may reference same-workspace or global secrets and
--     workspace-granted device endpoints
--   - agents enforce same-or-global model scope via trg_validate_nullable_ws_refs
--   - global_idempotency_keys removes the need to pass a dummy X-Workspace-Id
--     for system-level catalog mutations
-- ============================================================================

-- +goose Up

ALTER TABLE model_providers
    ADD COLUMN workspace_id UUID REFERENCES workspaces(id) ON DELETE CASCADE;

ALTER TABLE model_providers
    DROP CONSTRAINT IF EXISTS model_providers_name_key;

ALTER TABLE model_providers
    ADD CONSTRAINT model_providers_workspace_name_key
    UNIQUE NULLS NOT DISTINCT (workspace_id, name);

CREATE INDEX idx_model_providers_workspace
    ON model_providers (workspace_id);

ALTER TABLE models
    ADD COLUMN workspace_id UUID REFERENCES workspaces(id) ON DELETE CASCADE;

UPDATE models m
SET workspace_id = p.workspace_id
FROM model_providers p
WHERE p.id = m.provider_id;

CREATE INDEX idx_models_workspace
    ON models (workspace_id);

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION trg_models_sync_workspace() RETURNS TRIGGER
LANGUAGE plpgsql SET search_path = public, pg_temp AS $$
DECLARE
    prov_ws UUID;
    found_p BOOLEAN;
BEGIN
    SELECT workspace_id, true INTO prov_ws, found_p
    FROM model_providers
    WHERE id = NEW.provider_id;
    IF NOT COALESCE(found_p, false) THEN
        RAISE EXCEPTION 'models.provider_id % not found', NEW.provider_id
            USING ERRCODE = 'foreign_key_violation';
    END IF;
    IF TG_OP = 'UPDATE' AND OLD.workspace_id IS DISTINCT FROM prov_ws THEN
        RAISE EXCEPTION 'workspace_id is immutable on table models'
            USING ERRCODE = 'check_violation';
    END IF;
    NEW.workspace_id := prov_ws;
    RETURN NEW;
END $$;
-- +goose StatementEnd

CREATE TRIGGER a_trg_models_sync_workspace
    BEFORE INSERT OR UPDATE ON models
    FOR EACH ROW EXECUTE FUNCTION trg_models_sync_workspace();

CREATE TRIGGER z_trg_model_providers_immutable_ws
    AFTER UPDATE OF workspace_id ON model_providers
    FOR EACH ROW EXECUTE FUNCTION forbid_workspace_id_change();

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION trg_validate_nullable_ws_refs() RETURNS TRIGGER
LANGUAGE plpgsql SET search_path = public, pg_temp AS $$
DECLARE
    a_ws   UUID;
    t_ws   UUID;
    s_ws   UUID;
    sup_ws UUID;
BEGIN
    CASE TG_TABLE_NAME
        WHEN 'devices' THEN
            PERFORM assert_same_or_global_ws('secrets', NEW.wg_psk_secret_id, NULL);
        WHEN 'device_endpoints' THEN
            PERFORM assert_same_or_global_ws('secrets', NEW.auth_secret_id, NULL);
        WHEN 'model_providers' THEN
            PERFORM assert_same_or_global_ws('secrets', NEW.secret_id, NEW.workspace_id);
            IF NEW.workspace_id IS NOT NULL AND NEW.device_endpoint_id IS NOT NULL THEN
                IF NOT EXISTS (
                    SELECT 1
                    FROM device_endpoints de
                    JOIN device_workspaces dw ON dw.device_id = de.device_id
                    WHERE de.id = NEW.device_endpoint_id
                      AND dw.workspace_id = NEW.workspace_id
                ) THEN
                    RAISE EXCEPTION 'model_providers.device_endpoint_id % is not granted to workspace %',
                        NEW.device_endpoint_id, NEW.workspace_id
                        USING ERRCODE = 'foreign_key_violation';
                END IF;
            END IF;
        WHEN 'agents' THEN
            PERFORM assert_same_or_global_ws('models', NEW.model_id, NEW.workspace_id);
        WHEN 'workspaces' THEN
            PERFORM assert_same_or_global_ws('secrets', NEW.git_secret_id, NEW.id);
        WHEN 'tools' THEN
            PERFORM assert_same_or_global_ws('secrets', NEW.secret_id, NEW.workspace_id);
        WHEN 'sessions' THEN
            PERFORM assert_same_or_global_ws('agents', NEW.agent_id, NEW.workspace_id);
        WHEN 'tasks' THEN
            PERFORM assert_same_or_global_ws('agents', NEW.assignee_agent_id, NEW.workspace_id);
        WHEN 'task_events' THEN
            PERFORM assert_same_or_global_ws('agents', NEW.actor_agent_id, NEW.workspace_id);
        WHEN 'task_tag_links' THEN
            PERFORM assert_same_or_global_ws('agents', NEW.assigned_by_agent_id, NEW.workspace_id);
        WHEN 'message_blocks' THEN
            PERFORM assert_same_or_global_ws('tools', NEW.tool_id, NEW.workspace_id);
        WHEN 'tool_approvals' THEN
            PERFORM assert_same_or_global_ws('tools', NEW.tool_id, NEW.workspace_id);
        WHEN 'agent_delegations' THEN
            PERFORM assert_same_or_global_ws('agents', NEW.source_agent_id, NEW.workspace_id);
            PERFORM assert_same_or_global_ws('agents', NEW.target_agent_id, NEW.workspace_id);
        WHEN 'notification_channels' THEN
            PERFORM assert_same_or_global_ws('secrets', NEW.secret_id, NEW.workspace_id);
        WHEN 'agent_tools' THEN
            SELECT workspace_id INTO a_ws FROM agents WHERE id = NEW.agent_id;
            SELECT workspace_id INTO t_ws FROM tools WHERE id = NEW.tool_id;
            IF t_ws IS NOT NULL AND t_ws IS DISTINCT FROM a_ws THEN
                RAISE EXCEPTION 'agent_tools cross-workspace grant (agent ws=%, tool ws=%)', a_ws, t_ws
                    USING ERRCODE = 'foreign_key_violation';
            END IF;
        WHEN 'memories' THEN
            PERFORM assert_same_or_global_ws('agents', NEW.agent_id, NEW.workspace_id);
            IF NEW.source_session_id IS NOT NULL THEN
                SELECT workspace_id INTO s_ws FROM sessions WHERE id = NEW.source_session_id;
                IF NEW.workspace_id IS NOT NULL AND s_ws IS DISTINCT FROM NEW.workspace_id THEN
                    RAISE EXCEPTION 'memories.source_session_id belongs to another workspace'
                        USING ERRCODE = 'foreign_key_violation';
                END IF;
            ELSIF NEW.source_message_id IS NOT NULL
                  AND (TG_OP = 'INSERT' OR NEW.source_message_id IS DISTINCT FROM OLD.source_message_id) THEN
                RAISE EXCEPTION 'memories.source_message_id requires source_session_id'
                    USING ERRCODE = 'check_violation';
            END IF;
            IF NEW.superseded_by_id IS NOT NULL THEN
                SELECT workspace_id INTO sup_ws FROM memories WHERE id = NEW.superseded_by_id;
                IF sup_ws IS DISTINCT FROM NEW.workspace_id THEN
                    RAISE EXCEPTION 'memories.superseded_by_id crosses workspace boundary'
                        USING ERRCODE = 'foreign_key_violation';
                END IF;
            END IF;
    END CASE;
    RETURN NEW;
END $$;
-- +goose StatementEnd

CREATE TRIGGER z_trg_agents_scope_refs
    BEFORE INSERT OR UPDATE ON agents
    FOR EACH ROW EXECUTE FUNCTION trg_validate_nullable_ws_refs();

ALTER TABLE model_providers ENABLE ROW LEVEL SECURITY;
ALTER TABLE model_providers FORCE ROW LEVEL SECURITY;
CREATE POLICY rls_model_providers_select ON model_providers
    FOR SELECT USING (app_is_system() OR workspace_id IS NULL OR app_can_read_workspace(workspace_id));
CREATE POLICY rls_model_providers_write ON model_providers
    FOR ALL
    USING (app_is_system() OR (workspace_id IS NOT NULL AND app_is_workspace_admin(workspace_id)))
    WITH CHECK (app_is_system() OR (workspace_id IS NOT NULL AND app_is_workspace_admin(workspace_id)));

ALTER TABLE models ENABLE ROW LEVEL SECURITY;
ALTER TABLE models FORCE ROW LEVEL SECURITY;
CREATE POLICY rls_models_select ON models
    FOR SELECT USING (app_is_system() OR workspace_id IS NULL OR app_can_read_workspace(workspace_id));
CREATE POLICY rls_models_write ON models
    FOR ALL
    USING (app_is_system() OR (workspace_id IS NOT NULL AND app_is_workspace_admin(workspace_id)))
    WITH CHECK (app_is_system() OR (workspace_id IS NOT NULL AND app_is_workspace_admin(workspace_id)));

CREATE TABLE global_idempotency_keys (
    idempotency_key  VARCHAR(160) PRIMARY KEY,
    operation        VARCHAR(64)  NOT NULL,
    request_hash     VARCHAR(64)  NOT NULL,
    status           VARCHAR(16)  NOT NULL DEFAULT 'in_progress' CHECK (status IN (
                         'in_progress', 'completed', 'failed'
                     )),
    response_payload JSONB,
    expires_at       TIMESTAMPTZ  NOT NULL,
    created_at       TIMESTAMPTZ  NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ  NOT NULL DEFAULT now()
);

CREATE INDEX idx_global_idempotency_expires
    ON global_idempotency_keys (expires_at);

CREATE TRIGGER trg_global_idempotency_keys_updated_at
    BEFORE UPDATE ON global_idempotency_keys
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

ALTER TABLE global_idempotency_keys ENABLE ROW LEVEL SECURITY;
ALTER TABLE global_idempotency_keys FORCE ROW LEVEL SECURITY;
CREATE POLICY rls_global_idempotency_system ON global_idempotency_keys
    FOR ALL
    USING (app_is_system())
    WITH CHECK (app_is_system());

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'agent_mesh_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON global_idempotency_keys TO agent_mesh_app;
    END IF;
END $$;
-- +goose StatementEnd

-- +goose Down

DROP POLICY IF EXISTS rls_global_idempotency_system ON global_idempotency_keys;
DROP TRIGGER IF EXISTS trg_global_idempotency_keys_updated_at ON global_idempotency_keys;
DROP TABLE IF EXISTS global_idempotency_keys;

DROP POLICY IF EXISTS rls_models_write ON models;
DROP POLICY IF EXISTS rls_models_select ON models;
ALTER TABLE models NO FORCE ROW LEVEL SECURITY;
ALTER TABLE models DISABLE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS rls_model_providers_write ON model_providers;
DROP POLICY IF EXISTS rls_model_providers_select ON model_providers;
ALTER TABLE model_providers NO FORCE ROW LEVEL SECURITY;
ALTER TABLE model_providers DISABLE ROW LEVEL SECURITY;

DROP TRIGGER IF EXISTS z_trg_agents_scope_refs ON agents;

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION trg_validate_nullable_ws_refs() RETURNS TRIGGER
LANGUAGE plpgsql SET search_path = public, pg_temp AS $$
DECLARE
    a_ws   UUID;
    t_ws   UUID;
    s_ws   UUID;
    sup_ws UUID;
BEGIN
    CASE TG_TABLE_NAME
        WHEN 'devices' THEN
            PERFORM assert_same_or_global_ws('secrets', NEW.wg_psk_secret_id, NULL);
        WHEN 'device_endpoints' THEN
            PERFORM assert_same_or_global_ws('secrets', NEW.auth_secret_id, NULL);
        WHEN 'model_providers' THEN
            PERFORM assert_same_or_global_ws('secrets', NEW.secret_id, NULL);
        WHEN 'workspaces' THEN
            PERFORM assert_same_or_global_ws('secrets', NEW.git_secret_id, NEW.id);
        WHEN 'tools' THEN
            PERFORM assert_same_or_global_ws('secrets', NEW.secret_id, NEW.workspace_id);
        WHEN 'sessions' THEN
            PERFORM assert_same_or_global_ws('agents', NEW.agent_id, NEW.workspace_id);
        WHEN 'tasks' THEN
            PERFORM assert_same_or_global_ws('agents', NEW.assignee_agent_id, NEW.workspace_id);
        WHEN 'task_events' THEN
            PERFORM assert_same_or_global_ws('agents', NEW.actor_agent_id, NEW.workspace_id);
        WHEN 'task_tag_links' THEN
            PERFORM assert_same_or_global_ws('agents', NEW.assigned_by_agent_id, NEW.workspace_id);
        WHEN 'message_blocks' THEN
            PERFORM assert_same_or_global_ws('tools', NEW.tool_id, NEW.workspace_id);
        WHEN 'tool_approvals' THEN
            PERFORM assert_same_or_global_ws('tools', NEW.tool_id, NEW.workspace_id);
        WHEN 'agent_delegations' THEN
            PERFORM assert_same_or_global_ws('agents', NEW.source_agent_id, NEW.workspace_id);
            PERFORM assert_same_or_global_ws('agents', NEW.target_agent_id, NEW.workspace_id);
        WHEN 'notification_channels' THEN
            PERFORM assert_same_or_global_ws('secrets', NEW.secret_id, NEW.workspace_id);
        WHEN 'agent_tools' THEN
            SELECT workspace_id INTO a_ws FROM agents WHERE id = NEW.agent_id;
            SELECT workspace_id INTO t_ws FROM tools WHERE id = NEW.tool_id;
            IF t_ws IS NOT NULL AND t_ws IS DISTINCT FROM a_ws THEN
                RAISE EXCEPTION 'agent_tools cross-workspace grant (agent ws=%, tool ws=%)', a_ws, t_ws
                    USING ERRCODE = 'foreign_key_violation';
            END IF;
        WHEN 'memories' THEN
            PERFORM assert_same_or_global_ws('agents', NEW.agent_id, NEW.workspace_id);
            IF NEW.source_session_id IS NOT NULL THEN
                SELECT workspace_id INTO s_ws FROM sessions WHERE id = NEW.source_session_id;
                IF NEW.workspace_id IS NOT NULL AND s_ws IS DISTINCT FROM NEW.workspace_id THEN
                    RAISE EXCEPTION 'memories.source_session_id belongs to another workspace'
                        USING ERRCODE = 'foreign_key_violation';
                END IF;
            ELSIF NEW.source_message_id IS NOT NULL
                  AND (TG_OP = 'INSERT' OR NEW.source_message_id IS DISTINCT FROM OLD.source_message_id) THEN
                RAISE EXCEPTION 'memories.source_message_id requires source_session_id'
                    USING ERRCODE = 'check_violation';
            END IF;
            IF NEW.superseded_by_id IS NOT NULL THEN
                SELECT workspace_id INTO sup_ws FROM memories WHERE id = NEW.superseded_by_id;
                IF sup_ws IS DISTINCT FROM NEW.workspace_id THEN
                    RAISE EXCEPTION 'memories.superseded_by_id crosses workspace boundary'
                        USING ERRCODE = 'foreign_key_violation';
                END IF;
            END IF;
    END CASE;
    RETURN NEW;
END $$;
-- +goose StatementEnd

DROP TRIGGER IF EXISTS z_trg_model_providers_immutable_ws ON model_providers;
DROP TRIGGER IF EXISTS a_trg_models_sync_workspace ON models;
DROP FUNCTION IF EXISTS trg_models_sync_workspace();

DROP INDEX IF EXISTS idx_models_workspace;
ALTER TABLE models DROP COLUMN IF EXISTS workspace_id;

DROP INDEX IF EXISTS idx_model_providers_workspace;
ALTER TABLE model_providers DROP CONSTRAINT IF EXISTS model_providers_workspace_name_key;
DELETE FROM model_providers WHERE workspace_id IS NOT NULL;
ALTER TABLE model_providers ADD CONSTRAINT model_providers_name_key UNIQUE (name);
ALTER TABLE model_providers DROP COLUMN IF EXISTS workspace_id;
