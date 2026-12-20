-- ============================================================================
-- Resident node daemon work discovery (HubControlService.WaitForWork).
--
-- The three projections are read-only polls: they never claim or lease the
-- offered work, and the daemon calls SessionClaim/AcquireWorktreeLease
-- afterwards to resolve concurrent daemons. WaitForWork may separately run a
-- bounded, device-authorized reconciliation of permanently stale approval
-- epochs before querying these projections; that reconciliation is supported
-- only for an online/busy device with a current workspace execute grant and
-- worktree ownership, and is independently excluded from these queries so
-- skipped/overflow rows can never starve runnable work.
--
-- Approval batches without an execution-claim protocol authority are still
-- readable here for drain/manual reconciliation; execution itself fails closed.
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
LEFT JOIN tasks t ON t.id = s.task_id AND t.workspace_id = s.workspace_id
LEFT JOIN task_columns tc ON tc.id = t.column_id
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
WHERE (
    (
      s.task_id IS NOT NULL
      AND t.id IS NOT NULL
      AND t.archived_at IS NULL
      AND tc.category <> 'done'
      AND (
          -- Offline/dispatch queued task session (no task claim yet).
          (s.status = 'queued' AND t.active_session_id IS NULL)
          -- Online StartTaskSession claims the task immediately and creates an
          -- active row before any node has leased it. Offer that unleased row to
          -- the assigned daemon; once a node acquires the worktree lease the
          -- session carries a fencing token and is no longer offered here.
          OR (
              s.status = 'active'
              AND t.active_session_id = s.id
              AND s.device_id = d.id
              AND s.execution_fencing_token IS NULL
              AND NOT EXISTS (
                  SELECT 1
                  FROM worktrees lw
                  WHERE lw.id = s.worktree_id
                    AND lw.lease_session_id IS NOT NULL
                    AND lw.lease_expires_at IS NOT NULL
                    AND lw.lease_expires_at > clock_timestamp()
              )
          )
      )
    )
    OR (
      -- Task-less child sessions created by session_create share the queue but
      -- have no task row. Offer queued rows and active rows created for an
      -- online device that no node has leased yet.
      s.task_id IS NULL
      AND (
          s.status = 'queued'
          OR (
              s.status = 'active'
              AND s.device_id = d.id
              AND s.execution_started_at IS NOT NULL
              AND s.execution_deadline_at > clock_timestamp()
              AND s.execution_fencing_token IS NULL
              AND NOT EXISTS (
                  SELECT 1
                  FROM worktrees lw
                  WHERE lw.id = s.worktree_id
                    AND lw.lease_session_id IS NOT NULL
                    AND lw.lease_expires_at IS NOT NULL
                    AND lw.lease_expires_at > clock_timestamp()
              )
          )
      )
    )
  )
  AND d.status IN ('online', 'busy')
  -- An assigned queued row belongs to one device; an unassigned row may be
  -- claimed by any device holding an execute grant (the claim resolves races).
  AND (s.device_id IS NULL OR s.device_id = d.id)
  AND NOT (s.id = ANY(sqlc.arg(exclude_session_ids)::uuid[]))
  AND (s.worktree_id IS NULL OR NOT (s.worktree_id = ANY(sqlc.arg(exclude_worktree_ids)::uuid[])))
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
ORDER BY
    CASE WHEN s.status = 'active' THEN 0 ELSE 1 END,
    s.created_at ASC,
    s.id ASC
LIMIT sqlc.arg(row_limit)::integer;

