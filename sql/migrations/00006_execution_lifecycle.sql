-- ============================================================================
-- 00006: Execution lifecycle — worktree lease CAS, session terminal state,
--        task crash recovery, idempotent per-message settlement.
-- Depends on 00001..00004; 00005 composite FKs are honored (sessions.task_id
-- is written before tasks.active_session_id). No queue tables (00007 owns it).
-- Canonical contract: docs/database/execution-lifecycle.md
-- ============================================================================
-- +goose Up
-- 1. Columns, constraints, precision
ALTER TABLE messages ADD COLUMN IF NOT EXISTS settled_at TIMESTAMPTZ;
ALTER TABLE messages          ALTER COLUMN cost_usd           TYPE NUMERIC(18,6);
ALTER TABLE sessions          ALTER COLUMN max_budget_usd     TYPE NUMERIC(18,6);
ALTER TABLE sessions          ALTER COLUMN spent_usd          TYPE NUMERIC(18,6);
ALTER TABLE agents            ALTER COLUMN default_budget_usd TYPE NUMERIC(18,6);
ALTER TABLE agent_delegations ALTER COLUMN budget_limit_usd   TYPE NUMERIC(18,6);
ALTER TABLE agent_delegations ALTER COLUMN spent_usd          TYPE NUMERIC(18,6);
ALTER TABLE sessions
    ADD COLUMN IF NOT EXISTS execution_started_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS execution_deadline_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS execution_fencing_token BIGINT CHECK (execution_fencing_token IS NULL OR execution_fencing_token >= 0),
    ADD COLUMN IF NOT EXISTS terminal_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS terminal_reason TEXT;
ALTER TABLE sessions DROP CONSTRAINT IF EXISTS sessions_status_check;
ALTER TABLE sessions ADD CONSTRAINT chk_sessions_lifecycle_status CHECK (status IN (
    'active', 'waiting_approval', 'paused', 'completed', 'failed', 'aborted', 'archived'
));
UPDATE sessions
SET terminal_at = COALESCE(terminal_at, updated_at, created_at, clock_timestamp()),
    terminal_reason = COALESCE(terminal_reason, status)
WHERE status IN ('completed', 'archived') AND terminal_at IS NULL;
ALTER TABLE task_events DROP CONSTRAINT IF EXISTS task_events_event_type_check;
ALTER TABLE task_events ADD CONSTRAINT chk_task_events_event_type CHECK (event_type IN (
    'created', 'updated', 'moved', 'assigned',
    'session_started', 'session_waiting_approval',
    'session_completed', 'session_failed', 'session_aborted',
    'archived', 'tag_added', 'tag_removed', 'classification_applied'
));
CREATE INDEX IF NOT EXISTS idx_exec_sessions_deadline ON sessions (execution_deadline_at)
    WHERE execution_deadline_at IS NOT NULL AND status IN ('active', 'waiting_approval', 'paused');
