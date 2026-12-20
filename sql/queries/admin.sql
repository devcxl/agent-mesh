-- Admin console Phase A queries (issue #123).
--
-- These queries back AdminService reads and the AuthService workspace
-- update/archive mutations. Every caller re-checks RBAC in the app layer:
-- workspace_members has self-only RLS (rosters need a system tx), while
-- devices/device_endpoints/users/model_* have no RLS at all and are gated by
-- explicit membership/system-admin checks plus workspace-scoped joins.

-- ============================================================================
-- Workspace mutation (owner/admin enforced by the caller)
-- ============================================================================

-- name: AdminGetWorkspaceForUpdate :one
SELECT
    id, name, description, repo_url, default_branch, git_secret_id,
    system_prompt, settings, status, created_at, updated_at,
    owner_user_id, workspace_mode, tag_vocab_version, monthly_budget_usd,
    budget_period_start, budget_period_spent_usd, max_concurrent_sessions
FROM workspaces
WHERE id = $1
FOR UPDATE;

-- name: AdminUpdateWorkspace :one
UPDATE workspaces
SET name                    = $2,
    description             = $3,
    repo_url                = $4,
    default_branch          = $5,
    git_secret_id           = $6,
    system_prompt           = $7,
    settings                = $8,
    workspace_mode          = $9,
    monthly_budget_usd      = $10,
    max_concurrent_sessions = $11,
    updated_at              = now()
WHERE id = $1
RETURNING
    id, name, description, repo_url, default_branch, git_secret_id,
    system_prompt, settings, status, created_at, updated_at,
    owner_user_id, workspace_mode, tag_vocab_version, monthly_budget_usd,
    budget_period_start, budget_period_spent_usd, max_concurrent_sessions;

-- name: AdminSetWorkspaceStatus :one
UPDATE workspaces
SET status     = $2,
    updated_at = now()
WHERE id = $1
RETURNING
    id, name, description, repo_url, default_branch, git_secret_id,
    system_prompt, settings, status, created_at, updated_at,
    owner_user_id, workspace_mode, tag_vocab_version, monthly_budget_usd,
    budget_period_start, budget_period_spent_usd, max_concurrent_sessions;

-- name: AdminCountNonTerminalSessions :one
SELECT count(*)::bigint
FROM sessions
WHERE workspace_id = $1
  AND status IN ('queued', 'active', 'waiting_approval', 'paused');

-- ============================================================================
-- Workspace members (requires system tx; RLS select is self-only)
-- ============================================================================

-- name: AdminGetWorkspaceMemberRole :one
SELECT role
FROM workspace_members
WHERE workspace_id = $1
  AND user_id = $2;

-- name: AdminListWorkspaceMembers :many
SELECT
    wm.user_id,
    COALESCE(u.email, '')::text AS email,
    u.display_name,
    wm.role,
    wm.created_at
FROM workspace_members wm
INNER JOIN users u ON u.id = wm.user_id
WHERE wm.workspace_id = sqlc.arg(workspace_id)
  AND (
      sqlc.narg(query)::text IS NULL
      OR u.email ILIKE '%' || sqlc.narg(query)::text || '%'
      OR u.display_name ILIKE '%' || sqlc.narg(query)::text || '%'
  )
ORDER BY wm.created_at ASC, wm.user_id ASC
LIMIT sqlc.arg(page_limit)
OFFSET sqlc.arg(page_offset);

-- name: AdminCountWorkspaceMembers :one
SELECT count(*)::bigint
FROM workspace_members wm
INNER JOIN users u ON u.id = wm.user_id
WHERE wm.workspace_id = sqlc.arg(workspace_id)
  AND (
      sqlc.narg(query)::text IS NULL
      OR u.email ILIKE '%' || sqlc.narg(query)::text || '%'
      OR u.display_name ILIKE '%' || sqlc.narg(query)::text || '%'
  );

-- ============================================================================
-- System users (no RLS; caller must be system owner/admin)
-- ============================================================================

-- name: AdminListUsers :many
SELECT
    id,
    COALESCE(email, '')::text AS email,
    display_name,
    system_role,
    status,
    auth_provider,
    created_at
FROM users
WHERE (
        sqlc.narg(query)::text IS NULL
        OR email ILIKE '%' || sqlc.narg(query)::text || '%'
        OR display_name ILIKE '%' || sqlc.narg(query)::text || '%'
    )
  AND (sqlc.narg(system_role)::text IS NULL OR system_role = sqlc.narg(system_role)::text)
  AND (sqlc.narg(status)::text IS NULL OR status = sqlc.narg(status)::text)
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(page_limit)
OFFSET sqlc.arg(page_offset);

-- name: AdminCountUsers :one
SELECT count(*)::bigint
FROM users
WHERE (
        sqlc.narg(query)::text IS NULL
        OR email ILIKE '%' || sqlc.narg(query)::text || '%'
        OR display_name ILIKE '%' || sqlc.narg(query)::text || '%'
    )
  AND (sqlc.narg(system_role)::text IS NULL OR system_role = sqlc.narg(system_role)::text)
  AND (sqlc.narg(status)::text IS NULL OR status = sqlc.narg(status)::text);

-- ============================================================================
-- Devices granted to a workspace (devices/endpoints have no RLS)
-- ============================================================================

-- name: AdminListDevicesByWorkspace :many
SELECT
    d.id,
    d.name,
    d.device_type,
    d.acl_role,
    d.status,
    d.owner_user_id,
    d.last_seen_at,
    d.wg_ip,
    d.wg_last_handshake_at,
    d.protocol_version,
    d.supported_builtin_keys,
    d.created_at,
    d.updated_at
FROM devices d
INNER JOIN device_workspaces dw
    ON dw.device_id = d.id
   AND dw.workspace_id = sqlc.arg(workspace_id)
WHERE (sqlc.arg(include_revoked)::boolean OR d.status <> 'revoked')
  AND (sqlc.narg(status)::text IS NULL OR d.status = sqlc.narg(status)::text)
ORDER BY d.created_at ASC, d.id ASC
LIMIT sqlc.arg(page_limit)
OFFSET sqlc.arg(page_offset);

-- name: AdminCountDevicesByWorkspace :one
SELECT count(*)::bigint
FROM devices d
INNER JOIN device_workspaces dw
    ON dw.device_id = d.id
   AND dw.workspace_id = sqlc.arg(workspace_id)
WHERE (sqlc.arg(include_revoked)::boolean OR d.status <> 'revoked')
  AND (sqlc.narg(status)::text IS NULL OR d.status = sqlc.narg(status)::text);

-- name: AdminListDeviceGrants :many
SELECT
    device_id,
    workspace_id,
    access_mode
FROM device_workspaces
WHERE device_id = ANY(sqlc.arg(device_ids)::uuid[])
  AND workspace_id = sqlc.arg(workspace_id)
ORDER BY device_id ASC;

-- name: AdminListDeviceEndpoints :many
SELECT
    de.device_id,
    de.service_type,
    de.protocol,
    de.port,
    de.health_status,
    de.last_health_check_at
FROM device_endpoints de
INNER JOIN device_workspaces dw
    ON dw.device_id = de.device_id
   AND dw.workspace_id = sqlc.arg(workspace_id)
WHERE de.device_id = ANY(sqlc.arg(device_ids)::uuid[])
ORDER BY de.device_id ASC, de.port ASC, de.base_path ASC;

-- ============================================================================
-- Agents (RLS already scopes workspace + global rows; reads only)
-- ============================================================================

-- name: AdminListAgents :many
SELECT
    a.id,
    a.workspace_id,
    a.name,
    a.role_type,
    a.model_id,
    m.display_name AS model_display_name,
    a.system_prompt,
    a.is_default,
    a.max_steps,
    a.default_budget_usd,
    a.created_at,
    a.updated_at
FROM agents a
INNER JOIN models m ON m.id = a.model_id
WHERE a.workspace_id = sqlc.arg(workspace_id)
   OR (sqlc.arg(include_global)::boolean AND a.workspace_id IS NULL)
ORDER BY (a.workspace_id IS NULL) ASC, a.name ASC, a.id ASC
LIMIT sqlc.arg(page_limit)
OFFSET sqlc.arg(page_offset);

-- name: AdminCountAgents :one
SELECT count(*)::bigint
FROM agents a
WHERE a.workspace_id = sqlc.arg(workspace_id)
   OR (sqlc.arg(include_global)::boolean AND a.workspace_id IS NULL);

-- name: AdminListAgentToolKeys :many
SELECT
    at.agent_id,
    t.builtin_key
FROM agent_tools at
INNER JOIN tools t ON t.id = at.tool_id
WHERE at.agent_id = ANY(sqlc.arg(agent_ids)::uuid[])
  AND t.builtin_key IS NOT NULL
ORDER BY at.agent_id ASC, t.builtin_key ASC;

-- ============================================================================
-- Usage / cost reporting (Phase B1)
--
-- Accounting rules:
--   * total_spent_usd is SUM(sessions.spent_usd) for sessions created in the
--     window. Child sessions of a delegation carry their own spend, so
--     delegation spend is reported separately and never added on top.
--   * Message-level cost (settled_at IS NOT NULL) drives model/device/day/agent
--     series and the settled message count; session rows drive session_count.
--   * Reserved budget comes from sessions.reserved_budget_usd and
--     agent_delegations.reserved_budget_usd.
--   * Every query filters workspace_id explicitly; RLS is the second gate.
-- ============================================================================

-- name: AdminUsageWorkspaceBudget :one
SELECT
    id,
    monthly_budget_usd,
    budget_period_start,
    budget_period_spent_usd
FROM workspaces
WHERE id = sqlc.arg(workspace_id)::uuid;

-- name: AdminUsageSessionTotals :one
SELECT
    COALESCE(SUM(s.spent_usd), 0)::numeric             AS spent_usd,
    COALESCE(SUM(s.reserved_budget_usd), 0)::numeric   AS reserved_usd,
    count(*)::bigint                                   AS session_count
FROM sessions s
WHERE s.workspace_id = sqlc.arg(workspace_id)::uuid
  AND s.created_at >= sqlc.arg(period_start)::timestamptz
  AND s.created_at < sqlc.arg(period_end)::timestamptz;

-- name: AdminUsageMessageTotals :one
SELECT
    COALESCE(SUM(m.cost_usd), 0)::numeric AS cost_usd,
    count(*)::bigint                      AS message_count
FROM messages m
INNER JOIN sessions s ON s.id = m.session_id
WHERE s.workspace_id = sqlc.arg(workspace_id)::uuid
  AND m.settled_at IS NOT NULL
  AND m.created_at >= sqlc.arg(period_start)::timestamptz
  AND m.created_at < sqlc.arg(period_end)::timestamptz;

-- name: AdminUsageDelegationTotals :one
SELECT
    COALESCE(SUM(d.spent_usd), 0)::numeric           AS spent_usd,
    COALESCE(SUM(d.reserved_budget_usd), 0)::numeric AS reserved_usd
FROM agent_delegations d
WHERE d.workspace_id = sqlc.arg(workspace_id)::uuid
  AND d.created_at >= sqlc.arg(period_start)::timestamptz
  AND d.created_at < sqlc.arg(period_end)::timestamptz;

-- ============================================================================
-- Usage-period snapshots (#141)
-- ============================================================================

-- Exact closed-period snapshot lookup used by GetUsageSummary for historical
-- reads. The caller still enforces workspace membership and system/admin scope.
-- name: AdminGetUsageSnapshot :one
SELECT
    s.id,
    s.workspace_id,
    s.period_kind,
    s.period_start,
    s.period_end,
    s.total_spent_usd,
    s.reserved_usd,
    s.settled_message_cost_usd,
    s.delegation_spent_usd,
    s.delegation_reserved_usd,
    s.session_count,
    s.message_count,
    s.dimensions,
    s.generated_at,
    s.created_at
FROM usage_period_snapshots s
WHERE s.workspace_id = sqlc.arg(workspace_id)::uuid
  AND s.period_kind = sqlc.arg(period_kind)::text
  AND s.period_start = sqlc.arg(period_start)::timestamptz
  AND s.period_end = sqlc.arg(period_end)::timestamptz;

-- name: AdminListUsageSnapshots :many
SELECT
    s.id,
    s.workspace_id,
    s.period_kind,
    s.period_start,
    s.period_end,
    s.total_spent_usd,
    s.reserved_usd,
    s.settled_message_cost_usd,
    s.delegation_spent_usd,
    s.delegation_reserved_usd,
    s.session_count,
    s.message_count,
    s.dimensions,
    s.generated_at,
    s.created_at
FROM usage_period_snapshots s
WHERE s.workspace_id = sqlc.arg(workspace_id)::uuid
  AND (sqlc.narg(from_ts)::timestamptz IS NULL OR s.period_start >= sqlc.narg(from_ts)::timestamptz)
  AND (sqlc.narg(to_ts)::timestamptz IS NULL OR s.period_end <= sqlc.narg(to_ts)::timestamptz)
ORDER BY s.period_start DESC, s.id DESC
LIMIT sqlc.arg(page_limit)
OFFSET sqlc.arg(page_offset);

-- name: AdminCountUsageSnapshots :one
SELECT count(*)::bigint
FROM usage_period_snapshots s
WHERE s.workspace_id = sqlc.arg(workspace_id)::uuid
  AND (sqlc.narg(from_ts)::timestamptz IS NULL OR s.period_start >= sqlc.narg(from_ts)::timestamptz)
  AND (sqlc.narg(to_ts)::timestamptz IS NULL OR s.period_end <= sqlc.narg(to_ts)::timestamptz);

-- Idle workspaces whose budget period is behind the current calendar month and
-- which have not been captured yet. The NOT EXISTS keeps every sweep pass
-- bounded: a captured workspace never appears again for the same start.
-- name: AdminWorkspacesNeedingUsageSnapshot :many
SELECT
    w.id,
    w.budget_period_start,
    w.budget_period_spent_usd
FROM workspaces w
WHERE w.status <> 'deleted'
  AND w.budget_period_start < date_trunc('month', now())
  AND NOT EXISTS (
      SELECT 1
      FROM usage_period_snapshots s
      WHERE s.workspace_id = w.id
        AND s.period_kind = 'budget_period'
        AND s.period_start = w.budget_period_start
  )
ORDER BY w.budget_period_start ASC, w.id ASC
LIMIT sqlc.arg(batch_size)::integer;

-- name: AdminCaptureUsageSnapshot :one
SELECT usage_period_snapshot_capture(
    sqlc.arg(workspace_id)::uuid,
    sqlc.arg(period_kind)::text,
    sqlc.arg(period_start)::timestamptz,
    sqlc.arg(period_end)::timestamptz,
    sqlc.narg(budget_period_spent_usd)::numeric
) AS id;

-- Shared series projection for model/device/agent/day. The grouping column and
-- ordering are supplied by each query; token counters tolerate non-numeric
-- token_usage payloads by ignoring them.
-- name: AdminUsageSeriesByModel :many
SELECT
    m.model_id AS key_id,
    COALESCE(SUM(m.cost_usd), 0)::numeric AS spent_usd,
    COALESCE(SUM(
        CASE WHEN jsonb_typeof(m.token_usage->'input_tokens') = 'number'
             THEN (m.token_usage->>'input_tokens')::bigint
             WHEN jsonb_typeof(m.token_usage->'input') = 'number'
             THEN (m.token_usage->>'input')::bigint ELSE 0 END
    ), 0)::bigint AS input_tokens,
    COALESCE(SUM(
        CASE WHEN jsonb_typeof(m.token_usage->'output_tokens') = 'number'
             THEN (m.token_usage->>'output_tokens')::bigint
             WHEN jsonb_typeof(m.token_usage->'output') = 'number'
             THEN (m.token_usage->>'output')::bigint ELSE 0 END
    ), 0)::bigint AS output_tokens,
    count(DISTINCT m.session_id)::bigint AS session_count
FROM messages m
INNER JOIN sessions s ON s.id = m.session_id
WHERE s.workspace_id = sqlc.arg(workspace_id)::uuid
  AND m.settled_at IS NOT NULL
  AND m.created_at >= sqlc.arg(period_start)::timestamptz
  AND m.created_at < sqlc.arg(period_end)::timestamptz
GROUP BY m.model_id
ORDER BY spent_usd DESC, m.model_id ASC
LIMIT sqlc.arg(limit_count)::integer;

-- name: AdminUsageSeriesByDevice :many
SELECT
    m.device_id AS key_id,
    COALESCE(SUM(m.cost_usd), 0)::numeric AS spent_usd,
    COALESCE(SUM(
        CASE WHEN jsonb_typeof(m.token_usage->'input_tokens') = 'number'
             THEN (m.token_usage->>'input_tokens')::bigint
             WHEN jsonb_typeof(m.token_usage->'input') = 'number'
             THEN (m.token_usage->>'input')::bigint ELSE 0 END
    ), 0)::bigint AS input_tokens,
    COALESCE(SUM(
        CASE WHEN jsonb_typeof(m.token_usage->'output_tokens') = 'number'
             THEN (m.token_usage->>'output_tokens')::bigint
             WHEN jsonb_typeof(m.token_usage->'output') = 'number'
             THEN (m.token_usage->>'output')::bigint ELSE 0 END
    ), 0)::bigint AS output_tokens,
    count(DISTINCT m.session_id)::bigint AS session_count
FROM messages m
INNER JOIN sessions s ON s.id = m.session_id
WHERE s.workspace_id = sqlc.arg(workspace_id)::uuid
  AND m.settled_at IS NOT NULL
  AND m.created_at >= sqlc.arg(period_start)::timestamptz
  AND m.created_at < sqlc.arg(period_end)::timestamptz
GROUP BY m.device_id
ORDER BY spent_usd DESC, m.device_id ASC
LIMIT sqlc.arg(limit_count)::integer;

-- name: AdminUsageSeriesByAgent :many
SELECT
    s.agent_id AS key_id,
    COALESCE(SUM(m.cost_usd), 0)::numeric AS spent_usd,
    COALESCE(SUM(
        CASE WHEN jsonb_typeof(m.token_usage->'input_tokens') = 'number'
             THEN (m.token_usage->>'input_tokens')::bigint
             WHEN jsonb_typeof(m.token_usage->'input') = 'number'
             THEN (m.token_usage->>'input')::bigint ELSE 0 END
    ), 0)::bigint AS input_tokens,
    COALESCE(SUM(
        CASE WHEN jsonb_typeof(m.token_usage->'output_tokens') = 'number'
             THEN (m.token_usage->>'output_tokens')::bigint
             WHEN jsonb_typeof(m.token_usage->'output') = 'number'
             THEN (m.token_usage->>'output')::bigint ELSE 0 END
    ), 0)::bigint AS output_tokens,
    count(DISTINCT m.session_id)::bigint AS session_count
FROM messages m
INNER JOIN sessions s ON s.id = m.session_id
WHERE s.workspace_id = sqlc.arg(workspace_id)::uuid
  AND m.settled_at IS NOT NULL
  AND m.created_at >= sqlc.arg(period_start)::timestamptz
  AND m.created_at < sqlc.arg(period_end)::timestamptz
GROUP BY s.agent_id
ORDER BY spent_usd DESC, s.agent_id ASC
LIMIT sqlc.arg(limit_count)::integer;

-- name: AdminUsageSeriesByDay :many
SELECT
    to_char(date_trunc('day', m.created_at AT TIME ZONE 'UTC'), 'YYYY-MM-DD') AS key_text,
    COALESCE(SUM(m.cost_usd), 0)::numeric AS spent_usd,
    COALESCE(SUM(
        CASE WHEN jsonb_typeof(m.token_usage->'input_tokens') = 'number'
             THEN (m.token_usage->>'input_tokens')::bigint
             WHEN jsonb_typeof(m.token_usage->'input') = 'number'
             THEN (m.token_usage->>'input')::bigint ELSE 0 END
    ), 0)::bigint AS input_tokens,
    COALESCE(SUM(
        CASE WHEN jsonb_typeof(m.token_usage->'output_tokens') = 'number'
             THEN (m.token_usage->>'output_tokens')::bigint
             WHEN jsonb_typeof(m.token_usage->'output') = 'number'
             THEN (m.token_usage->>'output')::bigint ELSE 0 END
    ), 0)::bigint AS output_tokens,
    count(DISTINCT m.session_id)::bigint AS session_count
FROM messages m
INNER JOIN sessions s ON s.id = m.session_id
WHERE s.workspace_id = sqlc.arg(workspace_id)::uuid
  AND m.settled_at IS NOT NULL
  AND m.created_at >= sqlc.arg(period_start)::timestamptz
  AND m.created_at < sqlc.arg(period_end)::timestamptz
GROUP BY 1
ORDER BY 1 ASC
LIMIT sqlc.arg(limit_count)::integer;

-- Unified record feed. Session rows project session budget/spend, message rows
-- project settled cost and token counters, delegation rows project the
-- delegation budget. Columns are NULL/0 where a kind has no equivalent.
-- name: AdminListUsageRecords :many
WITH usage_records AS (
    SELECT
        'session'::text        AS kind,
        s.id                   AS id,
        s.created_at           AS created_at,
        s.updated_at           AS updated_at,
        s.id                   AS session_id,
        s.agent_id             AS agent_id,
        NULL::uuid             AS model_id,
        s.device_id            AS device_id,
        NULL::text             AS role,
        s.status               AS status,
        s.spent_usd            AS spent_usd,
        s.reserved_budget_usd  AS reserved_usd,
        NULL::numeric          AS budget_limit_usd,
        NULL::numeric          AS cost_usd,
        s.max_budget_usd       AS max_budget_usd,
        NULL::timestamptz      AS settled_at,
        NULL::timestamptz      AS completed_at,
        0::bigint              AS input_tokens,
        0::bigint              AS output_tokens,
        NULL::uuid             AS source_agent_id,
        NULL::uuid             AS target_agent_id,
        NULL::uuid             AS child_session_id
    FROM sessions s
    WHERE s.workspace_id = sqlc.arg(workspace_id)::uuid
      AND s.created_at >= COALESCE(sqlc.narg(from_ts)::timestamptz, '-infinity'::timestamptz)
      AND s.created_at < COALESCE(sqlc.narg(to_ts)::timestamptz, 'infinity'::timestamptz)
      AND (sqlc.narg(session_id)::uuid IS NULL OR s.id = sqlc.narg(session_id)::uuid)
      AND (sqlc.narg(agent_id)::uuid IS NULL OR s.agent_id = sqlc.narg(agent_id)::uuid)

    UNION ALL

    SELECT
        'message'::text,
        m.id,
        m.created_at,
        NULL::timestamptz,
        m.session_id,
        NULL::uuid,
        m.model_id,
        m.device_id,
        m.role,
        m.status,
        NULL::numeric,
        NULL::numeric,
        NULL::numeric,
        m.cost_usd,
        NULL::numeric,
        m.settled_at,
        NULL::timestamptz,
        CASE WHEN jsonb_typeof(m.token_usage->'input_tokens') = 'number'
             THEN (m.token_usage->>'input_tokens')::bigint
             WHEN jsonb_typeof(m.token_usage->'input') = 'number'
             THEN (m.token_usage->>'input')::bigint ELSE 0 END,
        CASE WHEN jsonb_typeof(m.token_usage->'output_tokens') = 'number'
             THEN (m.token_usage->>'output_tokens')::bigint
             WHEN jsonb_typeof(m.token_usage->'output') = 'number'
             THEN (m.token_usage->>'output')::bigint ELSE 0 END,
        NULL::uuid,
        NULL::uuid,
        NULL::uuid
    FROM messages m
    INNER JOIN sessions s ON s.id = m.session_id
    WHERE s.workspace_id = sqlc.arg(workspace_id)::uuid
      AND m.created_at >= COALESCE(sqlc.narg(from_ts)::timestamptz, '-infinity'::timestamptz)
      AND m.created_at < COALESCE(sqlc.narg(to_ts)::timestamptz, 'infinity'::timestamptz)
      AND (sqlc.narg(session_id)::uuid IS NULL OR m.session_id = sqlc.narg(session_id)::uuid)
      AND (sqlc.narg(agent_id)::uuid IS NULL OR s.agent_id = sqlc.narg(agent_id)::uuid)

    UNION ALL

    SELECT
        'delegation'::text,
        d.id,
        d.created_at,
        NULL::timestamptz,
        d.parent_session_id,
        NULL::uuid,
        NULL::uuid,
        NULL::uuid,
        NULL::text,
        d.status,
        d.spent_usd,
        d.reserved_budget_usd,
        d.budget_limit_usd,
        NULL::numeric,
        NULL::numeric,
        NULL::timestamptz,
        d.completed_at,
        0::bigint,
        0::bigint,
        d.source_agent_id,
        d.target_agent_id,
        d.child_session_id
    FROM agent_delegations d
    WHERE d.workspace_id = sqlc.arg(workspace_id)::uuid
      AND d.created_at >= COALESCE(sqlc.narg(from_ts)::timestamptz, '-infinity'::timestamptz)
      AND d.created_at < COALESCE(sqlc.narg(to_ts)::timestamptz, 'infinity'::timestamptz)
      AND (
          sqlc.narg(session_id)::uuid IS NULL
          OR d.parent_session_id = sqlc.narg(session_id)::uuid
          OR d.child_session_id = sqlc.narg(session_id)::uuid
      )
      AND (
          sqlc.narg(agent_id)::uuid IS NULL
          OR d.source_agent_id = sqlc.narg(agent_id)::uuid
          OR d.target_agent_id = sqlc.narg(agent_id)::uuid
      )
)
SELECT *
FROM usage_records
WHERE (sqlc.narg(kind)::text IS NULL OR kind = sqlc.narg(kind)::text)
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(page_limit)
OFFSET sqlc.arg(page_offset);

-- name: AdminCountUsageSessionRecords :one
SELECT count(*)::bigint
FROM sessions s
WHERE s.workspace_id = sqlc.arg(workspace_id)::uuid
  AND s.created_at >= COALESCE(sqlc.narg(from_ts)::timestamptz, '-infinity'::timestamptz)
  AND s.created_at < COALESCE(sqlc.narg(to_ts)::timestamptz, 'infinity'::timestamptz)
  AND (sqlc.narg(session_id)::uuid IS NULL OR s.id = sqlc.narg(session_id)::uuid)
  AND (sqlc.narg(agent_id)::uuid IS NULL OR s.agent_id = sqlc.narg(agent_id)::uuid);

-- name: AdminCountUsageMessageRecords :one
SELECT count(*)::bigint
FROM messages m
INNER JOIN sessions s ON s.id = m.session_id
WHERE s.workspace_id = sqlc.arg(workspace_id)::uuid
  AND m.created_at >= COALESCE(sqlc.narg(from_ts)::timestamptz, '-infinity'::timestamptz)
  AND m.created_at < COALESCE(sqlc.narg(to_ts)::timestamptz, 'infinity'::timestamptz)
  AND (sqlc.narg(session_id)::uuid IS NULL OR m.session_id = sqlc.narg(session_id)::uuid)
  AND (sqlc.narg(agent_id)::uuid IS NULL OR s.agent_id = sqlc.narg(agent_id)::uuid);

-- name: AdminCountUsageDelegationRecords :one
SELECT count(*)::bigint
FROM agent_delegations d
WHERE d.workspace_id = sqlc.arg(workspace_id)::uuid
  AND d.created_at >= COALESCE(sqlc.narg(from_ts)::timestamptz, '-infinity'::timestamptz)
  AND d.created_at < COALESCE(sqlc.narg(to_ts)::timestamptz, 'infinity'::timestamptz)
  AND (
      sqlc.narg(session_id)::uuid IS NULL
      OR d.parent_session_id = sqlc.narg(session_id)::uuid
      OR d.child_session_id = sqlc.narg(session_id)::uuid
  )
  AND (
      sqlc.narg(agent_id)::uuid IS NULL
      OR d.source_agent_id = sqlc.narg(agent_id)::uuid
      OR d.target_agent_id = sqlc.narg(agent_id)::uuid
  );

-- ============================================================================
-- Memory management (Phase B1)
--
-- Workspace reads require membership (enforced in the admin package); global
-- reads require a system owner/admin and run under a system transaction. The
-- `*Active*` variants keep the partial idx_memories_active_scope predicate
-- usable; `*All*` variants expose superseded/expired rows for audit only.
-- ============================================================================

-- name: AdminListWorkspaceMemories :many
SELECT
    sqlc.embed(m),
    (m.embedding IS NOT NULL)::boolean AS has_embedding
FROM memories m
WHERE (m.workspace_id = sqlc.arg(workspace_id)::uuid OR (sqlc.arg(include_global)::boolean AND m.workspace_id IS NULL))
  AND m.superseded_by_id IS NULL
  AND (m.expires_at IS NULL OR m.expires_at > clock_timestamp())
  AND (sqlc.narg(memory_type)::text IS NULL OR m.memory_type = sqlc.narg(memory_type)::text)
  AND (sqlc.narg(trust_level)::text IS NULL OR m.trust_level = sqlc.narg(trust_level)::text)
  AND (sqlc.narg(query)::text IS NULL OR m.content ILIKE '%' || sqlc.narg(query)::text || '%')
ORDER BY m.importance DESC, m.created_at DESC, m.id DESC
LIMIT sqlc.arg(page_limit)
OFFSET sqlc.arg(page_offset);

-- name: AdminCountWorkspaceMemories :one
SELECT count(*)::bigint
FROM memories m
WHERE (m.workspace_id = sqlc.arg(workspace_id)::uuid OR (sqlc.arg(include_global)::boolean AND m.workspace_id IS NULL))
  AND m.superseded_by_id IS NULL
  AND (m.expires_at IS NULL OR m.expires_at > clock_timestamp())
  AND (sqlc.narg(memory_type)::text IS NULL OR m.memory_type = sqlc.narg(memory_type)::text)
  AND (sqlc.narg(trust_level)::text IS NULL OR m.trust_level = sqlc.narg(trust_level)::text)
  AND (sqlc.narg(query)::text IS NULL OR m.content ILIKE '%' || sqlc.narg(query)::text || '%');

-- name: AdminListWorkspaceMemoriesAll :many
SELECT
    sqlc.embed(m),
    (m.embedding IS NOT NULL)::boolean AS has_embedding
FROM memories m
WHERE (m.workspace_id = sqlc.arg(workspace_id)::uuid OR (sqlc.arg(include_global)::boolean AND m.workspace_id IS NULL))
  AND (sqlc.narg(memory_type)::text IS NULL OR m.memory_type = sqlc.narg(memory_type)::text)
  AND (sqlc.narg(trust_level)::text IS NULL OR m.trust_level = sqlc.narg(trust_level)::text)
  AND (sqlc.narg(query)::text IS NULL OR m.content ILIKE '%' || sqlc.narg(query)::text || '%')
ORDER BY m.importance DESC, m.created_at DESC, m.id DESC
LIMIT sqlc.arg(page_limit)
OFFSET sqlc.arg(page_offset);

-- name: AdminCountWorkspaceMemoriesAll :one
SELECT count(*)::bigint
FROM memories m
WHERE (m.workspace_id = sqlc.arg(workspace_id)::uuid OR (sqlc.arg(include_global)::boolean AND m.workspace_id IS NULL))
  AND (sqlc.narg(memory_type)::text IS NULL OR m.memory_type = sqlc.narg(memory_type)::text)
  AND (sqlc.narg(trust_level)::text IS NULL OR m.trust_level = sqlc.narg(trust_level)::text)
  AND (sqlc.narg(query)::text IS NULL OR m.content ILIKE '%' || sqlc.narg(query)::text || '%');

-- name: AdminListGlobalMemories :many
SELECT
    sqlc.embed(m),
    (m.embedding IS NOT NULL)::boolean AS has_embedding
FROM memories m
WHERE m.workspace_id IS NULL
  AND m.superseded_by_id IS NULL
  AND (m.expires_at IS NULL OR m.expires_at > clock_timestamp())
  AND (sqlc.narg(memory_type)::text IS NULL OR m.memory_type = sqlc.narg(memory_type)::text)
  AND (sqlc.narg(trust_level)::text IS NULL OR m.trust_level = sqlc.narg(trust_level)::text)
  AND (sqlc.narg(query)::text IS NULL OR m.content ILIKE '%' || sqlc.narg(query)::text || '%')
ORDER BY m.importance DESC, m.created_at DESC, m.id DESC
LIMIT sqlc.arg(page_limit)
OFFSET sqlc.arg(page_offset);

-- name: AdminCountGlobalMemories :one
SELECT count(*)::bigint
FROM memories m
WHERE m.workspace_id IS NULL
  AND m.superseded_by_id IS NULL
  AND (m.expires_at IS NULL OR m.expires_at > clock_timestamp())
  AND (sqlc.narg(memory_type)::text IS NULL OR m.memory_type = sqlc.narg(memory_type)::text)
  AND (sqlc.narg(trust_level)::text IS NULL OR m.trust_level = sqlc.narg(trust_level)::text)
  AND (sqlc.narg(query)::text IS NULL OR m.content ILIKE '%' || sqlc.narg(query)::text || '%');

-- name: AdminListGlobalMemoriesAll :many
SELECT
    sqlc.embed(m),
    (m.embedding IS NOT NULL)::boolean AS has_embedding
FROM memories m
WHERE m.workspace_id IS NULL
  AND (sqlc.narg(memory_type)::text IS NULL OR m.memory_type = sqlc.narg(memory_type)::text)
  AND (sqlc.narg(trust_level)::text IS NULL OR m.trust_level = sqlc.narg(trust_level)::text)
  AND (sqlc.narg(query)::text IS NULL OR m.content ILIKE '%' || sqlc.narg(query)::text || '%')
ORDER BY m.importance DESC, m.created_at DESC, m.id DESC
LIMIT sqlc.arg(page_limit)
OFFSET sqlc.arg(page_offset);

-- name: AdminCountGlobalMemoriesAll :one
SELECT count(*)::bigint
FROM memories m
WHERE m.workspace_id IS NULL
  AND (sqlc.narg(memory_type)::text IS NULL OR m.memory_type = sqlc.narg(memory_type)::text)
  AND (sqlc.narg(trust_level)::text IS NULL OR m.trust_level = sqlc.narg(trust_level)::text)
  AND (sqlc.narg(query)::text IS NULL OR m.content ILIKE '%' || sqlc.narg(query)::text || '%');

-- name: AdminGetMemoriesByIDs :many
SELECT
    sqlc.embed(m),
    (m.embedding IS NOT NULL)::boolean AS has_embedding
FROM memories m
WHERE m.id = ANY(sqlc.arg(memory_ids)::uuid[])
  AND (m.workspace_id = sqlc.arg(workspace_id)::uuid OR m.workspace_id IS NULL);

-- name: AdminGetMemoryForUpdate :one
SELECT
    sqlc.embed(m),
    (m.embedding IS NOT NULL)::boolean AS has_embedding
FROM memories m
WHERE m.id = sqlc.arg(memory_id)::uuid
  AND m.workspace_id IS NOT DISTINCT FROM sqlc.narg(workspace_id)::uuid
FOR UPDATE;

-- name: AdminExpireMemory :one
UPDATE memories
SET expires_at = clock_timestamp(),
    updated_at = now()
WHERE id = sqlc.arg(memory_id)::uuid
  AND workspace_id IS NOT DISTINCT FROM sqlc.narg(workspace_id)::uuid
  AND superseded_by_id IS NULL
  AND (expires_at IS NULL OR expires_at > clock_timestamp())
RETURNING id;

-- name: AdminVerifyMemory :one
UPDATE memories
SET trust_level = sqlc.arg(trust_level)::varchar,
    updated_at = now()
WHERE id = sqlc.arg(memory_id)::uuid
  AND workspace_id IS NOT DISTINCT FROM sqlc.narg(workspace_id)::uuid
  AND superseded_by_id IS NULL
  AND (expires_at IS NULL OR expires_at > clock_timestamp())
RETURNING id;

-- Re-embed backfill input: active workspace rows missing a vector, marked
-- failed/stale, or bound to a different (older) embedding model code. The
-- current_model_code guard means a Hub with no resolvable binding only picks
-- up missing/failed rows instead of rewriting every ready vector.
-- name: AdminListMemoriesForReembed :many
SELECT
    m.id,
    m.content,
    m.embedding_model_code
FROM memories m
WHERE m.workspace_id = sqlc.arg(workspace_id)::uuid
  AND m.superseded_by_id IS NULL
  AND (m.expires_at IS NULL OR m.expires_at > clock_timestamp())
  AND (
      m.embedding IS NULL
      OR m.embedding_status IN ('failed', 'stale')
      OR (
          sqlc.narg(current_model_code)::text IS NOT NULL
          AND m.embedding_model_code IS DISTINCT FROM sqlc.narg(current_model_code)::text
      )
  )
ORDER BY m.created_at ASC, m.id ASC
LIMIT sqlc.arg(limit_count)::integer;

-- name: AdminUpdateMemoryEmbedding :execrows
UPDATE memories
SET embedding = sqlc.arg(embedding)::vector,
    embedding_model_id = sqlc.arg(embedding_model_id)::uuid,
    embedding_model_code = sqlc.arg(embedding_model_code)::text,
    embedding_status = 'ready',
    embedding_error_redacted = '',
    embedding_attempted_at = clock_timestamp(),
    updated_at = now()
WHERE id = sqlc.arg(memory_id)::uuid
  AND workspace_id = sqlc.arg(workspace_id)::uuid;

-- ============================================================================
-- Audit / event feed (Phase B3)
--
-- A read-only union of the two existing workspace-scoped audit sources:
-- task_events (append-only task lifecycle) and tool_approvals (one row per
-- approval, projected as a single event derived from its current status). No
-- global audit table and no notification-delivery table exist; this query does
-- not create one. Approval arguments, modified arguments, and decision notes
-- are deliberately NOT selected. Callers re-check workspace membership in
-- internal/hub/admin on top of RLS.
--
-- Approval event time is COALESCE(decided_at, created_at), so a decided row is
-- ordered and filtered by the decision instant while a pending/cancelled row
-- stays at its request instant.
-- ============================================================================


-- name: AdminListAuditEvents :many
WITH feed AS (
    SELECT
        ae.id                        AS id,
        ae.source                    AS source,
        ae.event_type                AS event_type,
        ae.actor_type                AS actor_type,
        ae.actor_user_id             AS actor_user_id,
        ae.actor_device_id           AS actor_device_id,
        ae.actor_agent_id            AS actor_agent_id,
        ae.task_id                   AS task_id,
        ae.session_id                AS session_id,
        ae.approval_id               AS approval_id,
        NULL::text                   AS from_column_name,
        NULL::text                   AS to_column_name,
        NULL::text                   AS tool_name,
        NULL::text                   AS risk_reason,
        ae.payload                   AS payload,
        ae.occurred_at               AS created_at,
        ae.summary                   AS stored_summary,
        ae.resource_type             AS resource_type,
        ae.resource_id               AS resource_id
    FROM audit_events ae
    WHERE ae.workspace_id = sqlc.arg(workspace_id)::uuid
      -- Backfilled task/approval rows are duplicated by the legacy projections
      -- below; only the administrative sources are served from audit_events.
      AND ae.source NOT IN ('task', 'approval')
      AND (
          sqlc.narg(sources)::text[] IS NULL
          OR ae.source = ANY(sqlc.narg(sources)::text[])
      )

    UNION ALL

    SELECT
        te.id                        AS id,
        'task'::text                 AS source,
        te.event_type                AS event_type,
        te.actor_type                AS actor_type,
        te.actor_user_id             AS actor_user_id,
        te.actor_device_id           AS actor_device_id,
        te.actor_agent_id            AS actor_agent_id,
        te.task_id                   AS task_id,
        CASE
            WHEN te.payload->>'session_id' ~ '^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$'
                THEN (te.payload->>'session_id')::uuid
            ELSE NULL::uuid
        END                          AS session_id,
        NULL::uuid                   AS approval_id,
        from_col.name                AS from_column_name,
        to_col.name                  AS to_column_name,
        NULL::text                   AS tool_name,
        NULL::text                   AS risk_reason,
        te.payload                   AS payload,
        te.created_at                AS created_at,
        ''::text                     AS stored_summary,
        NULL::text                   AS resource_type,
        NULL::uuid                   AS resource_id
    FROM task_events te
    LEFT JOIN task_columns from_col
        ON from_col.id = te.from_column_id AND from_col.workspace_id = te.workspace_id
    LEFT JOIN task_columns to_col
        ON to_col.id = te.to_column_id AND to_col.workspace_id = te.workspace_id
    WHERE te.workspace_id = sqlc.arg(workspace_id)::uuid
      AND sqlc.arg(include_task)::boolean

    UNION ALL

    SELECT
        a.id                         AS id,
        'approval'::text             AS source,
        CASE a.status
            WHEN 'pending'           THEN 'approval.created'
            WHEN 'approved'          THEN 'approval.approved'
            WHEN 'modified_approved' THEN 'approval.modified_approved'
            WHEN 'rejected'          THEN 'approval.rejected'
            WHEN 'expired'           THEN 'approval.expired'
            WHEN 'cancelled'         THEN 'approval.cancelled'
            ELSE 'approval.created'
        END                          AS event_type,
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
        END                          AS actor_type,
        CASE
            WHEN a.status IN ('approved', 'modified_approved', 'rejected', 'expired', 'cancelled')
                THEN a.decided_by_user_id
            ELSE a.requested_by_user_id
        END                          AS actor_user_id,
        CASE
            WHEN a.status IN ('approved', 'modified_approved', 'rejected', 'expired', 'cancelled')
                THEN a.decided_by_device_id
            ELSE a.requested_by_device_id
        END                          AS actor_device_id,
        NULL::uuid                   AS actor_agent_id,
        s.task_id                    AS task_id,
        a.session_id                 AS session_id,
        a.id                         AS approval_id,
        NULL::text                   AS from_column_name,
        NULL::text                   AS to_column_name,
        a.tool_name                  AS tool_name,
        a.risk_reason                AS risk_reason,
        NULL::jsonb                  AS payload,
        COALESCE(a.decided_at, a.created_at) AS created_at,
        ''::text                     AS stored_summary,
        NULL::text                   AS resource_type,
        NULL::uuid                   AS resource_id
    FROM tool_approvals a
    LEFT JOIN sessions s
        ON s.id = a.session_id AND s.workspace_id = a.workspace_id
    WHERE a.workspace_id = sqlc.arg(workspace_id)::uuid
      AND sqlc.arg(include_approval)::boolean
)
SELECT
    id,
    source,
    event_type,
    actor_type,
    actor_user_id,
    actor_device_id,
    actor_agent_id,
    task_id,
    session_id,
    approval_id,
    from_column_name,
    to_column_name,
    tool_name,
    risk_reason,
    payload,
    created_at,
    stored_summary,
    resource_type,
    resource_id
FROM feed
WHERE (sqlc.narg(event_types)::text[] IS NULL OR event_type = ANY(sqlc.narg(event_types)::text[]))
  AND (sqlc.narg(actor_user_id)::uuid IS NULL OR actor_user_id = sqlc.narg(actor_user_id)::uuid)
  AND (sqlc.narg(actor_device_id)::uuid IS NULL OR actor_device_id = sqlc.narg(actor_device_id)::uuid)
  AND created_at >= COALESCE(sqlc.narg(from_ts)::timestamptz, '-infinity'::timestamptz)
  AND created_at < COALESCE(sqlc.narg(to_ts)::timestamptz, 'infinity'::timestamptz)
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(page_limit)
OFFSET sqlc.arg(page_offset);

-- name: AdminCountAuditEvents :one
WITH feed AS (
    SELECT
        ae.id                        AS id,
        ae.source                    AS source,
        ae.event_type                AS event_type,
        ae.actor_type                AS actor_type,
        ae.actor_user_id             AS actor_user_id,
        ae.actor_device_id           AS actor_device_id,
        ae.actor_agent_id            AS actor_agent_id,
        ae.task_id                   AS task_id,
        ae.session_id                AS session_id,
        ae.approval_id               AS approval_id,
        NULL::text                   AS from_column_name,
        NULL::text                   AS to_column_name,
        NULL::text                   AS tool_name,
        NULL::text                   AS risk_reason,
        ae.payload                   AS payload,
        ae.occurred_at               AS created_at,
        ae.summary                   AS stored_summary,
        ae.resource_type             AS resource_type,
        ae.resource_id               AS resource_id
    FROM audit_events ae
    WHERE ae.workspace_id = sqlc.arg(workspace_id)::uuid
      AND ae.source NOT IN ('task', 'approval')
      AND (
          sqlc.narg(sources)::text[] IS NULL
          OR ae.source = ANY(sqlc.narg(sources)::text[])
      )

    UNION ALL

    SELECT
        te.id                        AS id,
        'task'::text                 AS source,
        te.event_type                AS event_type,
        te.actor_type                AS actor_type,
        te.actor_user_id             AS actor_user_id,
        te.actor_device_id           AS actor_device_id,
        te.actor_agent_id            AS actor_agent_id,
        te.task_id                   AS task_id,
        CASE
            WHEN te.payload->>'session_id' ~ '^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$'
                THEN (te.payload->>'session_id')::uuid
            ELSE NULL::uuid
        END                          AS session_id,
        NULL::uuid                   AS approval_id,
        from_col.name                AS from_column_name,
        to_col.name                  AS to_column_name,
        NULL::text                   AS tool_name,
        NULL::text                   AS risk_reason,
        te.payload                   AS payload,
        te.created_at                AS created_at,
        ''::text                     AS stored_summary,
        NULL::text                   AS resource_type,
        NULL::uuid                   AS resource_id
    FROM task_events te
    LEFT JOIN task_columns from_col
        ON from_col.id = te.from_column_id AND from_col.workspace_id = te.workspace_id
    LEFT JOIN task_columns to_col
        ON to_col.id = te.to_column_id AND to_col.workspace_id = te.workspace_id
    WHERE te.workspace_id = sqlc.arg(workspace_id)::uuid
      AND sqlc.arg(include_task)::boolean

    UNION ALL

    SELECT
        a.id                         AS id,
        'approval'::text             AS source,
        CASE a.status
            WHEN 'pending'           THEN 'approval.created'
            WHEN 'approved'          THEN 'approval.approved'
            WHEN 'modified_approved' THEN 'approval.modified_approved'
            WHEN 'rejected'          THEN 'approval.rejected'
            WHEN 'expired'           THEN 'approval.expired'
            WHEN 'cancelled'         THEN 'approval.cancelled'
            ELSE 'approval.created'
        END                          AS event_type,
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
        END                          AS actor_type,
        CASE
            WHEN a.status IN ('approved', 'modified_approved', 'rejected', 'expired', 'cancelled')
                THEN a.decided_by_user_id
            ELSE a.requested_by_user_id
        END                          AS actor_user_id,
        CASE
            WHEN a.status IN ('approved', 'modified_approved', 'rejected', 'expired', 'cancelled')
                THEN a.decided_by_device_id
            ELSE a.requested_by_device_id
        END                          AS actor_device_id,
        NULL::uuid                   AS actor_agent_id,
        s.task_id                    AS task_id,
        a.session_id                 AS session_id,
        a.id                         AS approval_id,
        NULL::text                   AS from_column_name,
        NULL::text                   AS to_column_name,
        a.tool_name                  AS tool_name,
        a.risk_reason                AS risk_reason,
        NULL::jsonb                  AS payload,
        COALESCE(a.decided_at, a.created_at) AS created_at,
        ''::text                     AS stored_summary,
        NULL::text                   AS resource_type,
        NULL::uuid                   AS resource_id
    FROM tool_approvals a
    LEFT JOIN sessions s
        ON s.id = a.session_id AND s.workspace_id = a.workspace_id
    WHERE a.workspace_id = sqlc.arg(workspace_id)::uuid
      AND sqlc.arg(include_approval)::boolean
)
SELECT count(*)::bigint
FROM feed
WHERE (sqlc.narg(event_types)::text[] IS NULL OR event_type = ANY(sqlc.narg(event_types)::text[]))
  AND (sqlc.narg(actor_user_id)::uuid IS NULL OR actor_user_id = sqlc.narg(actor_user_id)::uuid)
  AND (sqlc.narg(actor_device_id)::uuid IS NULL OR actor_device_id = sqlc.narg(actor_device_id)::uuid)
  AND created_at >= COALESCE(sqlc.narg(from_ts)::timestamptz, '-infinity'::timestamptz)
  AND created_at < COALESCE(sqlc.narg(to_ts)::timestamptz, 'infinity'::timestamptz);

-- ============================================================================
-- Notification delivery history (issue #141)
-- ============================================================================

-- name: AdminListNotificationDeliveries :many
SELECT
    d.id,
    d.channel_id,
    d.channel_type,
    d.channel_name,
    d.event_type,
    d.approval_batch_id,
    d.approval_id,
    d.status,
    d.attempt,
    COALESCE(d.http_status, 0)::int     AS http_status,
    COALESCE(d.error_code, '')::text    AS error_code,
    COALESCE(d.error_redacted, '')::text AS error_redacted,
    COALESCE(d.duration_ms, 0)::int     AS duration_ms,
    d.recipient_hint,
    d.created_at,
    d.finished_at
FROM notification_deliveries d
WHERE d.workspace_id = sqlc.arg(workspace_id)::uuid
  AND (sqlc.narg(channel_id)::uuid IS NULL OR d.channel_id = sqlc.narg(channel_id)::uuid)
  AND (sqlc.narg(status)::text IS NULL OR d.status = sqlc.narg(status)::text)
  AND d.created_at >= COALESCE(sqlc.narg(from_ts)::timestamptz, '-infinity'::timestamptz)
  AND d.created_at < COALESCE(sqlc.narg(to_ts)::timestamptz, 'infinity'::timestamptz)
ORDER BY d.created_at DESC, d.id DESC
LIMIT sqlc.arg(page_limit)
OFFSET sqlc.arg(page_offset);

-- name: AdminCountNotificationDeliveries :one
SELECT count(*)::bigint
FROM notification_deliveries d
WHERE d.workspace_id = sqlc.arg(workspace_id)::uuid
  AND (sqlc.narg(channel_id)::uuid IS NULL OR d.channel_id = sqlc.narg(channel_id)::uuid)
  AND (sqlc.narg(status)::text IS NULL OR d.status = sqlc.narg(status)::text)
  AND d.created_at >= COALESCE(sqlc.narg(from_ts)::timestamptz, '-infinity'::timestamptz)
  AND d.created_at < COALESCE(sqlc.narg(to_ts)::timestamptz, 'infinity'::timestamptz);
