-- ============================================================================
-- 00027: Fix token_usage JSON field names in usage snapshot dimensions
--
-- llmgw persists UsageRecord as input_tokens/output_tokens, while the 00020
-- snapshot capture function only read the legacy input/output keys, so token
-- counters in captured dimensions were always 0. Prefer the canonical keys and
-- fall back to the legacy keys for older rows.
-- ============================================================================

-- +goose Up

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
                    COALESCE(SUM(CASE WHEN jsonb_typeof(m.token_usage->'input_tokens') = 'number'
                                      THEN (m.token_usage->>'input_tokens')::bigint
                                      WHEN jsonb_typeof(m.token_usage->'input') = 'number'
                                      THEN (m.token_usage->>'input')::bigint ELSE 0 END), 0)::BIGINT AS input_tokens,
                    COALESCE(SUM(CASE WHEN jsonb_typeof(m.token_usage->'output_tokens') = 'number'
                                      THEN (m.token_usage->>'output_tokens')::bigint
                                      WHEN jsonb_typeof(m.token_usage->'output') = 'number'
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
