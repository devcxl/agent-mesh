-- ============================================================================
-- tests/db/check_scope.sql
-- Integration assertions for migration 00005 (same-domain integrity).
-- Run only on a disposable database after all migrations:
--   goose -dir sql/migrations postgres "$DATABASE_URL" up
--   psql -X -v ON_ERROR_STOP=1 -f tests/db/check_scope.sql
--
-- One transaction, all fixtures rolled back.  Covers:
--   * denormalized columns, unique keys, validated composite FKs, indexes,
--     triggers and fill functions;
--   * derivation of omitted scope keys;
--   * rejection of every cross-domain insert / key-changing update;
--   * RESTRICT on parent reparenting;
--   * ON DELETE SET NULL (column) preserving the NOT NULL scope key;
--   * CASCADE cleanup for links, runs and approvals.
-- Historical mismatches are not repaired: 00005 fails closed on them and rolls
-- back the whole migration; this check therefore expects all FKs validated.
-- ============================================================================

\set ON_ERROR_STOP on
\set QUIET on

BEGIN;

CREATE FUNCTION pg_temp.assert_true(cond BOOLEAN, label TEXT)
RETURNS void LANGUAGE plpgsql AS $$
BEGIN
    IF cond IS DISTINCT FROM true THEN
        RAISE EXCEPTION 'ASSERT FAILED: %', label;
    END IF;
END $$;

-- Assert that a statement (insert/update/delete) is rejected by a scope FK.
CREATE FUNCTION pg_temp.expect_fk(stmt TEXT, expected TEXT DEFAULT NULL)
RETURNS void LANGUAGE plpgsql AS $$
DECLARE got TEXT;
BEGIN
    BEGIN
        EXECUTE stmt;
    EXCEPTION WHEN foreign_key_violation THEN
        GET STACKED DIAGNOSTICS got = CONSTRAINT_NAME;
        IF expected IS NOT NULL AND got IS DISTINCT FROM expected THEN
            RAISE EXCEPTION 'expected FK % but got % for: %', expected, got, stmt;
        END IF;
        RAISE NOTICE 'PASS: rejected by %', got;
        RETURN;
    END;
    RAISE EXCEPTION 'expected FK violation but statement succeeded: %', stmt;
END $$;

-- ----------------------------------------------------------------------------
-- 0. Catalog contract
-- ----------------------------------------------------------------------------
DO $catalog$
DECLARE
    fks TEXT[] := ARRAY[
        'fk_tasks_board_scope', 'fk_tasks_board_column', 'fk_tasks_worktree_scope',
        'fk_tasks_active_session_scope', 'fk_tasks_active_session_task',
        'fk_sessions_worktree_scope', 'fk_sessions_task_scope',
        'fk_sessions_compacted_message_scope', 'fk_worktrees_lease_session_scope',
        'fk_message_blocks_message_scope', 'fk_tool_approvals_block_scope',
        'fk_task_tags_parent_scope', 'fk_task_tag_links_task_scope',
        'fk_task_tag_links_tag_scope', 'fk_task_tag_links_classifier_run_task',
        'fk_tag_classification_runs_policy_scope', 'fk_tag_classification_runs_task_scope'];
    uqs TEXT[] := ARRAY[
        'uq_task_boards_id_workspace', 'uq_task_columns_board_id', 'uq_tasks_id_workspace',
        'uq_sessions_id_workspace', 'uq_sessions_id_task', 'uq_worktrees_id_workspace',
        'uq_messages_id_session', 'uq_message_blocks_id_session',
        'uq_task_tags_id_workspace', 'uq_tag_classification_policies_id_workspace',
        'uq_tag_classification_runs_id_task'];
    idxs TEXT[] := ARRAY[
        'idx_tasks_column_board_scope', 'idx_tasks_worktree_scope',
        'idx_sessions_worktree_scope', 'idx_sessions_compacted_scope',
        'idx_worktrees_lease_session_scope', 'idx_task_tag_links_run_task'];