-- name: DaemonListApprovalResumeWork :many
WITH RECURSIVE approval_sessions AS (
    SELECT s0.id, s0.head_message_id
    FROM sessions s0
    WHERE s0.status IN ('waiting_approval', 'active')
      AND s0.device_id = sqlc.arg(device_id)::uuid
),
active_branch(session_id, id, depth) AS (
    SELECT a.id, mh.id, 0
    FROM approval_sessions a
    JOIN messages mh
      ON mh.id = a.head_message_id
     AND mh.session_id = a.id
    UNION ALL
    SELECT ab.session_id, mp.id, ab.depth + 1
    FROM active_branch ab
    JOIN messages cur
      ON cur.id = ab.id
     AND cur.session_id = ab.session_id
    JOIN messages mp
      ON mp.id = cur.parent_id
     AND mp.session_id = ab.session_id
    WHERE ab.depth < 10000
)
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
    ta.approval_batch_id,
    -- Use the session's current epoch (not the epoch frozen on the approval
    -- row) so repeated restarts while still waiting can each re-acquire.
    COALESCE(s.execution_fencing_token, ta.expected_fencing_token, 0)::bigint AS approval_expected_fencing_token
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
JOIN LATERAL (
    SELECT ta.approval_batch_id, ta.expected_fencing_token
    FROM tool_approvals ta
    JOIN message_blocks mb
        ON mb.id = ta.message_block_id
       AND mb.session_id = ta.session_id
    JOIN messages m
        ON m.id = mb.message_id
       AND m.session_id = s.id
    WHERE ta.workspace_id = s.workspace_id
      AND ta.session_id = s.id
      AND mb.block_type = 'tool_use'
      AND mb.tool_call_id IS NOT NULL
      -- The approval batch belongs to the assistant message that is still the
      -- branch head: the tool result was never persisted before the crash.
      AND mb.message_id = s.head_message_id
      -- Pair a tool_result with the exact assistant message + block that
      -- produced the tool_use and require the result to be on the active
      -- branch (ancestor path from head). Earlier results with the same
      -- tool_call_id, or results on a forked branch, do not satisfy this use.
      AND NOT EXISTS (
          SELECT 1
          FROM message_blocks tr
          JOIN messages tm
              ON tm.id = tr.message_id
             AND tm.session_id = s.id
          WHERE tr.session_id = s.id
            AND tr.block_type = 'tool_result'
            AND tr.tool_call_id = mb.tool_call_id
            AND tm.parent_id = mb.message_id
            AND EXISTS (
                SELECT 1
                FROM active_branch ab
                WHERE ab.session_id = s.id
                  AND ab.id = tm.id
                  AND ab.depth > 0
            )
      )
    ORDER BY ta.created_at DESC, ta.id DESC
    LIMIT 1
) ta ON TRUE
WHERE s.status IN ('waiting_approval', 'active')
  AND s.device_id = d.id
  AND d.status IN ('online', 'busy')
  AND NOT (s.id = ANY(sqlc.arg(exclude_session_ids)::uuid[]))
  AND (s.worktree_id IS NULL OR NOT (s.worktree_id = ANY(sqlc.arg(exclude_worktree_ids)::uuid[])))
  -- Independently exclude permanently stale approval epochs from being
  -- offered, even if the bounded reconciler skipped a locked row or hit its
  -- limit: such a session can never re-acquire the worktree at its old epoch
  -- and must not win discovery forever. Zero/empty epoch is allowed for
  -- unfenced sessions (worktree_id NULL), not for a bound worktree.
  AND NOT (
      s.worktree_id IS NOT NULL
      AND s.execution_fencing_token IS NOT NULL
      AND EXISTS (
          SELECT 1
          FROM worktrees sw
          WHERE sw.id = s.worktree_id
            AND sw.workspace_id = s.workspace_id
            AND sw.fencing_token > s.execution_fencing_token
      )
  )
  -- A healthy waiter releases the worktree lease while blocked in approval
  -- wait; its short-TTL waiter heartbeat distinguishes it from an orphaned
  -- session. A crashed waiter's row expires quickly and becomes resumable.
  AND NOT EXISTS (
      SELECT 1
      FROM approval_waiters aw
      WHERE aw.session_id = s.id
        AND aw.expires_at > clock_timestamp()
        AND aw.device_id = s.device_id
        AND ta.approval_batch_id IS NOT NULL
        AND aw.approval_batch_id = ta.approval_batch_id
  )
  -- Any live worktree lease (this session resuming/executing, or another
  -- session holding the worktree) makes worktree execution unavailable.
  AND NOT EXISTS (
      SELECT 1
      FROM worktrees lw
      WHERE lw.id = s.worktree_id
        AND lw.lease_session_id IS NOT NULL
        AND lw.lease_expires_at IS NOT NULL
        AND lw.lease_expires_at > clock_timestamp()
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
ORDER BY s.updated_at ASC, s.id ASC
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
  AND NOT (s.id = ANY(sqlc.arg(exclude_session_ids)::uuid[]))
  AND (s.worktree_id IS NULL OR NOT (s.worktree_id = ANY(sqlc.arg(exclude_worktree_ids)::uuid[])))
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
