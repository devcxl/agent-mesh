-- Auth, Workspace, RBAC, Refresh Token, Device Workspace & Bootstrap Queries
-- Matches migrations 00001..00008 and sqlc.yaml overrides.

-- ============================================================================
-- Users
-- ============================================================================

-- name: AuthGetUserByID :one
SELECT
    id, email, display_name, system_role, status, auth_provider,
    external_subject, password_hash, token_version, created_at, updated_at
FROM users
WHERE id = $1;

-- name: AuthGetUserByEmail :one
SELECT
    id, email, display_name, system_role, status, auth_provider,
    external_subject, password_hash, token_version, created_at, updated_at
FROM users
WHERE email = $1;

-- name: AuthGetUserByExternalSubject :one
SELECT
    id, email, display_name, system_role, status, auth_provider,
    external_subject, password_hash, token_version, created_at, updated_at
FROM users
WHERE auth_provider = $1
  AND external_subject = $2;

-- name: AuthCreateUser :one
INSERT INTO users (
    id, email, display_name, system_role, status,
    auth_provider, external_subject, password_hash
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8
)
RETURNING
    id, email, display_name, system_role, status, auth_provider,
    external_subject, password_hash, token_version, created_at, updated_at;

-- name: AuthIncrementUserTokenVersion :one
UPDATE users
SET token_version = token_version + 1
WHERE id = $1
RETURNING token_version;

-- name: AuthUpdateUserStatus :exec
UPDATE users
SET status = $2
WHERE id = $1;

-- ============================================================================
-- Workspaces & Default Task Board
-- ============================================================================

-- name: AuthCreateWorkspace :one
INSERT INTO workspaces (
    id, name, description, repo_url, default_branch, git_secret_id,
    system_prompt, settings, status, owner_user_id, workspace_mode,
    monthly_budget_usd, max_concurrent_sessions
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13
)
RETURNING
    id, name, description, repo_url, default_branch, git_secret_id,
    system_prompt, settings, status, created_at, updated_at,
    owner_user_id, workspace_mode, tag_vocab_version, monthly_budget_usd,
    budget_period_start, budget_period_spent_usd, max_concurrent_sessions;

-- name: AuthGetWorkspaceByID :one
SELECT
    id, name, description, repo_url, default_branch, git_secret_id,
    system_prompt, settings, status, created_at, updated_at,
    owner_user_id, workspace_mode, tag_vocab_version, monthly_budget_usd,
    budget_period_start, budget_period_spent_usd, max_concurrent_sessions
FROM workspaces
WHERE id = $1;

-- name: AuthGetOwnerPersonalWorkspace :one
SELECT
    id, name, description, repo_url, default_branch, git_secret_id,
    system_prompt, settings, status, created_at, updated_at,
    owner_user_id, workspace_mode, tag_vocab_version, monthly_budget_usd,
    budget_period_start, budget_period_spent_usd, max_concurrent_sessions
FROM workspaces
WHERE owner_user_id = $1
  AND workspace_mode = 'personal'
  AND status <> 'deleted'
ORDER BY created_at ASC, id ASC
LIMIT 1;

-- name: AuthListWorkspaces :many
SELECT
    id, name, description, repo_url, default_branch, git_secret_id,
    system_prompt, settings, status, created_at, updated_at,
    owner_user_id, workspace_mode, tag_vocab_version, monthly_budget_usd,
    budget_period_start, budget_period_spent_usd, max_concurrent_sessions
FROM workspaces
WHERE status <> 'deleted'
  AND (sqlc.arg(include_archived)::boolean OR status <> 'archived')
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(page_limit)
OFFSET sqlc.arg(page_offset);

-- name: AuthCreateTaskBoard :one
INSERT INTO task_boards (
    id, workspace_id, name, description, automation
) VALUES (
    $1, $2, $3, $4, $5
)
RETURNING id, workspace_id, name, description, automation, created_at, updated_at;

