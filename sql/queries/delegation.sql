-- ============================================================================
-- Cross-Device Multi-AI Delegation Queries (Wave 5 #21 / T5.2)
-- All query names are prefixed with Delegation to avoid sqlc symbol collisions.
-- Hub read/write paths run through db.WithScopeTx (RLS enforced); lifecycle
-- workers run through db.WithSystemTx.
-- ============================================================================

-- ============================================================================
-- Validation lookups
-- ============================================================================

-- name: DelegationGetParentSession :one
SELECT
    id,
    workspace_id,
    agent_id,
    device_id,
    max_budget_usd,
    spent_usd,
    reserved_budget_usd,
    status,
    session_depth,
    call_chain
FROM sessions
WHERE id = sqlc.arg(session_id)::uuid
FOR UPDATE;

-- name: DelegationGetDevice :one
SELECT
    id,
    status,
    max_concurrent_sessions
FROM devices
WHERE id = sqlc.arg(device_id)::uuid
FOR UPDATE;

-- name: DelegationGetDeviceWorkspace :one
SELECT
    device_id,
    workspace_id,
    access_mode
FROM device_workspaces
WHERE device_id = sqlc.arg(device_id)::uuid
  AND workspace_id = sqlc.arg(workspace_id)::uuid;

-- name: DelegationGetAgent :one
SELECT
    id,
    workspace_id,
    is_default
FROM agents
WHERE id = sqlc.arg(agent_id)::uuid;

-- name: DelegationCountActiveForDevice :one
SELECT count(*)::bigint
FROM agent_delegations
WHERE target_device_id = sqlc.arg(device_id)::uuid
  AND status IN ('pending', 'dispatched', 'running', 'waiting_approval');

-- ============================================================================
-- Budget reservation (00008 session_budget_reserve / session_budget_release)
-- ============================================================================

-- name: DelegationReserveBudget :one
SELECT *
FROM session_budget_reserve(
    sqlc.arg(session_id)::uuid,
    sqlc.arg(amount)::numeric
);

-- name: DelegationReleaseBudget :one
SELECT *
FROM session_budget_release(
    sqlc.arg(session_id)::uuid,
    sqlc.arg(reserved_amount)::numeric,
    sqlc.arg(actual_spent)::numeric
);

-- ============================================================================
-- Delegation rows
-- ============================================================================

-- name: DelegationCreate :one
INSERT INTO agent_delegations (
    id,
    workspace_id,
    parent_session_id,
    child_session_id,
    trigger_block_id,
    source_agent_id,
    source_device_id,
    target_agent_id,
    target_device_id,
    target_endpoint_id,
    collaboration_mode,
    delegation_depth,
    call_chain,
    budget_limit_usd,
    reserved_budget_usd,
    git_sync_ref,
    git_patch_attachment_id,
    git_bundle_attachment_id,
    base_commit_sha,
    input_payload,
    output_payload,
    status,
    timeout_seconds,
    dispatched_at,
    deadline_at,
    ticket_jti,
    ticket_expires_at,
    max_attempts,
    next_retry_at,
    merge_status
) VALUES (
    sqlc.arg(id)::uuid,
    sqlc.arg(workspace_id)::uuid,
    sqlc.arg(parent_session_id)::uuid,
    sqlc.narg(child_session_id)::uuid,
    sqlc.narg(trigger_block_id)::uuid,
    sqlc.arg(source_agent_id)::uuid,
    sqlc.arg(source_device_id)::uuid,
    sqlc.arg(target_agent_id)::uuid,
    sqlc.arg(target_device_id)::uuid,
    sqlc.narg(target_endpoint_id)::uuid,
    sqlc.arg(collaboration_mode)::text,
    sqlc.arg(delegation_depth)::smallint,
    sqlc.arg(call_chain)::uuid[],
    sqlc.arg(budget_limit_usd)::numeric,
    sqlc.arg(reserved_budget_usd)::numeric,
    sqlc.narg(git_sync_ref)::text,
    sqlc.narg(git_patch_attachment_id)::uuid,
    sqlc.narg(git_bundle_attachment_id)::uuid,
    sqlc.narg(base_commit_sha)::text,
    sqlc.arg(input_payload)::jsonb,
    sqlc.arg(output_payload)::jsonb,
    sqlc.arg(status)::text,
    sqlc.arg(timeout_seconds)::integer,
    sqlc.narg(dispatched_at)::timestamptz,
    sqlc.narg(deadline_at)::timestamptz,
    sqlc.narg(ticket_jti)::uuid,
    sqlc.narg(ticket_expires_at)::timestamptz,
    sqlc.narg(max_attempts)::smallint,
    sqlc.narg(next_retry_at)::timestamptz,
    sqlc.arg(merge_status)::text
)
RETURNING *;

-- name: DelegationGet :one
SELECT *
FROM agent_delegations
WHERE id = sqlc.arg(id)::uuid;

-- name: DelegationGetForUpdate :one
SELECT *
FROM agent_delegations
WHERE id = sqlc.arg(id)::uuid
FOR UPDATE;

-- name: DelegationGetByTicketJTI :one
SELECT *
FROM agent_delegations
WHERE ticket_jti = sqlc.arg(ticket_jti)::uuid;

-- name: DelegationSetTicket :execrows
UPDATE agent_delegations
SET ticket_jti         = sqlc.arg(ticket_jti)::uuid,
    ticket_expires_at  = sqlc.arg(ticket_expires_at)::timestamptz,
    updated_at         = now()
WHERE id = sqlc.arg(id)::uuid;

-- name: DelegationClaim :one
UPDATE agent_delegations
SET status            = 'running',
    claim_token       = sqlc.arg(claim_token)::uuid,
    lease_owner_id    = sqlc.arg(lease_owner_id)::text,
    lease_expires_at  = now() + (sqlc.arg(lease_seconds)::integer * interval '1 second'),
    last_heartbeat_at = now(),
    fencing_token     = fencing_token + 1,
    attempt_count     = attempt_count + 1,
    dispatched_at     = COALESCE(dispatched_at, now()),
    updated_at        = now()
WHERE id = sqlc.arg(id)::uuid
  AND status IN ('pending', 'dispatched')
  AND (next_retry_at IS NULL OR next_retry_at <= now())
  AND (deadline_at IS NULL OR deadline_at > now())
RETURNING *;

-- name: DelegationSetStatus :execrows
UPDATE agent_delegations
SET status       = sqlc.arg(status)::text,
    completed_at = CASE
                       WHEN sqlc.arg(status)::text IN ('completed', 'failed', 'timed_out', 'cancelled') THEN now()
                       ELSE completed_at
                   END,
    updated_at   = now()
WHERE id = sqlc.arg(id)::uuid
  AND workspace_id = sqlc.arg(workspace_id)::uuid;

-- name: DelegationLeaseHeartbeat :one
SELECT *
FROM delegation_lease_heartbeat(
    sqlc.arg(delegation_id)::uuid,
    sqlc.arg(claim_token)::uuid,
    sqlc.arg(lease_owner_id)::text,
    sqlc.arg(lease_seconds)::integer
);

-- name: DelegationLifecycleConverge :many
SELECT *
FROM delegation_lifecycle_converge(sqlc.arg(max_rows)::integer);

-- name: DelegationRegisterReturn :one
UPDATE agent_delegations
SET return_commit_sha         = sqlc.narg(return_commit_sha)::text,
    return_patch_attachment_id = sqlc.narg(return_patch_attachment_id)::uuid,
    return_git_sync_ref       = sqlc.narg(return_git_sync_ref)::text,
    merge_status              = sqlc.arg(merge_status)::text,
    output_payload            = COALESCE(sqlc.narg(output_payload)::jsonb, output_payload),
    status                    = sqlc.arg(status)::text,
    completed_at              = CASE
                                    WHEN sqlc.arg(status)::text IN ('completed', 'failed') THEN now()
                                    ELSE completed_at
                                END,
    updated_at                = now()
WHERE id = sqlc.arg(id)::uuid
  AND workspace_id = sqlc.arg(workspace_id)::uuid
RETURNING *;

-- name: DelegationSetReturnMERGEConflict :execrows
UPDATE agent_delegations
SET merge_status = 'conflict',
    updated_at   = now()
WHERE id = sqlc.arg(id)::uuid
  AND workspace_id = sqlc.arg(workspace_id)::uuid
  AND merge_status <> 'applied';

-- ============================================================================
-- Call-chain scoped listing / cancellation propagation
-- ============================================================================

-- name: DelegationListByParentSession :many
SELECT *
FROM agent_delegations
WHERE parent_session_id = sqlc.arg(parent_session_id)::uuid
ORDER BY created_at ASC, id ASC;

-- name: DelegationListByCallChain :many
SELECT *
FROM agent_delegations
WHERE call_chain @> sqlc.arg(ancestor_chain)::uuid[]
ORDER BY created_at ASC, id ASC;

-- name: DelegationListCancelChain :many
WITH RECURSIVE chain AS (
    SELECT d.id, d.parent_session_id, d.reserved_budget_usd, d.status
    FROM agent_delegations d
    WHERE d.id = sqlc.arg(delegation_id)::uuid
    UNION
    SELECT d.id, d.parent_session_id, d.reserved_budget_usd, d.status
    FROM agent_delegations d
    JOIN chain c ON d.call_chain @> ARRAY[c.parent_session_id]::uuid[]
    WHERE sqlc.arg(propagate)::boolean
)
SELECT id, parent_session_id, reserved_budget_usd, status
FROM chain;

-- name: DelegationCancelByIDs :many
UPDATE agent_delegations
SET status              = 'cancelled',
    completed_at        = now(),
    reserved_budget_usd = 0,
    updated_at          = now()
WHERE id = ANY(sqlc.arg(ids)::uuid[])
  AND status NOT IN ('completed', 'failed', 'timed_out', 'cancelled')
RETURNING id;

-- ============================================================================
-- Admin console read-only listing (issue #123, Phase B2)
--
-- These queries back DelegationService.ListDelegations/GetDelegation. They
-- deliberately never select ticket_jti, ticket_expires_at, input_payload or
-- output_payload; the ticket JWT is not stored in this table at all. Callers
-- run under a scoped READ ONLY transaction so RLS enforces the workspace
-- boundary on top of the explicit workspace_id predicate.
-- ============================================================================

-- name: DelegationListForWorkspace :many
SELECT
    d.id,
    d.workspace_id,
    d.parent_session_id,
    d.child_session_id,
    d.source_agent_id,
    d.source_device_id,
    d.target_agent_id,
    d.target_device_id,
    d.collaboration_mode,
    d.delegation_depth,
    d.call_chain,
    d.status,
    d.budget_limit_usd,
    d.spent_usd,
    d.reserved_budget_usd,
    d.git_sync_ref,
    d.git_patch_attachment_id,
    d.return_patch_attachment_id,
    d.dispatched_at,
    d.completed_at,
    d.deadline_at,
    d.created_at,
    d.merge_status
FROM agent_delegations d
WHERE d.workspace_id = sqlc.arg(workspace_id)::uuid
  AND (sqlc.narg(statuses)::text[] IS NULL OR d.status = ANY(sqlc.narg(statuses)::text[]))
  AND (sqlc.narg(parent_session_id)::uuid IS NULL OR d.parent_session_id = sqlc.narg(parent_session_id)::uuid)
  AND (sqlc.narg(target_agent_id)::uuid IS NULL OR d.target_agent_id = sqlc.narg(target_agent_id)::uuid)
  AND (sqlc.narg(target_device_id)::uuid IS NULL OR d.target_device_id = sqlc.narg(target_device_id)::uuid)
  AND (sqlc.narg(created_from)::timestamptz IS NULL OR d.created_at >= sqlc.narg(created_from)::timestamptz)
  AND (sqlc.narg(created_to)::timestamptz IS NULL OR d.created_at <= sqlc.narg(created_to)::timestamptz)
ORDER BY d.created_at DESC, d.id DESC
LIMIT sqlc.arg(page_limit)
OFFSET sqlc.arg(page_offset);

-- name: DelegationCountForWorkspace :one
SELECT count(*)::bigint
FROM agent_delegations d
WHERE d.workspace_id = sqlc.arg(workspace_id)::uuid
  AND (sqlc.narg(statuses)::text[] IS NULL OR d.status = ANY(sqlc.narg(statuses)::text[]))
  AND (sqlc.narg(parent_session_id)::uuid IS NULL OR d.parent_session_id = sqlc.narg(parent_session_id)::uuid)
  AND (sqlc.narg(target_agent_id)::uuid IS NULL OR d.target_agent_id = sqlc.narg(target_agent_id)::uuid)
  AND (sqlc.narg(target_device_id)::uuid IS NULL OR d.target_device_id = sqlc.narg(target_device_id)::uuid)
  AND (sqlc.narg(created_from)::timestamptz IS NULL OR d.created_at >= sqlc.narg(created_from)::timestamptz)
  AND (sqlc.narg(created_to)::timestamptz IS NULL OR d.created_at <= sqlc.narg(created_to)::timestamptz);

-- name: DelegationGetReturnArtifact :one
SELECT
    id,
    kind,
    filename,
    mime_type,
    size_bytes,
    sha256
FROM attachments
WHERE id = sqlc.arg(attachment_id)::uuid
  AND workspace_id = sqlc.arg(workspace_id)::uuid
  AND deleted_at IS NULL;
