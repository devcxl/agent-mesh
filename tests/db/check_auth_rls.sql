-- ============================================================================
-- tests/db/check_auth_rls.sql
-- Integration assertions for migration 00008:
--   * 45 core tables + 41 FORCE RLS tables (00013 passkeys, 00018..00020 history, 00022 approval_waiters, 00023 approval_execution_claims, 00024 claim cutover/scope FKs, 00025 workspace-scoped catalog + global_idempotency_keys);
--   * Fail-closed RLS under a NOBYPASSRLS role (no GUC -> 0 rows, write denied);
--   * Member / viewer / admin / device execute / device read_only isolation;
--   * Cross-workspace inbox SELECT aggregation (user_id only, write denied);
--   * Global tools/agents/memories read-only & secrets admin-only policies;
--   * Residual composite FKs + nullable-workspace scope triggers + cycle guards;
--   * DELETE FROM workspaces cascade succeeds with tasks/sessions/delegations;
--   * storage_objects refcount trigger + tag_vocab_version bump;
--   * task_tag_dismissals honored by complete_tag_classification_run;
--   * Budget reservation/release, delegation heartbeat/converge, memory queue
--     claim/reap/dead_letter, hub_startup_reconcile;
--   * wg_ip rejects network (10.66.0.0) and broadcast (10.66.255.255).
-- One transaction, all fixtures and test role rolled back.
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

-- 1. Catalog contract: 45 tables, 41 FORCE RLS tables, auto_apply default false
SELECT pg_temp.assert_true(
    (SELECT count(*) FROM pg_tables
     WHERE schemaname = 'public' AND tablename NOT LIKE 'goose%') = 45,
    '00008..00025: total core table count is 45');

SELECT pg_temp.assert_true(
    (SELECT count(*) FROM pg_class c
     JOIN pg_namespace n ON n.oid = c.relnamespace
     WHERE n.nspname = 'public' AND c.relkind = 'r'
       AND c.relrowsecurity AND c.relforcerowsecurity) = 41,
    '00008..00025: 41 tables enforce FORCE ROW LEVEL SECURITY');

SELECT pg_temp.assert_true(
    (SELECT column_default FROM information_schema.columns
     WHERE table_schema = 'public'
       AND table_name = 'tag_classification_policies'
       AND column_name = 'auto_apply') = 'false',
    '00008: tag_classification_policies.auto_apply defaults to false');

SELECT pg_temp.assert_true(
    to_regclass('public.approval_execution_claims') IS NOT NULL
    AND (SELECT relrowsecurity AND relforcerowsecurity FROM pg_class
         WHERE oid = 'public.approval_execution_claims'::regclass),
    '00023: approval_execution_claims exists and enforces FORCE RLS');
SELECT pg_temp.assert_true(
    (SELECT count(*) FROM pg_policies
     WHERE schemaname = 'public' AND tablename = 'approval_execution_claims') = 4,
    '00023: approval_execution_claims has 4 per-workspace RLS policies');
SELECT pg_temp.assert_true(
    (SELECT count(*) FROM pg_constraint
     WHERE conrelid = 'public.approval_execution_claims'::regclass
       AND conname = 'chk_approval_execution_claim_completion') = 1,
    '00023: completion consistency constraint exists');
SELECT pg_temp.assert_true(
    (SELECT pg_get_constraintdef(oid) FROM pg_constraint
     WHERE conrelid = 'public.approval_execution_claims'::regclass
       AND conname = 'chk_approval_execution_claim_completion') LIKE '%authorized%',
    '00024: completion constraint allows authorized claims');
SELECT pg_temp.assert_true(
    (SELECT count(*) FROM pg_constraint
     WHERE conrelid = 'public.approval_execution_claims'::regclass
       AND contype = 'f' AND convalidated = true
       AND conname IN (
           'fk_approval_execution_claims_session_scope',
           'fk_approval_execution_claims_approval_session',
           'fk_approval_execution_claims_approval_block',
           'fk_approval_execution_claims_block_scope')) = 4,
    '00024: approval_execution_claims has 4 validated composite scope FKs');
SELECT pg_temp.assert_true(
    (SELECT count(*) FROM pg_constraint
     WHERE conrelid = 'public.tool_approvals'::regclass AND contype = 'u' AND convalidated = true
       AND conname IN ('uq_tool_approvals_id_session', 'uq_tool_approvals_id_block')) = 2,
    '00024: tool_approvals composite unique FK targets exist');
-- Conditional production app-role grant: when the role exists it must be able
-- to use the new table without a superuser grant after migration. Each required
-- privilege is checked independently (has_table_privilege with a comma list is
-- ANY, not ALL).
DO $$
DECLARE
    priv TEXT;
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'agent_mesh_app') THEN
        FOREACH priv IN ARRAY ARRAY['SELECT', 'INSERT', 'UPDATE', 'DELETE'] LOOP
            IF NOT has_table_privilege('agent_mesh_app', 'approval_execution_claims', priv) THEN
                RAISE EXCEPTION '00023: agent_mesh_app lacks % privilege on approval_execution_claims', priv;
            END IF;
        END LOOP;
    END IF;
