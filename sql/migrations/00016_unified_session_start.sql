-- ============================================================================
-- 00016: Unified, capacity-safe task session start
--
-- Online `StartTaskSession` and offline queued dispatch used to take different
-- paths: the online path checked workspace capacity only after routing, the
-- queued path never checked it, and a new idempotency key could insert a second
-- non-terminal session for the same task. This migration makes the database the
-- single authority for both:
--
--   * a partial unique index allows at most one open session per task;
--   * `session_start_admit` locks the workspace (then the device) and reports
--     whether the workspace/device `max_concurrent_sessions` ceiling still has a
--     slot. Active/waiting_approval/paused count; queued/waiting_input do not.
--   * `session_execution_claim_guarded` runs that admission check before the
--     existing claim, so a `queued -> active` promotion cannot exceed the limit.
--
-- The node-side `waiting_input + pending_turn -> active` promotion is checked by
-- the gateway in the same transaction (session_start_admit) so the lease path
-- stays unchanged and compatible with the reaper.
-- ============================================================================

-- +goose Up

-- Refuse a silent migration when legacy data already violates the invariant:
-- the operator must resolve the duplicate sessions deliberately instead of
-- having one of them dropped from the index.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (
        SELECT 1
        FROM sessions
        WHERE task_id IS NOT NULL
          AND status IN ('queued', 'active', 'waiting_approval', 'paused', 'waiting_input')
        GROUP BY task_id
        HAVING count(*) > 1
    ) THEN
        RAISE EXCEPTION '00016 up: tasks with more than one open session exist; close duplicates before migrating';
    END IF;
END $$;
-- +goose StatementEnd

CREATE UNIQUE INDEX IF NOT EXISTS uq_sessions_open_task
    ON sessions (task_id)
    WHERE task_id IS NOT NULL
      AND status IN ('queued', 'active', 'waiting_approval', 'paused', 'waiting_input');

-- Admission gate shared by every start/promote path.
--
-- p_session_id is excluded from both counts: an active row that is merely
-- re-claiming (retry, heartbeat, lease re-acquire) must not count against
-- itself, and the caller always passes the session it is about to start.
-- The workspace row lock serializes concurrent starts in one workspace, so the
-- counted value cannot change before the caller inserts/claims.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION session_start_admit(
    p_workspace_id UUID,
    p_session_id UUID,
    p_device_id UUID DEFAULT NULL
) RETURNS TABLE (
    admitted BOOLEAN,
    reason TEXT,
    workspace_active INTEGER,
    workspace_limit INTEGER,
    device_active INTEGER,
    device_limit INTEGER
)
LANGUAGE plpgsql SET search_path = public, pg_temp AS $$
DECLARE
    v_ws_limit INTEGER;
    v_ws_active INTEGER;
    v_dev_limit INTEGER;
    v_dev_active INTEGER;
BEGIN
    IF p_workspace_id IS NULL OR p_session_id IS NULL THEN
        RETURN QUERY SELECT false, 'invalid_arguments'::text, 0, 0, 0, 0;
        RETURN;
    END IF;

    SELECT w.max_concurrent_sessions INTO v_ws_limit
    FROM workspaces w
    WHERE w.id = p_workspace_id
    FOR UPDATE;
    IF NOT FOUND THEN
        RETURN QUERY SELECT false, 'workspace_not_found'::text, 0, 0, 0, 0;
        RETURN;
    END IF;

    SELECT count(*)::int INTO v_ws_active
    FROM sessions s
    WHERE s.workspace_id = p_workspace_id
      AND s.id <> p_session_id
      AND s.status IN ('active', 'waiting_approval', 'paused');

    IF v_ws_active >= v_ws_limit THEN
        RETURN QUERY SELECT false, 'workspace_concurrency_reached'::text,
                            v_ws_active, v_ws_limit, 0, 0;
        RETURN;
    END IF;

    IF p_device_id IS NOT NULL THEN
        SELECT d.max_concurrent_sessions INTO v_dev_limit
        FROM devices d
        WHERE d.id = p_device_id
        FOR UPDATE;
        IF NOT FOUND THEN
            RETURN QUERY SELECT false, 'device_not_found'::text,
                                v_ws_active, v_ws_limit, 0, 0;
            RETURN;
        END IF;

        SELECT count(*)::int INTO v_dev_active
        FROM sessions s
        WHERE s.device_id = p_device_id
          AND s.id <> p_session_id
          AND s.status IN ('active', 'waiting_approval', 'paused');

        IF v_dev_active >= v_dev_limit THEN
            RETURN QUERY SELECT false, 'device_concurrency_reached'::text,
                                v_ws_active, v_ws_limit, v_dev_active, v_dev_limit;
            RETURN;
        END IF;

        RETURN QUERY SELECT true, 'admitted'::text,
                            v_ws_active, v_ws_limit, v_dev_active, v_dev_limit;
        RETURN;
    END IF;

    RETURN QUERY SELECT true, 'admitted'::text, v_ws_active, v_ws_limit, 0, 0;
END $$;
-- +goose StatementEnd

-- Guarded claim: the workspace admission gate runs before `session_execution_claim`,
-- and a queued session is promoted to active in the same statement that records
-- the execution deadline. Callers must already hold (or acquire here) the
-- canonical workspace -> session -> task lock order.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION session_execution_claim_guarded(
    p_task_id UUID,
    p_session_id UUID,
    p_device_id UUID DEFAULT NULL,
    p_execution_timeout_seconds INTEGER DEFAULT 300
) RETURNS TABLE (
    claimed BOOLEAN,
    task_id UUID,
    execution_deadline_at TIMESTAMPTZ,
    reason TEXT,
    workspace_active INTEGER,
    workspace_limit INTEGER,
    device_active INTEGER,
    device_limit INTEGER
)
LANGUAGE plpgsql SET search_path = public, pg_temp AS $$
DECLARE
    v_workspace UUID;
    v_device UUID;
    v_admit RECORD;
    v_claim RECORD;
BEGIN
    SELECT s.workspace_id, COALESCE(p_device_id, s.device_id)
      INTO v_workspace, v_device
    FROM sessions s
    WHERE s.id = p_session_id;

    IF NOT FOUND THEN
        RETURN QUERY SELECT false, p_task_id, NULL::timestamptz,
                            'session_not_found'::text, 0, 0, 0, 0;
        RETURN;
    END IF;

    SELECT * INTO v_admit
    FROM session_start_admit(v_workspace, p_session_id, v_device);

    IF NOT v_admit.admitted THEN
        RETURN QUERY SELECT false, p_task_id, NULL::timestamptz, v_admit.reason,
                            v_admit.workspace_active, v_admit.workspace_limit,
                            v_admit.device_active, v_admit.device_limit;
        RETURN;
    END IF;

    SELECT * INTO v_claim
    FROM session_execution_claim(p_task_id, p_session_id, p_device_id, p_execution_timeout_seconds);

    IF v_claim.claimed THEN
        UPDATE sessions s
        SET status = 'active'
        WHERE s.id = p_session_id AND s.status = 'queued';
    END IF;

    RETURN QUERY SELECT v_claim.claimed, v_claim.task_id, v_claim.execution_deadline_at,
                        v_claim.reason, v_admit.workspace_active, v_admit.workspace_limit,
                        v_admit.device_active, v_admit.device_limit;
END $$;
-- +goose StatementEnd

-- +goose Down

DROP FUNCTION IF EXISTS session_execution_claim_guarded(uuid, uuid, uuid, integer);
DROP FUNCTION IF EXISTS session_start_admit(uuid, uuid, uuid);
DROP INDEX IF EXISTS uq_sessions_open_task;
