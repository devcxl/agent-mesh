#!/usr/bin/env bash
# Packaged-desktop release smoke test.
#
# Proves that the **release artifact** (not a locally built binary) can accept
# credentials typed into the real login form and authenticate against a real
# Hub. This is deliberately an opt-in, Linux/Xvfb-only test: it boots a
# throwaway PostgreSQL/pgvector database, a real agent-hub process, and the
# agent-desktop binary from a GitHub release, then drives the UI with xdotool.
#
# Usage:
#   scripts/desktop-release-smoke.sh
#
# Environment:
#   RELEASE_TAG          Release tag to download (any tag; the default is only a
#                        fallback for a run that omits it, e.g. v0.0.1-beta.6)
#   SMOKE_PG_URL         Admin PostgreSQL URL used to CREATE/DROP the disposable
#                        database (default: postgres://agent_mesh:agent_mesh@127.0.0.1:5432/postgres?sslmode=disable)
#   SMOKE_HUB_FROM_SOURCE=1  Build agent-hub from this checkout instead of downloading
#                            the release asset (the desktop binary is always the
#                            release asset; that is the artifact under test).
#   SMOKE_GOOSE          Path to the goose binary (default: `goose` on PATH,
#                        otherwise `go run github.com/pressly/goose/v3/cmd/goose@v3.30.2`)
#   SMOKE_ARTIFACTS      Artifact directory (default: ./artifacts/desktop-release-smoke-<tag>-<utc>)
#   SMOKE_WORKDIR        Temp work directory (default: mktemp -d)
#   SMOKE_KEEP=1         Keep the work directory and the disposable database
#   SMOKE_LOGIN_TIMEOUT  Seconds to wait for the login request (default: 30)
#   SMOKE_DISPLAY        Use an existing X display instead of starting Xvfb
#
# Exit status is non-zero on: no window, desktop crash, no LoginLocal row in the
# database, login screen still visible after the deadline, or an unclean cleanup
# of the release checksum.
#
# Secrets (owner password, JWT key, KEK) are generated inside this script and
# are never echoed. Logs copied to the artifact directory are redacted.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
RELEASE_TAG="${RELEASE_TAG:-v0.0.1-beta.5}"
VERSION="${RELEASE_TAG#v}"
SMOKE_PG_URL="${SMOKE_PG_URL:-postgres://agent_mesh:agent_mesh@127.0.0.1:5432/postgres?sslmode=disable}"
SMOKE_LOGIN_TIMEOUT="${SMOKE_LOGIN_TIMEOUT:-30}"
SMOKE_KEEP="${SMOKE_KEEP:-0}"

STAMP="$(date -u +%Y%m%dT%H%M%SZ)"
ARTIFACTS="${SMOKE_ARTIFACTS:-${REPO_ROOT}/artifacts/desktop-release-smoke-${RELEASE_TAG}-${STAMP}}"
WORKDIR="${SMOKE_WORKDIR:-$(mktemp -d "${TMPDIR:-/tmp}/agent-mesh-desktop-smoke.XXXXXX")}"
RELEASE_DIR="${WORKDIR}/release"
DESKTOP_DIR="${WORKDIR}/desktop"
STATE_DIR="${WORKDIR}/state"

DESKTOP_ASSET="agent-desktop-${VERSION}-linux-amd64.tar.gz"
HUB_ASSET="agent-hub_${VERSION}_linux_amd64"

DB_NAME="agent_mesh_smoke_$(date -u +%s)_${RANDOM}"
DB_URL=""
HUB_PID=""
DESKTOP_PID=""
XVFB_PID=""
# shellcheck disable=SC2034  # read by scripts/lib/desktop-release-smoke.sh
DB_CREATED=0
FAILED=0
WINDOW_ID=""

mkdir -p "${ARTIFACTS}" "${RELEASE_DIR}" "${DESKTOP_DIR}" "${STATE_DIR}"

log() { printf '[desktop-smoke] %s\n' "$*"; }
warn() { printf '[desktop-smoke] WARN: %s\n' "$*" >&2; }

