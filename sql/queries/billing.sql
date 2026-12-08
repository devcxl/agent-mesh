-- ============================================================================
-- Hub LLM Gateway & 6-Decimal Idempotent Billing Queries (Issue #13 / T3.1)
-- All query names are prefixed with Billing to avoid sqlc symbol collisions.
-- ============================================================================

-- name: BillingGetModelWithProvider :one
SELECT
    m.id                 AS model_id,
    m.provider_id        AS provider_id,
    m.model_code         AS model_code,
    m.display_name       AS display_name,
    m.context_window     AS context_window,
    m.max_output_tokens  AS max_output_tokens,
    m.capabilities       AS capabilities,
    m.pricing_per_1m     AS pricing_per_1m,
    m.is_enabled         AS model_enabled,
    p.name               AS provider_name,
    p.provider_type      AS provider_type,
    p.base_url           AS base_url,
    p.secret_id          AS secret_id,
    p.device_endpoint_id AS device_endpoint_id,
    p.extra_headers      AS extra_headers,
    p.is_enabled         AS provider_enabled
FROM models m
JOIN model_providers p ON p.id = m.provider_id
WHERE m.id = $1;

-- name: BillingListEnabledModelsWithProviders :many
SELECT
    m.id                 AS model_id,
    m.provider_id        AS provider_id,
    m.model_code         AS model_code,
    m.display_name       AS display_name,
    m.context_window     AS context_window,
    m.max_output_tokens  AS max_output_tokens,
    m.capabilities       AS capabilities,
    m.pricing_per_1m     AS pricing_per_1m,
    m.is_enabled         AS model_enabled,
    p.name               AS provider_name,
    p.provider_type      AS provider_type,
    p.base_url           AS base_url,
    p.secret_id          AS secret_id,
    p.device_endpoint_id AS device_endpoint_id,
    p.extra_headers      AS extra_headers,
    p.is_enabled         AS provider_enabled
FROM models m
JOIN model_providers p ON p.id = m.provider_id
WHERE m.is_enabled = true
  AND p.is_enabled = true
ORDER BY m.created_at ASC, m.id ASC;

-- name: BillingGetDeviceEndpointTarget :one
SELECT
    de.id             AS endpoint_id,
    de.device_id      AS device_id,
    de.service_type   AS service_type,
    de.protocol       AS protocol,
    de.port           AS port,
    de.base_path      AS base_path,
    de.auth_secret_id AS auth_secret_id,
    de.health_status  AS health_status,
    d.wg_ip           AS wg_ip,
    d.status          AS device_status
FROM device_endpoints de
JOIN devices d ON d.id = de.device_id
WHERE de.id = $1;

-- name: BillingGetSessionAndWorkspaceForChat :one
SELECT
    s.id                      AS session_id,
    s.workspace_id            AS workspace_id,
    s.worktree_id             AS worktree_id,
    s.agent_id                AS agent_id,
    s.device_id               AS device_id,
    s.model_override_id       AS model_override_id,
    s.max_budget_usd          AS max_budget_usd,
    s.spent_usd               AS spent_usd,
    s.reserved_budget_usd     AS reserved_budget_usd,
    s.status                  AS session_status,
    s.execution_fencing_token AS session_fencing_token,
    s.execution_deadline_at   AS execution_deadline_at,
    a.model_id                AS agent_model_id,
    w.fencing_token           AS worktree_fencing_token,
    w.lease_session_id        AS worktree_lease_session_id,
    w.lease_expires_at        AS worktree_lease_expires_at,
    ws.status                 AS workspace_status,
    ws.monthly_budget_usd     AS monthly_budget_usd,
    ws.budget_period_start    AS budget_period_start,
    ws.budget_period_spent_usd AS budget_period_spent_usd,
    (date_trunc('month', now()) > ws.budget_period_start) AS period_rollover_due
FROM sessions s
JOIN agents a ON a.id = s.agent_id
JOIN workspaces ws ON ws.id = s.workspace_id
LEFT JOIN worktrees w ON w.id = s.worktree_id
WHERE s.id = $1;

-- name: BillingGetMessageForSettle :one
SELECT
    id,
    session_id,
    workspace_id,
    model_id,
    role,
    status,
    token_usage,
    cost_usd,
    settled_at,
    created_at
FROM messages
WHERE id = $1;

-- name: BillingInsertStreamingMessage :one
INSERT INTO messages (
    id,
    session_id,
    workspace_id,
    parent_id,
    device_id,
    model_id,
    role,
    status,
    token_usage,
    cost_usd,
    created_by_user_id
) VALUES (
    $1,
    $2,
    $3,
    $4,
    $5,
    $6,
    'assistant',
    'streaming',
    '{}'::jsonb,
    0.000000,
    $7
)
ON CONFLICT (id) DO UPDATE SET
    model_id = COALESCE(EXCLUDED.model_id, messages.model_id)
RETURNING
    id,
    session_id,
    workspace_id,
    parent_id,
    device_id,
    model_id,
    role,
    status,
    token_usage,
    cost_usd,
    settled_at,
    created_at;

-- name: BillingUpdateMessageResult :one
UPDATE messages
SET status      = $2,
    model_id    = COALESCE($3, model_id),
    token_usage = $4,
    cost_usd    = $5
WHERE id = $1
  AND settled_at IS NULL
RETURNING
    id,
    session_id,
    workspace_id,
    model_id,
    status,
    token_usage,
    cost_usd,
    settled_at;

-- name: BillingUpsertMessageBlock :exec
INSERT INTO message_blocks (
    id,
    message_id,
    session_id,
    workspace_id,
    seq_index,
    block_type,
    content,
    payload,
    tool_call_id
) VALUES (
    $1,
    $2,
    $3,
    $4,
    $5,
    $6,
    $7,
    $8,
    $9
)
ON CONFLICT (message_id, seq_index) DO UPDATE SET
    content      = EXCLUDED.content,
    payload      = EXCLUDED.payload,
    tool_call_id = COALESCE(EXCLUDED.tool_call_id, message_blocks.tool_call_id);

-- name: BillingSettleMessageCost :one
SELECT *
FROM message_cost_settle($1::uuid, sqlc.narg(expected_cost_usd)::numeric);

-- name: BillingAddWorkspacePeriodSpend :one
UPDATE workspaces
SET budget_period_spent_usd = CASE
        WHEN date_trunc('month', now()) > budget_period_start THEN @delta_usd::numeric(18,6)
        ELSE budget_period_spent_usd + @delta_usd::numeric(18,6)
    END,
    budget_period_start = CASE
        WHEN date_trunc('month', now()) > budget_period_start THEN date_trunc('month', now())
        ELSE budget_period_start
    END
WHERE id = @workspace_id
RETURNING
    id,
    monthly_budget_usd,
    budget_period_start,
    budget_period_spent_usd;

-- name: BillingRolloverWorkspaceBudgetPeriodIfNeeded :one
UPDATE workspaces
SET budget_period_spent_usd = 0.000000,
    budget_period_start     = date_trunc('month', now())
WHERE id = @workspace_id
  AND date_trunc('month', now()) > budget_period_start
RETURNING
    id,
    monthly_budget_usd,
    budget_period_start,
    budget_period_spent_usd;
