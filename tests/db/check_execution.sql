-- 00006 execution lifecycle contract checks.
-- Run after all migrations on a disposable database; everything ROLLBACKs.
--   psql -X -v ON_ERROR_STOP=1 -f tests/db/check_execution.sql
\set ON_ERROR_STOP on
\set QUIET on
BEGIN;

CREATE FUNCTION pg_temp.assert_true(cond BOOLEAN, label TEXT) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
    IF cond IS DISTINCT FROM true THEN RAISE EXCEPTION 'ASSERT FAILED: %', label; END IF;
END $$;

-- Fixtures
INSERT INTO workspaces (id, name) VALUES ('10000000-0000-4000-8000-000000000001', 'exec-check');
INSERT INTO devices (id, device_fingerprint, name, device_type, acl_role) VALUES
 ('20000000-0000-4000-8000-000000000001', 'exec-node-1', 'exec-node-1', 'server_node', 'worker_node'),
 ('20000000-0000-4000-8000-000000000002', 'exec-node-2', 'exec-node-2', 'server_node', 'worker_node');
INSERT INTO model_providers (id, name, provider_type, base_url)
VALUES ('30000000-0000-4000-8000-000000000001', 'exec-provider', 'openai_compatible', 'https://example.invalid/v1');
INSERT INTO models (id, provider_id, model_code, display_name, context_window, max_output_tokens)
VALUES ('31000000-0000-4000-8000-000000000001', '30000000-0000-4000-8000-000000000001',
        'exec-model', 'Exec Model', 8192, 4096);
INSERT INTO agents (id, workspace_id, name, model_id)
VALUES ('32000000-0000-4000-8000-000000000001', '10000000-0000-4000-8000-000000000001',
        'exec-agent', '31000000-0000-4000-8000-000000000001');
INSERT INTO worktrees (id, workspace_id, device_id, name, local_path, branch_name, base_branch, base_commit_sha) VALUES
 ('50000000-0000-4000-8000-000000000001', '10000000-0000-4000-8000-000000000001',
  '20000000-0000-4000-8000-000000000001', 'wt-1', '/tmp/wt-1', 'agent/wt-1', 'main', repeat('a', 40)),
 ('50000000-0000-4000-8000-000000000002', '10000000-0000-4000-8000-000000000001',
  '20000000-0000-4000-8000-000000000001', 'wt-2', '/tmp/wt-2', 'agent/wt-2', 'main', repeat('b', 40));
INSERT INTO task_boards (id, workspace_id, name)
VALUES ('40000000-0000-4000-8000-000000000001', '10000000-0000-4000-8000-000000000001', 'Exec Board');
INSERT INTO task_columns (id, board_id, name, category, position, is_default)
VALUES ('41000000-0000-4000-8000-000000000001', '40000000-0000-4000-8000-000000000001', 'Active', 'active', 1, true);
INSERT INTO tasks (id, board_id, column_id, title, position) VALUES
 ('60000000-0000-4000-8000-000000000001', '40000000-0000-4000-8000-000000000001', '41000000-0000-4000-8000-000000000001', 'Lease task', 1),
 ('60000000-0000-4000-8000-000000000002', '40000000-0000-4000-8000-000000000001', '41000000-0000-4000-8000-000000000001', 'Crash task', 2),
 ('60000000-0000-4000-8000-000000000003', '40000000-0000-4000-8000-000000000001', '41000000-0000-4000-8000-000000000001', 'Orphan task', 3);