-- 升级前必须停写。活跃租约安全接管；过期/无效租约清空并让收敛函数立即处理。
-- +goose StatementBegin
DO $$
DECLARE v_streaming INTEGER;
BEGIN
    IF EXISTS (SELECT 1 FROM tasks t JOIN sessions s ON s.id = t.active_session_id
               WHERE s.task_id IS DISTINCT FROM t.id) THEN
        RAISE EXCEPTION '00006: task claim and sessions.task_id mismatch; stop writes and repair before upgrade';
    END IF;
    UPDATE sessions s
    SET execution_fencing_token   = w.fencing_token,
        execution_started_at      = COALESCE(s.execution_started_at, w.updated_at, clock_timestamp()),
        execution_deadline_at     = w.lease_expires_at,
        device_id                 = COALESCE(s.device_id, w.lease_device_id)
    FROM worktrees w
    WHERE w.lease_session_id = s.id
      AND w.lease_expires_at > clock_timestamp()
      AND s.status IN ('active', 'waiting_approval', 'paused')
      AND s.worktree_id = w.id
      AND s.workspace_id = w.workspace_id
      AND w.lease_device_id IS NOT NULL
      AND (s.device_id IS NULL OR s.device_id = w.lease_device_id);
    UPDATE sessions s
    SET execution_started_at = COALESCE(s.execution_started_at, s.updated_at, clock_timestamp()),
        execution_deadline_at = clock_timestamp(),
        execution_fencing_token = NULL
    FROM worktrees w
    WHERE w.lease_session_id = s.id
      AND (w.lease_expires_at IS NULL OR w.lease_expires_at <= clock_timestamp())
      AND s.status IN ('active', 'waiting_approval', 'paused');
    UPDATE sessions
    SET execution_started_at  = COALESCE(execution_started_at, updated_at, clock_timestamp()),
        execution_deadline_at = clock_timestamp()
    WHERE status IN ('active', 'waiting_approval', 'paused')
      AND execution_deadline_at IS NULL
      AND task_id IS NOT NULL;
    UPDATE worktrees w
    SET lease_session_id = NULL, lease_device_id = NULL, lease_expires_at = NULL
    WHERE w.lease_session_id IS NOT NULL
      AND (w.lease_expires_at IS NULL OR w.lease_expires_at <= clock_timestamp()
           OR NOT EXISTS (
               SELECT 1 FROM sessions s
               WHERE s.id = w.lease_session_id
                 AND s.status IN ('active', 'waiting_approval', 'paused')
                 AND s.worktree_id = w.id
                 AND s.workspace_id = w.workspace_id
                 AND (s.device_id IS NULL OR s.device_id = w.lease_device_id)
                 AND (w.lease_device_id IS NOT NULL AND w.lease_device_id = w.device_id)));
    -- 不重建历史余额：升级前已终态的消息标记已结算，避免重放翻倍。
    UPDATE messages SET settled_at = clock_timestamp() WHERE status <> 'streaming' AND settled_at IS NULL;
    SELECT count(*) INTO v_streaming FROM messages WHERE status = 'streaming' AND settled_at IS NULL;
    IF v_streaming > 0 THEN
        RAISE NOTICE '00006: % streaming message(s) remain unsettled; finalize/abort them, then settle', v_streaming;
    END IF;
END $$;
-- +goose StatementEnd
-- 2. Guards: terminal state is irreversible; settled cost is immutable
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION exec_guard_session_terminal() RETURNS TRIGGER
LANGUAGE plpgsql SET search_path = public, pg_temp AS $$
BEGIN
    IF OLD.status IN ('completed', 'failed', 'aborted', 'archived')
       AND NEW.status NOT IN ('completed', 'failed', 'aborted', 'archived') THEN
        RAISE EXCEPTION 'session % is terminal (%); cannot transition to %',
            OLD.id, OLD.status, NEW.status USING ERRCODE = 'check_violation';
    END IF;
    IF NEW.status IN ('completed', 'failed', 'aborted', 'archived') THEN
        NEW.terminal_at := COALESCE(NEW.terminal_at, OLD.terminal_at, clock_timestamp());
        NEW.terminal_reason := COALESCE(NEW.terminal_reason, OLD.terminal_reason, NEW.status);
    ELSE
        NEW.terminal_at := NULL;
        NEW.terminal_reason := NULL;
    END IF;
    RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER trg_sessions_guard_terminal BEFORE UPDATE ON sessions
    FOR EACH ROW EXECUTE FUNCTION exec_guard_session_terminal();

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION exec_guard_settled_message() RETURNS TRIGGER
LANGUAGE plpgsql SET search_path = public, pg_temp AS $$
BEGIN
    IF OLD.settled_at IS NOT NULL AND (NEW.settled_at IS DISTINCT FROM OLD.settled_at
       OR NEW.cost_usd IS DISTINCT FROM OLD.cost_usd OR NEW.session_id IS DISTINCT FROM OLD.session_id) THEN
        RAISE EXCEPTION 'message % is settled; settlement fields are immutable', OLD.id USING ERRCODE = 'check_violation'; END IF;
    RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER trg_messages_guard_settled BEFORE UPDATE ON messages
    FOR EACH ROW EXECUTE FUNCTION exec_guard_settled_message();
