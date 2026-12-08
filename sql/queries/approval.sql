-- ============================================================================
-- Approval State Machine, Batch Wakeup & Notification Channels (Issue #16 / T3.4)
-- ============================================================================

-- name: ApprovalGetSessionForBatch :one
SELECT
    id,
    workspace_id,
    task_id,
    status,
    execution_fencing_token
FROM sessions
WHERE id = $1
  AND workspace_id = $2
FOR UPDATE;

-- name: ApprovalSetSessionWaitingApproval :exec
UPDATE sessions
SET status = 'waiting_approval'
WHERE id = $1
  AND workspace_id = $2
  AND status = 'active';

-- name: ApprovalResumeSessionFromWaiting :execrows
UPDATE sessions
SET status = 'active'
WHERE id = $1
  AND workspace_id = $2
  AND status = 'waiting_approval';

-- name: ApprovalInsertToolApproval :one
INSERT INTO tool_approvals (
    id,
    workspace_id,
    session_id,
    message_block_id,
    tool_id,
    requested_by_device_id,
    requested_by_user_id,
    tool_name,
    arguments_snapshot,
    risk_reason,
    status,
    checkpoint_id,
    expected_git_tree_sha,
    expected_fencing_token,
    approval_batch_id,
    expires_at
) VALUES (
    $1,
    $2,
    $3,
    $4,
    $5,
    $6,
    $7,
    $8,
    $9,
    $10,
    'pending',
    $11,
    $12,
    $13,
    $14,
    $15
)
RETURNING
    id,
    workspace_id,
    session_id,
    message_block_id,
    tool_id,
    requested_by_device_id,
    requested_by_user_id,
    tool_name,
    arguments_snapshot,
    risk_reason,
    status,
    modified_arguments,
    decision_note,
    decided_by_device_id,
    decided_by_user_id,
    checkpoint_id,
    expected_git_tree_sha,
    expected_fencing_token,
    approval_batch_id,
    expires_at,
    created_at,
    decided_at;

-- name: ApprovalListPending :many
SELECT
    id,
    workspace_id,
    session_id,
    message_block_id,
    tool_id,
    requested_by_device_id,
    requested_by_user_id,
    tool_name,
    arguments_snapshot,
    risk_reason,
    status,
    modified_arguments,
    decision_note,
    decided_by_device_id,
    decided_by_user_id,
    checkpoint_id,
    expected_git_tree_sha,
    expected_fencing_token,
    approval_batch_id,
    expires_at,
    created_at,
    decided_at
FROM tool_approvals
WHERE status = 'pending'
  AND expires_at > now()
  AND (sqlc.narg(workspace_id)::uuid IS NULL OR workspace_id = sqlc.narg(workspace_id)::uuid)
  AND (sqlc.narg(session_id)::uuid IS NULL OR session_id = sqlc.narg(session_id)::uuid)
  AND (
      sqlc.narg(cursor_created_at)::timestamptz IS NULL
      OR (created_at, id) < (sqlc.narg(cursor_created_at)::timestamptz, sqlc.narg(cursor_id)::uuid)
  )
ORDER BY created_at DESC, id DESC
LIMIT $1;

-- name: ApprovalGetByID :one
SELECT
    id,
    workspace_id,
    session_id,
    message_block_id,
    tool_id,
    requested_by_device_id,
    requested_by_user_id,
    tool_name,
    arguments_snapshot,
    risk_reason,
    status,
    modified_arguments,
    decision_note,
    decided_by_device_id,
    decided_by_user_id,
    checkpoint_id,
    expected_git_tree_sha,
    expected_fencing_token,
    approval_batch_id,
    expires_at,
    created_at,
    decided_at
FROM tool_approvals
WHERE workspace_id = $1
  AND id = $2;

-- name: ApprovalGetByIDForUpdate :one
SELECT
    id,
    workspace_id,
    session_id,
    message_block_id,
    tool_id,
    requested_by_device_id,
    requested_by_user_id,
    tool_name,
    arguments_snapshot,
    risk_reason,
    status,
    modified_arguments,
    decision_note,
    decided_by_device_id,
    decided_by_user_id,
    checkpoint_id,
    expected_git_tree_sha,
    expected_fencing_token,
    approval_batch_id,
    expires_at,
    created_at,
    decided_at
FROM tool_approvals
WHERE workspace_id = $1
  AND id = $2
FOR UPDATE;

-- name: ApprovalResolveCAS :one
UPDATE tool_approvals
SET status = @new_status::varchar(32),
    modified_arguments = sqlc.narg(modified_arguments)::jsonb,
    decision_note = sqlc.narg(decision_note)::text,
    decided_by_device_id = sqlc.narg(decided_by_device_id)::uuid,
    decided_by_user_id = sqlc.narg(decided_by_user_id)::uuid,
    decided_at = now()
WHERE workspace_id = @workspace_id
  AND id = @id
  AND status = 'pending'
  AND expires_at > now()
RETURNING
    id,
    workspace_id,
    session_id,
    message_block_id,
    tool_id,
    requested_by_device_id,
    requested_by_user_id,
    tool_name,
    arguments_snapshot,
    risk_reason,
    status,
    modified_arguments,
    decision_note,
    decided_by_device_id,
    decided_by_user_id,
    checkpoint_id,
    expected_git_tree_sha,
    expected_fencing_token,
    approval_batch_id,
    expires_at,
    created_at,
    decided_at;

-- name: ApprovalCountRemainingPendingInBatch :one
SELECT count(*)::int AS remaining
FROM tool_approvals
WHERE workspace_id = $1
  AND session_id = $2
  AND approval_batch_id = $3
  AND status = 'pending';

-- name: ApprovalCountRemainingPendingInSession :one
SELECT count(*)::int AS remaining
FROM tool_approvals
WHERE workspace_id = $1
  AND session_id = $2
  AND status = 'pending';

-- name: ApprovalListBatchApprovals :many
SELECT
    id,
    workspace_id,
    session_id,
    message_block_id,
    tool_id,
    requested_by_device_id,
    requested_by_user_id,
    tool_name,
    arguments_snapshot,
    risk_reason,
    status,
    modified_arguments,
    decision_note,
    decided_by_device_id,
    decided_by_user_id,
    checkpoint_id,
    expected_git_tree_sha,
    expected_fencing_token,
    approval_batch_id,
    expires_at,
    created_at,
    decided_at
FROM tool_approvals
WHERE workspace_id = $1
  AND session_id = $2
  AND approval_batch_id = $3
ORDER BY created_at ASC, id ASC;

-- name: ApprovalGetToolByID :one
SELECT
    id,
    workspace_id,
    name,
    tool_type,
    risk_level,
    input_schema,
    execution_config,
    is_enabled
FROM tools
WHERE id = $1;

-- name: ApprovalGetToolByName :one
SELECT
    id,
    workspace_id,
    name,
    tool_type,
    risk_level,
    input_schema,
    execution_config,
    is_enabled
FROM tools
WHERE (workspace_id = $1 OR workspace_id IS NULL)
  AND name = $2
ORDER BY workspace_id NULLS LAST
LIMIT 1;

-- name: ApprovalInsertIdempotencyKey :exec
INSERT INTO hub_idempotency_keys (
    workspace_id,
    idempotency_key,
    operation,
    request_hash,
    status,
    expires_at
) VALUES (
    $1,
    $2,
    $3,
    $4,
    'in_progress',
    $5
)
ON CONFLICT (workspace_id, idempotency_key) DO NOTHING;

-- name: ApprovalGetIdempotencyKeyForUpdate :one
SELECT
    operation,
    request_hash,
    status,
    response_payload,
    expires_at
FROM hub_idempotency_keys
WHERE workspace_id = $1
  AND idempotency_key = $2
FOR UPDATE;

-- name: ApprovalResetIdempotencyKey :exec
UPDATE hub_idempotency_keys
SET operation = $3,
    request_hash = $4,
    status = 'in_progress',
    response_payload = NULL,
    expires_at = $5
WHERE workspace_id = $1
  AND idempotency_key = $2;

-- name: ApprovalCompleteIdempotencyKey :exec
UPDATE hub_idempotency_keys
SET status = 'completed',
    response_payload = $3
WHERE workspace_id = $1
  AND idempotency_key = $2;

-- ============================================================================
-- Notification Channels
-- ============================================================================

-- name: NotifyCreateChannel :one
INSERT INTO notification_channels (
    id,
    user_id,
    workspace_id,
    device_id,
    channel_type,
    name,
    config,
    secret_id,
    is_enabled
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
RETURNING
    id,
    user_id,
    workspace_id,
    device_id,
    channel_type,
    name,
    config,
    secret_id,
    is_enabled,
    created_at,
    updated_at;

-- name: NotifyListChannels :many
SELECT
    id,
    user_id,
    workspace_id,
    device_id,
    channel_type,
    name,
    config,
    secret_id,
    is_enabled,
    created_at,
    updated_at
FROM notification_channels
WHERE (sqlc.narg(workspace_id)::uuid IS NULL OR workspace_id = sqlc.narg(workspace_id)::uuid)
ORDER BY created_at ASC, id ASC;

-- name: NotifyGetChannel :one
SELECT
    id,
    user_id,
    workspace_id,
    device_id,
    channel_type,
    name,
    config,
    secret_id,
    is_enabled,
    created_at,
    updated_at
FROM notification_channels
WHERE id = $1;

-- name: NotifyDeleteChannel :execrows
DELETE FROM notification_channels
WHERE id = $1;

-- name: NotifyListEnabledChannelsForWorkspace :many
SELECT
    nc.id,
    nc.user_id,
    nc.workspace_id,
    nc.device_id,
    nc.channel_type,
    nc.name,
    nc.config,
    nc.secret_id,
    nc.is_enabled,
    nc.created_at,
    nc.updated_at
FROM notification_channels nc
JOIN workspace_members wm
  ON wm.workspace_id = $1
 AND wm.user_id = nc.user_id
WHERE nc.is_enabled = true
  AND (nc.workspace_id = $1 OR nc.workspace_id IS NULL)
ORDER BY nc.created_at ASC, nc.id ASC;