INSERT INTO sessions (id, workspace_id, worktree_id, agent_id, device_id, status, max_budget_usd) VALUES
 ('70000000-0000-4000-8000-000000000001', '10000000-0000-4000-8000-000000000001', '50000000-0000-4000-8000-000000000001', '32000000-0000-4000-8000-000000000001', '20000000-0000-4000-8000-000000000001', 'active', 100),
 ('70000000-0000-4000-8000-000000000002', '10000000-0000-4000-8000-000000000001', '50000000-0000-4000-8000-000000000001', '32000000-0000-4000-8000-000000000001', '20000000-0000-4000-8000-000000000001', 'active', 100),
 ('70000000-0000-4000-8000-000000000003', '10000000-0000-4000-8000-000000000001', '50000000-0000-4000-8000-000000000002', '32000000-0000-4000-8000-000000000001', '20000000-0000-4000-8000-000000000001', 'active', 100),
 ('70000000-0000-4000-8000-000000000004', '10000000-0000-4000-8000-000000000001', '50000000-0000-4000-8000-000000000002', '32000000-0000-4000-8000-000000000001', '20000000-0000-4000-8000-000000000001', 'active', 100),
 ('70000000-0000-4000-8000-000000000005', '10000000-0000-4000-8000-000000000001', '50000000-0000-4000-8000-000000000002', '32000000-0000-4000-8000-000000000001', '20000000-0000-4000-8000-000000000001', 'active', 100),
 ('70000000-0000-4000-8000-000000000006', '10000000-0000-4000-8000-000000000001', '50000000-0000-4000-8000-000000000002', '32000000-0000-4000-8000-000000000001', '20000000-0000-4000-8000-000000000001', 'active', 100),
 ('70000000-0000-4000-8000-000000000007', '10000000-0000-4000-8000-000000000001', '50000000-0000-4000-8000-000000000002', '32000000-0000-4000-8000-000000000001', '20000000-0000-4000-8000-000000000001', 'active', 100),
 ('70000000-0000-4000-8000-000000000008', '10000000-0000-4000-8000-000000000001', NULL, '32000000-0000-4000-8000-000000000001', '20000000-0000-4000-8000-000000000001', 'active', 100),
 ('70000000-0000-4000-8000-000000000009', '10000000-0000-4000-8000-000000000001', NULL, '32000000-0000-4000-8000-000000000001', '20000000-0000-4000-8000-000000000001', 'active', 100),
 ('70000000-0000-4000-8000-000000000010', '10000000-0000-4000-8000-000000000001', '50000000-0000-4000-8000-000000000002', '32000000-0000-4000-8000-000000000001', '20000000-0000-4000-8000-000000000002', 'active', 100);

-- 1. Schema + simplification contract
SELECT pg_temp.assert_true((
    SELECT count(*) FROM information_schema.columns
    WHERE table_schema = current_schema()
      AND numeric_scale = 6
      AND (
          (table_name = 'messages' AND column_name = 'cost_usd') OR
          (table_name = 'sessions' AND column_name IN ('spent_usd', 'max_budget_usd')) OR
          (table_name = 'agents' AND column_name = 'default_budget_usd') OR
          (table_name = 'agent_delegations' AND column_name IN ('budget_limit_usd', 'spent_usd'))
      )
) = 6, 'schema: money is NUMERIC(x,6) across execution boundaries');
SELECT pg_temp.assert_true((SELECT count(*) FROM information_schema.columns
 WHERE table_schema = current_schema() AND table_name = 'sessions'
   AND column_name IN ('execution_started_at','execution_deadline_at','execution_fencing_token','terminal_at','terminal_reason')) = 5,
 'schema: minimal session execution columns exist');
SELECT pg_temp.assert_true((SELECT count(*) FROM information_schema.columns
 WHERE table_schema = current_schema() AND table_name = 'messages' AND column_name = 'settled_at') = 1,
 'schema: messages.settled_at exists');
SELECT pg_temp.assert_true(to_regclass('session_events') IS NULL AND to_regclass('message_cost_ledger') IS NULL,
 'schema: no extra event/ledger tables');
SELECT pg_temp.assert_true((SELECT count(*) FROM pg_tables
 WHERE schemaname = current_schema() AND tablename NOT LIKE 'goose%') = 37,
 'schema: core table count matches 00008 (37 tables)');

-- 2. Lease CAS: acquire only free/expired, renew only live holder+token
SELECT acquired AS ok, reason FROM worktree_lease_acquire(
 '50000000-0000-4000-8000-000000000001','70000000-0000-4000-8000-000000000001',
 '20000000-0000-4000-8000-000000000001', NULL, NULL, 120) \gset n1_
SELECT pg_temp.assert_true(NOT :'n1_ok'::boolean AND :'n1_reason' = 'invalid_ttl', 'lease: NULL TTL rejected');
SELECT acquired AS ok, fencing_token AS tok FROM worktree_lease_acquire(
 '50000000-0000-4000-8000-000000000001','70000000-0000-4000-8000-000000000001',
 '20000000-0000-4000-8000-000000000001', NULL, 60, 120) \gset a1_
