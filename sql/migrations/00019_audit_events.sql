-- ============================================================================
-- 00019: Durable audit event history
--
-- A single append-only table for the admin-console event feed and for
-- high-value administrative mutations. Historical task_events and
-- tool_approvals are backfilled here so the feed has a durable, queryable base
-- even if a source table is later compacted.
--
-- Redaction rules:
--   * `payload` is optional and written through the Go recorder
--     (internal/hub/audit), which redacts secrets and bounds it to 4 KiB.
--   * The backfill applies `audit_redact_jsonb` (drops secret-looking keys,
--     truncates long strings) and then bounds the result.
--   * Approval rows only copy the tool name and risk reason. Arguments,
--     modified arguments, and decision notes are never copied.
--   * Enrollment token plaintext/hash and notification channel config never
--     reach this table.
--
-- RLS: members of the row's workspace can read; NULL/global rows are
-- system-only; inserts come from system transactions and workspace writer
-- transactions. No UPDATE/DELETE policies: the table is append-only.
-- ============================================================================

-- +goose Up

-- Recursive, conservative redaction used by the backfill. It is also available
-- to future SQL-only maintenance jobs. Depth and string length are bounded so a
-- hostile payload cannot explode the migration.
-- +goose StatementBegin
CREATE FUNCTION audit_redact_jsonb(value JSONB, depth INT DEFAULT 0) RETURNS JSONB
LANGUAGE plpgsql IMMUTABLE SET search_path = public, pg_temp AS $$
DECLARE
    result JSONB;
    key    TEXT;
    item   JSONB;
