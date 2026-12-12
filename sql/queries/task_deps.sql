-- ============================================================================
-- task_deps.sql — task dependency DAG, subtask orchestration, start gating,
-- device routing and the offline queued-session dispatch queue (issue #22).
--
-- Every query is workspace-scoped so PostgreSQL FORCE RLS (00008/00009) and
-- the explicit predicates agree. Writers rely on the DB trigger
-- z_trg_task_dependencies_no_cycle to reject cycles; the caller maps the
-- resulting SQLSTATE 23514 to a typed conflict error.
-- ============================================================================

-- name: DepsGetTask :one
SELECT
    t.id, t.workspace_id, t.board_id, t.column_id, t.title, t.description,
    t.priority, t.position, t.assignee_agent_id, t.worktree_id,
    t.active_session_id, t.parent_task_id, t.preferred_device_id,
    t.review_note, t.auto_retry_count, t.last_auto_failed_at, t.due_at,
    t.metadata, t.archived_at, t.created_at, t.updated_at,
    c.category AS column_category
FROM tasks t
JOIN task_columns c ON c.id = t.column_id
WHERE t.id = $1 AND t.workspace_id = $2;

-- name: DepsListDependencies :many
SELECT
    d.depends_on_task_id AS task_id,
    t.title,
    t.column_id,
    t.archived_at,
    c.category AS column_category,
    d.created_at
FROM task_dependencies d
JOIN tasks t ON t.id = d.depends_on_task_id AND t.workspace_id = d.workspace_id
JOIN task_columns c ON c.id = t.column_id
WHERE d.task_id = $1 AND d.workspace_id = $2
ORDER BY d.depends_on_task_id ASC;

-- name: DepsListUnfinishedDependencies :many
SELECT
    d.depends_on_task_id AS task_id,
    t.title,
    t.column_id,
    t.archived_at,
    c.category AS column_category
FROM task_dependencies d
JOIN tasks t ON t.id = d.depends_on_task_id AND t.workspace_id = d.workspace_id
JOIN task_columns c ON c.id = t.column_id
WHERE d.task_id = $1
  AND d.workspace_id = $2
  AND c.category <> 'done'
ORDER BY d.depends_on_task_id ASC;

-- name: DepsListDependents :many
SELECT
    d.task_id,
    t.title,
    t.column_id,
    t.archived_at,
    c.category AS column_category,
    d.created_at
FROM task_dependencies d
JOIN tasks t ON t.id = d.task_id AND t.workspace_id = d.workspace_id
JOIN task_columns c ON c.id = t.column_id
WHERE d.depends_on_task_id = $1 AND d.workspace_id = $2
ORDER BY d.task_id ASC;

-- name: DepsInsertDependency :execrows
INSERT INTO task_dependencies (workspace_id, task_id, depends_on_task_id)
VALUES ($1, $2, $3)
ON CONFLICT (task_id, depends_on_task_id) DO NOTHING;

-- name: DepsDeleteDependency :execrows
DELETE FROM task_dependencies
WHERE workspace_id = $1 AND task_id = $2 AND depends_on_task_id = $3;

-- name: DepsCountTasksInWorkspace :one
SELECT count(*)::bigint
FROM tasks
WHERE workspace_id = $1 AND id = ANY(sqlc.arg(task_ids)::uuid[]);

-- name: DepsTaskAncestorDepth :one
WITH RECURSIVE chain AS (
    SELECT t.id, t.parent_task_id, 0 AS depth
    FROM tasks t
    WHERE t.id = $1 AND t.workspace_id = $2
    UNION ALL
    SELECT p.id, p.parent_task_id, c.depth + 1
    FROM tasks p
    JOIN chain c ON p.id = c.parent_task_id
    WHERE p.workspace_id = $2 AND c.depth < 64
)
SELECT COALESCE(max(depth), 0)::integer AS depth FROM chain;

-- name: DepsGetParentTask :one
SELECT
    parent.id,
    parent.title,
    parent.column_id,
    c.category AS column_category,
    parent.archived_at
FROM tasks child
JOIN tasks parent ON parent.id = child.parent_task_id AND parent.workspace_id = child.workspace_id
JOIN task_columns c ON c.id = parent.column_id
WHERE child.id = $1 AND child.workspace_id = $2;

-- name: DepsListDirectSubtasks :many
SELECT
    t.id,
    t.parent_task_id,
    t.title,
    t.column_id,
    c.category AS column_category,
    t.position,
    t.archived_at
FROM tasks t
JOIN task_columns c ON c.id = t.column_id
WHERE t.parent_task_id = $1 AND t.workspace_id = $2
ORDER BY t.position ASC, t.id ASC;

-- name: DepsListSubtree :many
WITH RECURSIVE subtree AS (
    SELECT t.id, t.parent_task_id, 0 AS depth
    FROM tasks t
    WHERE t.id = $1 AND t.workspace_id = $2
    UNION ALL
    SELECT child.id, child.parent_task_id, s.depth + 1
    FROM tasks child
    JOIN subtree s ON child.parent_task_id = s.id
    WHERE child.workspace_id = $2 AND s.depth < 64
)
SELECT
    s.id,
    s.parent_task_id,
    s.depth,
    t.title,
    t.column_id,
    c.category AS column_category,
    t.position,
    t.archived_at
FROM subtree s
JOIN tasks t ON t.id = s.id AND t.workspace_id = $2
JOIN task_columns c ON c.id = t.column_id
ORDER BY s.depth ASC, t.position ASC, s.id ASC;

-- name: DepsInsertSubtask :one
INSERT INTO tasks (
    id, board_id, workspace_id, column_id, title, description, priority, position,
    parent_task_id, created_by_user_id, created_by_device_id
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8,
    $9, $10, $11
)
RETURNING id, title, column_id, parent_task_id, position, created_at;

-- name: DepsUpdateReviewNote :execrows
UPDATE tasks
SET review_note = $3
WHERE id = $1 AND workspace_id = $2;

-- name: DepsClearReviewNote :execrows
UPDATE tasks
SET review_note = NULL
WHERE id = $1 AND workspace_id = $2 AND review_note IS NOT NULL;

-- name: DepsCountStartOverrideEvents :one
SELECT count(*)::bigint
FROM task_events
WHERE workspace_id = $1
  AND task_id = $2
  AND event_type = 'updated'
  AND payload->>'kind' = sqlc.arg(kind)::text
  AND payload->>'override_token' = sqlc.arg(override_token)::text;

-- name: DepsLatestSessionForTask :one
SELECT id, status, created_at
FROM sessions
WHERE workspace_id = $1 AND task_id = $2
ORDER BY created_at DESC, id DESC
LIMIT 1;

-- name: DepsGetDeviceAccess :one
SELECT
    d.id,
    d.status,
    d.last_seen_at,
    dw.access_mode
FROM devices d
JOIN device_workspaces dw ON dw.device_id = d.id AND dw.workspace_id = $2
WHERE d.id = $1;

-- name: DepsGetWorktreeHost :one
SELECT
    w.id AS worktree_id,
    w.device_id,
    d.status AS device_status,
    dw.access_mode
FROM worktrees w
JOIN devices d ON d.id = w.device_id
LEFT JOIN device_workspaces dw ON dw.device_id = d.id AND dw.workspace_id = w.workspace_id
WHERE w.id = $1 AND w.workspace_id = $2;

-- name: DepsListRoutableDevices :many
SELECT
    d.id,
    d.status,
    d.last_seen_at,
    COUNT(s.id) FILTER (WHERE s.status IN ('active', 'waiting_approval', 'paused'))::bigint AS active_sessions
FROM devices d
JOIN device_workspaces dw ON dw.device_id = d.id AND dw.workspace_id = $1
LEFT JOIN sessions s ON s.device_id = d.id AND s.workspace_id = $1
WHERE dw.access_mode = 'execute'
  AND d.status IN ('online', 'busy')
GROUP BY d.id, d.status, d.last_seen_at
ORDER BY
    CASE WHEN d.status = 'online' THEN 0 ELSE 1 END,
    active_sessions ASC,
    d.last_seen_at DESC NULLS LAST,
    d.id ASC
LIMIT sqlc.arg(row_limit)::integer;

-- name: DepsGetDefaultAgent :one
SELECT id, default_budget_usd
FROM agents
WHERE workspace_id = $1 OR workspace_id IS NULL
ORDER BY (workspace_id = $1) DESC NULLS LAST, is_default DESC, created_at ASC, id ASC
LIMIT 1;

-- name: DepsGetAgent :one
SELECT id, default_budget_usd
FROM agents
WHERE id = $1 AND (workspace_id IS NULL OR workspace_id = $2);

-- name: DepsGetQueuedSessionForTask :one
SELECT id, workspace_id, task_id, device_id, status, created_at
FROM sessions
WHERE workspace_id = $1 AND task_id = $2 AND status = 'queued'
ORDER BY created_at ASC, id ASC
LIMIT 1;

-- name: DepsGetQueuedSession :one
SELECT id, workspace_id, task_id, device_id, agent_id, worktree_id, status, created_at
FROM sessions
WHERE id = $1 AND workspace_id = $2
FOR UPDATE;

-- name: DepsInsertQueuedSession :one
INSERT INTO sessions (
    id, workspace_id, worktree_id, agent_id, device_id, task_id,
    title, max_budget_usd, status, created_by_user_id, session_depth, call_chain
) VALUES (
    $1, $2, $3, $4, $5, $6,
    $7, $8, 'queued', $9, 0, '{}'
)
RETURNING id, task_id, device_id, status, created_at;

-- name: DepsMarkQueuedSessionActive :execrows
UPDATE sessions
SET status = 'active'
WHERE id = $1 AND workspace_id = $2 AND status = 'queued';

-- name: DepsListDispatchableQueuedSessions :many
SELECT
    s.id AS session_id,
    s.workspace_id,
    s.task_id,
    s.device_id,
    s.created_at
FROM sessions s
JOIN tasks t ON t.id = s.task_id AND t.workspace_id = s.workspace_id
JOIN task_columns c ON c.id = t.column_id
JOIN devices d ON d.id = s.device_id
JOIN device_workspaces dw ON dw.device_id = d.id AND dw.workspace_id = s.workspace_id
WHERE s.workspace_id = $1
  AND s.status = 'queued'
  AND s.task_id IS NOT NULL
  AND t.archived_at IS NULL
  AND t.active_session_id IS NULL
  AND c.category <> 'done'
  AND d.status IN ('online', 'busy')
  AND dw.access_mode = 'execute'
  AND NOT EXISTS (
      SELECT 1
      FROM task_dependencies dep
      JOIN tasks dt ON dt.id = dep.depends_on_task_id AND dt.workspace_id = dep.workspace_id
      JOIN task_columns dc ON dc.id = dt.column_id
      WHERE dep.task_id = t.id
        AND dep.workspace_id = t.workspace_id
        AND dc.category <> 'done'
  )
ORDER BY s.created_at ASC, s.id ASC
LIMIT sqlc.arg(row_limit)::integer
FOR UPDATE OF s SKIP LOCKED;

-- name: DepsListQueueCandidateDevices :many
SELECT
    d.id,
    d.status,
    d.last_seen_at
FROM devices d
JOIN device_workspaces dw ON dw.device_id = d.id AND dw.workspace_id = $1
WHERE dw.access_mode = 'execute'
  AND d.status = 'offline'
ORDER BY d.last_seen_at DESC NULLS LAST, d.id ASC
LIMIT sqlc.arg(row_limit)::integer;

-- name: DepsListQueuedSessionWorkspaces :many
SELECT DISTINCT workspace_id
FROM sessions
WHERE status = 'queued'
ORDER BY workspace_id ASC;
