-- ============================================================================
-- 00020: Append-only usage-period snapshots
--
-- Budget rollover overwrites workspaces.budget_period_spent_usd at the month
-- boundary. Before that reset happens (settlement or streaming preflight, plus
-- an idle-workspace sweep), the old budget period is captured here so history
-- is never destroyed.
--
-- Accounting boundary
-- -------------------
-- Snapshots mirror AdminService.GetUsageSummary exactly so a historical read
-- from the snapshot matches a live re-aggregation of the same window:
--   * total_spent_usd / reserved_usd     -> sessions created in the window
--   * settled_message_cost_usd           -> messages with settled_at IS NOT NULL
--                                           and messages.created_at in the
--                                           window (created_at is the chosen
--                                           period boundary, matching the live
--                                           admin aggregation)
--   * delegation_*                       -> agent_delegations created in the
--                                           window, reported separately and
--                                           never added to total_spent_usd
-- A delegated child session carries its own sessions.spent_usd row, so it is
-- counted exactly once and delegation spend is informational only.
--
-- `dimensions` is optional bounded JSON (top 50 models/devices/agents plus the
-- UTC day buckets and the exact legacy budget_period_spent_usd that was
-- overwritten). It is not a per-row ledger.
--
-- RLS: workspace members can read their own snapshots; NULL global rows are
-- system-only (the table has no global rows today). Writes happen only through
-- the SECURITY DEFINER capture function or a system transaction, and the
-- table is append-only (UPDATE/DELETE trigger). The capture function relies on
-- the migration role being SUPERUSER/BYPASSRLS, which is already required for
-- the 00009 RLS helper functions.
-- ============================================================================

-- +goose Up

CREATE TABLE usage_period_snapshots (
    id                        UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id              UUID REFERENCES workspaces(id) ON DELETE CASCADE,
    period_kind               VARCHAR(32)  NOT NULL CHECK (period_kind IN (
                                  'calendar_month', 'budget_period'
                              )),
    period_start              TIMESTAMPTZ  NOT NULL,
    period_end                TIMESTAMPTZ  NOT NULL,
    total_spent_usd           NUMERIC(18,6) NOT NULL DEFAULT 0 CHECK (total_spent_usd >= 0),
    reserved_usd              NUMERIC(18,6) NOT NULL DEFAULT 0 CHECK (reserved_usd >= 0),
    settled_message_cost_usd  NUMERIC(18,6) NOT NULL DEFAULT 0 CHECK (settled_message_cost_usd >= 0),
    delegation_spent_usd      NUMERIC(18,6) NOT NULL DEFAULT 0 CHECK (delegation_spent_usd >= 0),
    delegation_reserved_usd   NUMERIC(18,6) NOT NULL DEFAULT 0 CHECK (delegation_reserved_usd >= 0),
    session_count             BIGINT       NOT NULL DEFAULT 0 CHECK (session_count >= 0),
    message_count             BIGINT       NOT NULL DEFAULT 0 CHECK (message_count >= 0),
    dimensions                JSONB,
    generated_at              TIMESTAMPTZ  NOT NULL DEFAULT now(),
    created_at                TIMESTAMPTZ  NOT NULL DEFAULT now(),
    CONSTRAINT chk_usage_period_snapshots_window CHECK (period_end > period_start)
);

-- Idempotence for concurrent settlement/preflight/sweep rollovers. The unique
-- constraint is the single source of truth: every capture path inserts with
-- ON CONFLICT DO NOTHING.
ALTER TABLE usage_period_snapshots
    ADD CONSTRAINT uq_usage_period_snapshots_period
    UNIQUE (workspace_id, period_kind, period_start, period_end);

CREATE INDEX idx_usage_period_snapshots_ws_start
    ON usage_period_snapshots (workspace_id, period_start DESC);

-- Append-only: rows can never be rewritten. DELETE is allowed only from a
-- system transaction (workspace deletion cascades its history away); ordinary
-- workspace writers can neither rewrite nor erase snapshots.
-- +goose StatementBegin
CREATE FUNCTION prevent_usage_period_snapshot_mutation() RETURNS TRIGGER
LANGUAGE plpgsql SET search_path = public, pg_temp AS $$
BEGIN
    IF TG_OP = 'DELETE' AND app_is_system() THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'usage_period_snapshots rows are append-only'
        USING ERRCODE = '23514';
END $$;
-- +goose StatementEnd

CREATE TRIGGER trg_usage_period_snapshots_immutable
    BEFORE UPDATE OR DELETE ON usage_period_snapshots
    FOR EACH ROW EXECUTE FUNCTION prevent_usage_period_snapshot_mutation();

-- RLS
ALTER TABLE usage_period_snapshots ENABLE ROW LEVEL SECURITY;
ALTER TABLE usage_period_snapshots FORCE ROW LEVEL SECURITY;

