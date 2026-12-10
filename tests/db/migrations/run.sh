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
}
trap cleanup EXIT

psql_admin() {
    psql -X -v ON_ERROR_STOP=1 -h "$PGHOST" -p "$PGPORT" -U "$PGUSER" -d postgres "$@"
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

echo "all migration upgrade tests passed"