BEGIN
    IF (SELECT count(*) FROM pg_constraint
        WHERE conname = ANY (fks) AND contype = 'f' AND convalidated) <> 17 THEN
        RAISE EXCEPTION 'missing or unvalidated 00005 composite FK';
    END IF;
    IF (SELECT count(*) FROM pg_constraint
        WHERE conname = ANY (uqs) AND contype = 'u' AND convalidated) <> 11 THEN
        RAISE EXCEPTION 'missing 00005 composite unique key';
    END IF;
    IF to_regprocedure('scope_set_task_workspace()') IS NULL
       OR to_regprocedure('scope_set_message_block_session()') IS NULL
       OR to_regprocedure('scope_set_classification_run_workspace()') IS NULL
       OR to_regprocedure('scope_set_task_tag_link_workspace()') IS NULL THEN
        RAISE EXCEPTION '00005 fill function is missing';
    END IF;
    IF (SELECT count(*) FROM pg_trigger WHERE tgname IN (
            'trg_tasks_scope_workspace', 'trg_message_blocks_scope_session',
            'trg_tag_classification_runs_scope_workspace',
            'trg_task_tag_links_scope_workspace') AND NOT tgisinternal) <> 4 THEN
        RAISE EXCEPTION '00005 fill trigger is missing';
    END IF;
    IF (SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = 'public' AND c.relname = ANY (idxs)) <> 6 THEN
        RAISE EXCEPTION '00005 FK lookup index is missing';
    END IF;
    IF (SELECT count(*) FROM information_schema.columns
        WHERE table_schema = 'public'
          AND ((table_name = 'tasks' AND column_name = 'workspace_id')
            OR (table_name = 'message_blocks' AND column_name = 'session_id')
            OR (table_name = 'tag_classification_runs' AND column_name = 'workspace_id')
            OR (table_name = 'task_tag_links' AND column_name = 'workspace_id'))
          AND is_nullable = 'NO') <> 4 THEN
        RAISE EXCEPTION '00005 denormalized scope column is missing or nullable';
    END IF;
    IF (SELECT count(*) FROM (VALUES
            ('fk_tasks_worktree_scope', 'ON DELETE SET NULL (worktree_id)'),
            ('fk_tasks_active_session_scope', 'ON DELETE SET NULL (active_session_id)'),
            ('fk_tasks_active_session_task', 'ON DELETE SET NULL (active_session_id)'),
            ('fk_sessions_worktree_scope', 'ON DELETE SET NULL (worktree_id)'),
            ('fk_sessions_task_scope', 'ON DELETE SET NULL (task_id)'),
            ('fk_sessions_compacted_message_scope', 'ON DELETE SET NULL (compacted_up_to_message_id)'),
            ('fk_worktrees_lease_session_scope', 'ON DELETE SET NULL (lease_session_id)'),
            ('fk_task_tags_parent_scope', 'ON DELETE SET NULL (parent_tag_id)'),
            ('fk_task_tag_links_classifier_run_task', 'ON DELETE SET NULL (classifier_run_id)'))
        AS v(con, frag)
        WHERE NOT EXISTS (SELECT 1 FROM pg_constraint c
            WHERE c.conname = v.con
              AND pg_get_constraintdef(c.oid) LIKE '%' || v.frag || '%')) <> 0 THEN
        RAISE EXCEPTION 'a nullable scope FK does not use SET NULL (column)';
    END IF;
END $catalog$;

-- ----------------------------------------------------------------------------
-- 1. Fixtures (workspace 3 is only used to test reparent rejection)
-- ----------------------------------------------------------------------------
INSERT INTO workspaces (id, name) VALUES
    ('a0000000-0000-4000-8000-000000000001', 'scope-ws-1'),
    ('a0000000-0000-4000-8000-000000000002', 'scope-ws-2'),
    ('a0000000-0000-4000-8000-000000000003', 'scope-ws-3');
INSERT INTO devices (id, device_fingerprint, name, device_type, acl_role) VALUES
    ('a1000000-0000-4000-8000-000000000001', 'scope-dev-1', 'scope-dev-1', 'server_node', 'worker_node'),
    ('a1000000-0000-4000-8000-000000000002', 'scope-dev-2', 'scope-dev-2', 'server_node', 'worker_node');