CREATE POLICY rls_usage_period_snapshots_select ON usage_period_snapshots
    FOR SELECT
    USING (
        app_is_system()
        OR (workspace_id IS NOT NULL AND app_can_read_workspace(workspace_id))
    );

-- Only system transactions may INSERT directly. The capture function below is
-- SECURITY DEFINER (owned by the migration role) and is the intended writer.
CREATE POLICY rls_usage_period_snapshots_insert ON usage_period_snapshots
    FOR INSERT
    WITH CHECK (app_is_system());

-- Capture the aggregate for one closed period and insert it idempotently.
-- Returns the existing/new snapshot id (NULL only when the period is invalid).
-- The caller supplies the legacy accumulator so the exact value overwritten by
-- rollover is preserved in dimensions.legacy_budget_period_spent_usd.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION usage_period_snapshot_capture(
    p_workspace_id UUID,
    p_period_kind TEXT,
    p_period_start TIMESTAMPTZ,
    p_period_end TIMESTAMPTZ,
    p_budget_period_spent_usd NUMERIC DEFAULT NULL
) RETURNS UUID
LANGUAGE plpgsql SECURITY DEFINER SET search_path = public, pg_temp AS $$
DECLARE
    v_id                 UUID;
    v_total_spent        NUMERIC(18,6);
    v_reserved           NUMERIC(18,6);
    v_settled_cost       NUMERIC(18,6);
    v_delegation_spent   NUMERIC(18,6);
    v_delegation_reserve NUMERIC(18,6);
    v_session_count      BIGINT;
    v_message_count      BIGINT;
    v_dimensions         JSONB;