-- 3. Lease functions: acquire only free/expired; renew only live holder+token; every new epoch increments.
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
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION worktree_lease_renew(
    p_worktree_id UUID, p_session_id UUID, p_device_id UUID, p_fencing_token BIGINT,
    p_lease_seconds INTEGER DEFAULT 60, p_execution_timeout_seconds INTEGER DEFAULT NULL
) RETURNS TABLE (renewed BOOLEAN, fencing_token BIGINT, lease_expires_at TIMESTAMPTZ,
                 execution_deadline_at TIMESTAMPTZ, reason TEXT)
LANGUAGE plpgsql SET search_path = public, pg_temp AS $$
DECLARE s sessions%ROWTYPE; w worktrees%ROWTYPE; v_now TIMESTAMPTZ; v_timeout INTEGER;
        v_expires TIMESTAMPTZ; v_deadline TIMESTAMPTZ;
BEGIN
    IF p_device_id IS NULL THEN RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'device_required'::text; RETURN; END IF;
    IF p_lease_seconds IS NULL OR p_lease_seconds NOT BETWEEN 1 AND 3600 THEN RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'invalid_ttl'::text; RETURN; END IF;
    SELECT * INTO s FROM sessions WHERE id = p_session_id FOR UPDATE;
    IF NOT FOUND THEN RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'session_not_found'::text; RETURN; END IF;
    IF s.status IN ('completed', 'failed', 'aborted', 'archived') THEN RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'session_terminal'::text; RETURN; END IF;
    IF s.worktree_id IS DISTINCT FROM p_worktree_id THEN RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'session_worktree_mismatch'::text; RETURN; END IF;
    IF s.device_id IS DISTINCT FROM p_device_id THEN RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'session_device_mismatch'::text; RETURN; END IF;
    SELECT * INTO w FROM worktrees WHERE id = p_worktree_id FOR UPDATE;
    v_now := clock_timestamp();
    IF s.execution_deadline_at IS NOT NULL AND s.execution_deadline_at <= v_now THEN
        RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'execution_expired'::text; RETURN; END IF;
    IF NOT FOUND THEN RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'worktree_not_found'::text; RETURN; END IF;
    IF w.status <> 'active' THEN RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'worktree_not_active'::text; RETURN; END IF;
    IF w.device_id IS DISTINCT FROM p_device_id THEN RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'not_worktree_host'::text; RETURN; END IF;
    IF w.lease_session_id IS DISTINCT FROM p_session_id THEN RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'holder_mismatch'::text; RETURN; END IF;
    IF w.lease_device_id IS DISTINCT FROM p_device_id THEN RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'device_mismatch'::text; RETURN; END IF;
    IF w.fencing_token IS DISTINCT FROM p_fencing_token OR s.execution_fencing_token IS DISTINCT FROM p_fencing_token THEN
        RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'stale_fencing_token'::text; RETURN; END IF;
    IF w.lease_expires_at IS NULL OR w.lease_expires_at <= v_now THEN
        RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'lease_expired'::text; RETURN; END IF;
    v_timeout := COALESCE(p_execution_timeout_seconds, 300);
    IF v_timeout NOT BETWEEN 30 AND 86400 THEN RETURN QUERY SELECT false, NULL::bigint, NULL::timestamptz, NULL::timestamptz, 'invalid_ttl'::text; RETURN; END IF;
    v_expires := v_now + make_interval(secs => p_lease_seconds);
    v_deadline := v_now + make_interval(secs => v_timeout);
    UPDATE worktrees w2 SET lease_expires_at = v_expires WHERE w2.id = p_worktree_id;
    UPDATE sessions s2 SET execution_deadline_at = v_deadline WHERE s2.id = p_session_id;
    RETURN QUERY SELECT true, p_fencing_token, v_expires, v_deadline, 'renewed'::text;