INSERT INTO model_providers (id, name, provider_type, base_url)
VALUES ('a2000000-0000-4000-8000-000000000001', 'scope-provider', 'openai_compatible', 'https://example.invalid/v1');
INSERT INTO models (id, provider_id, model_code, display_name, context_window, max_output_tokens)
VALUES ('a2100000-0000-4000-8000-000000000001', 'a2000000-0000-4000-8000-000000000001',
        'scope-model', 'Scope Model', 8192, 4096);
INSERT INTO agents (id, workspace_id, name, model_id) VALUES
    ('a3000000-0000-4000-8000-000000000001', 'a0000000-0000-4000-8000-000000000001',
     'scope-agent-1', 'a2100000-0000-4000-8000-000000000001'),
    ('a3000000-0000-4000-8000-000000000002', 'a0000000-0000-4000-8000-000000000002',
     'scope-agent-2', 'a2100000-0000-4000-8000-000000000001');
INSERT INTO task_boards (id, workspace_id, name) VALUES
    ('a4000000-0000-4000-8000-000000000001', 'a0000000-0000-4000-8000-000000000001', 'Scope Board 1'),
    ('a4000000-0000-4000-8000-000000000002', 'a0000000-0000-4000-8000-000000000002', 'Scope Board 2');
INSERT INTO task_columns (id, board_id, name, category, position, is_default) VALUES
    ('a4100000-0000-4000-8000-000000000001', 'a4000000-0000-4000-8000-000000000001', 'C1', 'ready', 1, true),
    ('a4100000-0000-4000-8000-000000000002', 'a4000000-0000-4000-8000-000000000001', 'C2', 'active', 2, false),
    ('a4100000-0000-4000-8000-000000000003', 'a4000000-0000-4000-8000-000000000002', 'C3', 'ready', 1, true);
INSERT INTO task_tags (id, workspace_id, name) VALUES
    ('a5000000-0000-4000-8000-000000000001', 'a0000000-0000-4000-8000-000000000001', 'T1'),
    ('a5000000-0000-4000-8000-000000000002', 'a0000000-0000-4000-8000-000000000001', 'T2'),
    ('a5000000-0000-4000-8000-000000000003', 'a0000000-0000-4000-8000-000000000002', 'T3');
UPDATE task_tags SET parent_tag_id = 'a5000000-0000-4000-8000-000000000001'
WHERE id = 'a5000000-0000-4000-8000-000000000002';
INSERT INTO tag_classification_policies (id, workspace_id, classifier_kind, strategy) VALUES
    ('a6000000-0000-4000-8000-000000000001', 'a0000000-0000-4000-8000-000000000001', 'typesafe_systemone', 'per_tag_noul'),
    ('a6000000-0000-4000-8000-000000000002', 'a0000000-0000-4000-8000-000000000002', 'typesafe_systemone', 'per_tag_noul');
INSERT INTO worktrees (id, workspace_id, device_id, name, local_path, branch_name, base_branch, base_commit_sha) VALUES
    ('a7000000-0000-4000-8000-000000000001', 'a0000000-0000-4000-8000-000000000001', 'a1000000-0000-4000-8000-000000000001', 'scope-wt-1', '/tmp/scope-wt-1', 'scope/wt-1', 'main', repeat('a', 40)),
    ('a7000000-0000-4000-8000-000000000002', 'a0000000-0000-4000-8000-000000000002', 'a1000000-0000-4000-8000-000000000002', 'scope-wt-2', '/tmp/scope-wt-2', 'scope/wt-2', 'main', repeat('b', 40));
