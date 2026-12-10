#!/usr/bin/env bash
# ============================================================================
# restore-drill.sh — reproducible offline DR drill for the agent-mesh Hub DB
# ----------------------------------------------------------------------------
# Restores the latest base backup + archived WAL into a throwaway scratch
# cluster, verifies migrations are current (`goose status`), runs
# hub_startup_reconcile(200, 30), and measures wall-clock time against the
# RTO target (default 300s). Prints PASS/FAIL.
#
# This script NEVER starts the real Hub, never touches the production data
# directory, and refuses to run against anything that looks like production.
#
# Usage:
#   sudo -u postgres deploy/backup/restore-drill.sh \
#     --tool pgbackrest \
#     --stanza agent_mesh \
#     --repo1-path /var/lib/pgbackrest \
#     --pgbin /usr/lib/postgresql/16/bin \
#     --scratch-dir /var/tmp/agent-mesh-drill \
#     --scratch-port 55432 \
#     --rto-seconds 300
#
#   sudo -u postgres deploy/backup/restore-drill.sh \
#     --tool wal-g --env-file /etc/agent-mesh/wal-g.env ...
#
# Exit codes: 0 = PASS (restore + reconcile within RTO), 1 = FAIL, 2 = usage /
# safety abort. Requires bash (set -euo pipefail) and PostgreSQL client+server
# binaries. See docs/ops/dr-runbook.md.
# ============================================================================
set -euo pipefail

PROG="$(basename "$0")"
LOG_PREFIX="[drill $(date -u +%Y-%m-%dT%H:%M:%SZ)]"

log()  { printf '%s %s\n' "$LOG_PREFIX" "$*" >&2; }
warn() { printf '%s WARN %s\n' "$LOG_PREFIX" "$*" >&2; }
die()  { printf '%s ERROR %s\n' "$LOG_PREFIX" "$*" >&2; exit 2; }
pass() { printf '%s PASS %s\n' "$LOG_PREFIX" "$*" >&2; }
fail() { printf '%s FAIL %s\n' "$LOG_PREFIX" "$*" >&2; exit 1; }

usage() {
  sed -n '3,30p' "$0" | sed 's/^# \{0,1\}//'
  exit 2
}

# ---------------------------------------------------------------------------
# Defaults (override via flags or environment).
# ---------------------------------------------------------------------------
TOOL="${BACKUP_TOOL:-pgbackrest}"
STANZA="${PGBACKREST_STANZA:-agent_mesh}"
REPO1="${PGBACKREST_REPO1_PATH:-/var/lib/pgbackrest}"
ENV_FILE="${WALG_ENV_FILE:-}"
PGBIN="${PGBIN:-/usr/lib/postgresql/16/bin}"
SCRATCH_DIR=""
SCRATCH_PORT="${DRILL_SCRATCH_PORT:-55432}"
RTO_SECONDS="${DRILL_RTO_SECONDS:-300}"
GOOSE_DIR="${GOOSE_DIR:-sql/migrations}"
DB_NAME="${DRILL_DB_NAME:-agent_mesh}"
DB_USER="${DRILL_DB_USER:-postgres}"
KEEP_DATA=0
ALLOW_PRODUCTION_REPO=0

while [ $# -gt 0 ]; do
  case "$1" in
    --tool)              TOOL="$2"; shift 2 ;;
    --stanza)            STANZA="$2"; shift 2 ;;
    --repo1-path)        REPO1="$2"; shift 2 ;;
    --env-file)          ENV_FILE="$2"; shift 2 ;;
    --pgbin)             PGBIN="$2"; shift 2 ;;
    --scratch-dir)       SCRATCH_DIR="$2"; shift 2 ;;
    --scratch-port)      SCRATCH_PORT="$2"; shift 2 ;;
    --rto-seconds)       RTO_SECONDS="$2"; shift 2 ;;
    --goose-dir)         GOOSE_DIR="$2"; shift 2 ;;
    --keep-data)         KEEP_DATA=1; shift ;;
    --allow-production-repo) ALLOW_PRODUCTION_REPO=1; shift ;;
    -h|--help)           usage ;;
    *) die "unknown argument: $1 (use --help)" ;;
  esac
done

[ -n "$SCRATCH_DIR" ] || die "--scratch-dir is required"
[ -d "$GOOSE_DIR" ] || die "goose migrations dir not found: $GOOSE_DIR"