END $$;
-- +goose StatementEnd
-- 4. Session execution, task claim, finish
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION session_execution_claim(
    p_task_id UUID, p_session_id UUID, p_device_id UUID DEFAULT NULL,
    p_execution_timeout_seconds INTEGER DEFAULT 300
) RETURNS TABLE (claimed BOOLEAN, task_id UUID, execution_deadline_at TIMESTAMPTZ, reason TEXT)
LANGUAGE plpgsql SET search_path = public, pg_temp AS $$
DECLARE s sessions%ROWTYPE; v_active UUID; v_archived TIMESTAMPTZ; v_workspace UUID;
        v_now TIMESTAMPTZ; v_deadline TIMESTAMPTZ;
BEGIN
    IF p_execution_timeout_seconds IS NULL OR p_execution_timeout_seconds NOT BETWEEN 30 AND 86400 THEN
        RETURN QUERY SELECT false, p_task_id, NULL::timestamptz, 'invalid_ttl'::text; RETURN; END IF;
    SELECT * INTO s FROM sessions WHERE id = p_session_id FOR UPDATE;
    IF NOT FOUND THEN RETURN QUERY SELECT false, p_task_id, NULL::timestamptz, 'session_not_found'::text; RETURN; END IF;
    IF s.status IN ('completed', 'failed', 'aborted', 'archived') THEN
        RETURN QUERY SELECT false, p_task_id, NULL::timestamptz, 'session_terminal'::text; RETURN; END IF;
    IF p_device_id IS NOT NULL AND s.device_id IS NOT NULL AND s.device_id IS DISTINCT FROM p_device_id THEN
        RETURN QUERY SELECT false, p_task_id, NULL::timestamptz, 'actor_device_mismatch'::text; RETURN; END IF;
    SELECT t.active_session_id, t.archived_at, tb.workspace_id INTO v_active, v_archived, v_workspace
    FROM tasks t JOIN task_boards tb ON tb.id = t.board_id WHERE t.id = p_task_id FOR UPDATE OF t;
    v_now := clock_timestamp();
    IF s.execution_started_at IS NOT NULL AND s.execution_deadline_at IS NOT NULL AND s.execution_deadline_at <= v_now THEN
        RETURN QUERY SELECT false, p_task_id, s.execution_deadline_at, 'execution_expired'::text; RETURN; END IF;
    IF NOT FOUND THEN RETURN QUERY SELECT false, p_task_id, NULL::timestamptz, 'task_not_found'::text; RETURN; END IF;
    IF v_archived IS NOT NULL THEN RETURN QUERY SELECT false, p_task_id, NULL::timestamptz, 'task_archived'::text; RETURN; END IF;
    IF v_workspace <> s.workspace_id THEN RETURN QUERY SELECT false, p_task_id, NULL::timestamptz, 'workspace_mismatch'::text; RETURN; END IF;
    IF s.task_id IS NOT NULL AND s.task_id <> p_task_id THEN
        RETURN QUERY SELECT false, p_task_id, NULL::timestamptz, 'session_task_mismatch'::text; RETURN; END IF;
    IF v_active IS NOT NULL THEN
        IF v_active = p_session_id THEN
            UPDATE sessions s2 SET task_id = p_task_id
            WHERE s2.id = p_session_id AND s2.task_id IS NULL;
            RETURN QUERY SELECT true, p_task_id, s.execution_deadline_at, 'already_claimed'::text;
        ELSE RETURN QUERY SELECT false, p_task_id, NULL::timestamptz, 'task_busy'::text; END IF;
        RETURN;
    END IF;
    v_deadline := v_now + make_interval(secs => p_execution_timeout_seconds);
    -- 00005 IM(mediate) FK: sessions.task_id 必须先于 tasks.active_session_id 写入。
    UPDATE sessions s2 SET task_id = p_task_id, device_id = COALESCE(s2.device_id, p_device_id),
        execution_started_at = COALESCE(s2.execution_started_at, v_now), execution_deadline_at = v_deadline
    WHERE s2.id = p_session_id;
    UPDATE tasks t2 SET active_session_id = p_session_id WHERE t2.id = p_task_id AND t2.active_session_id IS NULL;
    IF NOT FOUND THEN RAISE EXCEPTION 'task % claim changed concurrently', p_task_id USING ERRCODE = 'serialization_failure'; END IF;
    INSERT INTO task_events (task_id, actor_type, actor_agent_id, actor_device_id, event_type, payload)
    VALUES (p_task_id, 'agent', s.agent_id, COALESCE(s.device_id, p_device_id), 'session_started',
            jsonb_build_object('session_id', p_session_id, 'execution_deadline_at', v_deadline));
    RETURN QUERY SELECT true, p_task_id, v_deadline, 'claimed'::text;
