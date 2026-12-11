-- ============================================================================
-- Session listing for client history/browser surfaces (ListSessions RPC).
--
-- Kept separate from the builtin-control-plane queries in board_tools.sql so
-- that the tool-facing BuiltinListSessions projection and ordering stay
-- unchanged. RLS on sessions/messages enforces the workspace boundary; the
-- explicit workspace_id filter keeps the index scan tight for one tenant.
-- ============================================================================

-- name: ListSessionsForWorkspace :many
SELECT
    s.id,
    s.workspace_id,
    s.worktree_id,
    s.agent_id,
    s.device_id,
    s.parent_session_id,
    s.task_id,
    s.title,
    s.max_budget_usd,
    s.spent_usd,
    s.reserved_budget_usd,
    s.status,
    s.session_depth,
    s.call_chain,
    s.created_at,
    s.updated_at,
    COALESCE(mc.message_count, 0)::bigint AS message_count
FROM sessions s
LEFT JOIN LATERAL (
    SELECT count(*) AS message_count
    FROM messages m
    WHERE m.session_id = s.id
) mc ON TRUE
WHERE s.workspace_id = sqlc.arg(workspace_id)::uuid
  AND (sqlc.narg(status)::varchar IS NULL OR s.status = sqlc.narg(status)::varchar)
  AND (sqlc.narg(task_id)::uuid IS NULL OR s.task_id = sqlc.narg(task_id)::uuid)
ORDER BY s.created_at DESC, s.id DESC
LIMIT sqlc.arg(page_limit)
OFFSET sqlc.arg(page_offset);

-- name: CountSessionsForWorkspace :one
SELECT count(*)::bigint
FROM sessions
WHERE workspace_id = sqlc.arg(workspace_id)::uuid
  AND (sqlc.narg(status)::varchar IS NULL OR status = sqlc.narg(status)::varchar)
  AND (sqlc.narg(task_id)::uuid IS NULL OR task_id = sqlc.narg(task_id)::uuid);