SMOKE_LIB="${REPO_ROOT}/scripts/lib/desktop-release-smoke.sh"
# shellcheck source=lib/desktop-release-smoke.sh
if ! source "${SMOKE_LIB}"; then
  printf '[desktop-smoke] ERROR: cannot source %s\n' "${SMOKE_LIB}" >&2
  exit 1
fi

die() {
  # shellcheck disable=SC2034  # cleanup trap reads FAILED
  FAILED=1
  printf '[desktop-smoke] ERROR: %s\n' "$*" >&2
  desktop_smoke_capture_ui "failure" || true
  exit 1
}

trap desktop_smoke_cleanup EXIT

require() {
  command -v "$1" >/dev/null 2>&1 || die "required command not found: $1"
}

for bin in gh sha256sum tar psql xdotool import convert Xvfb xdpyinfo; do
  require "${bin}"
done

log "release ${RELEASE_TAG}; workdir ${WORKDIR}"

# ---------------------------------------------------------------------------
# 1. Disposable PostgreSQL/pgvector database
# ---------------------------------------------------------------------------
base_url="${SMOKE_PG_URL%%\?*}"
query=""
if [[ "${SMOKE_PG_URL}" == *\?* ]]; then
  query="?${SMOKE_PG_URL#*\?}"
fi
base_url="${base_url%/*}"
DB_URL="${base_url}/${DB_NAME}${query}"

log "creating database ${DB_NAME}"
psql "${SMOKE_PG_URL}" -v ON_ERROR_STOP=1 -q -c "CREATE DATABASE \"${DB_NAME}\"" ||
  die "CREATE DATABASE failed (SMOKE_PG_URL must allow CREATE DATABASE)"
# shellcheck disable=SC2034  # cleanup trap reads DB_CREATED
DB_CREATED=1
psql "${DB_URL}" -v ON_ERROR_STOP=1 -q \
  -c 'CREATE EXTENSION IF NOT EXISTS vector' \
  -c 'CREATE EXTENSION IF NOT EXISTS pg_trgm' ||
  die "could not create pgvector/pg_trgm extensions; use the pgvector PostgreSQL image and a superuser URL"

# ---------------------------------------------------------------------------
# 2. Migrations and binaries
# ---------------------------------------------------------------------------
if [[ -n "${SMOKE_GOOSE:-}" ]]; then
  GOOSE_CMD=("${SMOKE_GOOSE}")
elif command -v goose >/dev/null 2>&1; then
  GOOSE_CMD=(goose)
elif command -v go >/dev/null 2>&1; then
  GOOSE_CMD=(go run github.com/pressly/goose/v3/cmd/goose@v3.30.2)
else
  die "goose not found; install it or set SMOKE_GOOSE"
fi
log "running goose migrations from sql/migrations"
"${GOOSE_CMD[@]}" -dir "${REPO_ROOT}/sql/migrations" postgres "${DB_URL}" up >"${WORKDIR}/migrate.log" 2>&1 ||
  die "goose migrations failed; see ${WORKDIR}/migrate.log"
"${GOOSE_CMD[@]}" -dir "${REPO_ROOT}/sql/migrations" postgres "${DB_URL}" version >"${ARTIFACTS}/migration-version.txt" 2>&1 || true

download_release_asset() {
  local pattern="$1"
  local extra=()
  if [[ -n "${GITHUB_REPOSITORY:-}" ]]; then
    extra=(--repo "${GITHUB_REPOSITORY}")
  fi
  if ! gh release download "${RELEASE_TAG}" "${extra[@]}" --pattern "${pattern}" --dir "${RELEASE_DIR}" --clobber >>"${WORKDIR}/download.log" 2>&1; then
    die "could not download ${pattern} from ${RELEASE_TAG}. Draft releases require a token with repository read access (GH_TOKEN/GITHUB_TOKEN). See ${WORKDIR}/download.log"
  fi
}

