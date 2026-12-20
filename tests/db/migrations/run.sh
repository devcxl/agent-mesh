#!/usr/bin/env bash
# Migration upgrade tests for sql/migrations/00003..00010.
#
# Safety contract:
#   * every scenario creates its own new disposable database whose name ends in
#     _test; CREATE DATABASE without IF EXISTS fails loudly instead of taking
#     over an existing database;
#   * cleanup only drops databases created by this run, never uses FORCE and
#     never terminates other sessions;
#   * the password is passed through PGPASSWORD (libpq), not through the goose
#     DSN argv;
#   * the v3 seed/verify fixtures and every tests/db/check_*.sql are required.
set -euo pipefail

SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
ROOT_DIR=$(cd "$SCRIPT_DIR/../../.." && pwd)
MIGRATIONS_DIR=${MIGRATIONS_DIR:-"$ROOT_DIR/sql/migrations"}
SEED_FILE="$ROOT_DIR/tests/db/upgrade_v3_seed.sql"
VERIFY_FILE="$ROOT_DIR/tests/db/upgrade_v3_verify.sql"

PGHOST=${PGHOST:-127.0.0.1}
PGPORT=${PGPORT:-5432}
PGUSER=${PGUSER:-agent_mesh}
PGPASSWORD=${PGPASSWORD:-agent_mesh}
GOOSE_BIN=${GOOSE_BIN:-goose}

export PGHOST PGPORT PGUSER PGPASSWORD

if ! command -v "$GOOSE_BIN" >/dev/null 2>&1; then
    echo "goose binary '$GOOSE_BIN' not found in PATH" >&2
    exit 1
fi
for required_file in "$SEED_FILE" "$VERIFY_FILE" "$SCRIPT_DIR/00008_0010_assert.sql"; do
    if [[ ! -f "$required_file" ]]; then
        echo "required migration fixture '$required_file' is missing" >&2
        exit 1
    fi
done

