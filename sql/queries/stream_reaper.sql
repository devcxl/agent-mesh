-- Gateway & Reaper Queries (Execution Lifecycle, Block Streaming, Checkpoints, Endpoints, Reconciliation)
-- All query names are prefixed with Gateway or Reaper per Wave 3 #14 contract.

-- ============================================================================
-- Worktree Lease & Session Execution Lifecycle (00006 + 00008)
-- ============================================================================

-- name: GatewayWorktreeLeaseAcquire :one
SELECT *
FROM worktree_lease_acquire(
    sqlc.arg(worktree_id)::uuid,
    sqlc.arg(session_id)::uuid,
    sqlc.arg(device_id)::uuid,
    sqlc.narg(expected_fencing_token)::bigint,
    sqlc.arg(lease_seconds)::integer,
    sqlc.arg(execution_timeout_seconds)::integer
);

-- name: GatewayWorktreeLeaseRenew :one
SELECT *
FROM worktree_lease_renew(
    sqlc.arg(worktree_id)::uuid,
    sqlc.arg(session_id)::uuid,
    sqlc.arg(device_id)::uuid,
    sqlc.arg(fencing_token)::bigint,
    sqlc.arg(lease_seconds)::integer,
    sqlc.narg(execution_timeout_seconds)::integer
);

-- name: GatewayUpdateWorktreeLeaseOwner :exec
UPDATE worktrees
SET lease_owner_id    = COALESCE(NULLIF(sqlc.arg(lease_owner_id)::text, ''), lease_owner_id),
    last_heartbeat_at = now()
WHERE id = sqlc.arg(worktree_id)::uuid
  AND lease_session_id = sqlc.arg(session_id)::uuid;

-- name: GatewaySessionExecutionClaim :one
SELECT *
FROM session_execution_claim(
    sqlc.arg(task_id)::uuid,
    sqlc.arg(session_id)::uuid,
    sqlc.narg(device_id)::uuid,
    sqlc.arg(execution_timeout_seconds)::integer
);

-- name: GatewaySessionExecutionHeartbeat :one
SELECT *
FROM session_execution_heartbeat(
    sqlc.arg(session_id)::uuid,
    sqlc.narg(device_id)::uuid,
    sqlc.narg(execution_timeout_seconds)::integer
);

-- name: GatewayUpdateSessionHeartbeatMeta :exec
UPDATE sessions
SET lease_owner_id    = COALESCE(NULLIF(sqlc.arg(lease_owner_id)::text, ''), lease_owner_id),
    last_heartbeat_at = now()
WHERE id = sqlc.arg(session_id)::uuid;

-- name: GatewaySessionExecutionFinish :one
SELECT *
FROM session_execution_finish(
    sqlc.arg(session_id)::uuid,
    sqlc.arg(terminal_status)::varchar,
    sqlc.narg(terminal_reason)::text,
    sqlc.narg(actor_device_id)::uuid,
    sqlc.narg(expected_fencing_token)::bigint
);

-- ============================================================================
-- Device Endpoints & Capabilities
-- ============================================================================

-- name: GatewayUpsertDeviceEndpoint :one
INSERT INTO device_endpoints (
    device_id,
    service_type,
    protocol,
    port,
    base_path,
    capabilities,
    health_status,
    last_health_check_at
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, now()
)
ON CONFLICT (device_id, port, base_path) DO UPDATE
SET service_type         = EXCLUDED.service_type,
    protocol             = EXCLUDED.protocol,
    capabilities         = EXCLUDED.capabilities,
    health_status        = EXCLUDED.health_status,
    last_health_check_at = now()
RETURNING
    id,
    device_id,
    service_type,
    protocol,
    port,
    base_path,
    auth_secret_id,
    capabilities,
    health_status,
    last_health_check_at,
    created_at,
    updated_at;

-- name: GatewayUpdateDeviceProtocolCapabilities :exec
UPDATE devices
SET protocol_version       = COALESCE(NULLIF(sqlc.arg(protocol_version)::text, ''), protocol_version),
    supported_builtin_keys = sqlc.arg(supported_builtin_keys)::text[],
    last_seen_at           = now(),
    status                 = CASE WHEN status = 'offline' THEN 'online' ELSE status END
WHERE id = sqlc.arg(device_id)::uuid
  AND status <> 'revoked';