SELECT pg_temp.assert_true(:'a1_ok'::boolean AND :'a1_tok'::bigint = 1, 'lease: first acquire gets epoch 1');
SELECT pg_temp.assert_true((SELECT count(*) FROM worktrees w JOIN sessions s ON s.id = w.lease_session_id
 WHERE w.id = '50000000-0000-4000-8000-000000000001'
   AND w.lease_session_id = '70000000-0000-4000-8000-000000000001'
   AND w.lease_device_id = '20000000-0000-4000-8000-000000000001'
   AND w.fencing_token = 1 AND w.lease_expires_at > clock_timestamp()
   AND s.execution_fencing_token = 1 AND s.execution_deadline_at > clock_timestamp()) = 1,
 'lease: holder/token/expiry/deadline persisted atomically');

SELECT acquired AS ok, reason FROM worktree_lease_acquire(
 '50000000-0000-4000-8000-000000000001','70000000-0000-4000-8000-000000000001',
 '20000000-0000-4000-8000-000000000001', 1, 60, 120) \gset a2_
SELECT pg_temp.assert_true(NOT :'a2_ok'::boolean AND :'a2_reason' = 'lease_held',
 'lease: active lease requires renew, not acquire');

SELECT renewed AS ok, fencing_token AS tok FROM worktree_lease_renew(
 '50000000-0000-4000-8000-000000000001','70000000-0000-4000-8000-000000000001',
 '20000000-0000-4000-8000-000000000001', 1, 60, NULL) \gset r1_
SELECT pg_temp.assert_true(:'r1_ok'::boolean AND :'r1_tok'::bigint = 1, 'lease: live holder renew keeps token');
SELECT renewed AS ok, reason FROM worktree_lease_renew(
 '50000000-0000-4000-8000-000000000001','70000000-0000-4000-8000-000000000001',
 '20000000-0000-4000-8000-000000000001', 1, NULL, NULL) \gset r1n_
SELECT pg_temp.assert_true(NOT :'r1n_ok'::boolean AND :'r1n_reason' = 'invalid_ttl', 'lease: NULL renew TTL rejected');
SELECT renewed AS ok, reason FROM worktree_lease_renew(
 '50000000-0000-4000-8000-000000000001','70000000-0000-4000-8000-000000000001',
 '20000000-0000-4000-8000-000000000001', 99, 60, NULL) \gset r2_
SELECT pg_temp.assert_true(NOT :'r2_ok'::boolean AND :'r2_reason' = 'stale_fencing_token',
 'lease: renew rejects stale token');
SELECT renewed AS ok, reason FROM worktree_lease_renew(
 '50000000-0000-4000-8000-000000000001','70000000-0000-4000-8000-000000000001',
 '20000000-0000-4000-8000-000000000002', 1, 60, NULL) \gset r3_
SELECT pg_temp.assert_true(NOT :'r3_ok'::boolean AND :'r3_reason' = 'session_device_mismatch',
 'lease: renew rejects non-holder device');

SELECT acquired AS ok, reason FROM worktree_lease_acquire(
 '50000000-0000-4000-8000-000000000001','70000000-0000-4000-8000-000000000002',
 '20000000-0000-4000-8000-000000000001', NULL, 60, 120) \gset a3_
SELECT pg_temp.assert_true(NOT :'a3_ok'::boolean AND :'a3_reason' = 'lease_held', 'lease: second session rejected while held');
SELECT acquired AS ok, reason FROM worktree_lease_acquire(
 '50000000-0000-4000-8000-000000000002','70000000-0000-4000-8000-000000000001',
 '20000000-0000-4000-8000-000000000001', NULL, 60, 120) \gset a4_
SELECT pg_temp.assert_true(NOT :'a4_ok'::boolean AND :'a4_reason' = 'session_worktree_mismatch',
 'lease: session bound to another worktree rejected');
SELECT acquired AS ok, reason FROM worktree_lease_acquire(
 '50000000-0000-4000-8000-000000000002','70000000-0000-4000-8000-000000000010',
 '20000000-0000-4000-8000-000000000002', NULL, 60, 120) \gset a5_
SELECT pg_temp.assert_true(NOT :'a5_ok'::boolean AND :'a5_reason' = 'not_worktree_host',
 'lease: non-host device rejected');