END $$;
-- +goose StatementEnd
-- Heartbeat starts a non-task session on first call; expired deadlines never revive.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION session_execution_heartbeat(
    p_session_id UUID, p_device_id UUID DEFAULT NULL, p_execution_timeout_seconds INTEGER DEFAULT NULL
) RETURNS TABLE (accepted BOOLEAN, execution_deadline_at TIMESTAMPTZ, reason TEXT)
LANGUAGE plpgsql SET search_path = public, pg_temp AS $$
DECLARE s sessions%ROWTYPE; v_now TIMESTAMPTZ; v_timeout INTEGER; v_deadline TIMESTAMPTZ;
BEGIN
    SELECT * INTO s FROM sessions WHERE id = p_session_id FOR UPDATE;
    IF NOT FOUND THEN RETURN QUERY SELECT false, NULL::timestamptz, 'session_not_found'::text; RETURN; END IF;
    IF s.status IN ('completed', 'failed', 'aborted', 'archived') THEN
        RETURN QUERY SELECT false, NULL::timestamptz, 'session_terminal'::text; RETURN; END IF;
    IF p_device_id IS NOT NULL AND s.device_id IS NOT NULL AND s.device_id IS DISTINCT FROM p_device_id THEN
        RETURN QUERY SELECT false, NULL::timestamptz, 'actor_device_mismatch'::text; RETURN; END IF;
    v_now := clock_timestamp();
    IF s.execution_started_at IS NOT NULL AND s.execution_deadline_at IS NOT NULL AND s.execution_deadline_at <= v_now THEN
        RETURN QUERY SELECT false, s.execution_deadline_at, 'execution_expired'::text; RETURN; END IF;
    v_timeout := COALESCE(p_execution_timeout_seconds, 300);
    IF v_timeout NOT BETWEEN 30 AND 86400 THEN RETURN QUERY SELECT false, s.execution_deadline_at, 'invalid_ttl'::text; RETURN; END IF;
    v_deadline := v_now + make_interval(secs => v_timeout);
    UPDATE sessions s2 SET device_id = COALESCE(s2.device_id, p_device_id),
        execution_started_at = COALESCE(s2.execution_started_at, v_now), execution_deadline_at = v_deadline
    WHERE s2.id = p_session_id;
    RETURN QUERY SELECT true, v_deadline, CASE WHEN s.execution_started_at IS NULL THEN 'started' ELSE 'renewed' END::text;
END $$;
-- +goose StatementEnd
-- p_expected_fencing_token 供节点携带 epoch；不匹配则拒绝，防止旧代回报终止新代。
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION session_execution_finish(
    p_session_id UUID, p_terminal_status VARCHAR(32), p_terminal_reason TEXT DEFAULT NULL,
    p_actor_device_id UUID DEFAULT NULL, p_expected_fencing_token BIGINT DEFAULT NULL
) RETURNS TABLE (transitioned BOOLEAN, previous_status VARCHAR(32), status VARCHAR(32),
                 already_terminal BOOLEAN, lease_released BOOLEAN, task_released BOOLEAN,
                 terminal_at TIMESTAMPTZ, reason TEXT)