mkdir -p "$(dirname "$SCRATCH_DIR")"
SCRATCH_DIR="$(cd "$(dirname "$SCRATCH_DIR")" && pwd)/$(basename "$SCRATCH_DIR")"
SCRATCH_DATA="$SCRATCH_DIR/data"
SCRATCH_SOCK="$SCRATCH_DIR/sock"
DRILL_LOG="$SCRATCH_DIR/postgres.log"
DSN_HOST_ARGS=(-h "$SCRATCH_SOCK" -p "$SCRATCH_PORT" -U "$DB_USER" -d "$DB_NAME")

# ---------------------------------------------------------------------------
# Safety guards — refuse anything resembling production.
# ---------------------------------------------------------------------------
[ "$(id -u)" -eq 0 ] && die "run as the postgres OS user, not root (PostgreSQL refuses to start as root)"

if [ -n "${DATABASE_URL:-}" ]; then
  warn "DATABASE_URL is set; the drill ignores it and uses only the scratch cluster."
  unset DATABASE_URL || true
fi
if [ -n "${PGDATA:-}" ] && [ "${PGDATA}" = "$SCRATCH_DATA" ]; then
  die "SCRATCH_DATA resolves to \$PGDATA; refusing to overwrite production data"
fi
case "$SCRATCH_DIR" in
  /var/lib/postgresql/*) die "scratch dir must not live under the production data root: $SCRATCH_DIR" ;;
esac
[ "$SCRATCH_PORT" -eq 5432 ] && die "scratch port must differ from production 5432"
[ "$SCRATCH_PORT" -ge 1024 ] || die "scratch port must be unprivileged (>= 1024)"
[ "$RTO_SECONDS" -gt 0 ] || die "--rto-seconds must be positive"

if [ "$TOOL" = "wal-g" ]; then
  [ -n "$ENV_FILE" ] || die "--tool wal-g requires --env-file (see wal-g.env.example)"
  [ -r "$ENV_FILE" ] || die "cannot read --env-file: $ENV_FILE"
  # shellcheck disable=SC1090
  . "$ENV_FILE"
  [ -n "${WALG_S3_PREFIX:-}" ] || die "WALG_S3_PREFIX missing after sourcing $ENV_FILE"
  case "$WALG_S3_PREFIX" in
    *drill*) : ;;
    *) [ "$ALLOW_PRODUCTION_REPO" -eq 1 ] || \
         die "WALG_S3_PREFIX does not contain 'drill'; refusing (set --allow-production-repo to override)" ;;
  esac
elif [ "$TOOL" = "pgbackrest" ]; then
  [ -d "$REPO1" ] || die "pgBackRest repo1 not found: $REPO1"
  [ -r "$REPO1" ] || die "pgBackRest repo1 not readable: $REPO1"
else
  die "unknown --tool '$TOOL' (expected pgbackrest or wal-g)"
fi

need_cmd() { command -v "$1" >/dev/null 2>&1 || die "required command not found: $1"; }
need_cmd psql
need_cmd "$PGBIN/pg_ctl"
need_cmd "$PGBIN/pg_isready"

if [ -e "$SCRATCH_DIR" ] && [ -n "$(ls -A "$SCRATCH_DIR" 2>/dev/null || true)" ]; then
  die "scratch dir is not empty: $SCRATCH_DIR (remove it or pick another path)"
fi

# ---------------------------------------------------------------------------
# Cleanup: stop the scratch cluster on any exit. Never stop a cluster we did
# not start (we only ever pass $SCRATCH_DATA to pg_ctl).
# ---------------------------------------------------------------------------
STARTED=0
cleanup() {
  local rc=$?
  if [ "$STARTED" -eq 1 ]; then
    log "stopping scratch cluster"
    "$PGBIN/pg_ctl" -D "$SCRATCH_DATA" -m immediate -w stop >/dev/null 2>&1 || true
  fi
  if [ "$KEEP_DATA" -eq 0 ] && [ -d "$SCRATCH_DIR" ]; then
    rm -rf "$SCRATCH_DIR" 2>/dev/null || true
  else
    log "kept scratch data at $SCRATCH_DIR (--keep-data)"
  fi
  exit $rc
}
trap cleanup EXIT INT TERM

# ---------------------------------------------------------------------------
# Restore. Start the RTO clock immediately before the restore begins; the
# target covers restore + WAL replay + reconcile (see docs/ops/dr-runbook.md).
# ---------------------------------------------------------------------------
START_TS="$(date +%s)"
mkdir -p "$SCRATCH_DIR" "$SCRATCH_SOCK"
log "restoring via $TOOL into $SCRATCH_DATA (port $SCRATCH_PORT)"

if [ "$TOOL" = "pgbackrest" ]; then
  command -v pgbackrest >/dev/null 2>&1 || die "pgbackrest binary not found"
  pgbackrest --stanza="$STANZA" --repo1-path="$REPO1" --pg1-path="$SCRATCH_DATA" \
    --process-max=2 --log-level-console=info restore
  RESTORE_CMD="pgbackrest --stanza=$STANZA --repo1-path=$REPO1 archive-get %f \"%p\""
else
  command -v wal-g >/dev/null 2>&1 || die "wal-g binary not found"
  wal-g backup-fetch "$SCRATCH_DATA" LATEST
  RESTORE_CMD="wal-g wal-fetch %f %p"
fi

# Deterministic recovery config: replay all archived WAL then promote.
{
  printf "\n# --- injected by restore-drill.sh ---\n"
  printf "restore_command = '%s'\n" "$RESTORE_CMD"
  printf "recovery_target_action = 'promote'\n"
} >> "$SCRATCH_DATA/postgresql.auto.conf"
: > "$SCRATCH_DATA/recovery.signal"

# ---------------------------------------------------------------------------
# Start the scratch cluster on a private unix socket only (no TCP listener).
# ---------------------------------------------------------------------------
log "starting scratch cluster"
"$PGBIN/pg_ctl" -D "$SCRATCH_DATA" -l "$DRILL_LOG" -w -t 120 start \
  -o "-p $SCRATCH_PORT -k $SCRATCH_SOCK -c listen_addresses='' -c archive_mode=off"
STARTED=1

for _ in $(seq 1 60); do
  "$PGBIN/pg_isready" -h "$SCRATCH_SOCK" -p "$SCRATCH_PORT" -q && break
  sleep 1
done
"$PGBIN/pg_isready" -h "$SCRATCH_SOCK" -p "$SCRATCH_PORT" -q || \
  { tail -n 40 "$DRILL_LOG" >&2 || true; fail "scratch cluster did not become ready"; }

# Confirm replay finished (server accepts connections, not in recovery).
if psql "${DSN_HOST_ARGS[@]}" -tAc "SELECT pg_is_in_recovery();" | grep -q '^t$'; then
  fail "scratch cluster still in recovery; WAL replay incomplete"
fi

# ---------------------------------------------------------------------------
# Migration status: `goose version` + `goose status` (no Pending lines), and an
# independent goose_db_version floor. goose v3 prints "Pending" for every
# migration that has not run; the old grep '^Applied' counted only the header.
# ---------------------------------------------------------------------------
GOOSE_DSN="host=$SCRATCH_SOCK port=$SCRATCH_PORT user=$DB_USER dbname=$DB_NAME sslmode=disable"
MAXV="$(psql "${DSN_HOST_ARGS[@]}" -tAc "SELECT COALESCE(max(version_id),0) FROM goose_db_version;" || echo 0)"
# >= 10: 00008/00009 harden auth + RLS and fix the 54001 recursion bug; 00010
# adds tag dismissals/proposed_name. A backup older than this is not current.
[ "$MAXV" -ge 10 ] || fail "goose_db_version max=$MAXV, expected >= 10 (00008-00010)"

if command -v goose >/dev/null 2>&1; then
  log "goose version: $(goose version 2>&1)"
  STATUS_OUT="$(goose -dir "$GOOSE_DIR" postgres "$GOOSE_DSN" status 2>&1)" || fail "goose status failed"
  printf '%s\n' "$STATUS_OUT" >&2
  if printf '%s\n' "$STATUS_OUT" | grep -q 'Pending'; then
    fail "goose status reports pending migrations (restored backup is behind $GOOSE_DIR)"
  fi
  log "goose reports no pending migrations; goose_db_version max=$MAXV"
else
  warn "goose not found; verified goose_db_version max=$MAXV without a Pending check"
fi

# ---------------------------------------------------------------------------
# Reconcile: same call the Hub makes at startup.
# ---------------------------------------------------------------------------
log "running hub_startup_reconcile(200, 30)"
RECON_OUT="$(psql "${DSN_HOST_ARGS[@]}" -v ON_ERROR_STOP=1 -tAc \
  "SELECT * FROM hub_startup_reconcile(200, 30);")" || fail "hub_startup_reconcile failed"
log "reconcile output: $RECON_OUT"

# ---------------------------------------------------------------------------
# RTO check.
# ---------------------------------------------------------------------------
END_TS="$(date +%s)"
ELAPSED=$(( END_TS - START_TS ))
if [ "$ELAPSED" -le "$RTO_SECONDS" ]; then
  pass "RTO ${ELAPSED}s <= ${RTO_SECONDS}s; restore+reconcile OK"
else
  fail "RTO ${ELAPSED}s exceeds ${RTO_SECONDS}s target"
fi