BEGIN
    IF value IS NULL THEN
        RETURN NULL;
    END IF;
    IF depth >= 4 THEN
        RETURN to_jsonb('[truncated]');
    END IF;
    CASE jsonb_typeof(value)
        WHEN 'object' THEN
            result := '{}'::jsonb;
            FOR key, item IN SELECT * FROM jsonb_each(value) LOOP
                IF key ~* '(password|passwd|secret|token|api[_-]?key|authorization|credential|private[_-]?key|passphrase|cookie|signature)' THEN
                    result := result || jsonb_build_object(key, '[redacted]');
                ELSE
                    result := result || jsonb_build_object(key, audit_redact_jsonb(item, depth + 1));
                END IF;
            END LOOP;
            RETURN result;
        WHEN 'array' THEN
            SELECT COALESCE(jsonb_agg(audit_redact_jsonb(elem, depth + 1)), '[]'::jsonb)
            INTO result
            FROM jsonb_array_elements(value) AS elem;
            RETURN result;
        WHEN 'string' THEN
            IF length(value #>> '{}') > 512 THEN
                RETURN to_jsonb(left(value #>> '{}', 512));
            END IF;
            RETURN value;
        ELSE
            RETURN value;
    END CASE;
END $$;
-- +goose StatementEnd

CREATE TABLE audit_events (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id    UUID REFERENCES workspaces(id) ON DELETE SET NULL,
    source          VARCHAR(32)  NOT NULL CHECK (source IN (
                        'task', 'approval', 'notification', 'workspace', 'member',
                        'device', 'catalog', 'secret', 'memory'
                    )),
    event_type      VARCHAR(96)  NOT NULL,
    actor_type      VARCHAR(16)  NOT NULL DEFAULT 'system' CHECK (actor_type IN (
                        'user', 'agent', 'system'
                    )),
    actor_user_id   UUID REFERENCES users(id) ON DELETE SET NULL,
    actor_device_id UUID REFERENCES devices(id) ON DELETE SET NULL,
    actor_agent_id  UUID REFERENCES agents(id) ON DELETE SET NULL,
    resource_type   VARCHAR(32),
    resource_id     UUID,
    task_id         UUID,
    session_id      UUID,
    approval_id     UUID,
    summary         VARCHAR(512) NOT NULL DEFAULT '',
    payload         JSONB,
    occurred_at     TIMESTAMPTZ  NOT NULL DEFAULT now(),
    created_at      TIMESTAMPTZ  NOT NULL DEFAULT now(),
    source_id       VARCHAR(160),
    request_id      VARCHAR(160)
);

CREATE INDEX idx_audit_events_ws_occurred
    ON audit_events (workspace_id, occurred_at DESC, id DESC);

CREATE INDEX idx_audit_events_source_source_id
    ON audit_events (source, source_id);

CREATE UNIQUE INDEX uq_audit_events_source_dedupe
    ON audit_events (source, source_id, event_type)
    WHERE source_id IS NOT NULL;

ALTER TABLE audit_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE audit_events FORCE ROW LEVEL SECURITY;

CREATE POLICY rls_audit_events_select ON audit_events
    FOR SELECT
    USING (
        app_is_system()
        OR (workspace_id IS NOT NULL AND app_can_read_workspace(workspace_id))
    );

CREATE POLICY rls_audit_events_insert ON audit_events
    FOR INSERT
    WITH CHECK (
        app_is_system()
        OR (workspace_id IS NOT NULL AND app_can_write_workspace(workspace_id))
        -- A reader (e.g. a viewer managing their own notification channel) may
        -- append only a row attributed to themselves inside a workspace they
        -- can read. There is no user-facing audit write API.
        OR (
            workspace_id IS NOT NULL
            AND actor_user_id IS NOT NULL
            AND actor_user_id = app_current_user_id()
            AND app_can_read_workspace(workspace_id)
        )
    );

-- ============================================================================
-- Backfill historical task_events and tool_approvals
-- ============================================================================

INSERT INTO audit_events (
    workspace_id, source, event_type, actor_type,
    actor_user_id, actor_device_id, actor_agent_id,
    task_id, session_id, approval_id,
    summary, payload, occurred_at, source_id
)
SELECT
    te.workspace_id,
    'task',
    te.event_type,
    te.actor_type,
    te.actor_user_id,
    te.actor_device_id,
    te.actor_agent_id,
    te.task_id,
    CASE
        WHEN te.payload->>'session_id'
             ~ '^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$'
            THEN (te.payload->>'session_id')::uuid
        ELSE NULL::uuid
    END,
    NULL::uuid,
    left(te.event_type, 512),
    CASE
        WHEN te.payload IS NULL THEN NULL
        WHEN length(audit_redact_jsonb(te.payload)::text) > 4096 THEN '{"truncated":true}'::jsonb
        ELSE audit_redact_jsonb(te.payload)
    END,
    te.created_at,
    te.id::text
FROM task_events te
ON CONFLICT DO NOTHING;

INSERT INTO audit_events (
    workspace_id, source, event_type, actor_type,
    actor_user_id, actor_device_id, actor_agent_id,
    task_id, session_id, approval_id,
    summary, payload, occurred_at, source_id
)
SELECT
    a.workspace_id,
    'approval',
    CASE a.status
        WHEN 'pending'           THEN 'approval.created'
        WHEN 'approved'          THEN 'approval.approved'
        WHEN 'modified_approved' THEN 'approval.modified_approved'
        WHEN 'rejected'          THEN 'approval.rejected'
        WHEN 'expired'           THEN 'approval.expired'
        WHEN 'cancelled'         THEN 'approval.cancelled'
        ELSE 'approval.created'
    END,
    CASE
        WHEN a.status IN ('approved', 'modified_approved', 'rejected', 'expired', 'cancelled') THEN
            CASE
                WHEN a.decided_by_user_id IS NOT NULL   THEN 'user'
                WHEN a.decided_by_device_id IS NOT NULL THEN 'agent'
                ELSE 'system'
            END
        ELSE
            CASE
                WHEN a.requested_by_user_id IS NOT NULL   THEN 'user'
                WHEN a.requested_by_device_id IS NOT NULL THEN 'agent'
                ELSE 'system'
            END
    END,
    CASE
        WHEN a.status IN ('approved', 'modified_approved', 'rejected', 'expired', 'cancelled')
            THEN a.decided_by_user_id
        ELSE a.requested_by_user_id
    END,
    CASE
        WHEN a.status IN ('approved', 'modified_approved', 'rejected', 'expired', 'cancelled')
            THEN a.decided_by_device_id
        ELSE a.requested_by_device_id
    END,
    NULL::uuid,
    s.task_id,
    a.session_id,
    a.id,
    left(
        COALESCE(NULLIF(a.tool_name, ''), 'tool approval')
        || COALESCE(' : ' || NULLIF(a.risk_reason, ''), ''),
        256
    ),
    NULL::jsonb,
    COALESCE(a.decided_at, a.created_at),
    a.id::text
FROM tool_approvals a
LEFT JOIN sessions s
    ON s.id = a.session_id AND s.workspace_id = a.workspace_id
ON CONFLICT DO NOTHING;

-- +goose Down

DROP TABLE IF EXISTS audit_events CASCADE;
DROP FUNCTION IF EXISTS audit_redact_jsonb(JSONB, INT);