-- Expired re-acquire always increments; previous holder needs its token.
UPDATE worktrees SET lease_expires_at = clock_timestamp() - interval '1 second'
WHERE id = '50000000-0000-4000-8000-000000000001';
SELECT renewed AS ok, reason FROM worktree_lease_renew(
 '50000000-0000-4000-8000-000000000001','70000000-0000-4000-8000-000000000001',
 '20000000-0000-4000-8000-000000000001', 1, 60, NULL) \gset r4_
SELECT pg_temp.assert_true(NOT :'r4_ok'::boolean AND :'r4_reason' = 'lease_expired',
 'lease: expired lease cannot renew');
SELECT acquired AS ok, fencing_token AS tok FROM worktree_lease_acquire(
 '50000000-0000-4000-8000-000000000001','70000000-0000-4000-8000-000000000001',
 '20000000-0000-4000-8000-000000000001', 1, 60, 120) \gset a6_
SELECT pg_temp.assert_true(:'a6_ok'::boolean AND :'a6_tok'::bigint = 2,
 'lease: same holder expired re-acquire increments to 2');
UPDATE worktrees SET lease_expires_at = clock_timestamp() - interval '1 second'
WHERE id = '50000000-0000-4000-8000-000000000001';
SELECT acquired AS ok, fencing_token AS tok FROM worktree_lease_acquire(
 '50000000-0000-4000-8000-000000000001','70000000-0000-4000-8000-000000000001',
 '20000000-0000-4000-8000-000000000001', 2, 60, 120) \gset a7_
SELECT pg_temp.assert_true(:'a7_ok'::boolean AND :'a7_tok'::bigint = 3,
 'lease: every expired re-acquire bumps token');
UPDATE worktrees SET lease_expires_at = clock_timestamp() - interval '1 second'
WHERE id = '50000000-0000-4000-8000-000000000001';
SELECT acquired AS ok, fencing_token AS tok, reason FROM worktree_lease_acquire(
 '50000000-0000-4000-8000-000000000001','70000000-0000-4000-8000-000000000002',
 '20000000-0000-4000-8000-000000000001', NULL, 60, 120) \gset a8_
SELECT pg_temp.assert_true(:'a8_ok'::boolean AND :'a8_tok'::bigint = 4,
 'lease: new session takes over expired lease with callers own epoch');
SELECT renewed AS ok, reason FROM worktree_lease_renew(
 '50000000-0000-4000-8000-000000000001','70000000-0000-4000-8000-000000000001',
 '20000000-0000-4000-8000-000000000001', 3, 60, NULL) \gset r5_
SELECT pg_temp.assert_true(NOT :'r5_ok'::boolean AND :'r5_reason' = 'holder_mismatch',
 'lease: old epoch holder cannot renew');
UPDATE worktrees SET lease_expires_at = clock_timestamp() - interval '1 second'
WHERE id = '50000000-0000-4000-8000-000000000001';
SELECT acquired AS ok, reason FROM worktree_lease_acquire(
 '50000000-0000-4000-8000-000000000001','70000000-0000-4000-8000-000000000001',
 '20000000-0000-4000-8000-000000000001', 3, 60, 120) \gset a9_
SELECT pg_temp.assert_true(NOT :'a9_ok'::boolean AND :'a9_reason' = 'stale_fencing_token',
 'lease: stale old epoch cannot revive after another epoch existed');

-- 3. Claim, matching-session release, terminal/epoch safety
SELECT acquired AS ok, fencing_token AS tok FROM worktree_lease_acquire(
 '50000000-0000-4000-8000-000000000002','70000000-0000-4000-8000-000000000003',
 '20000000-0000-4000-8000-000000000001', NULL, 60, 120) \gset a10_
SELECT pg_temp.assert_true(:'a10_ok'::boolean AND :'a10_tok'::bigint = 1, 'lease: wt2 fixture acquired');
SELECT claimed AS ok, reason FROM session_execution_claim(
 '60000000-0000-4000-8000-000000000001','70000000-0000-4000-8000-000000000003',
 '20000000-0000-4000-8000-000000000001', NULL) \gset c0_