INSERT INTO tasks (id, board_id, column_id, title, position) VALUES
    ('a8000000-0000-4000-8000-000000000001', 'a4000000-0000-4000-8000-000000000001', 'a4100000-0000-4000-8000-000000000001', 'scope-task-1', 1),
    ('a8000000-0000-4000-8000-000000000002', 'a4000000-0000-4000-8000-000000000001', 'a4100000-0000-4000-8000-000000000002', 'scope-task-2', 2),
    ('a8000000-0000-4000-8000-000000000003', 'a4000000-0000-4000-8000-000000000002', 'a4100000-0000-4000-8000-000000000003', 'scope-task-3', 3),
    -- task-4 is in the other workspace and has no open session; it is used by the
    -- session-task scope FK check so uq_sessions_open_task cannot mask the FK.
    ('a8000000-0000-4000-8000-000000000004', 'a4000000-0000-4000-8000-000000000002', 'a4100000-0000-4000-8000-000000000003', 'scope-task-4', 4);
INSERT INTO sessions (id, workspace_id, worktree_id, agent_id, task_id) VALUES
    ('a9000000-0000-4000-8000-000000000001', 'a0000000-0000-4000-8000-000000000001', 'a7000000-0000-4000-8000-000000000001', 'a3000000-0000-4000-8000-000000000001', 'a8000000-0000-4000-8000-000000000001'),
    ('a9000000-0000-4000-8000-000000000002', 'a0000000-0000-4000-8000-000000000001', NULL, 'a3000000-0000-4000-8000-000000000001', NULL),
    ('a9000000-0000-4000-8000-000000000003', 'a0000000-0000-4000-8000-000000000002', NULL, 'a3000000-0000-4000-8000-000000000002', 'a8000000-0000-4000-8000-000000000003'),
    ('a9000000-0000-4000-8000-000000000004', 'a0000000-0000-4000-8000-000000000001', NULL, 'a3000000-0000-4000-8000-000000000001', NULL),
    ('a9000000-0000-4000-8000-000000000005', 'a0000000-0000-4000-8000-000000000001', NULL, 'a3000000-0000-4000-8000-000000000001', NULL),
    ('a9000000-0000-4000-8000-000000000006', 'a0000000-0000-4000-8000-000000000002', NULL, 'a3000000-0000-4000-8000-000000000002', NULL);
UPDATE worktrees SET lease_session_id = 'a9000000-0000-4000-8000-000000000004',
    lease_device_id = 'a1000000-0000-4000-8000-000000000001',
    lease_expires_at = now() + interval '1 hour'
WHERE id = 'a7000000-0000-4000-8000-000000000001';
UPDATE tasks SET worktree_id = 'a7000000-0000-4000-8000-000000000001'
WHERE id = 'a8000000-0000-4000-8000-000000000001';
UPDATE tasks SET active_session_id = 'a9000000-0000-4000-8000-000000000001'
WHERE id = 'a8000000-0000-4000-8000-000000000001';
UPDATE tasks SET active_session_id = 'a9000000-0000-4000-8000-000000000003'
WHERE id = 'a8000000-0000-4000-8000-000000000003';
INSERT INTO messages (id, session_id, role) VALUES
    ('aa000000-0000-4000-8000-000000000001', 'a9000000-0000-4000-8000-000000000001', 'user'),
    ('aa000000-0000-4000-8000-000000000002', 'a9000000-0000-4000-8000-000000000002', 'user'),
    ('aa000000-0000-4000-8000-000000000003', 'a9000000-0000-4000-8000-000000000003', 'user'),
    ('aa000000-0000-4000-8000-000000000004', 'a9000000-0000-4000-8000-000000000005', 'user');
INSERT INTO message_blocks (id, message_id, seq_index, block_type) VALUES
    ('ab000000-0000-4000-8000-000000000001', 'aa000000-0000-4000-8000-000000000001', 0, 'tool_use'),
    ('ab000000-0000-4000-8000-000000000002', 'aa000000-0000-4000-8000-000000000002', 0, 'tool_use'),
    ('ab000000-0000-4000-8000-000000000003', 'aa000000-0000-4000-8000-000000000004', 0, 'tool_use');