mkdir -p "${RELEASE_DIR}"
log "downloading ${DESKTOP_ASSET}, ${HUB_ASSET}, SHA256SUMS"
download_release_asset "${DESKTOP_ASSET}"
download_release_asset "SHA256SUMS"
if [[ "${SMOKE_HUB_FROM_SOURCE:-0}" == "1" ]]; then
  log "building agent-hub from current checkout"
  (cd "${REPO_ROOT}" && go build -trimpath -o "${RELEASE_DIR}/agent-hub-from-source" ./cmd/agent-hub) ||
    die "could not build agent-hub from source"
  HUB_BIN="${RELEASE_DIR}/agent-hub-from-source"
else
  download_release_asset "${HUB_ASSET}"
  HUB_BIN="${RELEASE_DIR}/${HUB_ASSET}"
fi
chmod +x "${HUB_BIN}"

(
  cd "${RELEASE_DIR}"
  sha256sum -c --ignore-missing SHA256SUMS
) >"${ARTIFACTS}/sha256sums-check.txt" 2>&1 || die "SHA256SUMS verification failed; see sha256sums-check.txt"
{
  echo "# ${RELEASE_TAG} artifact hashes"
  while read -r expected name; do
    name="${name#\*}"
    if [[ "${name}" != "${DESKTOP_ASSET}" ]]; then
      if [[ "${SMOKE_HUB_FROM_SOURCE:-0}" == "1" || "${name}" != "${HUB_ASSET}" ]]; then
        continue
      fi
    fi
    actual="$(sha256sum "${RELEASE_DIR}/${name}" | awk '{print $1}')"
    if [[ "${expected}" != "${actual}" ]]; then
      echo "MISMATCH ${name} expected=${expected} actual=${actual}"
      exit 1
    fi
    printf '%s  %s\n' "${actual}" "${name}"
  done <"${RELEASE_DIR}/SHA256SUMS"
} >"${ARTIFACTS}/release-hashes.txt" || die "artifact hash mismatch"
log "artifact hashes verified (see release-hashes.txt)"

tar -xzf "${RELEASE_DIR}/${DESKTOP_ASSET}" -C "${DESKTOP_DIR}" || die "could not extract ${DESKTOP_ASSET}"
DESKTOP_BIN="${DESKTOP_DIR}/agent-desktop"
[[ -x "${DESKTOP_BIN}" ]] || die "packaged tarball does not contain an executable agent-desktop"
DESKTOP_VERSION="$("${DESKTOP_BIN}" --version 2>/dev/null | head -1 || true)"
[[ -n "${DESKTOP_VERSION}" ]] || die "packaged agent-desktop did not answer --version"
log "packaged desktop reports version ${DESKTOP_VERSION}"

# ---------------------------------------------------------------------------
# 3. Bootstrap and start the real Hub
# ---------------------------------------------------------------------------
OWNER_EMAIL="smoke-owner-$(printf '%04x' "${RANDOM}")@example.invalid"
OWNER_PASSWORD="Sm0ke$(od -An -N12 -tx1 /dev/urandom | tr -d ' \n')"
JWT_KEY="$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')"
VAULT_KEK="$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')"
OWNER_NAME="Smoke Owner"
WORKSPACE_NAME="Smoke Workspace"

"${HUB_BIN}" bootstrap \
  --db-url "${DB_URL}" \
  --owner-email "${OWNER_EMAIL}" \
  --owner-name "${OWNER_NAME}" \
  --owner-password "${OWNER_PASSWORD}" \
  --workspace-name "${WORKSPACE_NAME}" \
  >"${WORKDIR}/bootstrap.raw" 2>&1 || {
    desktop_smoke_redact <"${WORKDIR}/bootstrap.raw" >"${ARTIFACTS}/bootstrap.txt"
    die "agent-hub bootstrap failed"
  }
desktop_smoke_redact <"${WORKDIR}/bootstrap.raw" >"${ARTIFACTS}/bootstrap.txt"
rm -f "${WORKDIR}/bootstrap.raw"

HUB_PORT="$(desktop_smoke_pick_port)" || die "could not find a free Hub public port"
INTERNAL_PORT="$(desktop_smoke_pick_port)" || die "could not find a free Hub internal port"
[[ "${HUB_PORT}" != "${INTERNAL_PORT}" ]] || die "port allocation collision"

