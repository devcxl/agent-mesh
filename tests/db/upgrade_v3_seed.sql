-- Disposable integration database only. Insert using the 00003 contract.
BEGIN;
INSERT INTO workspaces (name) VALUES ('upgrade-v3-fixture') RETURNING id AS workspace \gset
INSERT INTO task_boards (workspace_id) VALUES (:'workspace') RETURNING id AS board \gset
INSERT INTO task_columns (board_id, name, category, position)
VALUES (:'board', 'Done', 'done', 1) RETURNING id AS col \gset
INSERT INTO tasks (board_id, column_id, title, position)
VALUES (:'board', :'col', 'Historical task', 1) RETURNING id AS task \gset
INSERT INTO task_tags (workspace_id, name) VALUES (:'workspace', 'v3') RETURNING id AS tag \gset
INSERT INTO tag_classification_policies (workspace_id, classifier_kind, strategy)
VALUES (:'workspace', 'llm_structured', 'json_multi_label') RETURNING id AS policy \gset
INSERT INTO tag_classification_runs (policy_id, task_id, status, input_hash, finished_at)
VALUES (:'policy', :'task', 'succeeded', repeat('a', 64), now()) RETURNING id AS run \gset
INSERT INTO task_tag_links (task_id, tag_id, source, classifier_run_id)
VALUES (:'task', :'tag', 'classifier', :'run');
-- A pre-lease worker disappeared and a duplicate event arrived. Both IDs
-- must survive the upgrade, but neither may retain an ownerless running lease.
INSERT INTO tag_classification_runs (policy_id, task_id, status, input_hash)
VALUES (:'policy', :'task', 'running', repeat('b', 64)),
       (:'policy', :'task', 'queued', repeat('b', 64));

INSERT INTO model_providers (name, provider_type, base_url)
VALUES ('upgrade-v3-fixture', 'ollama', 'http://localhost') RETURNING id AS provider \gset
INSERT INTO models (provider_id, model_code, display_name, context_window, max_output_tokens)
VALUES (:'provider', 'fixture', 'Fixture', 32, 4) RETURNING id AS model \gset
INSERT INTO agents (workspace_id, name, model_id)
VALUES (:'workspace', 'Fixture', :'model') RETURNING id AS agent \gset
INSERT INTO sessions (workspace_id, agent_id, task_id, status, spent_usd)
VALUES (:'workspace', :'agent', :'task', 'completed', 0.0123) RETURNING id AS session \gset
INSERT INTO messages (session_id, role, cost_usd)
VALUES (:'session', 'assistant', 0.012300) RETURNING id AS msg \gset
UPDATE sessions SET compacted_up_to_message_id = :'msg' WHERE id = :'session';
INSERT INTO message_blocks (message_id, seq_index, block_type)
VALUES (:'msg', 0, 'tool_use') RETURNING id AS block \gset
INSERT INTO tool_approvals (session_id, message_block_id, tool_name, arguments_snapshot,
                            status, expires_at, decided_at)
VALUES (:'session', :'block', 'fixture', '{}', 'expired', now(), now());
COMMIT;