END $$;

-- 2. wg_ip rejects network & broadcast addresses
DO $$
DECLARE blocked BOOLEAN;
BEGIN
    blocked := false;
    BEGIN
        INSERT INTO devices (device_fingerprint, name, device_type, wg_ip, wg_public_key)
        VALUES ('wg-net', 'net', 'server_node', '10.66.0.0/32', 'pub-net');
    EXCEPTION WHEN check_violation THEN blocked := true; END;
    IF NOT blocked THEN RAISE EXCEPTION '10.66.0.0/32 was accepted'; END IF;

    blocked := false;
    BEGIN
        INSERT INTO devices (device_fingerprint, name, device_type, wg_ip, wg_public_key)
        VALUES ('wg-bcast', 'bcast', 'server_node', '10.66.255.255/32', 'pub-bcast');
    EXCEPTION WHEN check_violation THEN blocked := true; END;
    IF NOT blocked THEN RAISE EXCEPTION '10.66.255.255/32 was accepted'; END IF;
END $$;

-- 3. Fixtures (superuser seeds two workspaces, users, devices, secrets, tasks, sessions)
INSERT INTO users (id, email, display_name, system_role) VALUES
    ('c0000000-0000-4000-8000-000000000001', 'alice@example.invalid', 'Alice', 'owner'),
    ('c0000000-0000-4000-8000-000000000002', 'bob@example.invalid',   'Bob',   'member'),
    ('c0000000-0000-4000-8000-000000000003', 'carol@example.invalid', 'Carol', 'member');

INSERT INTO workspaces (id, name, owner_user_id, workspace_mode) VALUES
    ('c1000000-0000-4000-8000-000000000001', 'ws-a', 'c0000000-0000-4000-8000-000000000001', 'team'),
    ('c1000000-0000-4000-8000-000000000002', 'ws-b', 'c0000000-0000-4000-8000-000000000001', 'personal');

INSERT INTO workspace_members (workspace_id, user_id, role) VALUES
    ('c1000000-0000-4000-8000-000000000001', 'c0000000-0000-4000-8000-000000000001', 'owner'),
    ('c1000000-0000-4000-8000-000000000002', 'c0000000-0000-4000-8000-000000000001', 'owner'),
    ('c1000000-0000-4000-8000-000000000001', 'c0000000-0000-4000-8000-000000000002', 'member'),
    ('c1000000-0000-4000-8000-000000000001', 'c0000000-0000-4000-8000-000000000003', 'viewer');

INSERT INTO devices (id, device_fingerprint, name, device_type, owner_user_id, wg_ip, wg_public_key) VALUES
    ('c2000000-0000-4000-8000-000000000001', 'rls-dev-exec', 'exec-node', 'server_node',
     'c0000000-0000-4000-8000-000000000001', '10.66.0.10/32', 'pub-exec-10'),
    ('c2000000-0000-4000-8000-000000000002', 'rls-dev-ro',   'ro-node',   'desktop',
     'c0000000-0000-4000-8000-000000000002', '10.66.0.11/32', 'pub-ro-11');

INSERT INTO device_workspaces (device_id, workspace_id, access_mode) VALUES
    ('c2000000-0000-4000-8000-000000000001', 'c1000000-0000-4000-8000-000000000001', 'execute'),
    ('c2000000-0000-4000-8000-000000000002', 'c1000000-0000-4000-8000-000000000001', 'read_only');

INSERT INTO secrets (id, workspace_id, name, secret_type, encrypted_value, iv_nonce) VALUES
    ('c3000000-0000-4000-8000-000000000001', NULL, 'global-key', 'api_key', '\x01', '\x02'),
    ('c3000000-0000-4000-8000-000000000002', 'c1000000-0000-4000-8000-000000000001', 'ws-a-key', 'git_token', '\x03', '\x04'),
    ('c3000000-0000-4000-8000-000000000003', 'c1000000-0000-4000-8000-000000000002', 'ws-b-key', 'git_token', '\x05', '\x06');

INSERT INTO model_providers (id, name, provider_type, base_url, secret_id) VALUES
    ('c4000000-0000-4000-8000-000000000001', 'rls-prov', 'openai_compatible', 'https://example.invalid', 'c3000000-0000-4000-8000-000000000001');
INSERT INTO models (id, provider_id, model_code, display_name, context_window, max_output_tokens) VALUES
    ('c4100000-0000-4000-8000-000000000001', 'c4000000-0000-4000-8000-000000000001', 'm1', 'M1', 8192, 2048);