-- ============================================================================
-- Messages, Message Blocks (Throttled UPSERT), & Branch Traversal
-- ============================================================================

-- name: GatewayGetSessionByIDForUpdate :one
SELECT
    id,
    workspace_id,
    worktree_id,
    agent_id,
    device_id,
    parent_session_id,
    title,
    model_override_id,
    summary,
    compacted_up_to_message_id,
    max_budget_usd,
    spent_usd,
    reserved_budget_usd,
    status,
    task_id,
    head_message_id,
    execution_started_at,
    execution_deadline_at,
    execution_fencing_token,
    terminal_at,
    terminal_reason,
    lease_owner_id,
    last_heartbeat_at,
    created_at,
    updated_at
FROM sessions
WHERE id = $1
FOR UPDATE;

-- name: GatewayGetSessionSnapshot :one
SELECT
    id,
    workspace_id,
    worktree_id,
    device_id,
    status,
    head_message_id,
    summary,
    compacted_up_to_message_id,
    max_budget_usd,
    spent_usd,
    reserved_budget_usd,
    execution_fencing_token
FROM sessions
WHERE id = $1;

-- name: GatewayUpsertMessageShell :one
INSERT INTO messages (
    id,
    session_id,
    workspace_id,
    parent_id,
    device_id,
    role,
    status,
    created_by_user_id
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8
)
ON CONFLICT (id) DO UPDATE
SET status = CASE
        WHEN messages.status IN ('completed', 'failed', 'aborted') THEN messages.status
        ELSE EXCLUDED.status
    END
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
    created_at,
    settled_at;

-- name: GatewaySetSessionHeadMessage :exec
UPDATE sessions
SET head_message_id = $2
WHERE id = $1;

-- name: GatewayUpsertMessageBlock :one
INSERT INTO message_blocks (
    message_id,
    session_id,
    workspace_id,
    seq_index,
    block_type,
    content,
    payload,
    tool_id,
    tool_call_id,
    attachment_id,
    idempotency_key
) VALUES (
    $1, $2, $3, $4, $5,
    $6, $7, $8, $9, $10, $11
)
ON CONFLICT (message_id, seq_index) DO UPDATE
SET content       = EXCLUDED.content,
    payload       = EXCLUDED.payload,
    tool_id       = COALESCE(EXCLUDED.tool_id, message_blocks.tool_id),
    tool_call_id  = COALESCE(NULLIF(EXCLUDED.tool_call_id, ''), message_blocks.tool_call_id),
    attachment_id = COALESCE(EXCLUDED.attachment_id, message_blocks.attachment_id)
RETURNING
    id,
    message_id,
    session_id,
    workspace_id,
    seq_index,
    block_type,
    content,
    payload,
    tool_id,
    tool_call_id,
    attachment_id,
    created_at;

-- name: GatewayTraverseSessionBranch :many
WITH RECURSIVE branch(
    id, session_id, parent_id, device_id, model_id, role, status,
    token_usage, cost_usd, created_at, settled_at, depth
) AS (
    SELECT
        m.id, m.session_id, m.parent_id, m.device_id, m.model_id, m.role, m.status,
        m.token_usage, m.cost_usd, m.created_at, m.settled_at, 0
    FROM sessions s
    JOIN messages m ON m.id = s.head_message_id AND m.session_id = s.id
    WHERE s.id = sqlc.arg(session_id)::uuid
    UNION ALL
    SELECT
        p.id, p.session_id, p.parent_id, p.device_id, p.model_id, p.role, p.status,
        p.token_usage, p.cost_usd, p.created_at, p.settled_at, b.depth + 1
    FROM branch b
    JOIN messages p ON p.id = b.parent_id AND p.session_id = b.session_id
    WHERE (sqlc.narg(compacted_up_to_message_id)::uuid IS NULL OR b.id <> sqlc.narg(compacted_up_to_message_id)::uuid)
      AND b.depth < 10000
)
SELECT
    id,
    session_id,
    parent_id,
    device_id,
    model_id,
    role,
    status,
    token_usage,
    cost_usd,
    created_at,
    settled_at
FROM branch
ORDER BY depth DESC;

-- name: GatewayListBlocksByMessageIDs :many
SELECT
    id,
    message_id,
    seq_index,
    block_type,
    content,
    payload,
    tool_id,
    tool_call_id,
    attachment_id,
    created_at