shopt -s nullglob
check_files=( "$ROOT_DIR"/tests/db/check_*.sql )
if (( ${#check_files[@]} == 0 )); then
    echo "required tests/db/check_*.sql files are missing" >&2
    exit 1
fi

created_dbs=()
CURRENT_DB=
created_app_role=false

cleanup() {
    local db
    for db in "${created_dbs[@]}"; do
        if psql -X -v ON_ERROR_STOP=1 -h "$PGHOST" -p "$PGPORT" -U "$PGUSER" \
            -d postgres -c "DROP DATABASE \"$db\";" >/dev/null 2>&1; then
            echo "cleanup: dropped disposable database $db"
        else
            echo "cleanup: WARNING could not drop $db; remove it manually (no FORCE/kill used)" >&2
        fi
    done
    if [[ "$created_app_role" == true ]]; then
        if psql -X -v ON_ERROR_STOP=1 -h "$PGHOST" -p "$PGPORT" -U "$PGUSER" \
            -d postgres -c "DROP ROLE \"agent_mesh_app\";" >/dev/null 2>&1; then
            echo "cleanup: dropped role agent_mesh_app created by this run"
        else
            echo "cleanup: WARNING could not drop role agent_mesh_app; remove it manually" >&2
        fi
    fi
}
trap cleanup EXIT

psql_admin() {
    psql -X -v ON_ERROR_STOP=1 -h "$PGHOST" -p "$PGPORT" -U "$PGUSER" -d postgres "$@"
}

ensure_app_role() {
    local exists
    exists=$(psql_admin -Atqc "SELECT 1 FROM pg_roles WHERE rolname = 'agent_mesh_app'")
    if [[ -z "$exists" ]]; then
        psql_admin -c "CREATE ROLE agent_mesh_app LOGIN PASSWORD 'agent_mesh_app' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE;" >/dev/null
        created_app_role=true
        echo "created cluster role agent_mesh_app for migration grant assertions"
    fi
}

psql_db() {
    psql -X -v ON_ERROR_STOP=1 -h "$PGHOST" -p "$PGPORT" -U "$PGUSER" -d "$CURRENT_DB" "$@"
}

dsn_for_db() {
    printf 'host=%s port=%s user=%s dbname=%s sslmode=disable' \
        "$PGHOST" "$PGPORT" "$PGUSER" "$CURRENT_DB"
}

goose_cmd() {
    "$GOOSE_BIN" -dir "$MIGRATIONS_DIR" postgres "$(dsn_for_db)" "$@"
}

goose_up_to() {
    goose_cmd up-to "$1"
}

goose_up() {
    goose_cmd up
}

goose_down_to() {
    goose_cmd down-to "$1"
}

create_db() {
    local scenario=$1
    local db="agent_mesh_upg_${scenario}_$$_${RANDOM}_test"
    if [[ ! "$db" =~ ^[A-Za-z0-9_]+_test$ ]] || (( ${#db} > 63 )); then
        echo "generated invalid disposable database name '$db'" >&2
        exit 1
    fi
    # No IF EXISTS: a collision aborts instead of adopting someone else's DB.
    psql_admin -c "CREATE DATABASE \"$db\";" >/dev/null
    created_dbs+=("$db")
    CURRENT_DB=$db
    echo "using new disposable database $db"
}

insert_label_fixtures() {
    psql_db <<'SQL'
INSERT INTO workspaces (id, name)
VALUES ('00000000-0000-4000-8000-000000000001', 'upgrade-labels-fixture');
INSERT INTO task_boards (id, workspace_id)
VALUES ('00000000-0000-4000-8000-000000000002', '00000000-0000-4000-8000-000000000001');
INSERT INTO task_columns (id, board_id, name, category, position)
VALUES ('00000000-0000-4000-8000-000000000003', '00000000-0000-4000-8000-000000000002', 'Legacy', 'backlog', 1);
INSERT INTO tasks (id, board_id, column_id, title, position, labels)
VALUES
    ('00000000-0000-4000-8000-000000000004', '00000000-0000-4000-8000-000000000002',
     '00000000-0000-4000-8000-000000000003', 'Legacy task with duplicates', 1,
     ARRAY['backend', 'frontend', 'P0', 'backend']),
    ('00000000-0000-4000-8000-000000000005', '00000000-0000-4000-8000-000000000002',
     '00000000-0000-4000-8000-000000000003', 'Legacy task with long boundary label', 2,
     ARRAY['backend', '前端 UI', repeat('x', 64)]);
-- Same tag name in a second workspace must become a separate task_tags row.
INSERT INTO workspaces (id, name)
VALUES ('00000000-0000-4000-8000-000000000006', 'upgrade-labels-fixture-2');
INSERT INTO task_boards (id, workspace_id)
VALUES ('00000000-0000-4000-8000-000000000007', '00000000-0000-4000-8000-000000000006');
INSERT INTO task_columns (id, board_id, name, category, position)
VALUES ('00000000-0000-4000-8000-000000000008', '00000000-0000-4000-8000-000000000007', 'Legacy', 'backlog', 1);
INSERT INTO tasks (id, board_id, column_id, title, position, labels)
VALUES ('00000000-0000-4000-8000-000000000009', '00000000-0000-4000-8000-000000000007',
        '00000000-0000-4000-8000-000000000008', 'Scoped tag fixture', 1,
        ARRAY['backend']);
SQL
}

# ---------------------------------------------------------------------------
# Scenario 1: lossless 00003 backfill, mandatory v3 cross-version seed, and
#             00005 rejecting dirty cross-board data before full upgrade.
# ---------------------------------------------------------------------------
echo "== scenario 1: label backfill + v3 seed + 00005 dirty-data rollback =="
create_db s1
goose_up_to 2
insert_label_fixtures

goose_up_to 3
psql_db -f "$SCRIPT_DIR/00003_backfill_assert.sql"

echo "== scenario 1: seeding 00003 contract and upgrading to 00004 =="
psql_db -f "$SEED_FILE"
goose_up_to 4

psql_db <<'SQL'
-- Deliberately dirty row: task on board 1 but column from board 2.
INSERT INTO tasks (id, board_id, column_id, title, position)
VALUES ('00000000-0000-4000-8000-00000000000a', '00000000-0000-4000-8000-000000000002',
        '00000000-0000-4000-8000-000000000008', 'Cross-board column fixture', 3);
SQL

DIRTY_UPGRADE_LOG=$(mktemp)
if goose_up_to 5 >"$DIRTY_UPGRADE_LOG" 2>&1; then
    echo "expected up-to 5 to reject the cross-board task column, but it succeeded" >&2
    cat "$DIRTY_UPGRADE_LOG" >&2
    rm -f "$DIRTY_UPGRADE_LOG"
    exit 1
fi
if ! grep -q 'fk_tasks_board_column' "$DIRTY_UPGRADE_LOG"; then
    echo "up-to 5 failed without naming fk_tasks_board_column" >&2
    cat "$DIRTY_UPGRADE_LOG" >&2
    rm -f "$DIRTY_UPGRADE_LOG"
    exit 1
fi
rm -f "$DIRTY_UPGRADE_LOG"
echo "00005 rejected the cross-board task column as expected"
psql_db -f "$SCRIPT_DIR/00005_scope_failure_assert.sql"

psql_db -c "UPDATE tasks SET column_id = '00000000-0000-4000-8000-000000000003'
            WHERE id = '00000000-0000-4000-8000-00000000000a';"
goose_up
psql_db -f "$VERIFY_FILE"

psql_db <<'SQL'
INSERT INTO devices (id, device_fingerprint, name, device_type)
VALUES ('00000000-0000-4000-8000-000000000012', 'provider-endpoint-fixture', 'Provider endpoint fixture', 'server_node');
INSERT INTO device_endpoints (id, device_id, service_type, port)
VALUES ('00000000-0000-4000-8000-000000000011', '00000000-0000-4000-8000-000000000012', 'local_llm', 11434);
INSERT INTO model_providers (id, name, provider_type, device_endpoint_id)
VALUES ('00000000-0000-4000-8000-000000000010', 'provider-endpoint-fixture', 'ollama',
        '00000000-0000-4000-8000-000000000011');
SQL
psql_db -f "$SCRIPT_DIR/00004_provider_endpoint_assert.sql"

# ---------------------------------------------------------------------------
# Scenario 2: a label longer than VARCHAR(64) must fail the migration loudly,
#             remain intact, and leave the database at version 2.
# ---------------------------------------------------------------------------
echo "== scenario 2: overlong label fails explicitly and rolls back =="
create_db s2
goose_up_to 2

psql_db <<'SQL'
INSERT INTO workspaces (id, name)
VALUES ('00000000-0000-4000-8000-000000000001', 'upgrade-labels-fixture');
INSERT INTO task_boards (id, workspace_id)
VALUES ('00000000-0000-4000-8000-000000000002', '00000000-0000-4000-8000-000000000001');
INSERT INTO task_columns (id, board_id, name, category, position)
VALUES ('00000000-0000-4000-8000-000000000003', '00000000-0000-4000-8000-000000000002', 'Legacy', 'backlog', 1);
INSERT INTO tasks (id, board_id, column_id, title, position, labels)
VALUES ('00000000-0000-4000-8000-000000000004', '00000000-0000-4000-8000-000000000002',
        '00000000-0000-4000-8000-000000000003', 'Legacy task with overlong label', 1,
        ARRAY[repeat('y', 65)]);
SQL

LONG_LABEL_LOG=$(mktemp)
if goose_up_to 3 >"$LONG_LABEL_LOG" 2>&1; then
    echo "expected goose up-to 3 to fail on a 65-character label, but it succeeded" >&2
    cat "$LONG_LABEL_LOG" >&2
    rm -f "$LONG_LABEL_LOG"
    exit 1
fi
if ! grep -q 'exceed task_tags.name VARCHAR(64) limit' "$LONG_LABEL_LOG"; then
    echo "goose failed without the expected explicit overlong-label error" >&2
    cat "$LONG_LABEL_LOG" >&2
    rm -f "$LONG_LABEL_LOG"
    exit 1
fi
rm -f "$LONG_LABEL_LOG"
psql_db -f "$SCRIPT_DIR/00003_long_label_assert.sql"

# ---------------------------------------------------------------------------
# Scenario 3: 00003 down restores tasks.labels from task_tag_links and drops
#             the tag tables; ordering of the restored array is best-effort.
# ---------------------------------------------------------------------------
echo "== scenario 3: 00003 down/up compatibility =="
create_db s3
goose_up_to 2
insert_label_fixtures
goose_up_to 3
goose_down_to 2
psql_db -f "$SCRIPT_DIR/00003_rollback_assert.sql"

# ---------------------------------------------------------------------------
# Scenario 4: upgrading a v7 database through the 00008-00010 window keeps
#            all additive auth/RLS/queue objects and reaches the current floor.
# ---------------------------------------------------------------------------
echo "== scenario 4: 00008-00010 upgrade from v7 =="
create_db s4
goose_up_to 7
goose_up
psql_db -f "$SCRIPT_DIR/00008_0010_assert.sql"

# ---------------------------------------------------------------------------
# Scenario 5: 00019 backfills task_events and tool_approvals into
#             audit_events with redacted/bounded payloads, and a replay of the
#             migration is idempotent (ON CONFLICT DO NOTHING).
# ---------------------------------------------------------------------------
echo "== scenario 5: 00019 audit backfill + redaction + dedupe =="
create_db s5
goose_up_to 18

psql_db <<'SQL'
INSERT INTO users (id, email, display_name, system_role, status)
VALUES ('00000000-0000-4000-8000-000000000a01', 'audit-backfill@example.invalid', 'Audit Backfill', 'owner', 'active');
INSERT INTO workspaces (id, name, owner_user_id)
VALUES ('00000000-0000-4000-8000-000000000a02', 'audit-backfill-ws', '00000000-0000-4000-8000-000000000a01');
INSERT INTO task_boards (id, workspace_id, name)
VALUES ('00000000-0000-4000-8000-000000000a03', '00000000-0000-4000-8000-000000000a02', 'Audit Backfill Board');
INSERT INTO task_columns (id, board_id, workspace_id, name, category, position)
VALUES ('00000000-0000-4000-8000-000000000a04', '00000000-0000-4000-8000-000000000a03',
        '00000000-0000-4000-8000-000000000a02', 'Backlog', 'backlog', 1);
INSERT INTO tasks (id, workspace_id, board_id, column_id, title, position)
VALUES ('00000000-0000-4000-8000-000000000a05', '00000000-0000-4000-8000-000000000a02',
        '00000000-0000-4000-8000-000000000a03', '00000000-0000-4000-8000-000000000a04',
        'Audit backfill task', 1);
INSERT INTO task_events (id, workspace_id, task_id, actor_type, actor_user_id, event_type, payload, created_at)
VALUES ('00000000-0000-4000-8000-000000000a06', '00000000-0000-4000-8000-000000000a02',
        '00000000-0000-4000-8000-000000000a05', 'user', '00000000-0000-4000-8000-000000000a01',
        'created', '{"title":"Audit backfill task","api_key":"sk-backfillsecret00000000000001","position":"1"}',
        now() - interval '2 minutes');

INSERT INTO model_providers (id, name, provider_type, base_url)
VALUES ('00000000-0000-4000-8000-000000000b01', 'audit-backfill-provider', 'openai_compatible', 'https://example.invalid');
INSERT INTO models (id, provider_id, model_code, display_name, context_window, max_output_tokens)
VALUES ('00000000-0000-4000-8000-000000000b02', '00000000-0000-4000-8000-000000000b01',
        'audit-backfill-model', 'Audit Backfill Model', 4096, 1024);
INSERT INTO agents (id, workspace_id, name, model_id)
VALUES ('00000000-0000-4000-8000-000000000b03', '00000000-0000-4000-8000-000000000a02',
        'audit-backfill-agent', '00000000-0000-4000-8000-000000000b02');
INSERT INTO sessions (id, workspace_id, agent_id, status, created_at, updated_at)
VALUES ('00000000-0000-4000-8000-000000000b04', '00000000-0000-4000-8000-000000000a02',
        '00000000-0000-4000-8000-000000000b03', 'completed', now() - interval '3 minutes', now() - interval '3 minutes');
INSERT INTO messages (id, session_id, role, status, created_at)
VALUES ('00000000-0000-4000-8000-000000000b05', '00000000-0000-4000-8000-000000000b04', 'assistant', 'completed', now() - interval '3 minutes');
INSERT INTO message_blocks (id, message_id, seq_index, block_type, payload)
VALUES ('00000000-0000-4000-8000-000000000b06', '00000000-0000-4000-8000-000000000b05', 0, 'tool_use', '{}'::jsonb);
INSERT INTO tool_approvals (
    id, workspace_id, session_id, message_block_id, requested_by_user_id,
    tool_name, arguments_snapshot, risk_reason, status, modified_arguments,
    decision_note, decided_by_user_id, decided_at, expires_at, created_at
) VALUES (
    '00000000-0000-4000-8000-000000000b07', '00000000-0000-4000-8000-000000000a02',
    '00000000-0000-4000-8000-000000000b04', '00000000-0000-4000-8000-000000000b06',
    '00000000-0000-4000-8000-000000000a01', 'shell',
    '{"command":"echo sk-approvalargsecret00000000001"}', 'runs commands', 'approved',
    '{"command":"echo safe"}', 'secret decision note', '00000000-0000-4000-8000-000000000a01',
    now() - interval '1 minute', now() + interval '10 minutes', now() - interval '2 minutes'
);
SQL

goose_up

AUDIT_BACKFILL_ASSERT=$(mktemp)
cat >"$AUDIT_BACKFILL_ASSERT" <<'SQL'
DO $$
DECLARE
    task_count INT;
    approval_count INT;
    redacted_key TEXT;
    approval_summary TEXT;
BEGIN
    SELECT count(*) INTO task_count FROM audit_events
    WHERE source = 'task' AND source_id = '00000000-0000-4000-8000-000000000a06';
    IF task_count <> 1 THEN
        RAISE EXCEPTION '00019 backfill: task audit rows = %, want 1', task_count;
    END IF;
    SELECT payload->>'api_key' INTO redacted_key FROM audit_events
    WHERE source = 'task' AND source_id = '00000000-0000-4000-8000-000000000a06';
    IF redacted_key IS DISTINCT FROM '[redacted]' THEN
        RAISE EXCEPTION '00019 backfill: api_key was not redacted (got %)', redacted_key;
    END IF;
    IF EXISTS (
        SELECT 1 FROM audit_events
        WHERE source = 'task' AND source_id = '00000000-0000-4000-8000-000000000a06'
          AND payload::text LIKE '%sk-backfillsecret%'
    ) THEN
        RAISE EXCEPTION '00019 backfill: task payload leaked a secret';
    END IF;

    SELECT count(*), min(summary) INTO approval_count, approval_summary FROM audit_events
    WHERE source = 'approval' AND source_id = '00000000-0000-4000-8000-000000000b07';
    IF approval_count <> 1 THEN
        RAISE EXCEPTION '00019 backfill: approval audit rows = %, want 1', approval_count;
    END IF;
    IF approval_summary NOT LIKE 'shell%runs commands%' THEN
        RAISE EXCEPTION '00019 backfill: approval summary = %', approval_summary;
    END IF;
    IF EXISTS (
        SELECT 1 FROM audit_events
        WHERE source = 'approval'
          AND (payload IS NOT NULL
               OR summary LIKE '%sk-approvalargsecret%'
               OR summary LIKE '%secret decision note%')
    ) THEN
        RAISE EXCEPTION '00019 backfill: approval arguments/notes leaked';
    END IF;
END $$;
SQL
psql_db -f "$AUDIT_BACKFILL_ASSERT"
rm -f "$AUDIT_BACKFILL_ASSERT"

# Re-running the migration path must not duplicate backfilled rows.
goose_up
row_count=$(psql_db -X -Atqc "SELECT count(*) FROM audit_events WHERE source IN ('task','approval');")
if [[ "$row_count" != "2" ]]; then
    echo "00019 backfill replay produced $row_count rows, want 2" >&2
    exit 1
fi

# ---------------------------------------------------------------------------
# Scenario 6: 00022/00023 conditional grants when agent_mesh_app exists before
#             migrations, 00024 per-privilege assertions, and the 00024 down
#             guard (authorized rows refuse downgrade; claimed/completed only
#             downgrade and re-upgrade cleanly).
# ---------------------------------------------------------------------------
echo "== scenario 6: 00023/00024 app-role grants + 00024 down guard =="
ensure_app_role
create_db s6
goose_up

psql_db <<'SQL'
DO $$
DECLARE
    priv TEXT;
BEGIN
    FOREACH priv IN ARRAY ARRAY['SELECT', 'INSERT', 'UPDATE', 'DELETE'] LOOP
        IF NOT has_table_privilege('agent_mesh_app', 'approval_waiters', priv) THEN
            RAISE EXCEPTION '00022: agent_mesh_app lacks % privilege on approval_waiters', priv;
        END IF;
        IF NOT has_table_privilege('agent_mesh_app', 'approval_execution_claims', priv) THEN
            RAISE EXCEPTION '00023: agent_mesh_app lacks % privilege on approval_execution_claims', priv;
        END IF;
    END LOOP;
END $$;

INSERT INTO users (id, email, display_name, system_role)
VALUES ('00000000-0000-4000-8000-00000000c001', 'claim-down@example.invalid', 'Claim Down', 'owner');
INSERT INTO workspaces (id, name, owner_user_id)
VALUES ('00000000-0000-4000-8000-00000000c002', 'claim-down-ws', '00000000-0000-4000-8000-00000000c001');
INSERT INTO model_providers (id, name, provider_type, base_url)
VALUES ('00000000-0000-4000-8000-00000000c003', 'claim-down-provider', 'openai_compatible', 'https://example.invalid');
INSERT INTO models (id, provider_id, model_code, display_name, context_window, max_output_tokens)
VALUES ('00000000-0000-4000-8000-00000000c004', '00000000-0000-4000-8000-00000000c003', 'claim-down-model', 'Claim Down Model', 4096, 1024);
INSERT INTO agents (id, workspace_id, name, model_id)
VALUES ('00000000-0000-4000-8000-00000000c005', '00000000-0000-4000-8000-00000000c002', 'claim-down-agent', '00000000-0000-4000-8000-00000000c004');
INSERT INTO devices (id, device_fingerprint, name, device_type)
VALUES ('00000000-0000-4000-8000-00000000c006', 'claim-down-device', 'claim-down-device', 'server_node');
INSERT INTO device_workspaces (device_id, workspace_id, access_mode)
VALUES ('00000000-0000-4000-8000-00000000c006', '00000000-0000-4000-8000-00000000c002', 'execute');
INSERT INTO sessions (id, workspace_id, agent_id, device_id, status)
VALUES ('00000000-0000-4000-8000-00000000c007', '00000000-0000-4000-8000-00000000c002',
        '00000000-0000-4000-8000-00000000c005', '00000000-0000-4000-8000-00000000c006', 'waiting_approval');
INSERT INTO messages (id, session_id, workspace_id, role)
VALUES ('00000000-0000-4000-8000-00000000c008', '00000000-0000-4000-8000-00000000c007',
        '00000000-0000-4000-8000-00000000c002', 'assistant');
INSERT INTO message_blocks (id, message_id, session_id, workspace_id, seq_index, block_type, tool_call_id, payload)
VALUES ('00000000-0000-4000-8000-00000000c009', '00000000-0000-4000-8000-00000000c008',
        '00000000-0000-4000-8000-00000000c007', '00000000-0000-4000-8000-00000000c002',
        0, 'tool_use', 'claim-down-call', '{"tool_name":"bash","arguments":{"command":"echo hi"}}'::jsonb);
INSERT INTO tool_approvals (id, workspace_id, session_id, message_block_id, tool_name, arguments_snapshot, expires_at)
VALUES ('00000000-0000-4000-8000-00000000c00a', '00000000-0000-4000-8000-00000000c002',
        '00000000-0000-4000-8000-00000000c007', '00000000-0000-4000-8000-00000000c009',
        'bash', '{"command":"echo hi"}'::jsonb, now() + interval '10 minutes');
INSERT INTO approval_execution_claims (
    approval_id, workspace_id, session_id, device_id, message_block_id,
    tool_call_id, tool_name, arguments_fingerprint, status
) VALUES (
    '00000000-0000-4000-8000-00000000c00a', '00000000-0000-4000-8000-00000000c002',
    '00000000-0000-4000-8000-00000000c007', '00000000-0000-4000-8000-00000000c006',
    '00000000-0000-4000-8000-00000000c009', 'claim-down-call', 'bash', repeat('a', 64), 'authorized'
);
SQL

DOWN_GUARD_LOG=$(mktemp)
if goose_down_to 23 >"$DOWN_GUARD_LOG" 2>&1; then
    echo "expected 00024 down to refuse authorized claims, but it succeeded" >&2
    cat "$DOWN_GUARD_LOG" >&2
    rm -f "$DOWN_GUARD_LOG"
    exit 1
fi
if ! grep -q '00024 down refused' "$DOWN_GUARD_LOG"; then
    echo "00024 down failed without the explicit authorized-rows guard message" >&2
    cat "$DOWN_GUARD_LOG" >&2
    rm -f "$DOWN_GUARD_LOG"
    exit 1
fi
rm -f "$DOWN_GUARD_LOG"
version_after_refusal=$(psql_db -Atqc "SELECT max(version_id) FROM goose_db_version;")
if [[ "$version_after_refusal" != "24" ]]; then
    echo "00024 down refusal left schema version $version_after_refusal, want 24" >&2
    exit 1
fi
claim_status_after_refusal=$(psql_db -Atqc "SELECT status FROM approval_execution_claims WHERE approval_id='00000000-0000-4000-8000-00000000c00a';")
if [[ "$claim_status_after_refusal" != "authorized" ]]; then
    echo "00024 down refusal mutated claim status to $claim_status_after_refusal" >&2
    exit 1
fi
echo "00024 down refused the authorized claim without mutating state"

# Claimed and completed rows are representable in v23; add a completed row and
# downgrade/re-upgrade successfully.
psql_db <<'SQL'
UPDATE approval_execution_claims
SET status = 'claimed'
WHERE approval_id = '00000000-0000-4000-8000-00000000c00a';

INSERT INTO message_blocks (id, message_id, session_id, workspace_id, seq_index, block_type, tool_call_id, payload)
VALUES ('00000000-0000-4000-8000-00000000c00b', '00000000-0000-4000-8000-00000000c008',
        '00000000-0000-4000-8000-00000000c007', '00000000-0000-4000-8000-00000000c002',
        1, 'tool_use', 'claim-down-complete-call', '{"tool_name":"bash","arguments":{"command":"echo done"}}'::jsonb);
INSERT INTO tool_approvals (id, workspace_id, session_id, message_block_id, tool_name, arguments_snapshot, expires_at)
VALUES ('00000000-0000-4000-8000-00000000c00c', '00000000-0000-4000-8000-00000000c002',
        '00000000-0000-4000-8000-00000000c007', '00000000-0000-4000-8000-00000000c00b',
        'bash', '{"command":"echo done"}'::jsonb, now() + interval '10 minutes');
INSERT INTO approval_execution_claims (
    approval_id, workspace_id, session_id, device_id, message_block_id,
    tool_call_id, tool_name, arguments_fingerprint, status, result, completed_at
) VALUES (
    '00000000-0000-4000-8000-00000000c00c', '00000000-0000-4000-8000-00000000c002',
    '00000000-0000-4000-8000-00000000c007', '00000000-0000-4000-8000-00000000c006',
    '00000000-0000-4000-8000-00000000c00b', 'claim-down-complete-call', 'bash', repeat('b', 64),
    'completed', '{"content":"done"}'::jsonb, now()
);
SQL

goose_down_to 23
if [[ "$(psql_db -Atqc 'SELECT max(version_id) FROM goose_db_version;')" != "23" ]]; then
    echo "00024 down to 23 failed with claimed/completed-only rows" >&2
    exit 1
fi
# Version 23 must reject reintroducing the cutover-only authorized state.
if psql_db -c "UPDATE approval_execution_claims SET status='authorized' WHERE approval_id='00000000-0000-4000-8000-00000000c00a';" >/dev/null 2>&1; then
    echo "v23 schema unexpectedly accepted an authorized claim row" >&2
    exit 1
fi
goose_up
if [[ "$(psql_db -Atqc 'SELECT max(version_id) FROM goose_db_version;')" != "27" ]]; then
    echo "up after down with claimed/completed rows did not reach latest 27" >&2
    exit 1
fi
psql_db <<'SQL'
DO $$
DECLARE
    priv TEXT;
BEGIN
    FOREACH priv IN ARRAY ARRAY['SELECT', 'INSERT', 'UPDATE', 'DELETE'] LOOP
        IF NOT has_table_privilege('agent_mesh_app', 'global_idempotency_keys', priv) THEN
            RAISE EXCEPTION '00025: agent_mesh_app lacks % privilege on global_idempotency_keys', priv;
        END IF;
    END LOOP;
END $$;
SQL
echo "00024 down/up with claimed/completed-only rows and 00025 re-upgrade succeeded"

echo "all migration upgrade tests passed"
