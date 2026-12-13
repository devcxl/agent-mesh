-- ============================================================================
-- 00018: Durable notification delivery attempt history
--
-- Every approval-batch dispatch and every synchronous channel test leaves one
-- append-only row per channel per attempt. The row starts as `pending`, moves
-- to `sending` before the network call, and is finalized as `delivered`,
-- `failed`, or `dead_letter` after it. Only the finalization columns are
-- mutable; a trigger rejects any rewrite of the identity columns so history
-- cannot be silently re-pointed at another channel/workspace.
--
-- Privacy: the table never stores channel config, endpoints, chat ids, email
-- addresses, secret material, or notification bodies. `recipient_hint` is a
-- masked "channel type + channel name" label only, and `error_redacted` is
-- already redacted by the recorder.
--
-- RLS: a row is readable by its owner (user_id = app_current_user_id()), by any
-- member of its workspace (app_can_read_workspace(workspace_id)), and by system
-- transactions. Global (NULL workspace) rows are system-only. Writes are
-- system/app only; there is no DELETE policy, so application roles can never
-- erase history. Retention is not implemented yet (see admin-console docs).
-- ============================================================================

-- +goose Up

CREATE TABLE notification_deliveries (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id    UUID REFERENCES workspaces(id) ON DELETE CASCADE,
    channel_id      UUID REFERENCES notification_channels(id) ON DELETE SET NULL,
    -- Snapshot of the channel label at attempt time. The channel row may later
    -- be deleted or hidden from a workspace member by its self-only RLS, so the
    -- delivery history keeps the label itself.
    channel_type    VARCHAR(32)  NOT NULL,
    channel_name    VARCHAR(128) NOT NULL DEFAULT '',
    user_id         UUID REFERENCES users(id) ON DELETE SET NULL,
    device_id       UUID REFERENCES devices(id) ON DELETE SET NULL,
    event_type      VARCHAR(64)  NOT NULL,
    approval_batch_id UUID,
    approval_id     UUID,
    delivery_key    VARCHAR(160) NOT NULL,
    attempt         SMALLINT     NOT NULL DEFAULT 1 CHECK (attempt >= 1),
    status          VARCHAR(16)  NOT NULL CHECK (status IN (
                        'pending', 'sending', 'delivered', 'failed', 'dead_letter'
                    )),
    http_status     SMALLINT     CHECK (http_status IS NULL OR http_status BETWEEN 100 AND 599),
    error_code      VARCHAR(64),
    error_redacted  TEXT,
    duration_ms     INTEGER      CHECK (duration_ms IS NULL OR duration_ms >= 0),
    recipient_hint  VARCHAR(160) NOT NULL DEFAULT '',
    next_retry_at   TIMESTAMPTZ,
    created_at      TIMESTAMPTZ  NOT NULL DEFAULT now(),
    finished_at     TIMESTAMPTZ,
    CONSTRAINT chk_notification_deliveries_finished
        CHECK (status NOT IN ('delivered', 'failed', 'dead_letter') OR finished_at IS NOT NULL)
);

CREATE INDEX idx_notification_deliveries_ws_created
    ON notification_deliveries (workspace_id, created_at DESC);

CREATE INDEX idx_notification_deliveries_channel_created
    ON notification_deliveries (channel_id, created_at DESC);

CREATE INDEX idx_notification_deliveries_retry
    ON notification_deliveries (status, next_retry_at);

-- Identity/audit columns are immutable after INSERT. Only the delivery outcome
-- (status, http status, redacted error, duration, retry hint, finish time) may
-- transition in place.
-- +goose StatementBegin
CREATE FUNCTION prevent_notification_delivery_identity_change() RETURNS TRIGGER
LANGUAGE plpgsql SET search_path = public, pg_temp AS $$
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id
       OR (NEW.workspace_id IS NOT NULL AND NEW.workspace_id IS DISTINCT FROM OLD.workspace_id)
       OR (NEW.channel_id IS NOT NULL AND NEW.channel_id IS DISTINCT FROM OLD.channel_id)
       OR (NEW.user_id IS NOT NULL AND NEW.user_id IS DISTINCT FROM OLD.user_id)
       OR (NEW.device_id IS NOT NULL AND NEW.device_id IS DISTINCT FROM OLD.device_id)
       OR NEW.event_type IS DISTINCT FROM OLD.event_type
       OR NEW.approval_batch_id IS DISTINCT FROM OLD.approval_batch_id
       OR NEW.approval_id IS DISTINCT FROM OLD.approval_id
       OR NEW.delivery_key IS DISTINCT FROM OLD.delivery_key
       OR NEW.attempt IS DISTINCT FROM OLD.attempt
       OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'notification_deliveries rows are append-only; delivery identity is immutable'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END $$;
-- +goose StatementEnd

CREATE TRIGGER trg_notification_deliveries_immutable_identity
    BEFORE UPDATE ON notification_deliveries
    FOR EACH ROW EXECUTE FUNCTION prevent_notification_delivery_identity_change();

-- RLS
ALTER TABLE notification_deliveries ENABLE ROW LEVEL SECURITY;
ALTER TABLE notification_deliveries FORCE ROW LEVEL SECURITY;

CREATE POLICY rls_notification_deliveries_select ON notification_deliveries
    FOR SELECT
    USING (
        app_is_system()
        OR (user_id IS NOT NULL AND user_id = app_current_user_id())
        OR (workspace_id IS NOT NULL AND app_can_read_workspace(workspace_id))
    );

CREATE POLICY rls_notification_deliveries_insert ON notification_deliveries
    FOR INSERT
    WITH CHECK (
        app_is_system()
        OR (user_id IS NOT NULL AND user_id = app_current_user_id())
    );

CREATE POLICY rls_notification_deliveries_update ON notification_deliveries
    FOR UPDATE
    USING (
        app_is_system()
        OR (user_id IS NOT NULL AND user_id = app_current_user_id())
    )
    WITH CHECK (
        app_is_system()
        OR (user_id IS NOT NULL AND user_id = app_current_user_id())
    );

-- +goose Down

DROP TABLE IF EXISTS notification_deliveries CASCADE;
DROP FUNCTION IF EXISTS prevent_notification_delivery_identity_change();