-- name: AuthGetTaskBoardByWorkspaceID :one
SELECT id, workspace_id, name, description, automation, created_at, updated_at
FROM task_boards
WHERE workspace_id = $1;

-- name: AuthCreateTaskColumn :one
INSERT INTO task_columns (
    id, board_id, workspace_id, name, category, position, is_default
) VALUES (
    $1, $2, $3, $4, $5, $6, $7
)
RETURNING id, board_id, workspace_id, name, category, position, wip_limit, is_default, created_at, updated_at;

-- name: AuthListTaskColumnsByBoardID :many
SELECT id, board_id, workspace_id, name, category, position, wip_limit, is_default, created_at, updated_at
FROM task_columns
WHERE board_id = $1
ORDER BY position ASC, id ASC;

-- ============================================================================
-- Workspace Members
-- ============================================================================

-- name: AuthGetWorkspaceMember :one
SELECT workspace_id, user_id, role, created_at
FROM workspace_members
WHERE workspace_id = $1
  AND user_id = $2;

-- name: AuthListWorkspaceMembersByUserID :many
SELECT
    wm.workspace_id,
    wm.user_id,
    wm.role,
    u.email,
    u.display_name,
    wm.created_at
FROM workspace_members wm
JOIN users u ON u.id = wm.user_id
WHERE wm.user_id = $1
ORDER BY wm.created_at ASC, wm.workspace_id ASC;

-- name: AuthUpsertWorkspaceMember :one
INSERT INTO workspace_members (workspace_id, user_id, role)
VALUES ($1, $2, $3)
ON CONFLICT (workspace_id, user_id) DO UPDATE
SET role = EXCLUDED.role
RETURNING workspace_id, user_id, role, created_at;

-- name: AuthDeleteWorkspaceMember :execrows
DELETE FROM workspace_members
WHERE workspace_id = $1
  AND user_id = $2;

-- name: AuthCountWorkspaceOwners :one
SELECT count(*)::bigint
FROM workspace_members
WHERE workspace_id = $1
  AND role = 'owner';

-- ============================================================================
-- Devices & Device Workspaces
-- ============================================================================

-- name: AuthGetDeviceByID :one
SELECT
    id, device_fingerprint, name, device_type, acl_role, wg_ip, wg_public_key,
    wg_psk_secret_id, wg_last_handshake_at, os_info, capabilities, status,
    last_seen_at, created_at, updated_at, owner_user_id, auth_token_version,
    protocol_version, supported_builtin_keys, max_concurrent_sessions
FROM devices
WHERE id = $1;

-- name: AuthGetDeviceByFingerprint :one
SELECT
    id, device_fingerprint, name, device_type, acl_role, wg_ip, wg_public_key,
    wg_psk_secret_id, wg_last_handshake_at, os_info, capabilities, status,
    last_seen_at, created_at, updated_at, owner_user_id, auth_token_version,
    protocol_version, supported_builtin_keys, max_concurrent_sessions
FROM devices
WHERE device_fingerprint = $1;

-- name: AuthGetDeviceByWgIP :one
SELECT
    id, device_fingerprint, name, device_type, acl_role, wg_ip, wg_public_key,
    wg_psk_secret_id, wg_last_handshake_at, os_info, capabilities, status,
    last_seen_at, created_at, updated_at, owner_user_id, auth_token_version,
    protocol_version, supported_builtin_keys, max_concurrent_sessions
FROM devices
WHERE wg_ip = $1
  AND status <> 'revoked';

-- name: AuthInsertClientDeviceIfAbsent :one
INSERT INTO devices (
    id, device_fingerprint, name, device_type, acl_role, owner_user_id, status, last_seen_at
) VALUES (
    $1, $2, $3, $4, $5, $6, 'online', now()
)
ON CONFLICT (device_fingerprint) DO NOTHING
RETURNING
    id, device_fingerprint, name, device_type, acl_role, wg_ip, wg_public_key,
    wg_psk_secret_id, wg_last_handshake_at, os_info, capabilities, status,
    last_seen_at, created_at, updated_at, owner_user_id, auth_token_version,
    protocol_version, supported_builtin_keys, max_concurrent_sessions;

