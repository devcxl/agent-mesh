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
