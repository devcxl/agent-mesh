-- Multi-turn session contract checks (00014).
-- Run after all migrations on a disposable database; everything ROLLBACKs.
--   psql -X -v ON_ERROR_STOP=1 -f tests/db/check_multiturn.sql
\set ON_ERROR_STOP on
\set QUIET on
BEGIN;

CREATE FUNCTION pg_temp.assert_true(cond BOOLEAN, label TEXT) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
    IF cond IS DISTINCT FROM true THEN RAISE EXCEPTION 'ASSERT FAILED: %', label; END IF;
END $$;

-- Fixtures
INSERT INTO workspaces (id, name) VALUES ('a0000000-0000-4000-8000-000000000001', 'multiturn-check');
INSERT INTO devices (id, device_fingerprint, name, device_type, acl_role) VALUES
 ('a2000000-0000-4000-8000-000000000001', 'multiturn-node-1', 'multiturn-node-1', 'server_node', 'worker_node');
INSERT INTO model_providers (id, name, provider_type, base_url)
VALUES ('a3000000-0000-4000-8000-000000000001', 'multiturn-provider', 'openai_compatible', 'https://example.invalid/v1');
INSERT INTO models (id, provider_id, model_code, display_name, context_window, max_output_tokens)
VALUES ('a3100000-0000-4000-8000-000000000001', 'a3000000-0000-4000-8000-000000000001',
        'multiturn-model', 'Multi-turn Model', 8192, 4096);
INSERT INTO agents (id, workspace_id, name, model_id)
VALUES ('a3200000-0000-4000-8000-000000000001', 'a0000000-0000-4000-8000-000000000001',
        'multiturn-agent', 'a3100000-0000-4000-8000-000000000001');
INSERT INTO worktrees (id, workspace_id, device_id, name, local_path, branch_name, base_branch, base_commit_sha) VALUES
 ('a5000000-0000-4000-8000-000000000001', 'a0000000-0000-4000-8000-000000000001',
  'a2000000-0000-4000-8000-000000000001', 'mt-wt', '/tmp/mt-wt', 'agent/mt-wt', 'main', repeat('a', 40));
INSERT INTO sessions (id, workspace_id, worktree_id, agent_id, device_id, status, max_budget_usd) VALUES
 ('a7000000-0000-4000-8000-000000000001', 'a0000000-0000-4000-8000-000000000001',
  'a5000000-0000-4000-8000-000000000001', 'a3200000-0000-4000-8000-000000000001',
  'a2000000-0000-4000-8000-000000000001', 'waiting_input', 100),
 ('a7000000-0000-4000-8000-000000000002', 'a0000000-0000-4000-8000-000000000001',
  NULL, 'a3200000-0000-4000-8000-000000000001',
  'a2000000-0000-4000-8000-000000000001', 'completed', 100);

-- 1. Schema
SELECT pg_temp.assert_true((SELECT count(*) FROM information_schema.columns
 WHERE table_schema = current_schema() AND table_name = 'sessions' AND column_name = 'pending_turn_at') = 1,
 'schema: sessions.pending_turn_at exists');
SELECT pg_temp.assert_true((SELECT count(*) FROM pg_indexes
 WHERE schemaname = current_schema() AND indexname = 'idx_sessions_pending_turn') = 1,
 'schema: partial pending-turn index exists');
SELECT pg_temp.assert_true((SELECT pg_get_constraintdef(oid) FROM pg_constraint
 WHERE conname = 'chk_sessions_lifecycle_status') LIKE '%waiting_input%',
 'schema: waiting_input accepted by the lifecycle CHECK');

-- 2. Acquire: idle waiting_input is not runnable
SELECT acquired AS ok, reason FROM worktree_lease_acquire(
 'a5000000-0000-4000-8000-000000000001','a7000000-0000-4000-8000-000000000001',
 'a2000000-0000-4000-8000-000000000001', NULL, 60, 120) \gset q1_
SELECT pg_temp.assert_true(NOT :'q1_ok'::boolean AND :'q1_reason' = 'awaiting_input',
 'acquire: idle waiting_input rejected');

-- 3. Acquire: pending turn promotes to active and consumes the pending marker
UPDATE sessions SET pending_turn_at = clock_timestamp()
WHERE id = 'a7000000-0000-4000-8000-000000000001';
SELECT acquired AS ok, fencing_token AS tok FROM worktree_lease_acquire(
 'a5000000-0000-4000-8000-000000000001','a7000000-0000-4000-8000-000000000001',
 'a2000000-0000-4000-8000-000000000001', NULL, 60, 120) \gset q2_