INSERT INTO tool_approvals (id, session_id, message_block_id, tool_name, arguments_snapshot, expires_at) VALUES
    ('ac000000-0000-4000-8000-000000000001', 'a9000000-0000-4000-8000-000000000001',
     'ab000000-0000-4000-8000-000000000001', 'scope_tool', '{}'::jsonb, now() + interval '1 hour');
INSERT INTO task_tag_links (task_id, tag_id, source) VALUES
    ('a8000000-0000-4000-8000-000000000001', 'a5000000-0000-4000-8000-000000000001', 'user'),
    ('a8000000-0000-4000-8000-000000000002', 'a5000000-0000-4000-8000-000000000002', 'user');
INSERT INTO tag_classification_runs (id, policy_id, task_id, input_hash, status) VALUES
    ('ad000000-0000-4000-8000-000000000001', 'a6000000-0000-4000-8000-000000000001', 'a8000000-0000-4000-8000-000000000001', 'scope-run-1', 'queued'),
    ('ad000000-0000-4000-8000-000000000002', 'a6000000-0000-4000-8000-000000000002', 'a8000000-0000-4000-8000-000000000003', 'scope-run-2', 'queued');
UPDATE task_tag_links SET classifier_run_id = 'ad000000-0000-4000-8000-000000000001', source = 'classifier'
WHERE task_id = 'a8000000-0000-4000-8000-000000000001' AND tag_id = 'a5000000-0000-4000-8000-000000000001';
UPDATE sessions SET compacted_up_to_message_id = 'aa000000-0000-4000-8000-000000000001'
WHERE id = 'a9000000-0000-4000-8000-000000000001';

-- ----------------------------------------------------------------------------
-- 2. Fill functions derive omitted keys
-- ----------------------------------------------------------------------------
SELECT pg_temp.assert_true(
    (SELECT count(*) FROM tasks t JOIN task_boards b ON b.id = t.board_id
     WHERE t.id IN ('a8000000-0000-4000-8000-000000000001',
                    'a8000000-0000-4000-8000-000000000002',
                    'a8000000-0000-4000-8000-000000000003')
       AND t.workspace_id = b.workspace_id) = 3, 'tasks.workspace_id derived from board');
SELECT pg_temp.assert_true(
    (SELECT count(*) FROM message_blocks mb JOIN messages m ON m.id = mb.message_id
     WHERE mb.session_id = m.session_id) = 3, 'block session derived from message');
SELECT pg_temp.assert_true(
    (SELECT count(*) FROM task_tag_links l JOIN tasks t ON t.id = l.task_id
     WHERE l.workspace_id = t.workspace_id) = 2, 'link workspace derived from task');
SELECT pg_temp.assert_true(
    (SELECT count(*) FROM tag_classification_runs r JOIN tasks t ON t.id = r.task_id
     WHERE r.workspace_id = t.workspace_id) = 2, 'run workspace derived from task');

-- ----------------------------------------------------------------------------
-- 3. Reject cross-domain inserts and key-changing updates
-- ----------------------------------------------------------------------------
SELECT pg_temp.expect_fk($q$INSERT INTO tasks (id, board_id, column_id, title, position)
    VALUES ('a8000000-0000-4000-8000-000000000011', 'a4000000-0000-4000-8000-000000000001',
            'a4100000-0000-4000-8000-000000000003', 'bad', 10)$q$, 'fk_tasks_board_column');
SELECT pg_temp.expect_fk($q$INSERT INTO tasks (id, board_id, column_id, workspace_id, title, position)
    VALUES ('a8000000-0000-4000-8000-000000000012', 'a4000000-0000-4000-8000-000000000001',
            'a4100000-0000-4000-8000-000000000001', 'a0000000-0000-4000-8000-000000000002', 'bad', 11)$q$,
    'fk_tasks_board_scope');
SELECT pg_temp.expect_fk($q$INSERT INTO task_tag_links (task_id, tag_id)
    VALUES ('a8000000-0000-4000-8000-000000000001', 'a5000000-0000-4000-8000-000000000003')$q$,
    'fk_task_tag_links_tag_scope');