INSERT INTO agents (id, workspace_id, name, model_id, is_default) VALUES
    ('c5000000-0000-4000-8000-000000000001', NULL, 'global-agent', 'c4100000-0000-4000-8000-000000000001', true),
    ('c5000000-0000-4000-8000-000000000002', 'c1000000-0000-4000-8000-000000000001', 'agent-a', 'c4100000-0000-4000-8000-000000000001', true),
    ('c5000000-0000-4000-8000-000000000003', 'c1000000-0000-4000-8000-000000000002', 'agent-b', 'c4100000-0000-4000-8000-000000000001', true);

INSERT INTO task_boards (id, workspace_id, name) VALUES
    ('c6000000-0000-4000-8000-000000000001', 'c1000000-0000-4000-8000-000000000001', 'Board A'),
    ('c6000000-0000-4000-8000-000000000002', 'c1000000-0000-4000-8000-000000000002', 'Board B');
INSERT INTO task_columns (id, board_id, name, category, position, is_default) VALUES
    ('c6100000-0000-4000-8000-000000000001', 'c6000000-0000-4000-8000-000000000001', 'Ready A', 'ready', 1, true),
    ('c6100000-0000-4000-8000-000000000002', 'c6000000-0000-4000-8000-000000000002', 'Ready B', 'ready', 1, true);
INSERT INTO tasks (id, board_id, column_id, title, position) VALUES
    ('c6200000-0000-4000-8000-000000000001', 'c6000000-0000-4000-8000-000000000001', 'c6100000-0000-4000-8000-000000000001', 'Task A1', 1),
    ('c6200000-0000-4000-8000-000000000002', 'c6000000-0000-4000-8000-000000000001', 'c6100000-0000-4000-8000-000000000001', 'Task A2', 2),
    ('c6200000-0000-4000-8000-000000000003', 'c6000000-0000-4000-8000-000000000002', 'c6100000-0000-4000-8000-000000000002', 'Task B1', 1);

-- 4. Nullable-workspace scope guard & cycle guards & vocab bump & storage refcount
DO $$
DECLARE blocked BOOLEAN;
BEGIN
    -- Global model_providers cannot reference a workspace-scoped secret
    blocked := false;
    BEGIN
        INSERT INTO model_providers (name, provider_type, base_url, secret_id)
        VALUES ('bad-prov', 'openai_compatible', 'https://x.invalid', 'c3000000-0000-4000-8000-000000000002');
    EXCEPTION WHEN foreign_key_violation THEN blocked := true; END;
    IF NOT blocked THEN RAISE EXCEPTION 'global provider referenced workspace secret'; END IF;

    -- Workspace provider may reference same-workspace secret, never another workspace's secret
    INSERT INTO model_providers (id, workspace_id, name, provider_type, base_url, secret_id)
    VALUES ('c4000000-0000-4000-8000-000000000002', 'c1000000-0000-4000-8000-000000000001', 'ws-a-prov', 'openai_compatible', 'https://a.invalid', 'c3000000-0000-4000-8000-000000000002');
    INSERT INTO models (id, provider_id, model_code, display_name, context_window, max_output_tokens)
    VALUES ('c4100000-0000-4000-8000-000000000002', 'c4000000-0000-4000-8000-000000000002', 'ws-m1', 'WS M1', 8192, 2048);
    IF (SELECT workspace_id FROM models WHERE id = 'c4100000-0000-4000-8000-000000000002') IS DISTINCT FROM 'c1000000-0000-4000-8000-000000000001'::uuid THEN
        RAISE EXCEPTION 'models.workspace_id did not sync from provider';
    END IF;
    blocked := false;
    BEGIN
        INSERT INTO model_providers (workspace_id, name, provider_type, base_url, secret_id)
        VALUES ('c1000000-0000-4000-8000-000000000001', 'bad-cross-prov', 'openai_compatible', 'https://x.invalid', 'c3000000-0000-4000-8000-000000000003');
    EXCEPTION WHEN foreign_key_violation THEN blocked := true; END;
    IF NOT blocked THEN RAISE EXCEPTION 'ws-a provider referenced ws-b secret'; END IF;
    blocked := false;
    BEGIN
        INSERT INTO agents (workspace_id, name, model_id)
        VALUES ('c1000000-0000-4000-8000-000000000002', 'bad-cross-agent', 'c4100000-0000-4000-8000-000000000002');
    EXCEPTION WHEN foreign_key_violation THEN blocked := true; END;
    IF NOT blocked THEN RAISE EXCEPTION 'ws-b agent referenced ws-a model'; END IF;

    -- Session in ws-a cannot reference agent-b from ws-b (but CAN reference global-agent)
    blocked := false;
    BEGIN
        INSERT INTO sessions (workspace_id, agent_id)
        VALUES ('c1000000-0000-4000-8000-000000000001', 'c5000000-0000-4000-8000-000000000003');
    EXCEPTION WHEN foreign_key_violation THEN blocked := true; END;
    IF NOT blocked THEN RAISE EXCEPTION 'session referenced cross-workspace agent'; END IF;

    -- Task dependency cycle rejected
    INSERT INTO task_dependencies (task_id, depends_on_task_id)
    VALUES ('c6200000-0000-4000-8000-000000000001', 'c6200000-0000-4000-8000-000000000002');
    blocked := false;
    BEGIN
        INSERT INTO task_dependencies (task_id, depends_on_task_id)
        VALUES ('c6200000-0000-4000-8000-000000000002', 'c6200000-0000-4000-8000-000000000001');
    EXCEPTION WHEN check_violation THEN blocked := true; END;
    IF NOT blocked THEN RAISE EXCEPTION 'task_dependencies cycle was accepted'; END IF;