LANGUAGE plpgsql SET search_path = public, pg_temp AS $$
DECLARE s sessions%ROWTYPE; w worktrees%ROWTYPE; v_prev VARCHAR(32); v_reason TEXT;
        v_lease BOOLEAN := false; v_task BOOLEAN := false; v_task_id UUID; v_event VARCHAR(32); v_now TIMESTAMPTZ;
BEGIN
    IF p_terminal_status IS NULL OR p_terminal_status NOT IN ('completed', 'failed', 'aborted') THEN
        RETURN QUERY SELECT false, NULL::varchar, NULL::varchar, false, false, false, NULL::timestamptz, 'invalid_terminal_status'::text; RETURN; END IF;
    SELECT * INTO s FROM sessions WHERE id = p_session_id FOR UPDATE;
    IF NOT FOUND THEN RETURN QUERY SELECT false, NULL::varchar, NULL::varchar, false, false, false, NULL::timestamptz, 'session_not_found'::text; RETURN; END IF;
    IF s.status IN ('completed', 'failed', 'aborted', 'archived') THEN
        RETURN QUERY SELECT false, s.status, s.status, true, false, false, s.terminal_at, 'already_terminal'::text; RETURN; END IF;
    IF p_actor_device_id IS NOT NULL AND s.device_id IS NOT NULL AND s.device_id IS DISTINCT FROM p_actor_device_id THEN
        RETURN QUERY SELECT false, s.status, s.status, false, false, false, NULL::timestamptz, 'actor_device_mismatch'::text; RETURN; END IF;
    IF p_expected_fencing_token IS NOT NULL AND s.execution_fencing_token IS DISTINCT FROM p_expected_fencing_token THEN
        RETURN QUERY SELECT false, s.status, s.status, false, false, false, NULL::timestamptz, 'stale_fencing_token'::text; RETURN; END IF;
    IF p_actor_device_id IS NOT NULL AND s.execution_fencing_token IS NOT NULL
       AND p_expected_fencing_token IS NULL THEN
        RETURN QUERY SELECT false, s.status, s.status, false, false, false, NULL::timestamptz, 'epoch_required'::text; RETURN; END IF;
    v_prev := s.status; v_reason := COALESCE(NULLIF(p_terminal_reason, ''), p_terminal_status); v_now := clock_timestamp();
    UPDATE sessions s2 SET status = p_terminal_status, terminal_at = v_now, terminal_reason = v_reason,
        device_id = COALESCE(s2.device_id, p_actor_device_id) WHERE s2.id = p_session_id;
    IF s.worktree_id IS NOT NULL THEN
        SELECT * INTO w FROM worktrees WHERE id = s.worktree_id FOR UPDATE;
        IF FOUND AND w.lease_session_id IS NOT DISTINCT FROM s.id
           AND w.lease_device_id IS NOT DISTINCT FROM s.device_id
           AND w.fencing_token IS NOT DISTINCT FROM s.execution_fencing_token THEN
            UPDATE worktrees SET lease_session_id = NULL, lease_device_id = NULL, lease_expires_at = NULL WHERE id = w.id;
            v_lease := true;
        END IF;
    END IF;
    IF s.task_id IS NOT NULL THEN
        UPDATE tasks SET active_session_id = NULL WHERE id = s.task_id AND active_session_id = p_session_id RETURNING id INTO v_task_id;
        IF FOUND THEN
            v_task := true;
            v_event := CASE p_terminal_status WHEN 'completed' THEN 'session_completed' WHEN 'failed' THEN 'session_failed' ELSE 'session_aborted' END;
            INSERT INTO task_events (task_id, actor_type, actor_agent_id, actor_device_id, event_type, payload)
            VALUES (s.task_id, CASE WHEN p_actor_device_id IS NULL THEN 'system' ELSE 'agent' END,
                    s.agent_id, COALESCE(s.device_id, p_actor_device_id), v_event,
                    jsonb_build_object('session_id', p_session_id, 'terminal_reason', v_reason,
                                       'lease_released', v_lease, 'execution_fencing_token', s.execution_fencing_token));
        END IF;
    END IF;
    RETURN QUERY SELECT true, v_prev, p_terminal_status, false, v_lease, v_task, v_now, v_reason;