SELECT pg_temp.expect_fk($q$INSERT INTO task_tag_links (task_id, tag_id, workspace_id)
    VALUES ('a8000000-0000-4000-8000-000000000002', 'a5000000-0000-4000-8000-000000000001',
            'a0000000-0000-4000-8000-000000000002')$q$, 'fk_task_tag_links_task_scope');
SELECT pg_temp.expect_fk($q$INSERT INTO tag_classification_runs (id, policy_id, task_id, input_hash, status)
    VALUES ('ad000000-0000-4000-8000-000000000011', 'a6000000-0000-4000-8000-000000000002',
            'a8000000-0000-4000-8000-000000000001', 'scope-bad-policy', 'queued')$q$,
    'fk_tag_classification_runs_policy_scope');
SELECT pg_temp.expect_fk($q$INSERT INTO tag_classification_runs
        (id, policy_id, task_id, workspace_id, input_hash, status)
    VALUES ('ad000000-0000-4000-8000-000000000012', 'a6000000-0000-4000-8000-000000000001',
            'a8000000-0000-4000-8000-000000000001', 'a0000000-0000-4000-8000-000000000002',
            'scope-bad-ws', 'queued')$q$, NULL);
SELECT pg_temp.expect_fk($q$INSERT INTO task_tag_links (task_id, tag_id, classifier_run_id, source)
    VALUES ('a8000000-0000-4000-8000-000000000002', 'a5000000-0000-4000-8000-000000000001',
            'ad000000-0000-4000-8000-000000000001', 'classifier')$q$,
    'fk_task_tag_links_classifier_run_task');
SELECT pg_temp.expect_fk($q$INSERT INTO tool_approvals
        (id, session_id, message_block_id, tool_name, arguments_snapshot, expires_at)
    VALUES ('ac000000-0000-4000-8000-000000000011', 'a9000000-0000-4000-8000-000000000003',
            'ab000000-0000-4000-8000-000000000002', 'scope_tool', '{}'::jsonb,
            now() + interval '1 hour')$q$, 'fk_tool_approvals_block_scope');
SELECT pg_temp.expect_fk($q$INSERT INTO message_blocks (id, message_id, session_id, seq_index, block_type)
    VALUES ('ab000000-0000-4000-8000-000000000014', 'aa000000-0000-4000-8000-000000000001',
            'a9000000-0000-4000-8000-000000000002', 1, 'text')$q$,
    'fk_message_blocks_message_scope');
SELECT pg_temp.expect_fk($q$INSERT INTO task_tags (id, workspace_id, name, parent_tag_id)
    VALUES ('a5000000-0000-4000-8000-000000000014', 'a0000000-0000-4000-8000-000000000001',
            'T14', 'a5000000-0000-4000-8000-000000000003')$q$, 'fk_task_tags_parent_scope');
SELECT pg_temp.expect_fk($q$UPDATE sessions SET compacted_up_to_message_id =
        'aa000000-0000-4000-8000-000000000003' WHERE id = 'a9000000-0000-4000-8000-000000000001'$q$,
    'fk_sessions_compacted_message_scope');
SELECT pg_temp.expect_fk($q$UPDATE sessions SET task_id = 'a8000000-0000-4000-8000-000000000004'
    WHERE id = 'a9000000-0000-4000-8000-000000000002'$q$, 'fk_sessions_task_scope');
SELECT pg_temp.expect_fk($q$UPDATE tasks SET active_session_id = 'a9000000-0000-4000-8000-000000000006'
    WHERE id = 'a8000000-0000-4000-8000-000000000002'$q$, 'fk_tasks_active_session_scope');
SELECT pg_temp.expect_fk($q$UPDATE tasks SET active_session_id = 'a9000000-0000-4000-8000-000000000002'
    WHERE id = 'a8000000-0000-4000-8000-000000000002'$q$, 'fk_tasks_active_session_task');
SELECT pg_temp.expect_fk($q$UPDATE sessions SET task_id = 'a8000000-0000-4000-8000-000000000002'
    WHERE id = 'a9000000-0000-4000-8000-000000000001'$q$, 'fk_tasks_active_session_task');