SELECT pg_temp.assert_true(:'q2_ok'::boolean AND :'q2_tok'::bigint = 1,
 'acquire: pending waiting_input promoted with epoch 1');
SELECT pg_temp.assert_true((SELECT count(*) FROM sessions
 WHERE id = 'a7000000-0000-4000-8000-000000000001'
   AND status = 'active' AND pending_turn_at IS NULL
   AND execution_fencing_token = 1 AND execution_deadline_at > clock_timestamp()) = 1,
 'acquire: status/pending/deadline/epoch agree');

-- 4. Turn end parks the session and clears the epoch (mirrors SessionTurnEnd)
UPDATE worktrees SET lease_session_id = NULL, lease_device_id = NULL, lease_expires_at = NULL
WHERE id = 'a5000000-0000-4000-8000-000000000001';
UPDATE sessions
SET status = 'waiting_input', execution_started_at = NULL, execution_deadline_at = NULL,
    execution_fencing_token = NULL, pending_turn_at = NULL
WHERE id = 'a7000000-0000-4000-8000-000000000001';
SELECT pg_temp.assert_true((SELECT count(*) FROM sessions
 WHERE id = 'a7000000-0000-4000-8000-000000000001' AND status = 'waiting_input'
   AND execution_fencing_token IS NULL AND execution_deadline_at IS NULL) = 1,
 'turn end: parked idle with no epoch');

-- 5. Convergence ignores an idle session even with an expired deadline, and only
--    releases the expired dangling lease.
UPDATE sessions SET execution_started_at = clock_timestamp() - interval '2 hours',
    execution_deadline_at = clock_timestamp() - interval '1 hour'
WHERE id = 'a7000000-0000-4000-8000-000000000001';
UPDATE worktrees SET lease_session_id = 'a7000000-0000-4000-8000-000000000001',
    lease_device_id = 'a2000000-0000-4000-8000-000000000001',
    lease_expires_at = clock_timestamp() - interval '5 minutes'
WHERE id = 'a5000000-0000-4000-8000-000000000001';
SELECT count(*) AS n, max(action) AS act FROM execution_lifecycle_converge(100, 30) \gset cv_
SELECT pg_temp.assert_true(:'cv_n'::int = 1 AND :'cv_act' = 'idle_lease_released',
 'converge: only the dangling idle lease is released');
SELECT pg_temp.assert_true((SELECT count(*) FROM sessions
 WHERE id = 'a7000000-0000-4000-8000-000000000001'
   AND status = 'waiting_input' AND terminal_at IS NULL) = 1,
 'converge: idle session never terminalized');
SELECT pg_temp.assert_true((SELECT count(*) FROM worktrees
 WHERE id = 'a5000000-0000-4000-8000-000000000001'
   AND lease_session_id IS NULL AND fencing_token = 1) = 1,
 'converge: expired idle lease cleared, token retained');

-- 6. The next pending turn re-acquires with the next epoch
UPDATE sessions SET pending_turn_at = clock_timestamp(), execution_started_at = NULL,
    execution_deadline_at = NULL
WHERE id = 'a7000000-0000-4000-8000-000000000001';
SELECT acquired AS ok, fencing_token AS tok FROM worktree_lease_acquire(
 'a5000000-0000-4000-8000-000000000001','a7000000-0000-4000-8000-000000000001',
 'a2000000-0000-4000-8000-000000000001', NULL, 60, 120) \gset q3_
SELECT pg_temp.assert_true(:'q3_ok'::boolean AND :'q3_tok'::bigint = 2,
 'acquire: second turn increments the epoch');

-- 7. Terminal stays irreversible: a completed session cannot become waiting_input
DO $$ DECLARE blocked BOOLEAN := false; BEGIN
  BEGIN UPDATE sessions SET status = 'waiting_input' WHERE id = 'a7000000-0000-4000-8000-000000000002';
  EXCEPTION WHEN OTHERS THEN blocked := true; END;
  IF NOT blocked THEN RAISE EXCEPTION 'ASSERT FAILED: terminal session reopened as waiting_input'; END IF;
END $$;

ROLLBACK;
\echo 'ALL MULTI-TURN SESSION CHECKS PASSED'