END $$;

-- Tag vocab version bump + task_tag_dismissals honored by complete_tag_classification_run
INSERT INTO task_tags (id, workspace_id, name, description) VALUES
    ('c7000000-0000-4000-8000-000000000001', 'c1000000-0000-4000-8000-000000000001', 'backend', 'API'),
    ('c7000000-0000-4000-8000-000000000002', 'c1000000-0000-4000-8000-000000000001', 'security', 'Auth');
SELECT pg_temp.assert_true(
    (SELECT tag_vocab_version FROM workspaces WHERE id = 'c1000000-0000-4000-8000-000000000001') = 3,
    'vocab: two inserted tags bumped version from 1 to 3');

INSERT INTO tag_classification_policies (id, workspace_id, classifier_kind, strategy, trigger_events, auto_apply)
VALUES ('c7100000-0000-4000-8000-000000000001', 'c1000000-0000-4000-8000-000000000001',
        'llm_structured', 'json_multi_label', ARRAY['task.updated'], true);

-- Dismiss 'security' on Task A1; verify complete_tag_classification_run skips it and runtime circuit fields do not change hash
DO $$
DECLARE v_h1 TEXT; v_run UUID; v_tok UUID; v_ok BOOLEAN; v_applied UUID[]; v_hb BOOLEAN;
BEGIN
    v_h1 := tag_classification_input_hash('c6200000-0000-4000-8000-000000000001', 'c7100000-0000-4000-8000-000000000001');
    UPDATE tag_classification_policies
    SET consecutive_failures = 2, circuit_open_until = now() + interval '5 minutes', requests_per_minute = 10
    WHERE id = 'c7100000-0000-4000-8000-000000000001';
    IF tag_classification_input_hash('c6200000-0000-4000-8000-000000000001', 'c7100000-0000-4000-8000-000000000001') <> v_h1 THEN
        RAISE EXCEPTION 'runtime circuit/quota columns changed v1 input_hash';
    END IF;
    INSERT INTO task_tag_dismissals (task_id, tag_id, dismissed_by_user_id, reason)
    VALUES ('c6200000-0000-4000-8000-000000000001', 'c7000000-0000-4000-8000-000000000002',
            'c0000000-0000-4000-8000-000000000001', 'not security');
    v_run := enqueue_tag_classification_run('c6200000-0000-4000-8000-000000000001', 'task.updated', 3);
    SELECT claim_token INTO v_tok FROM claim_tag_classification_runs('rls-worker', 1, 60);
    SELECT renewed INTO v_hb FROM heartbeat_tag_classification_run(v_run, v_tok, 120);
    IF NOT v_hb THEN RAISE EXCEPTION 'classification heartbeat failed'; END IF;
    SELECT out_completed, out_applied_tag_ids INTO v_ok, v_applied
    FROM complete_tag_classification_run(
        v_run, v_tok,
        jsonb_build_array(
            jsonb_build_object('tag_id', 'c7000000-0000-4000-8000-000000000001', 'confidence', 0.9),
            jsonb_build_object('tag_id', 'c7000000-0000-4000-8000-000000000002', 'confidence', 0.95)
        ),
        ARRAY['c7000000-0000-4000-8000-000000000001'::uuid, 'c7000000-0000-4000-8000-000000000002'::uuid]
    );
    IF NOT v_ok OR v_applied <> ARRAY['c7000000-0000-4000-8000-000000000001'::uuid] THEN
        RAISE EXCEPTION 'dismissed tag was re-applied: %', v_applied;
    END IF;
END $$;

-- storage_objects refcount trigger
INSERT INTO storage_objects (id, workspace_id, storage_backend, sha256, size_bytes, storage_uri)
VALUES ('c8000000-0000-4000-8000-000000000001', 'c1000000-0000-4000-8000-000000000001',
        's3', repeat('f', 64), 128, 'workspaces/c1000000/blobs/' || repeat('f', 64));