SELECT pg_temp.assert_true(NOT :'c0_ok'::boolean AND :'c0_reason' = 'invalid_ttl', 'task: NULL claim TTL rejected');
SELECT claimed AS ok, execution_deadline_at AS deadline FROM session_execution_claim(
 '60000000-0000-4000-8000-000000000001','70000000-0000-4000-8000-000000000003',
 '20000000-0000-4000-8000-000000000001', 60) \gset c1_
SELECT pg_temp.assert_true(:'c1_ok'::boolean AND :'c1_deadline'::timestamptz > clock_timestamp(), 'task: claim persists deadline');
SELECT pg_temp.assert_true((SELECT count(*) FROM tasks t JOIN sessions s ON s.id = t.active_session_id
 WHERE t.id = '60000000-0000-4000-8000-000000000001'
   AND t.active_session_id = '70000000-0000-4000-8000-000000000003'
   AND s.task_id = t.id) = 1, 'task: active_session_id and session.task_id agree');
SELECT claimed AS ok, reason FROM session_execution_claim(
 '60000000-0000-4000-8000-000000000001','70000000-0000-4000-8000-000000000003',
 '20000000-0000-4000-8000-000000000001', 60) \gset c2_
SELECT pg_temp.assert_true(:'c2_ok'::boolean AND :'c2_reason' = 'already_claimed', 'task: duplicate claim is idempotent');
SELECT claimed AS ok, reason FROM session_execution_claim(
 '60000000-0000-4000-8000-000000000001','70000000-0000-4000-8000-000000000004',
 '20000000-0000-4000-8000-000000000001', 60) \gset c3_
SELECT pg_temp.assert_true(NOT :'c3_ok'::boolean AND :'c3_reason' = 'task_busy', 'task: second session sees busy task');

SELECT transitioned AS ok, status AS st, lease_released AS lr, task_released AS tr FROM session_execution_finish(
 '70000000-0000-4000-8000-000000000003','completed','done','20000000-0000-4000-8000-000000000001',1) \gset f1_
SELECT pg_temp.assert_true(:'f1_ok'::boolean AND :'f1_st' = 'completed' AND :'f1_lr'::boolean AND :'f1_tr'::boolean,
 'finish: terminal + matching lease + matching task released atomically');
SELECT pg_temp.assert_true((SELECT count(*) FROM worktrees WHERE id = '50000000-0000-4000-8000-000000000002'
 AND lease_session_id IS NULL AND fencing_token = 1) = 1, 'finish: lease cleared, token retained');
SELECT pg_temp.assert_true((SELECT count(*) FROM task_events WHERE task_id = '60000000-0000-4000-8000-000000000001'
 AND event_type = 'session_completed') = 1, 'finish: task completed event written once');
SELECT transitioned AS ok, already_terminal AS dup, status AS st FROM session_execution_finish(
 '70000000-0000-4000-8000-000000000003','failed','late','20000000-0000-4000-8000-000000000001',1) \gset f2_
SELECT pg_temp.assert_true(NOT :'f2_ok'::boolean AND :'f2_dup'::boolean AND :'f2_st' = 'completed',
 'finish: duplicate cannot overwrite terminal state');

SELECT claimed AS ok FROM session_execution_claim(
 '60000000-0000-4000-8000-000000000001','70000000-0000-4000-8000-000000000004',
 '20000000-0000-4000-8000-000000000001', 60) \gset c4_
SELECT pg_temp.assert_true(:'c4_ok'::boolean, 'task: new run claims after release');
SELECT transitioned AS ok, already_terminal AS dup, task_released AS tr FROM session_execution_finish(
 '70000000-0000-4000-8000-000000000003','completed','old duplicate',
 '20000000-0000-4000-8000-000000000001',1) \gset f3_
SELECT pg_temp.assert_true(NOT :'f3_ok'::boolean AND :'f3_dup'::boolean AND NOT :'f3_tr'::boolean,
 'finish: old run duplicate never releases the new run');
SELECT pg_temp.assert_true((SELECT count(*) FROM tasks WHERE id = '60000000-0000-4000-8000-000000000001'
 AND active_session_id = '70000000-0000-4000-8000-000000000004') = 1,
 'finish: new run claim still held');
SELECT transitioned AS ok, task_released AS tr FROM session_execution_finish(
 '70000000-0000-4000-8000-000000000004','failed','tool crash',
 '20000000-0000-4000-8000-000000000001',NULL) \gset f4_