FROM message_blocks
WHERE session_id = $1
  AND message_id = ANY(sqlc.arg(message_ids)::uuid[])
ORDER BY message_id ASC, seq_index ASC;

-- ============================================================================
-- Checkpoints & Non-Destructive Branch Restore (ADR-0015)
-- ============================================================================

-- name: GatewayCreateCheckpoint :one
INSERT INTO checkpoints (
    id,
    workspace_id,
    session_id,
    message_id,
    worktree_id,
    parent_checkpoint_id,
    label,
    git_head_sha,
    git_tree_sha,
    git_ref_name,
    diff_attachment_id,
    agent_state,
    git_branch_name,
    git_head_detached,
    git_stage_tree_sha,
    is_safety_snapshot,
    session_summary_snapshot,
    compacted_up_to_message_id_snapshot,
    bundle_attachment_id,
    ref_status
) VALUES (
    $1, $2, $3, $4, $5,
    $6, $7, $8, $9, $10,
    $11, $12, $13, $14, $15,
    $16, $17, $18, $19, 'active'
)
RETURNING
    id,
    workspace_id,
    session_id,
    message_id,
    worktree_id,
    parent_checkpoint_id,
    label,
    git_head_sha,
    git_tree_sha,
    git_ref_name,
    diff_attachment_id,
    agent_state,
    git_branch_name,
    git_head_detached,
    git_stage_tree_sha,
    is_safety_snapshot,
    session_summary_snapshot,
    compacted_up_to_message_id_snapshot,
    bundle_attachment_id,
    ref_status,
    created_at;

-- name: GatewayGetCheckpointByID :one
SELECT
    id,
    workspace_id,
    session_id,
    message_id,
    worktree_id,
    parent_checkpoint_id,
    label,
    git_head_sha,
    git_tree_sha,
    git_ref_name,
    diff_attachment_id,
    agent_state,
    git_branch_name,
    git_head_detached,
    git_stage_tree_sha,
    is_safety_snapshot,
    session_summary_snapshot,
    compacted_up_to_message_id_snapshot,
    bundle_attachment_id,
    ref_status,
    created_at
FROM checkpoints
WHERE id = $1
  AND session_id = $2
  AND workspace_id = $3;

-- name: GatewayIsMessageAncestor :one
WITH RECURSIVE ancestors(id, parent_id, depth) AS (
    SELECT m.id, m.parent_id, 0
    FROM messages m
    WHERE m.id = sqlc.arg(leaf_message_id)::uuid
      AND m.session_id = sqlc.arg(session_id)::uuid
    UNION ALL
    SELECT p.id, p.parent_id, a.depth + 1
    FROM ancestors a
    JOIN messages p ON p.id = a.parent_id AND p.session_id = sqlc.arg(session_id)::uuid
    WHERE a.depth < 10000
)
SELECT EXISTS (
    SELECT 1 FROM ancestors WHERE id = sqlc.arg(target_message_id)::uuid
)::boolean AS is_ancestor;

-- name: GatewayRestoreCheckpointSession :one
UPDATE sessions
SET head_message_id            = sqlc.arg(head_message_id)::uuid,
    summary                    = CASE WHEN sqlc.arg(restore_summary)::boolean THEN sqlc.narg(restored_summary)::text ELSE summary END,
    compacted_up_to_message_id = CASE WHEN sqlc.arg(restore_summary)::boolean THEN sqlc.narg(restored_compacted_up_to_message_id)::uuid ELSE compacted_up_to_message_id END
WHERE id = sqlc.arg(session_id)::uuid
  AND workspace_id = sqlc.arg(workspace_id)::uuid
RETURNING
    id,
    head_message_id,
    summary,
    compacted_up_to_message_id;

-- ============================================================================
-- Reaper Reconciliation (00006 + 00008)
-- ============================================================================

-- name: ReaperHubStartupReconcile :one
SELECT *
FROM hub_startup_reconcile(
    sqlc.arg(batch_limit)::integer,
    sqlc.arg(lease_grace_seconds)::integer
);

-- name: ReaperExecutionLifecycleConverge :many
SELECT *
FROM execution_lifecycle_converge(
    sqlc.arg(batch_limit)::integer,
    sqlc.arg(lease_grace_seconds)::integer
);
