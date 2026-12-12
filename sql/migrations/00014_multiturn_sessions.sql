-- ============================================================================
-- 00014: Multi-turn interactive sessions
--
-- Adds the non-terminal `waiting_input` status: a session that finished a turn
-- and is idle, waiting for a user follow-up. This migration:
--   * widens the sessions status CHECK with `waiting_input`;
--   * adds sessions.pending_turn_at (set by AppendUserMessage, consumed by the
--     next lease acquire) plus a partial index for the dispatch scan;
--   * teaches worktree_lease_acquire to promote a waiting_input session with a
--     pending turn back to `active` in the same transaction as the new epoch;
--   * keeps execution_lifecycle_converge off idle sessions, and releases only
--     expired dangling leases left behind by a crashed node.
--
-- Terminal statuses stay irreversible (exec_guard_session_terminal from 00006).
-- See docs/dev/architecture/multi-turn-sessions.md for the lifecycle contract.
-- ============================================================================

-- +goose Up

ALTER TABLE sessions
    ADD COLUMN IF NOT EXISTS pending_turn_at TIMESTAMPTZ;

-- One pending follow-up per session: AppendUserMessage requires this to be NULL
-- while the session is waiting_input, and the lease acquire clears it.
CREATE INDEX IF NOT EXISTS idx_sessions_pending_turn
    ON sessions (pending_turn_at)
    WHERE pending_turn_at IS NOT NULL;

ALTER TABLE sessions DROP CONSTRAINT IF EXISTS chk_sessions_lifecycle_status;
ALTER TABLE sessions ADD CONSTRAINT chk_sessions_lifecycle_status CHECK (status IN (
    'queued', 'active', 'waiting_approval', 'paused', 'waiting_input',
    'completed', 'failed', 'aborted', 'archived'
));

-- Lease acquire: a waiting_input session needs a pending turn to become active
-- again; without one it is idle and must not be re-executed. The promotion and
-- the new fencing epoch happen in one statement so no observer sees an active
-- session with a stale/empty epoch.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION worktree_lease_acquire(
    p_worktree_id UUID, p_session_id UUID, p_device_id UUID,
    p_expected_fencing_token BIGINT DEFAULT NULL,
    p_lease_seconds INTEGER DEFAULT 60, p_execution_timeout_seconds INTEGER DEFAULT 300
) RETURNS TABLE (acquired BOOLEAN, fencing_token BIGINT, lease_expires_at TIMESTAMPTZ,
                 execution_deadline_at TIMESTAMPTZ, reason TEXT)
LANGUAGE plpgsql SET search_path = public, pg_temp AS $$
DECLARE s sessions%ROWTYPE; w worktrees%ROWTYPE;
        v_now TIMESTAMPTZ; v_token BIGINT; v_expires TIMESTAMPTZ; v_deadline TIMESTAMPTZ;