INSERT INTO attachments (id, workspace_id, kind, filename, mime_type, size_bytes, sha256, storage_uri, storage_object_id, upload_status) VALUES
    ('c8100000-0000-4000-8000-000000000001', 'c1000000-0000-4000-8000-000000000001', 'tool_output', 'a.txt', 'text/plain', 128, repeat('f', 64), 'workspaces/c1000000/blobs/' || repeat('f', 64), 'c8000000-0000-4000-8000-000000000001', 'verified'),
    ('c8100000-0000-4000-8000-000000000002', 'c1000000-0000-4000-8000-000000000001', 'user_upload', 'b.txt', 'text/plain', 128, repeat('f', 64), 'workspaces/c1000000/blobs/' || repeat('f', 64), 'c8000000-0000-4000-8000-000000000001', 'verified');
SELECT pg_temp.assert_true((SELECT ref_count = 2 AND gc_status = 'active' FROM storage_objects WHERE id = 'c8000000-0000-4000-8000-000000000001'), 'storage: ref_count incremented to 2');
DELETE FROM attachments WHERE id = 'c8100000-0000-4000-8000-000000000001';
SELECT pg_temp.assert_true((SELECT ref_count = 1 AND gc_status = 'active' FROM storage_objects WHERE id = 'c8000000-0000-4000-8000-000000000001'), 'storage: shared object remains active at ref_count 1');
DELETE FROM attachments WHERE id = 'c8100000-0000-4000-8000-000000000002';
SELECT pg_temp.assert_true((SELECT ref_count = 0 AND gc_status = 'pending_delete' FROM storage_objects WHERE id = 'c8000000-0000-4000-8000-000000000001'), 'storage: zero ref_count moves to pending_delete');

-- 5. Budget reservation, delegation heartbeat/converge, memory queue & hub_startup_reconcile
INSERT INTO sessions (id, workspace_id, agent_id, max_budget_usd, status) VALUES
    ('c9000000-0000-4000-8000-000000000001', 'c1000000-0000-4000-8000-000000000001', 'c5000000-0000-4000-8000-000000000001', 2.000000, 'active'),
    ('c9000000-0000-4000-8000-000000000002', 'c1000000-0000-4000-8000-000000000002', 'c5000000-0000-4000-8000-000000000003', 5.000000, 'active');

SELECT pg_temp.assert_true((SELECT reserved FROM session_budget_reserve('c9000000-0000-4000-8000-000000000001', 1.250000)), 'budget: first reserve ok');
SELECT pg_temp.assert_true(NOT (SELECT reserved FROM session_budget_reserve('c9000000-0000-4000-8000-000000000001', 1.000000)), 'budget: concurrent over-reserve rejected');

INSERT INTO agent_delegations (
    id, workspace_id, parent_session_id, source_agent_id, source_device_id,
    target_agent_id, target_device_id, status, reserved_budget_usd,
    claim_token, lease_owner_id, lease_expires_at, attempt_count, max_attempts
) VALUES (
    'ca000000-0000-4000-8000-000000000001', 'c1000000-0000-4000-8000-000000000001',
    'c9000000-0000-4000-8000-000000000001', 'c5000000-0000-4000-8000-000000000002',
    'c2000000-0000-4000-8000-000000000001', 'c5000000-0000-4000-8000-000000000002',
    'c2000000-0000-4000-8000-000000000001', 'running', 1.250000,
    'cb000000-0000-4000-8000-000000000001', 'proc-1', clock_timestamp() + interval '60 seconds', 1, 1
);
SELECT pg_temp.assert_true(
    (SELECT renewed FROM delegation_lease_heartbeat('ca000000-0000-4000-8000-000000000001', 'cb000000-0000-4000-8000-000000000001', 'proc-1', 60)),
    'delegation: valid heartbeat renewed');
UPDATE agent_delegations SET lease_expires_at = clock_timestamp() - interval '1 second'
WHERE id = 'ca000000-0000-4000-8000-000000000001';

-- Memory extraction queue dead_letter
INSERT INTO memory_extraction_runs (id, session_id, input_hash, max_attempts)
VALUES ('cc000000-0000-4000-8000-000000000001', 'c9000000-0000-4000-8000-000000000001', repeat('d', 64), 1);
SELECT pg_temp.assert_true((SELECT count(*) FROM claim_memory_extraction_runs('mem-w1', 5, 60)) = 1, 'memory queue: claimed');
UPDATE memory_extraction_runs SET claimed_at = clock_timestamp() - interval '2 seconds',
    claim_expires_at = clock_timestamp() - interval '1 second'
WHERE id = 'cc000000-0000-4000-8000-000000000001';

-- Expired idempotency key + unified hub_startup_reconcile
INSERT INTO hub_idempotency_keys (workspace_id, idempotency_key, operation, request_hash, expires_at)
VALUES ('c1000000-0000-4000-8000-000000000001', 'k-expired', 'task_create', repeat('1', 64), clock_timestamp() - interval '1 second');

SELECT pg_temp.assert_true(
    (SELECT delegations_reconciled = 1 AND memory_runs_reconciled = 1 AND idempotency_pruned = 1
     FROM hub_startup_reconcile(100, 30)),
    'reconcile: delegation, memory queue, and idempotency key converged');