SELECT pg_temp.expect_fk($q$UPDATE sessions SET worktree_id = 'a7000000-0000-4000-8000-000000000002'
    WHERE id = 'a9000000-0000-4000-8000-000000000002'$q$, 'fk_sessions_worktree_scope');
SELECT pg_temp.expect_fk($q$UPDATE tasks SET worktree_id = 'a7000000-0000-4000-8000-000000000002'
    WHERE id = 'a8000000-0000-4000-8000-000000000002'$q$, 'fk_tasks_worktree_scope');
SELECT pg_temp.expect_fk($q$UPDATE worktrees SET lease_session_id = 'a9000000-0000-4000-8000-000000000003'
    WHERE id = 'a7000000-0000-4000-8000-000000000001'$q$, 'fk_worktrees_lease_session_scope');
SELECT pg_temp.expect_fk($q$UPDATE task_boards SET workspace_id = 'a0000000-0000-4000-8000-000000000003'
    WHERE id = 'a4000000-0000-4000-8000-000000000001'$q$, 'fk_tasks_board_scope');
SELECT pg_temp.expect_fk($q$UPDATE task_columns SET board_id = 'a4000000-0000-4000-8000-000000000002'
    WHERE id = 'a4100000-0000-4000-8000-000000000002'$q$, 'fk_tasks_board_column');
SELECT pg_temp.expect_fk($q$UPDATE tag_classification_policies
    SET workspace_id = 'a0000000-0000-4000-8000-000000000003'
    WHERE id = 'a6000000-0000-4000-8000-000000000001'$q$,
    'fk_tag_classification_runs_policy_scope');
SELECT pg_temp.expect_fk($q$UPDATE tag_classification_runs
    SET task_id = 'a8000000-0000-4000-8000-000000000002'
    WHERE id = 'ad000000-0000-4000-8000-000000000001'$q$,
    'fk_task_tag_links_classifier_run_task');
SELECT pg_temp.expect_fk($q$UPDATE tool_approvals SET session_id = 'a9000000-0000-4000-8000-000000000003'
    WHERE id = 'ac000000-0000-4000-8000-000000000001'$q$, 'fk_tool_approvals_block_scope');
SELECT pg_temp.expect_fk($q$UPDATE messages SET session_id = 'a9000000-0000-4000-8000-000000000003'
    WHERE id = 'aa000000-0000-4000-8000-000000000002'$q$, 'fk_message_blocks_message_scope');
SELECT pg_temp.expect_fk($q$UPDATE tasks SET board_id = 'a4000000-0000-4000-8000-000000000002',
        column_id = 'a4100000-0000-4000-8000-000000000003',
        workspace_id = 'a0000000-0000-4000-8000-000000000002'
    WHERE id = 'a8000000-0000-4000-8000-000000000001'$q$, NULL);
SELECT pg_temp.assert_true(
    (SELECT workspace_id = 'a0000000-0000-4000-8000-000000000001'
            AND board_id = 'a4000000-0000-4000-8000-000000000001'
            AND column_id = 'a4100000-0000-4000-8000-000000000001'
     FROM tasks WHERE id = 'a8000000-0000-4000-8000-000000000001'),
    'failed cross-workspace task move leaves the task untouched');
SELECT pg_temp.expect_fk($q$UPDATE sessions SET workspace_id = 'a0000000-0000-4000-8000-000000000002'
    WHERE id = 'a9000000-0000-4000-8000-000000000001'$q$, NULL);
SELECT pg_temp.assert_true(
    (SELECT workspace_id = 'a0000000-0000-4000-8000-000000000001'
     FROM sessions WHERE id = 'a9000000-0000-4000-8000-000000000001'),
    'failed session reparent leaves the session untouched');
SELECT pg_temp.expect_fk($q$UPDATE worktrees SET workspace_id = 'a0000000-0000-4000-8000-000000000002'
    WHERE id = 'a7000000-0000-4000-8000-000000000001'$q$, NULL);