BEGIN
    IF p_device_id IS NULL THEN
        RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'device_required'::text; RETURN;
    END IF;
    IF p_lease_seconds IS NULL OR p_execution_timeout_seconds IS NULL
       OR p_lease_seconds NOT BETWEEN 1 AND 3600 OR p_execution_timeout_seconds NOT BETWEEN 30 AND 86400 THEN
        RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'invalid_ttl'::text; RETURN;
    END IF;
    SELECT * INTO s FROM sessions WHERE id = p_session_id FOR UPDATE;
    IF NOT FOUND THEN RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'session_not_found'::text; RETURN; END IF;
    IF s.status IN ('completed', 'failed', 'aborted', 'archived') THEN
        RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'session_terminal'::text; RETURN; END IF;
    IF s.status = 'waiting_input' AND s.pending_turn_at IS NULL THEN
        RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'awaiting_input'::text; RETURN; END IF;
    IF s.worktree_id IS DISTINCT FROM p_worktree_id THEN
        RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'session_worktree_mismatch'::text; RETURN; END IF;
    IF s.device_id IS NOT NULL AND s.device_id IS DISTINCT FROM p_device_id THEN
        RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'session_device_mismatch'::text; RETURN; END IF;
    SELECT * INTO w FROM worktrees WHERE id = p_worktree_id FOR UPDATE;
    v_now := clock_timestamp();
    IF s.execution_started_at IS NOT NULL AND s.execution_deadline_at IS NOT NULL
       AND s.execution_deadline_at <= v_now THEN
        RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'execution_expired'::text; RETURN; END IF;
    IF NOT FOUND THEN RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'worktree_not_found'::text; RETURN; END IF;
    IF w.status <> 'active' THEN RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'worktree_not_active'::text; RETURN; END IF;
    IF w.device_id IS DISTINCT FROM p_device_id THEN
        RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'not_worktree_host'::text; RETURN; END IF;
    IF w.workspace_id <> s.workspace_id THEN
        RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'workspace_mismatch'::text; RETURN; END IF;
    IF w.lease_session_id IS NOT NULL AND w.lease_expires_at IS NOT NULL
       AND w.lease_expires_at > v_now THEN
        RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'lease_held'::text; RETURN; END IF;
    IF s.execution_fencing_token IS NOT NULL THEN
        IF s.execution_fencing_token IS DISTINCT FROM w.fencing_token
           OR p_expected_fencing_token IS DISTINCT FROM s.execution_fencing_token THEN
            RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'stale_fencing_token'::text; RETURN; END IF;
    ELSIF p_expected_fencing_token IS NOT NULL THEN
        RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'unexpected_fencing_token'::text; RETURN;
    END IF;
    v_token := w.fencing_token + 1;
    v_expires := v_now + make_interval(secs => p_lease_seconds);
    v_deadline := v_now + make_interval(secs => p_execution_timeout_seconds);
    UPDATE worktrees w2 SET lease_session_id = p_session_id, lease_device_id = p_device_id,
        lease_expires_at = v_expires, fencing_token = v_token WHERE w2.id = p_worktree_id;
    UPDATE sessions s2 SET device_id = COALESCE(s2.device_id, p_device_id),
        status = CASE WHEN s2.status = 'waiting_input' THEN 'active' ELSE s2.status END,
        pending_turn_at = CASE WHEN s2.status = 'waiting_input' THEN NULL ELSE s2.pending_turn_at END,
        execution_started_at = COALESCE(s2.execution_started_at, v_now),
        execution_deadline_at = v_deadline, execution_fencing_token = v_token
    WHERE s2.id = p_session_id;
    RETURN QUERY SELECT true, v_token, v_expires, v_deadline, 'acquired'::text;
END $$;
-- +goose StatementEnd

-- Convergence: waiting_input sessions are idle and never have a live deadline,
-- so the expired-run loop must not finish them. A crashed node can still leave a
-- dangling lease pointer; release it once expired so the next turn can acquire.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION execution_lifecycle_converge(
    p_limit INTEGER DEFAULT 100, p_lease_grace_seconds INTEGER DEFAULT 30
) RETURNS TABLE (session_id UUID, action TEXT, new_status VARCHAR(32),
                 lease_released BOOLEAN, task_released BOOLEAN, reason TEXT)