SELECT pg_temp.assert_true(
    (SELECT reserved_budget_usd = 0 FROM sessions WHERE id = 'c9000000-0000-4000-8000-000000000001'),
    'reconcile: timed-out delegation released reserved_budget_usd');
SELECT pg_temp.assert_true(
    (SELECT status = 'dead_letter' FROM memory_extraction_runs WHERE id = 'cc000000-0000-4000-8000-000000000001'),
    'reconcile: exhausted memory run moved to dead_letter');

-- Seed pending approvals in ws-a & ws-b for cross-workspace inbox RLS check
INSERT INTO messages (id, session_id, role) VALUES
    ('cd000000-0000-4000-8000-000000000001', 'c9000000-0000-4000-8000-000000000001', 'assistant'),
    ('cd000000-0000-4000-8000-000000000002', 'c9000000-0000-4000-8000-000000000002', 'assistant');
INSERT INTO message_blocks (id, message_id, seq_index, block_type) VALUES
    ('ce000000-0000-4000-8000-000000000001', 'cd000000-0000-4000-8000-000000000001', 0, 'tool_use'),
    ('ce000000-0000-4000-8000-000000000002', 'cd000000-0000-4000-8000-000000000002', 0, 'tool_use');
INSERT INTO tool_approvals (id, session_id, message_block_id, tool_name, arguments_snapshot, expires_at) VALUES
    ('cf000000-0000-4000-8000-000000000001', 'c9000000-0000-4000-8000-000000000001', 'ce000000-0000-4000-8000-000000000001', 'bash', '{}', now() + interval '10 min'),
    ('cf000000-0000-4000-8000-000000000002', 'c9000000-0000-4000-8000-000000000002', 'ce000000-0000-4000-8000-000000000002', 'bash', '{}', now() + interval '10 min');

-- 00024 negative SQL tests: composite scope FKs reject cross-workspace/session/
-- approval/block claim rows. A second block/approval in session A lets the
-- approval-block constraint be exercised in isolation.
INSERT INTO devices (id, device_fingerprint, name, device_type)
VALUES ('c2000000-0000-4000-8000-000000000009', 'rls-dev-claim', 'claim-node', 'server_node');
INSERT INTO message_blocks (id, message_id, seq_index, block_type) VALUES
    ('ce000000-0000-4000-8000-000000000003', 'cd000000-0000-4000-8000-000000000001', 1, 'tool_use');
INSERT INTO tool_approvals (id, session_id, message_block_id, tool_name, arguments_snapshot, expires_at) VALUES
    ('cf000000-0000-4000-8000-000000000003', 'c9000000-0000-4000-8000-000000000001', 'ce000000-0000-4000-8000-000000000003', 'bash', '{}', now() + interval '10 min');
DO $$
DECLARE
    blocked BOOLEAN;
