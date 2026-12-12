-- ============================================================================
-- Task Board & Builtin Control-Plane Tool Queries (Issue #15 / T3.3)
-- Matches migrations 00001..00008 and sqlc.yaml overrides.
-- ============================================================================

-- ============================================================================
-- Task Boards & Columns
-- ============================================================================

-- name: BoardGetByWorkspaceID :one
SELECT
    id,
    workspace_id,
    name,
    description,
    automation,
    created_at,
    updated_at
FROM task_boards
WHERE workspace_id = $1;

-- name: BoardCreate :one
INSERT INTO task_boards (
    id,
    workspace_id,
    name,
    description,
    automation
) VALUES (
    $1, $2, $3, $4, $5
)
ON CONFLICT (workspace_id) DO NOTHING
RETURNING
    id,
    workspace_id,
    name,
    description,
    automation,
    created_at,
    updated_at;

-- name: BoardCreateColumn :one
INSERT INTO task_columns (
    id,
    board_id,
    workspace_id,
    name,
    category,
    position,
    wip_limit,
    is_default
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8
)
RETURNING
    id,
    board_id,
    workspace_id,
    name,
    category,
    position,
    wip_limit,
    is_default,
    created_at,
    updated_at;

-- name: BoardListColumnsByBoardID :many
SELECT
    id,
    board_id,
    workspace_id,
    name,
    category,
    position,
    wip_limit,
    is_default,
    created_at,
    updated_at
FROM task_columns
WHERE board_id = $1
ORDER BY position ASC, id ASC;

-- name: BoardLockColumnsForUpdate :many
SELECT
    id,
    board_id,
    workspace_id,
    name,
    category,
    position,
    wip_limit,
    is_default,
    created_at,
    updated_at
FROM task_columns
WHERE id = ANY($1::uuid[])
  AND board_id = $2
ORDER BY id ASC
FOR UPDATE;

-- name: BoardGetDefaultColumn :one
SELECT
    id,
    board_id,
    workspace_id,
    name,
    category,
    position,
    wip_limit,
    is_default,
    created_at,
    updated_at
FROM task_columns
WHERE board_id = $1
  AND is_default = true
LIMIT 1;

-- name: BoardGetColumnByCategory :one
SELECT
    id,
    board_id,
    workspace_id,
    name,
    category,
    position,
    wip_limit,
    is_default,
    created_at,
    updated_at
FROM task_columns
WHERE board_id = $1
  AND category = $2
ORDER BY position ASC, id ASC
LIMIT 1;

-- name: BoardCountActiveTasksInColumn :one
SELECT count(*)::bigint
FROM tasks
WHERE column_id = $1
  AND archived_at IS NULL;

-- ============================================================================
-- Tasks & Tags
-- ============================================================================

-- name: BoardListTagsByWorkspaceID :many
SELECT
    id,
    workspace_id,
    name,
    description,
    color,
    parent_tag_id,
    is_archived,
    metadata,
    created_at,
    updated_at
FROM task_tags
WHERE workspace_id = $1
  AND is_archived = false
ORDER BY name ASC, id ASC;

-- name: BoardListTasks :many
SELECT
    t.id,
    t.board_id,
    t.workspace_id,
    t.column_id,
    t.title,
    t.description,
    t.priority,
    t.position,
    t.assignee_agent_id,
    t.worktree_id,
    t.active_session_id,
    t.parent_task_id,
    t.preferred_device_id,
    t.review_note,
    t.auto_retry_count,
    t.last_auto_failed_at,
    t.due_at,
    t.metadata,
    t.archived_at,
    t.created_at,
    t.updated_at
FROM tasks t
WHERE t.workspace_id = $1
  AND (sqlc.narg(column_id)::uuid IS NULL OR t.column_id = sqlc.narg(column_id)::uuid)
  AND (sqlc.arg(include_archived)::boolean OR t.archived_at IS NULL)
  AND (
      cardinality(sqlc.arg(tag_ids)::uuid[]) = 0
      OR EXISTS (
          SELECT 1
          FROM task_tag_links ttl
          WHERE ttl.task_id = t.id
            AND ttl.tag_id = ANY(sqlc.arg(tag_ids)::uuid[])
      )
  )
ORDER BY t.position ASC, t.id ASC
LIMIT sqlc.arg(page_limit)
OFFSET sqlc.arg(page_offset);

-- name: BoardListColumnTaskPositionsForUpdate :many
SELECT
    id,
    position
FROM tasks
WHERE column_id = $1
  AND archived_at IS NULL
ORDER BY position ASC, id ASC
FOR UPDATE;

-- name: BoardGetTaskByID :one
SELECT
    id,
    board_id,
    workspace_id,
    column_id,
    title,
    description,
    priority,
    position,
    assignee_agent_id,
    worktree_id,
    active_session_id,
    parent_task_id,
    preferred_device_id,
    review_note,
    auto_retry_count,
    last_auto_failed_at,
    due_at,
    metadata,
    archived_at,
    created_at,
    updated_at
FROM tasks
WHERE id = $1
  AND workspace_id = $2;

-- name: BoardGetTaskByIDForUpdate :one
SELECT
    id,
    board_id,
    workspace_id,
    column_id,
    title,
    description,
    priority,
    position,
    assignee_agent_id,
    worktree_id,
    active_session_id,
    parent_task_id,
    preferred_device_id,
    review_note,
    auto_retry_count,
    last_auto_failed_at,
    due_at,
    metadata,
    archived_at,
    created_at,
    updated_at
FROM tasks
WHERE id = $1
  AND workspace_id = $2
FOR UPDATE;

-- name: BoardCreateTask :one
INSERT INTO tasks (
    id,
    board_id,
    workspace_id,
    column_id,
    title,
    description,
    priority,
    position,
    assignee_agent_id,
    worktree_id,
    parent_task_id,
    preferred_device_id,
    created_by_user_id,
    created_by_device_id,
    due_at,
    metadata
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8,
    $9, $10, $11, $12, $13, $14, $15, $16
)
RETURNING
    id,
    board_id,
    workspace_id,
    column_id,
    title,
    description,
    priority,
    position,
    assignee_agent_id,
    worktree_id,
    active_session_id,
    parent_task_id,
    preferred_device_id,
    review_note,
    auto_retry_count,
    last_auto_failed_at,
    due_at,
    metadata,
    archived_at,
    created_at,
    updated_at;

-- name: BoardUpdateTask :one
UPDATE tasks
SET
    title               = $3,
    description         = $4,
    priority            = $5,
    assignee_agent_id   = $6,
    worktree_id         = $7,
    preferred_device_id = $8,
    due_at              = $9,
    metadata            = $10,
    review_note         = $11
WHERE id = $1
  AND workspace_id = $2
RETURNING
    id,
    board_id,
    workspace_id,
    column_id,
    title,
    description,
    priority,
    position,
    assignee_agent_id,
    worktree_id,
    active_session_id,
    parent_task_id,
    preferred_device_id,
    review_note,
    auto_retry_count,
    last_auto_failed_at,
    due_at,
    metadata,
    archived_at,
    created_at,
    updated_at;

-- name: BoardMoveTaskColumnAndPosition :one
UPDATE tasks
SET column_id = $3,
    position  = $4
WHERE id = $1
  AND workspace_id = $2
RETURNING
    id,
    board_id,
    workspace_id,
    column_id,
    title,
    description,
    priority,
    position,
    assignee_agent_id,
    worktree_id,
    active_session_id,
    parent_task_id,
    preferred_device_id,
    review_note,
    auto_retry_count,
    last_auto_failed_at,
    due_at,
    metadata,
    archived_at,
    created_at,
    updated_at;

-- name: BoardUpdateTaskPosition :exec
UPDATE tasks
SET position = $3
WHERE id = $1
  AND workspace_id = $2;

-- name: BoardArchiveTask :one
UPDATE tasks
SET archived_at = $3
WHERE id = $1
  AND workspace_id = $2
RETURNING
    id,
    board_id,
    workspace_id,
    column_id,
    title,
    description,
    priority,
    position,
    assignee_agent_id,
    worktree_id,
    active_session_id,
    parent_task_id,
    preferred_device_id,
    review_note,
    auto_retry_count,
    last_auto_failed_at,
    due_at,
    metadata,
    archived_at,
    created_at,
    updated_at;

-- name: BoardRecordAutoFailure :one
UPDATE tasks
SET auto_retry_count    = auto_retry_count + 1,
    last_auto_failed_at = $3
WHERE id = $1
  AND workspace_id = $2
RETURNING
    auto_retry_count,
    last_auto_failed_at;

-- name: BoardListTagLinksByTaskIDs :many
SELECT
    l.task_id,
    l.tag_id,
    g.name AS tag_name,
    g.color AS tag_color,
    l.source,
    l.confidence,
    l.classifier_run_id,
    l.reason,
    l.created_at
FROM task_tag_links l
JOIN task_tags g ON g.id = l.tag_id
WHERE l.workspace_id = $1
  AND l.task_id = ANY($2::uuid[])
ORDER BY l.created_at ASC, g.name ASC, l.tag_id ASC;

-- name: BoardInsertTaskTagLink :exec
INSERT INTO task_tag_links (
    task_id,
    tag_id,
    workspace_id,
    source,
    assigned_by_user_id,
    assigned_by_agent_id,
    reason
) VALUES (
    $1, $2, $3, $4, $5, $6, $7
)
ON CONFLICT (task_id, tag_id) DO NOTHING;

-- ============================================================================
-- Task Events & Execution Lifecycle
-- ============================================================================

-- name: BoardInsertTaskEvent :one
INSERT INTO task_events (
    id,
    workspace_id,
    task_id,
    actor_type,
    actor_agent_id,
    actor_device_id,
    actor_user_id,
    event_type,
    from_column_id,
    to_column_id,
    payload
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11
)
RETURNING
    id,
    workspace_id,
    task_id,
    actor_type,
    actor_agent_id,
    actor_device_id,
    actor_user_id,
    event_type,
    from_column_id,
    to_column_id,
    payload,
    created_at;

-- name: BoardListTaskEvents :many
SELECT
    id,
    workspace_id,
    task_id,
    actor_type,
    actor_agent_id,
    actor_device_id,
    actor_user_id,
    event_type,
    from_column_id,
    to_column_id,
    payload,
    created_at
FROM task_events
WHERE workspace_id = $1
  AND task_id = $2
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(page_limit)
OFFSET sqlc.arg(page_offset);

-- name: BoardListWorkspaceTaskEventsSince :many
SELECT
    id,
    workspace_id,
    task_id,
    actor_type,
    actor_agent_id,
    actor_device_id,
    actor_user_id,
    event_type,
    from_column_id,
    to_column_id,
    payload,
    created_at
FROM task_events
WHERE workspace_id = $1
  AND created_at > $2
ORDER BY created_at ASC, id ASC
LIMIT $3;

-- name: BoardResolveAgentForSession :one
SELECT
    id,
    workspace_id,
    name,
    role_type,
    model_id,
    default_budget_usd,
    is_default
FROM agents
WHERE id = $1
  AND (workspace_id IS NULL OR workspace_id = $2);

-- name: BoardGetDefaultAgentForWorkspace :one
SELECT
    id,
    workspace_id,
    name,
    role_type,
    model_id,
    default_budget_usd,
    is_default
FROM agents
WHERE (workspace_id = $1 OR workspace_id IS NULL)
ORDER BY (workspace_id = $1) DESC NULLS LAST, is_default DESC, created_at ASC, id ASC
LIMIT 1;

-- name: BoardCreateTaskSession :one
INSERT INTO sessions (
    id,
    workspace_id,
    worktree_id,
    agent_id,
    device_id,
    title,
    max_budget_usd,
    status,
    created_by_user_id,
    session_depth,
    call_chain
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, 'active', $8, 0, '{}'
)
RETURNING
    id,
    workspace_id,
    worktree_id,
    agent_id,
    device_id,
    task_id,
    title,
    max_budget_usd,
    status,
    created_at;

-- name: BoardClaimTaskExecution :one
SELECT *
FROM session_execution_claim(
    sqlc.arg(task_id)::uuid,
    sqlc.arg(session_id)::uuid,
    sqlc.narg(device_id)::uuid,
    sqlc.narg(execution_timeout_seconds)::integer
);

-- name: BoardFinishTaskExecution :one
SELECT *
FROM session_execution_finish(
    sqlc.arg(session_id)::uuid,
    sqlc.arg(terminal_status)::varchar,
    sqlc.narg(terminal_reason)::text,
    sqlc.narg(actor_device_id)::uuid,
    sqlc.narg(expected_fencing_token)::bigint
);

-- ============================================================================
-- Builtin Tools Catalog, Idempotency & Scoped Agents/Sessions
-- ============================================================================

-- name: BuiltinUpsertGlobalTool :one
INSERT INTO tools (
    id,
    workspace_id,
    name,
    description,
    tool_type,
    risk_level,
    input_schema,
    execution_config,
    is_enabled,
    execution_target,
    builtin_key
) VALUES (
    $1, NULL, $2, $3, 'builtin', $4, $5, $6, $7, $8, $9
)
ON CONFLICT (builtin_key) WHERE builtin_key IS NOT NULL DO UPDATE
SET name             = EXCLUDED.name,
    description      = EXCLUDED.description,
    tool_type        = 'builtin',
    risk_level       = EXCLUDED.risk_level,
    input_schema     = EXCLUDED.input_schema,
    execution_config = EXCLUDED.execution_config,
    is_enabled       = EXCLUDED.is_enabled,
    execution_target = EXCLUDED.execution_target
RETURNING
    id,
    workspace_id,
    name,
    description,
    tool_type,
    risk_level,
    input_schema,
    execution_config,
    is_enabled,
    execution_target,
    builtin_key,
    created_at,
    updated_at;

-- name: BuiltinListCatalog :many
SELECT
    id,
    workspace_id,
    name,
    description,
    tool_type,
    risk_level,
    input_schema,
    execution_config,
    is_enabled,
    execution_target,
    builtin_key
FROM tools
WHERE builtin_key IS NOT NULL
  AND is_enabled = true
  AND (workspace_id IS NULL OR workspace_id = sqlc.narg(workspace_id)::uuid)
  AND (sqlc.narg(execution_target)::varchar IS NULL OR execution_target = sqlc.narg(execution_target)::varchar)
ORDER BY builtin_key ASC, id ASC;

-- name: BuiltinGetToolByKey :one
SELECT
    id,
    workspace_id,
    name,
    description,
    tool_type,
    risk_level,
    input_schema,
    execution_config,
    is_enabled,
    execution_target,
    builtin_key
FROM tools
WHERE builtin_key = $1
  AND is_enabled = true
LIMIT 1;

-- name: BuiltinGetDeviceSupportedKeys :one
SELECT
    id,
    supported_builtin_keys
FROM devices
WHERE id = $1;

-- name: BuiltinAcquireIdempotencyKey :execrows
INSERT INTO hub_idempotency_keys (
    workspace_id,
    idempotency_key,
    operation,
    request_hash,
    status,
    expires_at
) VALUES (
    $1, $2, $3, $4, 'in_progress', $5
)
ON CONFLICT (workspace_id, idempotency_key) DO NOTHING;

-- name: BuiltinGetIdempotencyKeyForUpdate :one
SELECT
    workspace_id,
    idempotency_key,
    operation,
    request_hash,
    status,
    response_payload,
    expires_at
FROM hub_idempotency_keys
WHERE workspace_id = $1
  AND idempotency_key = $2
FOR UPDATE;

-- name: BuiltinRefreshExpiredIdempotencyKey :exec
UPDATE hub_idempotency_keys
SET operation        = $3,
    request_hash     = $4,
    status           = 'in_progress',
    response_payload = NULL,
    expires_at       = $5
WHERE workspace_id = $1
  AND idempotency_key = $2;

-- name: BuiltinCompleteIdempotencyKey :exec
UPDATE hub_idempotency_keys
SET status           = 'completed',
    response_payload = $3
WHERE workspace_id = $1
  AND idempotency_key = $2;

-- name: BuiltinGetSessionForExecution :one
SELECT
    id,
    workspace_id,
    worktree_id,
    agent_id,
    device_id,
    parent_session_id,
    task_id,
    max_budget_usd,
    spent_usd,
    reserved_budget_usd,
    status,
    session_depth,
    call_chain,
    execution_fencing_token
FROM sessions
WHERE id = $1
FOR UPDATE;

-- name: BuiltinListAgentTools :many
SELECT
    at.agent_id,
    at.tool_id,
    t.builtin_key,
    t.name,
    at.approval_policy,
    at.policy_rules
FROM agent_tools at
JOIN tools t ON t.id = at.tool_id
WHERE at.agent_id = $1
ORDER BY at.tool_id ASC;

-- name: BuiltinListAgents :many
SELECT
    id,
    workspace_id,
    name,
    role_type,
    model_id,
    system_prompt,
    model_params,
    memory_policy,
    max_steps,
    default_budget_usd,
    is_default,
    created_at,
    updated_at
FROM agents
WHERE workspace_id = $1 OR workspace_id IS NULL
ORDER BY (workspace_id IS NULL) ASC, name ASC, id ASC;

-- name: BuiltinGetAgentByIDForUpdate :one
SELECT
    id,
    workspace_id,
    name,
    role_type,
    model_id,
    system_prompt,
    model_params,
    memory_policy,
    max_steps,
    default_budget_usd,
    is_default,
    created_at,
    updated_at
FROM agents
WHERE id = $1
FOR UPDATE;

-- name: BuiltinCreateAgent :one
INSERT INTO agents (
    id,
    workspace_id,
    name,
    role_type,
    model_id,
    system_prompt,
    model_params,
    memory_policy,
    max_steps,
    default_budget_usd,
    is_default
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11
)
RETURNING
    id,
    workspace_id,
    name,
    role_type,
    model_id,
    system_prompt,
    model_params,
    memory_policy,
    max_steps,
    default_budget_usd,
    is_default,
    created_at,
    updated_at;

-- name: BuiltinUpdateAgent :one
UPDATE agents
SET name               = $3,
    role_type          = $4,
    model_id           = $5,
    system_prompt      = $6,
    model_params       = $7,
    memory_policy      = $8,
    max_steps          = $9,
    default_budget_usd = $10,
    is_default         = $11
WHERE id = $1
  AND workspace_id = $2
RETURNING
    id,
    workspace_id,
    name,
    role_type,
    model_id,
    system_prompt,
    model_params,
    memory_policy,
    max_steps,
    default_budget_usd,
    is_default,
    created_at,
    updated_at;

-- name: BuiltinUpsertAgentTool :exec
INSERT INTO agent_tools (
    agent_id,
    tool_id,
    approval_policy,
    policy_rules
) VALUES (
    $1, $2, $3, $4
)
ON CONFLICT (agent_id, tool_id) DO UPDATE
SET approval_policy = EXCLUDED.approval_policy,
    policy_rules    = EXCLUDED.policy_rules;

-- name: BuiltinDeleteAgentTools :exec
DELETE FROM agent_tools
WHERE agent_id = $1;

-- name: BuiltinReserveParentSessionBudget :one
SELECT *
FROM session_budget_reserve(
    sqlc.arg(session_id)::uuid,
    sqlc.arg(amount)::numeric
);

-- name: BuiltinCreateChildSession :one
INSERT INTO sessions (
    id,
    workspace_id,
    worktree_id,
    agent_id,
    device_id,
    parent_session_id,
    title,
    model_override_id,
    max_budget_usd,
    status,
    created_by_user_id,
    session_depth,
    call_chain
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9, 'queued', $10, $11, $12
)
RETURNING
    id,
    workspace_id,
    worktree_id,
    agent_id,
    device_id,
    parent_session_id,
    task_id,
    title,
    model_override_id,
    max_budget_usd,
    spent_usd,
    reserved_budget_usd,
    status,
    session_depth,
    call_chain,
    created_at,
    updated_at;

-- name: BuiltinListSessions :many
SELECT
    id,
    workspace_id,
    worktree_id,
    agent_id,
    device_id,
    parent_session_id,
    task_id,
    title,
    max_budget_usd,
    spent_usd,
    reserved_budget_usd,
    status,
    session_depth,
    call_chain,
    created_at,
    updated_at
FROM sessions
WHERE workspace_id = $1
  AND (sqlc.narg(status)::varchar IS NULL OR status = sqlc.narg(status)::varchar)
  AND (sqlc.narg(parent_session_id)::uuid IS NULL OR parent_session_id = sqlc.narg(parent_session_id)::uuid)
  AND (sqlc.narg(task_id)::uuid IS NULL OR task_id = sqlc.narg(task_id)::uuid)
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(page_limit)
OFFSET sqlc.arg(page_offset);