SELECT pg_temp.assert_true(:'f4_ok'::boolean AND :'f4_tr'::boolean, 'finish: failed run releases its task');

-- Wrong epoch terminal report must not terminate the live generation.
SELECT transitioned AS ok, reason FROM session_execution_finish(
 '70000000-0000-4000-8000-000000000010', NULL, 'null status',
 '20000000-0000-4000-8000-000000000001', NULL) \gset fn_
SELECT pg_temp.assert_true(NOT :'fn_ok'::boolean AND :'fn_reason' = 'invalid_terminal_status', 'finish: NULL terminal status rejected');
SELECT claimed AS ok FROM session_execution_claim(
 '60000000-0000-4000-8000-000000000002','70000000-0000-4000-8000-000000000005',
 '20000000-0000-4000-8000-000000000001', 60) \gset c5_
SELECT acquired AS ok, fencing_token AS tok FROM worktree_lease_acquire(
 '50000000-0000-4000-8000-000000000002','70000000-0000-4000-8000-000000000005',
 '20000000-0000-4000-8000-000000000001', NULL, 60, 60) \gset a11_
SELECT pg_temp.assert_true(:'c5_ok'::boolean AND :'a11_ok'::boolean AND :'a11_tok'::bigint = 2,
 'epoch: live run claimed with epoch 2');
SELECT transitioned AS ok, status AS st, reason FROM session_execution_finish(
 '70000000-0000-4000-8000-000000000005','completed','missing epoch',
 '20000000-0000-4000-8000-000000000001',NULL) \gset f5m_
SELECT pg_temp.assert_true(NOT :'f5m_ok'::boolean AND :'f5m_st' = 'active'
 AND :'f5m_reason' = 'epoch_required', 'epoch: node must carry epoch for an epoch-bearing session');
SELECT transitioned AS ok, status AS st, reason FROM session_execution_finish(
 '70000000-0000-4000-8000-000000000005','completed','wrong epoch',
 '20000000-0000-4000-8000-000000000001',1) \gset f5_
SELECT pg_temp.assert_true(NOT :'f5_ok'::boolean AND :'f5_st' = 'active' AND :'f5_reason' = 'stale_fencing_token',
 'epoch: stale terminal report cannot terminate the live generation');

-- 4. Crash convergence + orphan claims + dangling terminal lease
UPDATE sessions SET execution_deadline_at = clock_timestamp() - interval '5 minutes'
WHERE id = '70000000-0000-4000-8000-000000000005';
UPDATE worktrees SET lease_expires_at = clock_timestamp() - interval '5 minutes'
WHERE id = '50000000-0000-4000-8000-000000000002';
SELECT count(*) AS n FROM execution_lifecycle_converge(100, 30) \gset cv1_
SELECT pg_temp.assert_true(:'cv1_n'::int = 1, 'recovery: one expired run converged');
SELECT pg_temp.assert_true((SELECT count(*) FROM sessions WHERE id = '70000000-0000-4000-8000-000000000005'
 AND status = 'failed' AND terminal_at IS NOT NULL) = 1, 'recovery: expired run failed');
SELECT pg_temp.assert_true((SELECT count(*) FROM worktrees WHERE id = '50000000-0000-4000-8000-000000000002'
 AND lease_session_id IS NULL AND fencing_token = 2) = 1, 'recovery: expired lease released, token retained');
SELECT pg_temp.assert_true((SELECT count(*) FROM tasks WHERE id = '60000000-0000-4000-8000-000000000002'
 AND active_session_id IS NULL) = 1, 'recovery: matching task released');
SELECT count(*) AS n FROM execution_lifecycle_converge(100, 30) \gset cv2_
SELECT pg_temp.assert_true(:'cv2_n'::int = 0, 'recovery: convergence is idempotent');

-- Terminal session with a dangling lease (old/buggy path) -> phase 3 releases.
SELECT acquired AS ok, fencing_token AS tok FROM worktree_lease_acquire(
 '50000000-0000-4000-8000-000000000002','70000000-0000-4000-8000-000000000006',
 '20000000-0000-4000-8000-000000000001', NULL, 60, 120) \gset a12_