LANGUAGE plpgsql SET search_path = public, pg_temp AS $$
DECLARE s RECORD; f RECORD; v_reason TEXT;
BEGIN
    IF p_limit IS NULL OR p_lease_grace_seconds IS NULL
       OR p_limit NOT BETWEEN 1 AND 1000 OR p_lease_grace_seconds NOT BETWEEN 0 AND 3600 THEN
        RAISE EXCEPTION 'invalid convergence bounds'; END IF;
    FOR s IN
        SELECT x.id, x.execution_deadline_at FROM sessions x
        WHERE x.status IN ('active', 'waiting_approval', 'paused')
          AND x.execution_started_at IS NOT NULL
          AND ((x.execution_deadline_at IS NOT NULL AND x.execution_deadline_at <= clock_timestamp())
               OR EXISTS (SELECT 1 FROM worktrees w WHERE w.lease_session_id = x.id
                          AND w.lease_expires_at IS NOT NULL
                          AND w.lease_expires_at <= clock_timestamp() - make_interval(secs => p_lease_grace_seconds)))
        ORDER BY x.execution_deadline_at NULLS LAST, x.id FOR UPDATE OF x SKIP LOCKED LIMIT p_limit
    LOOP
        v_reason := CASE WHEN s.execution_deadline_at IS NOT NULL AND s.execution_deadline_at <= clock_timestamp()
                         THEN 'execution_deadline_exceeded' ELSE 'lease_expired' END;
        SELECT f2.transitioned, f2.status, f2.lease_released, f2.task_released, f2.reason INTO f
        FROM session_execution_finish(s.id, 'failed', v_reason, NULL, NULL) f2;
        RETURN QUERY SELECT s.id, 'session_finished'::text, f.status, f.lease_released, f.task_released, v_reason;
    END LOOP;
    FOR s IN
        SELECT t.id AS task_id, t.active_session_id, x.status FROM tasks t JOIN sessions x ON x.id = t.active_session_id
        WHERE t.active_session_id IS NOT NULL AND x.status IN ('completed', 'failed', 'aborted', 'archived')
        ORDER BY t.id FOR UPDATE OF t SKIP LOCKED LIMIT p_limit
    LOOP
        UPDATE tasks t2 SET active_session_id = NULL WHERE t2.id = s.task_id AND t2.active_session_id = s.active_session_id;
        IF FOUND THEN
            INSERT INTO task_events (task_id, actor_type, event_type, payload)
            VALUES (s.task_id, 'system',
                    CASE s.status WHEN 'completed' THEN 'session_completed' WHEN 'aborted' THEN 'session_aborted'
                                  WHEN 'archived' THEN 'session_completed' ELSE 'session_failed' END,
                    jsonb_build_object('session_id', s.active_session_id, 'reconciled', true, 'reason', 'terminal_session_claim'));
            RETURN QUERY SELECT s.active_session_id, 'orphan_claim_released'::text, s.status, false, true, 'terminal_session_claim'::text;
        END IF;
    END LOOP;
    FOR s IN
        SELECT w.id AS worktree_id, w.lease_session_id, x.status FROM worktrees w JOIN sessions x ON x.id = w.lease_session_id
        WHERE w.lease_session_id IS NOT NULL AND x.status IN ('completed', 'failed', 'aborted', 'archived')
          AND x.execution_fencing_token IS NOT DISTINCT FROM w.fencing_token
        ORDER BY w.id FOR UPDATE OF w SKIP LOCKED LIMIT p_limit
    LOOP
        UPDATE worktrees w2 SET lease_session_id = NULL, lease_device_id = NULL, lease_expires_at = NULL
        WHERE w2.id = s.worktree_id AND w2.lease_session_id = s.lease_session_id;
        IF FOUND THEN
            RETURN QUERY SELECT s.lease_session_id, 'terminal_lease_released'::text, s.status, true, false, 'terminal_lease'::text;
        END IF;
    END LOOP;
    -- Idle sessions keep no deadline; only an expired dangling lease is cleaned.
    FOR s IN
        SELECT w.id AS worktree_id, w.lease_session_id, x.status FROM worktrees w JOIN sessions x ON x.id = w.lease_session_id
        WHERE w.lease_session_id IS NOT NULL AND x.status = 'waiting_input'
          AND w.lease_expires_at IS NOT NULL AND w.lease_expires_at <= clock_timestamp()
        ORDER BY w.id FOR UPDATE OF w SKIP LOCKED LIMIT p_limit
    LOOP
        UPDATE worktrees w2 SET lease_session_id = NULL, lease_device_id = NULL, lease_expires_at = NULL
        WHERE w2.id = s.worktree_id AND w2.lease_session_id = s.lease_session_id;
        IF FOUND THEN
            RETURN QUERY SELECT s.lease_session_id, 'idle_lease_released'::text, s.status, true, false, 'idle_expired_lease'::text;
        END IF;
    END LOOP;
END $$;
-- +goose StatementEnd

-- +goose Down

-- Restore the 00006 acquire definition (no waiting_input branch).
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION worktree_lease_acquire(
    p_worktree_id UUID, p_session_id UUID, p_device_id UUID,
    p_expected_fencing_token BIGINT DEFAULT NULL,
    p_lease_seconds INTEGER DEFAULT 60, p_execution_timeout_seconds INTEGER DEFAULT 300
) RETURNS TABLE (acquired BOOLEAN, fencing_token BIGINT, lease_expires_at TIMESTAMPTZ,
                 execution_deadline_at TIMESTAMPTZ, reason TEXT)
LANGUAGE plpgsql SET search_path = public, pg_temp AS $$
DECLARE s sessions%ROWTYPE; w worktrees%ROWTYPE;
        v_now TIMESTAMPTZ; v_token BIGINT; v_expires TIMESTAMPTZ; v_deadline TIMESTAMPTZ;