-- ----------------------------------------------------------------------------
-- 4. ON DELETE SET NULL / CASCADE / RESTRICT
-- ----------------------------------------------------------------------------
DELETE FROM sessions WHERE id = 'a9000000-0000-4000-8000-000000000004';
SELECT pg_temp.assert_true(
    (SELECT lease_session_id IS NULL AND workspace_id = 'a0000000-0000-4000-8000-000000000001'
     FROM worktrees WHERE id = 'a7000000-0000-4000-8000-000000000001'),
    'delete lease session: only lease_session_id cleared');
DELETE FROM worktrees WHERE id = 'a7000000-0000-4000-8000-000000000001';
SELECT pg_temp.assert_true(
    (SELECT worktree_id IS NULL AND workspace_id = 'a0000000-0000-4000-8000-000000000001'
     FROM sessions WHERE id = 'a9000000-0000-4000-8000-000000000001'),
    'delete worktree: session worktree cleared, workspace kept');
SELECT pg_temp.assert_true(
    (SELECT worktree_id IS NULL AND workspace_id = 'a0000000-0000-4000-8000-000000000001'
     FROM tasks WHERE id = 'a8000000-0000-4000-8000-000000000001'),
    'delete worktree: task worktree cleared, workspace kept');
DELETE FROM tasks WHERE id = 'a8000000-0000-4000-8000-000000000003';
SELECT pg_temp.assert_true(
    (SELECT task_id IS NULL AND workspace_id = 'a0000000-0000-4000-8000-000000000002'
     FROM sessions WHERE id = 'a9000000-0000-4000-8000-000000000003'),
    'delete task: session.task_id cleared, workspace kept');
SELECT pg_temp.assert_true(
    NOT EXISTS (SELECT 1 FROM tag_classification_runs WHERE id = 'ad000000-0000-4000-8000-000000000002'),
    'delete task: classification runs cascade');
DELETE FROM messages WHERE id = 'aa000000-0000-4000-8000-000000000001';
SELECT pg_temp.assert_true(
    NOT EXISTS (SELECT 1 FROM message_blocks WHERE id = 'ab000000-0000-4000-8000-000000000001'),
    'delete message: block cascades');
SELECT pg_temp.assert_true(
    NOT EXISTS (SELECT 1 FROM tool_approvals WHERE id = 'ac000000-0000-4000-8000-000000000001'),
    'delete message: approval cascades through block');
SELECT pg_temp.assert_true(
    (SELECT compacted_up_to_message_id IS NULL AND workspace_id = 'a0000000-0000-4000-8000-000000000001'
     FROM sessions WHERE id = 'a9000000-0000-4000-8000-000000000001'),
    'delete message: watermark cleared, workspace kept');
DELETE FROM tag_classification_runs WHERE id = 'ad000000-0000-4000-8000-000000000001';
SELECT pg_temp.assert_true(
    (SELECT classifier_run_id IS NULL AND workspace_id = 'a0000000-0000-4000-8000-000000000001'
     FROM task_tag_links WHERE task_id = 'a8000000-0000-4000-8000-000000000001'
       AND tag_id = 'a5000000-0000-4000-8000-000000000001'),
    'delete run: link run id cleared, link kept');
DELETE FROM task_tags WHERE id = 'a5000000-0000-4000-8000-000000000001';
SELECT pg_temp.assert_true(
    NOT EXISTS (SELECT 1 FROM task_tag_links WHERE tag_id = 'a5000000-0000-4000-8000-000000000001'),
    'delete tag: links cascade');
SELECT pg_temp.assert_true(
    (SELECT parent_tag_id IS NULL AND workspace_id = 'a0000000-0000-4000-8000-000000000001'
     FROM task_tags WHERE id = 'a5000000-0000-4000-8000-000000000002'),
    'delete tag: child parent cleared, workspace kept');
SELECT pg_temp.expect_fk($q$DELETE FROM task_columns WHERE id = 'a4100000-0000-4000-8000-000000000002'$q$, NULL);

ROLLBACK;

\echo 'ALL SCOPE INTEGRITY CHECKS PASSED'
