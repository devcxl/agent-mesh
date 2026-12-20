-- ============================================================================
-- 00026: Fenced session execution heartbeat
--
-- Adds an optional expected execution epoch to the heartbeat so an old worker
-- from a previous epoch cannot keep extending the current run's deadline (or
-- its approval waiter lease). Legacy callers that omit the epoch keep working;
-- nodes send their current fencing token on every heartbeat.
-- ============================================================================

-- +goose Up

-- +goose StatementBegin
DROP FUNCTION IF EXISTS session_execution_heartbeat(uuid, uuid, integer);
CREATE FUNCTION session_execution_heartbeat(
    p_session_id UUID,
    p_device_id UUID DEFAULT NULL,
    p_execution_timeout_seconds INTEGER DEFAULT NULL,
    p_expected_fencing_token BIGINT DEFAULT NULL
) RETURNS TABLE (accepted BOOLEAN, execution_deadline_at TIMESTAMPTZ, reason TEXT)
LANGUAGE plpgsql SET search_path = public, pg_temp AS $$
DECLARE s sessions%ROWTYPE; v_now TIMESTAMPTZ; v_timeout INTEGER; v_deadline TIMESTAMPTZ;
BEGIN
    SELECT * INTO s FROM sessions WHERE id = p_session_id FOR UPDATE;
    IF NOT FOUND THEN RETURN QUERY SELECT false, NULL::timestamptz, 'session_not_found'::text; RETURN; END IF;
    IF s.status IN ('completed', 'failed', 'aborted', 'archived') THEN
        RETURN QUERY SELECT false, NULL::timestamptz, 'session_terminal'::text; RETURN; END IF;
    IF s.status = 'waiting_input' AND s.pending_turn_at IS NULL THEN
        RETURN QUERY SELECT false, s.execution_deadline_at, 'session_not_active'::text; RETURN; END IF;
    IF p_device_id IS NOT NULL AND s.device_id IS NOT NULL AND s.device_id IS DISTINCT FROM p_device_id THEN
        RETURN QUERY SELECT false, NULL::timestamptz, 'actor_device_mismatch'::text; RETURN; END IF;
    IF p_expected_fencing_token IS NOT NULL AND (
        s.execution_fencing_token IS NULL
        OR s.execution_fencing_token IS DISTINCT FROM p_expected_fencing_token
    ) THEN
        RETURN QUERY SELECT false, s.execution_deadline_at, 'stale_fencing_token'::text; RETURN; END IF;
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

-- +goose Down

-- +goose StatementBegin
DROP FUNCTION IF EXISTS session_execution_heartbeat(uuid, uuid, integer, bigint);
CREATE FUNCTION session_execution_heartbeat(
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