BEGIN
    IF p_device_id IS NULL THEN
        RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'device_required'::text; RETURN;
    END IF;
    IF p_lease_seconds IS NULL OR p_execution_timeout_seconds IS NULL
       OR p_lease_seconds NOT BETWEEN 1 AND 3600 OR p_execution_timeout_seconds NOT BETWEEN 30 AND 86400 THEN
        RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'invalid_ttl'::text; RETURN;
    END IF;
    SELECT * INTO s FROM sessions WHERE id = p_session_id FOR UPDATE;
    IF NOT FOUND THEN RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'session_not_found'::text; RETURN; END IF;
    IF s.status IN ('completed', 'failed', 'aborted', 'archived') THEN
        RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'session_terminal'::text; RETURN; END IF;
    IF s.worktree_id IS DISTINCT FROM p_worktree_id THEN
        RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'session_worktree_mismatch'::text; RETURN; END IF;
    IF s.device_id IS NOT NULL AND s.device_id IS DISTINCT FROM p_device_id THEN
        RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'session_device_mismatch'::text; RETURN; END IF;
    SELECT * INTO w FROM worktrees WHERE id = p_worktree_id FOR UPDATE;
    v_now := clock_timestamp();
    IF s.execution_started_at IS NOT NULL AND s.execution_deadline_at IS NOT NULL
       AND s.execution_deadline_at <= v_now THEN
        RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'execution_expired'::text; RETURN; END IF;
    IF NOT FOUND THEN RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'worktree_not_found'::text; RETURN; END IF;
    IF w.status <> 'active' THEN RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'worktree_not_active'::text; RETURN; END IF;
    IF w.device_id IS DISTINCT FROM p_device_id THEN
        RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'not_worktree_host'::text; RETURN; END IF;
    IF w.workspace_id <> s.workspace_id THEN
        RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'workspace_mismatch'::text; RETURN; END IF;
    IF w.lease_session_id IS NOT NULL AND w.lease_expires_at IS NOT NULL
       AND w.lease_expires_at > v_now THEN
        RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'lease_held'::text; RETURN; END IF;
    IF s.execution_fencing_token IS NOT NULL THEN
        IF s.execution_fencing_token IS DISTINCT FROM w.fencing_token
           OR p_expected_fencing_token IS DISTINCT FROM s.execution_fencing_token THEN
            RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'stale_fencing_token'::text; RETURN; END IF;
    ELSIF p_expected_fencing_token IS NOT NULL THEN
        RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'unexpected_fencing_token'::text; RETURN;
    END IF;
    v_token := w.fencing_token + 1;
    v_expires := v_now + make_interval(secs => p_lease_seconds);
    v_deadline := v_now + make_interval(secs => p_execution_timeout_seconds);
    UPDATE worktrees w2 SET lease_session_id = p_session_id, lease_device_id = p_device_id,
        lease_expires_at = v_expires, fencing_token = v_token WHERE w2.id = p_worktree_id;
    UPDATE sessions s2 SET device_id = COALESCE(s2.device_id, p_device_id),
        execution_started_at = COALESCE(s2.execution_started_at, v_now),
        execution_deadline_at = v_deadline, execution_fencing_token = v_token
    WHERE s2.id = p_session_id;
    RETURN QUERY SELECT true, v_token, v_expires, v_deadline, 'acquired'::text;
END $$;
-- +goose StatementEnd

-- Restore the 00006 convergence definition (no idle branch).
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION execution_lifecycle_converge(
    p_limit INTEGER DEFAULT 100, p_lease_grace_seconds INTEGER DEFAULT 30
) RETURNS TABLE (session_id UUID, action TEXT, new_status VARCHAR(32),
                 lease_released BOOLEAN, task_released BOOLEAN, reason TEXT)