export DATABASE_URL="${DB_URL}"
export AGENT_MESH_JWT_SIGNING_KEY="${JWT_KEY}"
export AGENT_MESH_VAULT_KEK="${VAULT_KEK}"
export AGENT_MESH_JWT_ISSUER="agent-mesh-desktop-smoke"
export AGENT_MESH_PUBLIC_ADDR="127.0.0.1:${HUB_PORT}"
export AGENT_MESH_INTERNAL_ADDR="127.0.0.1:${INTERNAL_PORT}"
export AGENT_MESH_ALLOW_INSECURE_HTTP=true
export AGENT_MESH_STORAGE_BACKEND=local
export AGENT_MESH_STORAGE_LOCAL_DIR="${WORKDIR}/objects"
export AGENT_MESH_STORAGE_LOCAL_BASE_URL="http://127.0.0.1:${HUB_PORT}"
export AGENT_MESH_WG_ENABLED=false
export AGENT_MESH_ALLOW_LOOPBACK_DEVICE_AUTH=true
export OTEL_SDK_DISABLED=true

log "starting Hub on 127.0.0.1:${HUB_PORT} (internal ${INTERNAL_PORT})"
"${HUB_BIN}" serve >"${WORKDIR}/hub.log" 2>&1 &
HUB_PID=$!

hub_ready=0
for _ in $(seq 1 60); do
  if ! kill -0 "${HUB_PID}" 2>/dev/null; then
    die "Hub exited before becoming ready"
  fi
  if curl -fsS -o /dev/null "http://127.0.0.1:${HUB_PORT}/healthz" 2>/dev/null; then
    hub_ready=1
    break
  fi
  sleep 0.5
done
[[ "${hub_ready}" == "1" ]] || die "Hub did not become ready at http://127.0.0.1:${HUB_PORT}/healthz"
HUB_URL="http://127.0.0.1:${HUB_PORT}"

# ---------------------------------------------------------------------------
# 4. Xvfb + packaged desktop
# ---------------------------------------------------------------------------
if [[ -n "${SMOKE_DISPLAY:-}" ]]; then
  export DISPLAY="${SMOKE_DISPLAY}"
  log "using existing display ${DISPLAY}"
else
  display_num=""
  # Check both the socket file and an actual connection: inside a container
  # sharing the host network namespace, X servers also use Linux abstract
  # sockets that are not visible in /tmp but do collide on the display number.
  for n in $(seq 99 140); do
    if [[ ! -e "/tmp/.X11-unix/X${n}" ]] && ! xdpyinfo -display ":${n}" >/dev/null 2>&1; then
      display_num="${n}"
      break
    fi
  done
  [[ -n "${display_num}" ]] || die "no free X display number"
  log "starting Xvfb :${display_num}"
  Xvfb ":${display_num}" -screen 0 1440x900x24 -ac -nolisten tcp >"${WORKDIR}/xvfb.log" 2>&1 &
  XVFB_PID=$!
  export DISPLAY=":${display_num}"
  x_ready=0
  for _ in $(seq 1 40); do
    if ! kill -0 "${XVFB_PID}" 2>/dev/null; then
      break
    fi
    if xdpyinfo >/dev/null 2>&1; then
      x_ready=1
      break
    fi
    sleep 0.25
  done
  if [[ "${x_ready}" != "1" ]]; then
    die "Xvfb :${display_num} did not become ready: $(cat "${WORKDIR}/xvfb.log" 2>/dev/null | tr '\n' ' ')"
  fi
  dims="$(xdpyinfo | awk '/dimensions:/{print $2; exit}')"
  [[ "${dims}" == "1440x900" ]] || die "Xvfb :${display_num} has ${dims:-unknown} geometry instead of 1440x900"
fi

export HOME="${WORKDIR}/home"
export XDG_CONFIG_HOME="${HOME}/.config"
export XDG_CACHE_HOME="${HOME}/.cache"
export XDG_DATA_HOME="${HOME}/.local/share"
export XDG_RUNTIME_DIR="${HOME}/run"
export AGENT_MESH_DESKTOP_DATA="${STATE_DIR}"
mkdir -p "${XDG_CONFIG_HOME}" "${XDG_CACHE_HOME}" "${XDG_DATA_HOME}" "${XDG_RUNTIME_DIR}"
chmod 700 "${XDG_RUNTIME_DIR}" "${STATE_DIR}"