SELECT pg_temp.assert_true(:'a12_ok'::boolean AND :'a12_tok'::bigint = 3, 'recovery: dangling lease epoch 3');
UPDATE sessions SET status = 'aborted' WHERE id = '70000000-0000-4000-8000-000000000006';
SELECT count(*) AS n, max(action) AS act FROM execution_lifecycle_converge(100, 30) \gset cv3_
SELECT pg_temp.assert_true(:'cv3_n'::int = 1 AND :'cv3_act' = 'terminal_lease_released',
 'recovery: dangling terminal lease released');
SELECT pg_temp.assert_true((SELECT count(*) FROM worktrees WHERE id = '50000000-0000-4000-8000-000000000002'
 AND lease_session_id IS NULL AND fencing_token = 3) = 1, 'recovery: dangling token retained');

-- Orphan claim: session already terminal but task still points at it.
UPDATE sessions SET task_id = '60000000-0000-4000-8000-000000000003'
WHERE id = '70000000-0000-4000-8000-000000000006';
UPDATE tasks SET active_session_id = '70000000-0000-4000-8000-000000000006'
WHERE id = '60000000-0000-4000-8000-000000000003';
SELECT count(*) AS n, max(action) AS act FROM execution_lifecycle_converge(100, 30) \gset cv4_
SELECT pg_temp.assert_true(:'cv4_n'::int = 1 AND :'cv4_act' = 'orphan_claim_released',
 'recovery: orphan claim released');
SELECT pg_temp.assert_true((SELECT count(*) FROM task_events WHERE task_id = '60000000-0000-4000-8000-000000000003'
 AND event_type = 'session_aborted') = 1, 'recovery: orphan event written once');
SELECT claimed AS ok FROM session_execution_claim(
 '60000000-0000-4000-8000-000000000003','70000000-0000-4000-8000-000000000007',
 '20000000-0000-4000-8000-000000000001', 60) \gset c6_
SELECT pg_temp.assert_true(:'c6_ok'::boolean, 'recovery: new run can claim after convergence');
SELECT transitioned AS ok FROM session_execution_finish(
 '70000000-0000-4000-8000-000000000007','completed','post-recovery',
 '20000000-0000-4000-8000-000000000001',NULL) \gset f6_
SELECT pg_temp.assert_true(:'f6_ok'::boolean, 'recovery: post-recovery run finishes');

-- 5. Heartbeat starts non-task sessions; terminal is irreversible
SELECT accepted AS ok, reason FROM session_execution_heartbeat(
 '70000000-0000-4000-8000-000000000009','20000000-0000-4000-8000-000000000001',300) \gset hb1_
SELECT pg_temp.assert_true(:'hb1_ok'::boolean AND :'hb1_reason' = 'started', 'session: heartbeat starts run');
SELECT accepted AS ok, reason FROM session_execution_heartbeat(
 '70000000-0000-4000-8000-000000000009','20000000-0000-4000-8000-000000000001',300) \gset hb2_
SELECT pg_temp.assert_true(:'hb2_ok'::boolean AND :'hb2_reason' = 'renewed', 'session: heartbeat renews live run');
SELECT transitioned AS ok FROM session_execution_finish(
 '70000000-0000-4000-8000-000000000009','completed','no task',
 '20000000-0000-4000-8000-000000000001',NULL) \gset f7_
SELECT pg_temp.assert_true(:'f7_ok'::boolean, 'session: non-task run terminates');
DO $$ DECLARE blocked BOOLEAN := false; BEGIN
  BEGIN UPDATE sessions SET status = 'active' WHERE id = '70000000-0000-4000-8000-000000000005';
  EXCEPTION WHEN OTHERS THEN blocked := true; END;
  IF NOT blocked THEN RAISE EXCEPTION 'ASSERT FAILED: terminal session resurrected'; END IF;
END $$;

-- 6. Idempotent per-message settlement via messages.settled_at
INSERT INTO messages (id, session_id, role, status, cost_usd) VALUES
 ('80000000-0000-4000-8000-000000000001','70000000-0000-4000-8000-000000000008','assistant','completed',1.234567),
 ('80000000-0000-4000-8000-000000000002','70000000-0000-4000-8000-000000000008','assistant','completed',0.000001),
 ('80000000-0000-4000-8000-000000000003','70000000-0000-4000-8000-000000000008','assistant','streaming',0.500000),
 ('80000000-0000-4000-8000-000000000004','70000000-0000-4000-8000-000000000008','assistant','completed',0.000002);
