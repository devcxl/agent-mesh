-- ============================================================================
-- Resident node daemon work discovery (HubControlService.WaitForWork).
--
-- Both queries are read-only polls. They never claim, lease or mutate: the
-- daemon calls SessionClaim/AcquireWorktreeLease afterwards and those calls
-- resolve concurrent daemons.
--
-- The caller is always one authenticated device (`device_id` comes from the
-- request scope, never from the body), so every row is filtered by:
--
--   * an `execute` grant in device_workspaces for the session workspace;
--   * the device being online/busy;
--   * workspace and device `max_concurrent_sessions` headroom, counting
--     active/waiting_approval/paused rows (queued and waiting_input are idle).
--
-- Worktree paths are joined only when the worktree belongs to the caller, so a
-- daemon can never read another device's local checkout path.
-- ============================================================================

-- name: DaemonListQueuedWork :many
SELECT
    s.id            AS session_id,
    s.task_id,
    s.workspace_id,
    s.agent_id,
    s.worktree_id,
    s.head_message_id,
    s.title,
    a.model_id,
    a.system_prompt,
    w.local_path    AS worktree_path
FROM sessions s
JOIN tasks t ON t.id = s.task_id AND t.workspace_id = s.workspace_id
JOIN task_columns tc ON tc.id = t.column_id
JOIN agents a ON a.id = s.agent_id
JOIN workspaces ws ON ws.id = s.workspace_id
JOIN devices d ON d.id = sqlc.arg(device_id)::uuid
JOIN device_workspaces dw
    ON dw.device_id = d.id
   AND dw.workspace_id = s.workspace_id
   AND dw.access_mode = 'execute'
LEFT JOIN worktrees w
    ON w.id = s.worktree_id
   AND w.device_id = d.id
   AND w.workspace_id = s.workspace_id
WHERE s.status = 'queued'
  AND s.task_id IS NOT NULL
  AND t.archived_at IS NULL
  AND t.active_session_id IS NULL
  AND tc.category <> 'done'
  AND d.status IN ('online', 'busy')
  -- An assigned queued row belongs to one device; an unassigned row may be
  -- claimed by any device holding an execute grant (the claim resolves races).
  AND (s.device_id IS NULL OR s.device_id = d.id)
  AND NOT EXISTS (
      SELECT 1
      FROM task_dependencies dep
      JOIN tasks dt ON dt.id = dep.depends_on_task_id AND dt.workspace_id = dep.workspace_id
      JOIN task_columns dc ON dc.id = dt.column_id
      WHERE dep.task_id = t.id
        AND dep.workspace_id = t.workspace_id
        AND dc.category <> 'done'
  )
  AND (
      SELECT count(*)
      FROM sessions x
      WHERE x.workspace_id = s.workspace_id
        AND x.id <> s.id
        AND x.status IN ('active', 'waiting_approval', 'paused')
  ) < ws.max_concurrent_sessions
  AND (
      SELECT count(*)
      FROM sessions y
      WHERE y.device_id = d.id
        AND y.id <> s.id
        AND y.status IN ('active', 'waiting_approval', 'paused')
  ) < d.max_concurrent_sessions
ORDER BY s.created_at ASC, s.id ASC
LIMIT sqlc.arg(row_limit)::integer;

-- name: DaemonListPendingTurnWork :many
SELECT
    s.id            AS session_id,
    s.task_id,
    s.workspace_id,
    s.agent_id,
    s.worktree_id,
    s.head_message_id,
    s.title,
    a.model_id,
    a.system_prompt,
    w.local_path    AS worktree_path,
    s.pending_turn_at
FROM sessions s
JOIN agents a ON a.id = s.agent_id
JOIN workspaces ws ON ws.id = s.workspace_id
JOIN devices d ON d.id = sqlc.arg(device_id)::uuid
JOIN device_workspaces dw
    ON dw.device_id = d.id
   AND dw.workspace_id = s.workspace_id
   AND dw.access_mode = 'execute'
LEFT JOIN worktrees w
    ON w.id = s.worktree_id
   AND w.device_id = d.id
   AND w.workspace_id = s.workspace_id
WHERE s.status = 'waiting_input'
  AND s.pending_turn_at IS NOT NULL
  -- A follow-up belongs to the executing device; never hand it to another node.
  AND s.device_id = d.id
  AND d.status IN ('online', 'busy')
  AND (
      SELECT count(*)
      FROM sessions x
      WHERE x.workspace_id = s.workspace_id
        AND x.id <> s.id
        AND x.status IN ('active', 'waiting_approval', 'paused')
  ) < ws.max_concurrent_sessions
  AND (
      SELECT count(*)
      FROM sessions y
      WHERE y.device_id = d.id
        AND y.id <> s.id
        AND y.status IN ('active', 'waiting_approval', 'paused')
  ) < d.max_concurrent_sessions
ORDER BY s.pending_turn_at ASC, s.id ASC
LIMIT sqlc.arg(row_limit)::integer;