BEGIN
    IF p_workspace_id IS NULL OR p_period_start IS NULL OR p_period_end IS NULL THEN
        RAISE EXCEPTION 'usage snapshot: workspace and period are required'
            USING ERRCODE = '22023';
    END IF;
    IF p_period_kind NOT IN ('calendar_month', 'budget_period') THEN
        RAISE EXCEPTION 'usage snapshot: unsupported period kind %', p_period_kind
            USING ERRCODE = '22023';
    END IF;
    IF p_period_end <= p_period_start THEN
        RAISE EXCEPTION 'usage snapshot: period_end must be after period_start'
            USING ERRCODE = '22023';
    END IF;

    IF NOT (app_is_system() OR app_can_read_workspace(p_workspace_id)) THEN
        RAISE EXCEPTION 'usage snapshot: workspace access denied'
            USING ERRCODE = '42501';
    END IF;

    -- Periodic captures may race with settlement/preflight; the unique key makes
    -- this a cheap no-op and returns the winner.
    SELECT s.id INTO v_id
    FROM usage_period_snapshots s
    WHERE s.workspace_id = p_workspace_id
      AND s.period_kind = p_period_kind
      AND s.period_start = p_period_start
      AND s.period_end = p_period_end;
    IF FOUND THEN
        RETURN v_id;
    END IF;

    SELECT
        COALESCE(SUM(x.spent_usd), 0)::NUMERIC(18,6),
        COALESCE(SUM(x.reserved_budget_usd), 0)::NUMERIC(18,6),
        count(*)::BIGINT
    INTO v_total_spent, v_reserved, v_session_count
    FROM sessions x
    WHERE x.workspace_id = p_workspace_id
      AND x.created_at >= p_period_start
      AND x.created_at < p_period_end;

    SELECT
        COALESCE(SUM(m.cost_usd), 0)::NUMERIC(18,6),
        count(*)::BIGINT
    INTO v_settled_cost, v_message_count
    FROM messages m
    INNER JOIN sessions x ON x.id = m.session_id
    WHERE x.workspace_id = p_workspace_id
      AND m.settled_at IS NOT NULL
      AND m.created_at >= p_period_start
      AND m.created_at < p_period_end;

    SELECT
        COALESCE(SUM(d.spent_usd), 0)::NUMERIC(18,6),
        COALESCE(SUM(d.reserved_budget_usd), 0)::NUMERIC(18,6)
    INTO v_delegation_spent, v_delegation_reserve
    FROM agent_delegations d
    WHERE d.workspace_id = p_workspace_id
      AND d.created_at >= p_period_start
      AND d.created_at < p_period_end;

    SELECT jsonb_build_object(
        'legacy_budget_period_spent_usd',
            to_jsonb(COALESCE(p_budget_period_spent_usd, 0)::NUMERIC(18,6)),
        'models', (
            SELECT COALESCE(jsonb_agg(to_jsonb(x) ORDER BY x.spent_usd DESC), '[]'::jsonb)
            FROM (
                SELECT
                    m.model_id,
                    SUM(m.cost_usd)::NUMERIC(18,6) AS spent_usd,
                    COALESCE(SUM(CASE WHEN jsonb_typeof(m.token_usage->'input') = 'number'
                                      THEN (m.token_usage->>'input')::bigint ELSE 0 END), 0)::BIGINT AS input_tokens,
                    COALESCE(SUM(CASE WHEN jsonb_typeof(m.token_usage->'output') = 'number'
                                      THEN (m.token_usage->>'output')::bigint ELSE 0 END), 0)::BIGINT AS output_tokens,
                    count(DISTINCT m.session_id)::BIGINT AS session_count
                FROM messages m
                INNER JOIN sessions x ON x.id = m.session_id
                WHERE x.workspace_id = p_workspace_id
                  AND m.settled_at IS NOT NULL
                  AND m.created_at >= p_period_start
                  AND m.created_at < p_period_end
                GROUP BY m.model_id
                ORDER BY SUM(m.cost_usd) DESC, m.model_id
                LIMIT 50
            ) x
        ),
        'devices', (
            SELECT COALESCE(jsonb_agg(to_jsonb(x) ORDER BY x.spent_usd DESC), '[]'::jsonb)
            FROM (
                SELECT
                    m.device_id,
                    SUM(m.cost_usd)::NUMERIC(18,6) AS spent_usd,
                    count(DISTINCT m.session_id)::BIGINT AS session_count
                FROM messages m
                INNER JOIN sessions x ON x.id = m.session_id
                WHERE x.workspace_id = p_workspace_id
                  AND m.settled_at IS NOT NULL
                  AND m.created_at >= p_period_start
                  AND m.created_at < p_period_end
                GROUP BY m.device_id
                ORDER BY SUM(m.cost_usd) DESC, m.device_id
                LIMIT 50
            ) x
        ),
        'agents', (
            SELECT COALESCE(jsonb_agg(to_jsonb(x) ORDER BY x.spent_usd DESC), '[]'::jsonb)
            FROM (
                SELECT
                    x.agent_id,
                    SUM(m.cost_usd)::NUMERIC(18,6) AS spent_usd,
                    count(DISTINCT m.session_id)::BIGINT AS session_count
                FROM messages m
                INNER JOIN sessions x ON x.id = m.session_id
                WHERE x.workspace_id = p_workspace_id
                  AND m.settled_at IS NOT NULL
                  AND m.created_at >= p_period_start
                  AND m.created_at < p_period_end
                GROUP BY x.agent_id
                ORDER BY SUM(m.cost_usd) DESC, x.agent_id
                LIMIT 50
            ) x
        ),
        'days', (
            SELECT COALESCE(jsonb_agg(to_jsonb(x) ORDER BY x.day ASC), '[]'::jsonb)
            FROM (
                SELECT
                    to_char(date_trunc('day', m.created_at AT TIME ZONE 'UTC'), 'YYYY-MM-DD') AS day,
                    SUM(m.cost_usd)::NUMERIC(18,6) AS spent_usd,
                    count(DISTINCT m.session_id)::BIGINT AS session_count
                FROM messages m
                INNER JOIN sessions x ON x.id = m.session_id
                WHERE x.workspace_id = p_workspace_id
                  AND m.settled_at IS NOT NULL
                  AND m.created_at >= p_period_start
                  AND m.created_at < p_period_end
                GROUP BY 1
                ORDER BY 1
                LIMIT 50
            ) x
        )
    ) INTO v_dimensions;

    INSERT INTO usage_period_snapshots (
        workspace_id, period_kind, period_start, period_end,
        total_spent_usd, reserved_usd, settled_message_cost_usd,
        delegation_spent_usd, delegation_reserved_usd,
        session_count, message_count, dimensions
    ) VALUES (
        p_workspace_id, p_period_kind, p_period_start, p_period_end,
        v_total_spent, v_reserved, v_settled_cost,
        v_delegation_spent, v_delegation_reserve,
        v_session_count, v_message_count, v_dimensions
    )
    ON CONFLICT (workspace_id, period_kind, period_start, period_end) DO NOTHING
    RETURNING id INTO v_id;

    IF v_id IS NULL THEN
        SELECT s.id INTO v_id
        FROM usage_period_snapshots s
        WHERE s.workspace_id = p_workspace_id
          AND s.period_kind = p_period_kind
          AND s.period_start = p_period_start
          AND s.period_end = p_period_end;
    END IF;

    RETURN v_id;
END $$;
-- +goose StatementEnd

-- +goose Down

DROP FUNCTION IF EXISTS usage_period_snapshot_capture(UUID, TEXT, TIMESTAMPTZ, TIMESTAMPTZ, NUMERIC);
DROP TABLE IF EXISTS usage_period_snapshots CASCADE;
DROP FUNCTION IF EXISTS prevent_usage_period_snapshot_mutation();