END $$;
-- +goose StatementEnd
-- 5. Restart convergence: expired runs, orphan claims, terminal dangling leases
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
-- 6. Per-message settlement: messages.settled_at is the CAS flag; no extra table.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION message_cost_settle(
    p_message_id UUID, p_expected_cost_usd NUMERIC DEFAULT NULL
) RETURNS TABLE (settled BOOLEAN, applied BOOLEAN, cost_usd NUMERIC(18,6),
                 session_id UUID, session_spent_usd NUMERIC(18,6), reason TEXT)
LANGUAGE plpgsql SET search_path = public, pg_temp AS $$
DECLARE m messages%ROWTYPE; s RECORD; v_now TIMESTAMPTZ; v_cost NUMERIC(18,6); v_spent NUMERIC(18,6);
BEGIN
    SELECT * INTO m FROM messages WHERE id = p_message_id;
    IF NOT FOUND THEN RETURN QUERY SELECT false, false, NULL::numeric, NULL::uuid, NULL::numeric, 'message_not_found'::text; RETURN; END IF;
    SELECT x.id AS session_id, x.spent_usd INTO s FROM sessions x WHERE x.id = m.session_id FOR UPDATE;
    IF NOT FOUND THEN RETURN QUERY SELECT false, false, NULL::numeric, m.session_id, NULL::numeric, 'session_not_found'::text; RETURN; END IF;
    SELECT * INTO m FROM messages WHERE id = p_message_id FOR UPDATE;
    IF NOT FOUND THEN RETURN QUERY SELECT false, false, NULL::numeric, s.session_id, NULL::numeric, 'message_not_found'::text; RETURN; END IF;
    IF m.status = 'streaming' THEN RETURN QUERY SELECT false, false, NULL::numeric, m.session_id, s.spent_usd, 'message_not_final'::text; RETURN; END IF;
    v_cost := ROUND(COALESCE(p_expected_cost_usd, m.cost_usd), 6)::NUMERIC(18,6);
    IF v_cost IS NULL OR v_cost < 0 THEN RETURN QUERY SELECT false, false, NULL::numeric, m.session_id, s.spent_usd, 'invalid_cost'::text; RETURN; END IF;
    IF v_cost <> m.cost_usd THEN RETURN QUERY SELECT false, false, m.cost_usd, m.session_id, s.spent_usd, 'cost_mismatch'::text; RETURN; END IF;
    IF m.settled_at IS NOT NULL THEN RETURN QUERY SELECT true, false, v_cost, m.session_id, s.spent_usd, 'already_settled'::text; RETURN; END IF;
    v_now := clock_timestamp();
    UPDATE messages SET settled_at = v_now WHERE id = p_message_id AND settled_at IS NULL;
    IF NOT FOUND THEN RETURN QUERY SELECT true, false, v_cost, m.session_id, s.spent_usd, 'already_settled'::text; RETURN; END IF;
    UPDATE sessions x SET spent_usd = x.spent_usd + v_cost WHERE x.id = m.session_id RETURNING x.spent_usd INTO v_spent;
    RETURN QUERY SELECT true, true, v_cost, m.session_id, v_spent, 'settled'::text;
