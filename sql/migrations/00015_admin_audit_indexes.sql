-- ============================================================================
-- 00015: Admin audit/event feed indexes
--
-- The Phase B3 read-only audit feed unions task_events and tool_approvals per
-- workspace, ordered by event time DESC, id DESC. No table is added; these
-- indexes keep the per-source scans and merge order cheap as a workspace grows.
--
-- tool_approvals event time is COALESCE(decided_at, created_at): a decided row
-- is ordered at the decision instant, a pending/cancelled row at its request
-- instant. The expression index matches that projection exactly.
-- ============================================================================

-- +goose Up

CREATE INDEX IF NOT EXISTS idx_task_events_ws_created
    ON task_events (workspace_id, created_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS idx_tool_approvals_ws_event_time
    ON tool_approvals (workspace_id, (COALESCE(decided_at, created_at)) DESC, id DESC);

-- +goose Down

DROP INDEX IF EXISTS idx_tool_approvals_ws_event_time;
DROP INDEX IF EXISTS idx_task_events_ws_created;