log "launching packaged agent-desktop against ${HUB_URL}"
"${DESKTOP_BIN}" --hub-url "${HUB_URL}" >"${WORKDIR}/desktop.log" 2>&1 &
DESKTOP_PID=$!

WINDOW_ID=""
for _ in $(seq 1 80); do
  if ! kill -0 "${DESKTOP_PID}" 2>/dev/null; then
    die "desktop exited before creating a window"
  fi
  WINDOW_ID="$(xdotool search --onlyvisible --name '^Agent Mesh$' 2>/dev/null | head -1 || true)"
  [[ -n "${WINDOW_ID}" ]] && break
  sleep 0.25
done
[[ -n "${WINDOW_ID}" ]] || die "no 'Agent Mesh' window appeared"
log "window ${WINDOW_ID}: $(xdotool getwindowname "${WINDOW_ID}" 2>/dev/null || true)"

# Bare Xvfb has no window manager, so xdotool windowactivate aborts with
# "_NET_ACTIVE_WINDOW not supported". XSetInputFocus via windowfocus is the
# reliable primitive; the keyboard events below prove the window has focus.
if ! xdotool windowfocus --sync "${WINDOW_ID}" 2>"${WORKDIR}/windowfocus.err"; then
  desktop_smoke_capture_ui "windowfocus-failed"
  die "xdotool windowfocus failed: $(cat "${WORKDIR}/windowfocus.err")"
fi
xdotool windowraise "${WINDOW_ID}" 2>/dev/null || true
sleep 0.5
import -window root "${ARTIFACTS}/login-before.png" >/dev/null 2>&1 || true

# Send keystrokes through XTEST (the same input path a human uses). The login
# view renders a "Change Hub" button before the fields, so the first Tab lands
# on that button; the second Tab focuses the email field, and the next Tab
# moves to the password field.
xdotool key --clearmodifiers Tab
sleep 0.25
type_into_window() {
  xdotool key --clearmodifiers Tab
  sleep 0.25
  xdotool type --clearmodifiers --delay 30 "$1"
  sleep 0.35
}
type_into_window "${OWNER_EMAIL}"
xdotool key --clearmodifiers Tab
sleep 0.25
# The password is typed but never logged or written to an artifact.
xdotool type --clearmodifiers --delay 30 "${OWNER_PASSWORD}"
sleep 0.5
import -window root "${ARTIFACTS}/login-typed.png" >/dev/null 2>&1 || true
log "typed owner email and password (password redacted); see login-typed.png"

login_count() {
  psql "${DB_URL}" -Atq -c \
    "SELECT count(*) FROM auth_refresh_tokens t JOIN users u ON u.id = t.user_id WHERE u.email = '${OWNER_EMAIL}'" 2>/dev/null || echo 0
}

wait_for_login() {
  local deadline=$((SECONDS + $1))
  while ((SECONDS < deadline)); do
    if [[ "$(login_count)" -gt 0 ]]; then
      return 0
    fi
    if ! kill -0 "${DESKTOP_PID}" 2>/dev/null; then
      return 1
    fi
    sleep 0.5
  done
  return 1
}


# In beta.5, Return inside the password field does not submit the form (verified
# visually: no spinner and no error appear). Keep the Return for future
# artifacts, then activate the focused primary button with keyboard traversal.
log "pressing Return in the password field"
xdotool key --clearmodifiers Return
if ! wait_for_login 2; then
  import -window root "${WORKDIR}/after-return.png" >/dev/null 2>&1 || true
  if desktop_smoke_login_screen_visible "${WORKDIR}/after-return.png"; then
    log "Return did not submit; tabbing to the login button and pressing Return"
    xdotool key --clearmodifiers Tab
    sleep 0.25
    xdotool key --clearmodifiers Return
  fi
fi