END $$;
-- +goose StatementEnd
-- +goose Down
DROP TRIGGER IF EXISTS trg_sessions_guard_terminal ON sessions;
DROP TRIGGER IF EXISTS trg_messages_guard_settled ON messages;
DROP FUNCTION IF EXISTS message_cost_settle(uuid, numeric);
DROP FUNCTION IF EXISTS execution_lifecycle_converge(integer, integer);
DROP FUNCTION IF EXISTS session_execution_finish(uuid, character varying, text, uuid, bigint);
DROP FUNCTION IF EXISTS session_execution_heartbeat(uuid, uuid, integer);
DROP FUNCTION IF EXISTS session_execution_claim(uuid, uuid, uuid, integer);
DROP FUNCTION IF EXISTS worktree_lease_renew(uuid, uuid, uuid, bigint, integer, integer);
DROP FUNCTION IF EXISTS worktree_lease_acquire(uuid, uuid, uuid, bigint, integer, integer);
DROP FUNCTION IF EXISTS exec_guard_session_terminal();
DROP FUNCTION IF EXISTS exec_guard_settled_message();
DROP INDEX IF EXISTS idx_exec_sessions_deadline;
-- 明确失败而不是静默改写：任一新终态/事件/精度信息存在时，Down 拒绝。
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM sessions WHERE status IN ('failed', 'aborted')) THEN
        RAISE EXCEPTION '00006 down: failed/aborted sessions exist; resolve before rollback';
    END IF;
    IF EXISTS (SELECT 1 FROM task_events WHERE event_type = 'session_aborted') THEN
        RAISE EXCEPTION '00006 down: session_aborted task events exist; resolve before rollback';
    END IF;
    IF EXISTS (SELECT 1 FROM sessions
               WHERE round(spent_usd, 4) IS DISTINCT FROM spent_usd
                  OR round(max_budget_usd, 4) IS DISTINCT FROM max_budget_usd) THEN
        RAISE EXCEPTION '00006 down: sessions money has 6dp information; export before rollback';
    END IF;
    IF EXISTS (SELECT 1 FROM agents WHERE round(default_budget_usd, 4) IS DISTINCT FROM default_budget_usd) THEN
        RAISE EXCEPTION '00006 down: agents money has 6dp information; export before rollback';
    END IF;
    IF EXISTS (SELECT 1 FROM agent_delegations
               WHERE round(budget_limit_usd, 4) IS DISTINCT FROM budget_limit_usd
                  OR round(spent_usd, 4) IS DISTINCT FROM spent_usd) THEN
        RAISE EXCEPTION '00006 down: delegation money has 6dp information; export before rollback';
    END IF;
    IF EXISTS (SELECT 1 FROM messages WHERE cost_usd >= 10000) THEN
        RAISE EXCEPTION '00006 down: message cost exceeds NUMERIC(10,6)';
    END IF;
END $$;
-- +goose StatementEnd
ALTER TABLE sessions DROP CONSTRAINT IF EXISTS chk_sessions_lifecycle_status;
ALTER TABLE sessions ADD CONSTRAINT sessions_status_check CHECK (status IN ('active', 'waiting_approval', 'paused', 'completed', 'archived'));
ALTER TABLE task_events DROP CONSTRAINT IF EXISTS chk_task_events_event_type;
ALTER TABLE task_events ADD CONSTRAINT task_events_event_type_check CHECK (event_type IN (
    'created', 'updated', 'moved', 'assigned', 'session_started', 'session_waiting_approval',
    'session_completed', 'session_failed', 'archived', 'tag_added', 'tag_removed', 'classification_applied'
));
ALTER TABLE messages DROP COLUMN IF EXISTS settled_at;
ALTER TABLE sessions
    DROP COLUMN IF EXISTS terminal_reason, DROP COLUMN IF EXISTS terminal_at,
    DROP COLUMN IF EXISTS execution_fencing_token, DROP COLUMN IF EXISTS execution_deadline_at,
    DROP COLUMN IF EXISTS execution_started_at;
ALTER TABLE messages          ALTER COLUMN cost_usd           TYPE NUMERIC(10,6);
ALTER TABLE sessions          ALTER COLUMN max_budget_usd     TYPE NUMERIC(10,4);
ALTER TABLE sessions          ALTER COLUMN spent_usd          TYPE NUMERIC(10,4);
ALTER TABLE agents            ALTER COLUMN default_budget_usd TYPE NUMERIC(10,4);
ALTER TABLE agent_delegations ALTER COLUMN budget_limit_usd   TYPE NUMERIC(10,4);
ALTER TABLE agent_delegations ALTER COLUMN spent_usd          TYPE NUMERIC(10,4);