LANGUAGE plpgsql SET search_path = public, pg_temp AS $$
DECLARE s RECORD; f RECORD; v_reason TEXT;
BEGIN
    IF p_limit IS NULL OR p_lease_grace_seconds IS NULL
       OR p_limit NOT BETWEEN 1 AND 1000 OR p_lease_grace_seconds NOT BETWEEN 0 AND 3600 THEN
        RAISE EXCEPTION 'invalid convergence bounds'; END IF;
    FOR s IN
        SELECT x.id, x.execution_deadline_at FROM sessions x
        WHERE x.status IN ('active', 'waiting_approval', 'paused')
          AND x.execution_started_at IS NOT NULL
          AND ((x.execution_deadline_at IS NOT NULL AND x.execution_deadline_at <= clock_timestamp())
               OR EXISTS (SELECT 1 FROM worktrees w WHERE w.lease_session_id = x.id
                          AND w.lease_expires_at IS NOT NULL
                          AND w.lease_expires_at <= clock_timestamp() - make_interval(secs => p_lease_grace_seconds)))
        ORDER BY x.execution_deadline_at NULLS LAST, x.id FOR UPDATE OF x SKIP LOCKED LIMIT p_limit
    LOOP
        v_reason := CASE WHEN s.execution_deadline_at IS NOT NULL AND s.execution_deadline_at <= clock_timestamp()
                         THEN 'execution_deadline_exceeded' ELSE 'lease_expired' END;
        SELECT f2.transitioned, f2.status, f2.lease_released, f2.task_released, f2.reason INTO f
        FROM session_execution_finish(s.id, 'failed', v_reason, NULL, NULL) f2;
        RETURN QUERY SELECT s.id, 'session_finished'::text, f.status, f.lease_released, f.task_released, v_reason;
    END LOOP;
    FOR s IN
        SELECT t.id AS task_id, t.active_session_id, x.status FROM tasks t JOIN sessions x ON x.id = t.active_session_id
        WHERE t.active_session_id IS NOT NULL AND x.status IN ('completed', 'failed', 'aborted', 'archived')
        ORDER BY t.id FOR UPDATE OF t SKIP LOCKED LIMIT p_limit
    LOOP
        UPDATE tasks t2 SET active_session_id = NULL WHERE t2.id = s.task_id AND t2.active_session_id = s.active_session_id;
        IF FOUND THEN
            INSERT INTO task_events (task_id, actor_type, event_type, payload)
            VALUES (s.task_id, 'system',
                    CASE s.status WHEN 'completed' THEN 'session_completed' WHEN 'aborted' THEN 'session_aborted'
                                  WHEN 'archived' THEN 'session_completed' ELSE 'session_failed' END,
                    jsonb_build_object('session_id', s.active_session_id, 'reconciled', true, 'reason', 'terminal_session_claim'));
            RETURN QUERY SELECT s.active_session_id, 'orphan_claim_released'::text, s.status, false, true, 'terminal_session_claim'::text;
        END IF;
    END LOOP;
    FOR s IN
        SELECT w.id AS worktree_id, w.lease_session_id, x.status FROM worktrees w JOIN sessions x ON x.id = w.lease_session_id
        WHERE w.lease_session_id IS NOT NULL AND x.status IN ('completed', 'failed', 'aborted', 'archived')
          AND x.execution_fencing_token IS NOT DISTINCT FROM w.fencing_token
        ORDER BY w.id FOR UPDATE OF w SKIP LOCKED LIMIT p_limit
    LOOP
        UPDATE worktrees w2 SET lease_session_id = NULL, lease_device_id = NULL, lease_expires_at = NULL
        WHERE w2.id = s.worktree_id AND w2.lease_session_id = s.lease_session_id;
        IF FOUND THEN
            RETURN QUERY SELECT s.lease_session_id, 'terminal_lease_released'::text, s.status, true, false, 'terminal_lease'::text;
        END IF;
    END LOOP;
END $$;
-- +goose StatementEnd

-- Refuse a silent rollback: waiting_input rows have no representation in the
-- narrower CHECK, so close/abort them first.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM sessions WHERE status = 'waiting_input') THEN
        RAISE EXCEPTION '00014 down: waiting_input sessions exist; close them before rollback';
    END IF;
END $$;
-- +goose StatementEnd

ALTER TABLE sessions DROP CONSTRAINT IF EXISTS chk_sessions_lifecycle_status;
ALTER TABLE sessions ADD CONSTRAINT chk_sessions_lifecycle_status CHECK (status IN (
    'queued', 'active', 'waiting_approval', 'paused', 'completed', 'failed', 'aborted', 'archived'
));
DROP INDEX IF EXISTS idx_sessions_pending_turn;
ALTER TABLE sessions DROP COLUMN IF EXISTS pending_turn_at;