BEGIN
    -- valid authorized claim passes the completion check and all scope FKs
    INSERT INTO approval_execution_claims (
        approval_id, workspace_id, session_id, device_id, message_block_id,
        tool_call_id, tool_name, arguments_fingerprint, status
    ) VALUES (
        'cf000000-0000-4000-8000-000000000001', 'c1000000-0000-4000-8000-000000000001',
        'c9000000-0000-4000-8000-000000000001', 'c2000000-0000-4000-8000-000000000009',
        'ce000000-0000-4000-8000-000000000001', 'call-a', 'bash', repeat('a',64), 'authorized'
    );
    UPDATE approval_execution_claims SET status='claimed' WHERE approval_id='cf000000-0000-4000-8000-000000000001';
    UPDATE approval_execution_claims SET status='completed', result='{}'::jsonb, completed_at=now()
        WHERE approval_id='cf000000-0000-4000-8000-000000000001';
    DELETE FROM approval_execution_claims WHERE approval_id='cf000000-0000-4000-8000-000000000001';

    -- session_scope: approval/session/block sessionA but workspace ws-b
    blocked := false;
    BEGIN
        INSERT INTO approval_execution_claims (
            approval_id, workspace_id, session_id, device_id, message_block_id,
            tool_call_id, tool_name, arguments_fingerprint, status
        ) VALUES (
            'cf000000-0000-4000-8000-000000000001', 'c1000000-0000-4000-8000-000000000002',
            'c9000000-0000-4000-8000-000000000001', 'c2000000-0000-4000-8000-000000000009',
            'ce000000-0000-4000-8000-000000000001', 'call-a', 'bash', repeat('b',64), 'authorized'
        );
    EXCEPTION WHEN foreign_key_violation THEN blocked := true; END;
    IF NOT blocked THEN RAISE EXCEPTION 'claim session/workspace scope FK was not enforced'; END IF;

    -- approval_block: approval 1 is bound to block 1, not block 3 (same session).
    blocked := false;
    BEGIN
        INSERT INTO approval_execution_claims (
            approval_id, workspace_id, session_id, device_id, message_block_id,
            tool_call_id, tool_name, arguments_fingerprint, status
        ) VALUES (
            'cf000000-0000-4000-8000-000000000001', 'c1000000-0000-4000-8000-000000000001',
            'c9000000-0000-4000-8000-000000000001', 'c2000000-0000-4000-8000-000000000009',
            'ce000000-0000-4000-8000-000000000003', 'call-c', 'bash', repeat('c',64), 'authorized'
        );
    EXCEPTION WHEN foreign_key_violation THEN blocked := true; END;
    IF NOT blocked THEN RAISE EXCEPTION 'claim approval/block scope FK was not enforced'; END IF;

    -- approval_session + block_scope: approval/session from ws-b cannot pair with session A.
    blocked := false;
    BEGIN
        INSERT INTO approval_execution_claims (
            approval_id, workspace_id, session_id, device_id, message_block_id,
            tool_call_id, tool_name, arguments_fingerprint, status
        ) VALUES (
            'cf000000-0000-4000-8000-000000000002', 'c1000000-0000-4000-8000-000000000001',
            'c9000000-0000-4000-8000-000000000001', 'c2000000-0000-4000-8000-000000000009',
            'ce000000-0000-4000-8000-000000000003', 'call-c', 'bash', repeat('d',64), 'authorized'
        );
    EXCEPTION WHEN foreign_key_violation THEN blocked := true; END;
    IF NOT blocked THEN RAISE EXCEPTION 'claim approval/session/block scope FKs were not enforced'; END IF;

    -- completion consistency rejects authorized with a result or completed without one.
    blocked := false;
    BEGIN
        INSERT INTO approval_execution_claims (
            approval_id, workspace_id, session_id, device_id, message_block_id,
            tool_call_id, tool_name, arguments_fingerprint, status, result
        ) VALUES (
            'cf000000-0000-4000-8000-000000000003', 'c1000000-0000-4000-8000-000000000001',
            'c9000000-0000-4000-8000-000000000001', 'c2000000-0000-4000-8000-000000000009',
            'ce000000-0000-4000-8000-000000000003', 'call-c', 'bash', repeat('e',64), 'authorized', '{}'::jsonb
        );
    EXCEPTION WHEN check_violation THEN blocked := true; END;
    IF NOT blocked THEN RAISE EXCEPTION 'authorized claim with result was accepted'; END IF;
END $$;

-- 6. Real Fail-Closed RLS tests under a NOBYPASSRLS role
CREATE ROLE rls_test_app NOLOGIN NOBYPASSRLS;
GRANT USAGE ON SCHEMA public TO rls_test_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO rls_test_app;
GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA public TO rls_test_app;

SET LOCAL ROLE rls_test_app;

-- 6a. No GUCs -> fail-closed (0 rows visible)
DO $$
BEGIN
    IF (SELECT count(*) FROM workspaces) <> 0 THEN RAISE EXCEPTION 'rls: no GUC sees workspaces'; END IF;
    IF (SELECT count(*) FROM tasks) <> 0 THEN RAISE EXCEPTION 'rls: no GUC sees tasks'; END IF;
    IF (SELECT count(*) FROM secrets) <> 0 THEN RAISE EXCEPTION 'rls: no GUC sees secrets'; END IF;
END $$;

-- 6b. Bob (member of ws-a only) sees ws-a only, cannot read secrets, cannot mutate global agent
SELECT set_config('app.current_user_id', 'c0000000-0000-4000-8000-000000000002', true),
       set_config('app.current_workspace_id', 'c1000000-0000-4000-8000-000000000001', true);
DO $$
DECLARE blocked BOOLEAN;
BEGIN
    IF (SELECT count(*) FROM tasks) <> 2 THEN RAISE EXCEPTION 'rls: Bob expected 2 ws-a tasks'; END IF;
    IF (SELECT count(*) FROM secrets) <> 0 THEN RAISE EXCEPTION 'rls: non-admin member sees secrets'; END IF;
    IF (SELECT count(*) FROM agents) <> 2 THEN RAISE EXCEPTION 'rls: Bob expected global-agent + agent-a'; END IF;

    blocked := false;
    BEGIN
        INSERT INTO agents (workspace_id, name, model_id)
        VALUES (NULL, 'evil-global', 'c4100000-0000-4000-8000-000000000001');
    EXCEPTION WHEN insufficient_privilege THEN blocked := true; END;
    IF NOT blocked THEN RAISE EXCEPTION 'rls: member created global agent'; END IF;

    -- Member cannot write into ws-b
    blocked := false;
    BEGIN
        INSERT INTO tasks (board_id, column_id, workspace_id, title, position)
        VALUES ('c6000000-0000-4000-8000-000000000002', 'c6100000-0000-4000-8000-000000000002',
                'c1000000-0000-4000-8000-000000000002', 'hack', 9);
    EXCEPTION WHEN insufficient_privilege THEN blocked := true; END;
    IF NOT blocked THEN RAISE EXCEPTION 'rls: Bob inserted task into ws-b'; END IF;