if ! wait_for_login "${SMOKE_LOGIN_TIMEOUT}"; then
  desktop_smoke_capture_ui "login-timeout"
  if ! kill -0 "${DESKTOP_PID}" 2>/dev/null; then
    die "desktop crashed before any LoginLocal request"
  fi
  die "no LoginLocal row appeared within ${SMOKE_LOGIN_TIMEOUT}s (window is still up; see login-timeout-root.png)"
fi

log "LoginLocal accepted: refresh-token row inserted"

# ---------------------------------------------------------------------------
# 5. Assert the authenticated shell is visible and stays alive
# ---------------------------------------------------------------------------
shell_seen=0
deadline=$((SECONDS + 15))
attempt=0
while ((SECONDS < deadline)); do
  attempt=$((attempt + 1))
  shot="${WORKDIR}/after-${attempt}.png"
  if import -window root "${shot}" >/dev/null 2>&1; then
    if ! desktop_smoke_login_screen_visible "${shot}"; then
      cp "${shot}" "${ARTIFACTS}/after-login.png"
      shell_seen=1
      break
    fi
  fi
  sleep 0.5
done
[[ "${shell_seen}" == "1" ]] || {
  desktop_smoke_capture_ui "login-screen-still-visible"
  die "login request succeeded but the login screen is still visible (the primary button is still rendered); see login-screen-still-visible-root.png"
}

# Bounded liveness check: the window must survive after the authenticated shell
# renders. A crash here would otherwise be mistaken for a successful login.
sleep 5
if ! kill -0 "${DESKTOP_PID}" 2>/dev/null; then
  die "desktop process died after login"
fi
if [[ -z "$(xdotool search --onlyvisible --name '^Agent Mesh$' 2>/dev/null | head -1 || true)" ]]; then
  die "Agent Mesh window disappeared after login"
fi
import -window root "${ARTIFACTS}/after-login.png" >/dev/null 2>&1 || true

# Evidence: no token values, only timestamps/identifiers that prove the login
# created a device and a refresh-token family for the bootstrapped owner.
{
  echo "# LoginLocal evidence (${STAMP} UTC)"
  echo "# owner: ${OWNER_EMAIL}"
  echo
  psql "${DB_URL}" -X -P pager=off -c "
    SELECT u.email,
           u.display_name,
           count(t.id) AS refresh_tokens,
           min(t.created_at) AS first_token_at,
           max(t.created_at) AS last_token_at
      FROM users u
      LEFT JOIN auth_refresh_tokens t ON t.user_id = u.id
     WHERE u.email = '${OWNER_EMAIL}'
     GROUP BY u.email, u.display_name;
  "
  psql "${DB_URL}" -X -P pager=off -c "
    SELECT d.id AS device_id,
           d.status,
           d.created_at,
           d.owner_user_id IS NOT NULL AS owned_by_user
      FROM devices d
      JOIN users u ON u.id = d.owner_user_id
     WHERE u.email = '${OWNER_EMAIL}';
  "
} >"${ARTIFACTS}/db-evidence.txt" 2>&1 || warn "could not write DB evidence"

{
  echo "release_tag=${RELEASE_TAG}"
  echo "desktop_version=${DESKTOP_VERSION}"
  echo "hub_url=${HUB_URL}"
  echo "window_id=${WINDOW_ID}"
  echo "window_name=$(xdotool getwindowname "${WINDOW_ID}" 2>/dev/null || true)"
  echo "login_seen=1"
  echo "login_evidence=auth_refresh_tokens row for ${OWNER_EMAIL}"
  echo "password_typed=yes (redacted; login-typed.png shows the masked field)"
  echo "submit_sequence=Tab->email->Tab->password->Return->(Return was a no-op)->Tab->Return on primary button"
  echo "post_login_liveness=process and window alive after 5s"
  echo "screenshots=login-before.png login-typed.png after-login.png"
} >"${ARTIFACTS}/summary.txt"

desktop_smoke_capture_ui "success"
log "PASS: packaged ${RELEASE_TAG} desktop accepted typed credentials and authenticated"
log "hub: ${HUB_URL}; owner: ${OWNER_EMAIL}"