-- name: AuthTouchOwnedClientDevice :exec
UPDATE devices
SET last_seen_at = now()
WHERE id = $1
  AND owner_user_id = $2;

-- name: AuthIncrementDeviceTokenVersion :one
UPDATE devices
SET auth_token_version = auth_token_version + 1
WHERE id = $1
RETURNING auth_token_version;

-- name: AuthGetDeviceWorkspace :one
SELECT device_id, workspace_id, access_mode, granted_by_user_id, created_at
FROM device_workspaces
WHERE device_id = $1
  AND workspace_id = $2;

-- name: AuthUpsertDeviceWorkspace :one
INSERT INTO device_workspaces (device_id, workspace_id, access_mode, granted_by_user_id)
VALUES ($1, $2, $3, $4)
ON CONFLICT (device_id, workspace_id) DO UPDATE
SET access_mode = EXCLUDED.access_mode,
    granted_by_user_id = EXCLUDED.granted_by_user_id
RETURNING device_id, workspace_id, access_mode, granted_by_user_id, created_at;

-- name: AuthDeleteDeviceWorkspace :execrows
DELETE FROM device_workspaces
WHERE device_id = $1
  AND workspace_id = $2;

-- ============================================================================
-- Refresh Tokens
-- ============================================================================

-- name: AuthCreateRefreshToken :one
INSERT INTO auth_refresh_tokens (
    id, user_id, device_id, token_hash, family_id, rotated_from_id, expires_at
) VALUES (
    $1, $2, $3, $4, $5, $6, $7
)
RETURNING
    id, user_id, device_id, token_hash, family_id, rotated_from_id,
    expires_at, revoked_at, last_used_at, created_at;

-- name: AuthGetRefreshTokenByHashForUpdate :one
SELECT
    id, user_id, device_id, token_hash, family_id, rotated_from_id,
    expires_at, revoked_at, last_used_at, created_at
FROM auth_refresh_tokens
WHERE token_hash = $1
FOR UPDATE;

-- name: AuthMarkRefreshTokenRotated :execrows
UPDATE auth_refresh_tokens
SET revoked_at = now(),
    last_used_at = now()
WHERE id = $1
  AND revoked_at IS NULL;

-- name: AuthRevokeRefreshTokenFamily :execrows
UPDATE auth_refresh_tokens
SET revoked_at = COALESCE(revoked_at, now())
WHERE family_id = $1
  AND revoked_at IS NULL;

-- name: AuthRevokeUserRefreshTokenFamily :execrows
UPDATE auth_refresh_tokens
SET revoked_at = COALESCE(revoked_at, now())
WHERE family_id = $1
  AND user_id = $2
  AND revoked_at IS NULL;

-- name: AuthRevokeAllUserRefreshTokens :execrows
UPDATE auth_refresh_tokens
SET revoked_at = COALESCE(revoked_at, now())
WHERE user_id = $1
  AND revoked_at IS NULL;

-- ============================================================================
-- Enrollment Tokens (Bootstrap)
-- ============================================================================

-- name: AuthCreateEnrollmentToken :one
INSERT INTO enrollment_tokens (
    id, token_hash, acl_role, note, created_by_user_id, target_user_id,
    workspace_ids, expires_at
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8
)
RETURNING
    id, token_hash, acl_role, note, created_by_device_id, used_by_device_id,
    expires_at, used_at, created_at, created_by_user_id, target_user_id, workspace_ids;

-- name: AuthGetActiveBootstrapEnrollmentToken :one
SELECT
    id, token_hash, acl_role, note, created_by_device_id, used_by_device_id,
    expires_at, used_at, created_at, created_by_user_id, target_user_id, workspace_ids
FROM enrollment_tokens
WHERE created_by_user_id = $1
  AND note = $2
  AND used_at IS NULL
  AND expires_at > now()
ORDER BY created_at DESC
LIMIT 1;