END $$;

-- Bob CAN create a tag in ws-a (triggers workspaces.tag_vocab_version bump cleanly under RLS)
INSERT INTO task_tags (workspace_id, name) VALUES ('c1000000-0000-4000-8000-000000000001', 'bob-tag');

-- 6c. Carol (viewer of ws-a) can read, cannot write
SELECT set_config('app.current_user_id', 'c0000000-0000-4000-8000-000000000003', true),
       set_config('app.current_workspace_id', 'c1000000-0000-4000-8000-000000000001', true);
DO $$
DECLARE blocked BOOLEAN := false;
BEGIN
    IF (SELECT count(*) FROM tasks) <> 2 THEN RAISE EXCEPTION 'rls: viewer expected 2 ws-a tasks'; END IF;
    BEGIN
        INSERT INTO tasks (board_id, column_id, workspace_id, title, position)
        VALUES ('c6000000-0000-4000-8000-000000000001', 'c6100000-0000-4000-8000-000000000001',
                'c1000000-0000-4000-8000-000000000001', 'viewer-write', 9);
    EXCEPTION WHEN insufficient_privilege THEN blocked := true; END;
    IF NOT blocked THEN RAISE EXCEPTION 'rls: viewer wrote task'; END IF;
END $$;

-- 6d. Alice (owner of ws-a & ws-b): cross-workspace inbox read (empty workspace_id) sees both approvals, write blocked
SELECT set_config('app.current_user_id', 'c0000000-0000-4000-8000-000000000001', true),
       set_config('app.current_workspace_id', '', true);
DO $$
DECLARE blocked BOOLEAN := false;
BEGIN
    IF (SELECT count(*) FROM tool_approvals) <> 3 THEN RAISE EXCEPTION 'rls: Alice inbox expected 3 approvals'; END IF;
    BEGIN
        INSERT INTO task_tags (workspace_id, name) VALUES ('c1000000-0000-4000-8000-000000000001', 'no-ws-guc');
    EXCEPTION WHEN insufficient_privilege THEN blocked := true; END;
    IF NOT blocked THEN RAISE EXCEPTION 'rls: write succeeded without explicit workspace_id GUC'; END IF;
END $$;

-- Alice scoped to ws-a sees only ws-a secret (NOT global secret, NOT ws-b secret)
SELECT set_config('app.current_workspace_id', 'c1000000-0000-4000-8000-000000000001', true);
DO $$
BEGIN
    IF NOT (SELECT count(*) = 1 AND min(name) = 'ws-a-key' FROM secrets) THEN
        RAISE EXCEPTION 'rls: workspace owner did not see exclusively own workspace secrets';
    END IF;
END $$;

-- 6e. Device RLS: execute device writes ws-a; read_only device reads ws-a only
SELECT set_config('app.current_user_id', '', true),
       set_config('app.current_device_id', 'c2000000-0000-4000-8000-000000000002', true),
       set_config('app.current_workspace_id', 'c1000000-0000-4000-8000-000000000001', true);
DO $$
DECLARE blocked BOOLEAN := false;
BEGIN
    IF (SELECT count(*) FROM tasks) <> 2 THEN RAISE EXCEPTION 'rls: read_only device expected 2 tasks'; END IF;
    BEGIN
        INSERT INTO task_tags (workspace_id, name) VALUES ('c1000000-0000-4000-8000-000000000001', 'ro-dev');
    EXCEPTION WHEN insufficient_privilege THEN blocked := true; END;
    IF NOT blocked THEN RAISE EXCEPTION 'rls: read_only device wrote tag'; END IF;
END $$;

SELECT set_config('app.current_device_id', 'c2000000-0000-4000-8000-000000000001', true);
INSERT INTO task_tags (workspace_id, name) VALUES ('c1000000-0000-4000-8000-000000000001', 'exec-dev');

RESET ROLE;

-- 7. DELETE FROM workspaces cascades cleanly even with tasks, sessions, delegations & agents
DELETE FROM workspaces WHERE id = 'c1000000-0000-4000-8000-000000000001';
SELECT pg_temp.assert_true(
    NOT EXISTS (SELECT 1 FROM tasks WHERE workspace_id = 'c1000000-0000-4000-8000-000000000001')
    AND NOT EXISTS (SELECT 1 FROM sessions WHERE workspace_id = 'c1000000-0000-4000-8000-000000000001')
    AND NOT EXISTS (SELECT 1 FROM agent_delegations WHERE workspace_id = 'c1000000-0000-4000-8000-000000000001')
    AND NOT EXISTS (SELECT 1 FROM storage_objects WHERE workspace_id = 'c1000000-0000-4000-8000-000000000001'),
    'cascade: DELETE FROM workspaces succeeds across agents/columns/tasks/sessions/delegations');

ROLLBACK;
\echo 'ALL AUTH / RLS / HARDENING CHECKS PASSED'