UPDATE messages SET settled_at = clock_timestamp() WHERE id = '80000000-0000-4000-8000-000000000004';
SELECT settled AS ok, applied AS ap, session_spent_usd AS spent, reason FROM message_cost_settle(
 '80000000-0000-4000-8000-000000000004') \gset s0_
SELECT pg_temp.assert_true(:'s0_ok'::boolean AND NOT :'s0_ap'::boolean AND :'s0_spent'::numeric = 0
 AND :'s0_reason' = 'already_settled', 'settle: pre-upgrade terminal message stays settled, no replay');
SELECT settled AS ok, applied AS ap, cost_usd AS cost, session_spent_usd AS spent FROM message_cost_settle(
 '80000000-0000-4000-8000-000000000001',1.234567) \gset s1_
SELECT pg_temp.assert_true(:'s1_ok'::boolean AND :'s1_ap'::boolean AND :'s1_cost'::numeric = 1.234567
 AND :'s1_spent'::numeric = 1.234567, 'settle: first message exact 6dp');
SELECT settled AS ok, applied AS ap, session_spent_usd AS spent, reason FROM message_cost_settle(
 '80000000-0000-4000-8000-000000000001') \gset s2_
SELECT pg_temp.assert_true(:'s2_ok'::boolean AND NOT :'s2_ap'::boolean
 AND :'s2_spent'::numeric = 1.234567 AND :'s2_reason' = 'already_settled',
 'settle: duplicate never double-charges');
SELECT settled AS ok, applied AS ap, reason FROM message_cost_settle(
 '80000000-0000-4000-8000-000000000001',1.234568) \gset s3_
SELECT pg_temp.assert_true(NOT :'s3_ok'::boolean AND NOT :'s3_ap'::boolean AND :'s3_reason' = 'cost_mismatch',
 'settle: cost drift rejected');
SELECT settled AS ok, applied AS ap, reason FROM message_cost_settle(
 '80000000-0000-4000-8000-000000000003',0.500000) \gset s4_
SELECT pg_temp.assert_true(NOT :'s4_ok'::boolean AND :'s4_reason' = 'message_not_final', 'settle: streaming rejected');
UPDATE messages SET status = 'completed' WHERE id = '80000000-0000-4000-8000-000000000003';
SELECT applied AS ap, session_spent_usd AS spent FROM message_cost_settle(
 '80000000-0000-4000-8000-000000000003',0.500000) \gset s5_
SELECT pg_temp.assert_true(:'s5_ap'::boolean AND :'s5_spent'::numeric = 1.734567, 'settle: second terminal message applied');
SELECT applied AS ap, session_spent_usd AS spent FROM message_cost_settle(
 '80000000-0000-4000-8000-000000000002',0.000001) \gset s6_
SELECT pg_temp.assert_true(:'s6_ap'::boolean AND :'s6_spent'::numeric = 1.734568, 'settle: exact 6dp total');
SELECT pg_temp.assert_true((SELECT count(*) FROM messages
 WHERE session_id = '70000000-0000-4000-8000-000000000008' AND settled_at IS NOT NULL) = 4,
 'settle: settled_at flag is the single source of truth');
DO $$ DECLARE blocked BOOLEAN := false; BEGIN
  BEGIN UPDATE messages SET cost_usd = 2.0, session_id = '70000000-0000-4000-8000-000000000009',
        settled_at = NULL WHERE id = '80000000-0000-4000-8000-000000000001';
  EXCEPTION WHEN OTHERS THEN blocked := true; END;
  IF NOT blocked THEN RAISE EXCEPTION 'ASSERT FAILED: settled message fields mutable'; END IF;
END $$;

-- 7. Delete semantics: messages follow session; no ledger/event leftovers
DELETE FROM sessions WHERE id = '70000000-0000-4000-8000-000000000008';
SELECT pg_temp.assert_true((SELECT count(*) FROM messages
 WHERE session_id = '70000000-0000-4000-8000-000000000008') = 0, 'delete: messages cascade');

ROLLBACK;
\echo 'ALL EXECUTION LIFECYCLE CHECKS PASSED'
