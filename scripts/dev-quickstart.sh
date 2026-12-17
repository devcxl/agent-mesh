#!/usr/bin/env bash
# Start a complete local Agent Mesh Hub (PostgreSQL 16 + pgvector + migrations + bootstrap + Web UI)
# for quick local evaluation.
#
# Usage:
#   scripts/dev-quickstart.sh
#
# Optional overrides:
#   DATABASE_URL=...
#   OWNER_EMAIL=admin@local.dev
#   OWNER_PASSWORD=dev-password-123
#   PUBLIC_PORT=8443
#   INTERNAL_PORT=7443
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"

OWNER_EMAIL="${OWNER_EMAIL:-admin@local.dev}"
OWNER_PASSWORD="${OWNER_PASSWORD:-agent-mesh-dev-password}"
PUBLIC_PORT="${PUBLIC_PORT:-8443}"
INTERNAL_PORT="${INTERNAL_PORT:-7443}"
STATE_DIR="${STATE_DIR:-${root}/.dev-quickstart}"
CONTAINER_NAME="${CONTAINER_NAME:-agent-mesh-dev-pg}"

mkdir -p "$STATE_DIR/objects"

if [[ -z "${DATABASE_URL:-}" ]]; then
  if ! command -v docker >/dev/null 2>&1; then
    echo "error: docker is required when DATABASE_URL is not set" >&2
    exit 1
  fi
  if ! docker ps -a --format '{{.Names}}' | grep -qx "$CONTAINER_NAME"; then
    echo "Starting PostgreSQL 16 + pgvector container ($CONTAINER_NAME)..."
    docker run -d --name "$CONTAINER_NAME" \
      -e POSTGRES_USER=agent_mesh \
      -e POSTGRES_PASSWORD=agent_mesh \
      -e POSTGRES_DB=agent_mesh \
      -p 127.0.0.1:5432:5432 \
      pgvector/pgvector:0.8.7-pg16 >/dev/null
  elif ! docker ps --format '{{.Names}}' | grep -qx "$CONTAINER_NAME"; then
    echo "Starting existing PostgreSQL container ($CONTAINER_NAME)..."
    docker start "$CONTAINER_NAME" >/dev/null
  fi
  for _ in $(seq 1 60); do
    if docker exec "$CONTAINER_NAME" pg_isready -U agent_mesh -d agent_mesh >/dev/null 2>&1; then
      break
    fi
    sleep 1
  done
  export DATABASE_URL="postgres://agent_mesh:agent_mesh@127.0.0.1:5432/agent_mesh?sslmode=disable"
fi

# Persist stable dev keys in STATE_DIR so restarts keep existing tokens/vault secrets readable.
ENV_FILE="$STATE_DIR/dev.env"
if [[ ! -f "$ENV_FILE" ]]; then
  JWT_KEY="$(openssl rand -hex 32)"
  VAULT_KEK="$(openssl rand -base64 32)"
  cat >"$ENV_FILE" <<EOF
AGENT_MESH_JWT_SIGNING_KEY=$JWT_KEY
AGENT_MESH_VAULT_KEK=$VAULT_KEK
EOF
  chmod 600 "$ENV_FILE"
fi
# shellcheck disable=SC1090
source "$ENV_FILE"
export AGENT_MESH_JWT_SIGNING_KEY AGENT_MESH_VAULT_KEK

HUB_BIN="$STATE_DIR/agent-hub"
echo "Building agent-hub..."
go build -o "$HUB_BIN" ./cmd/agent-hub

echo "Applying embedded database migrations..."
"$HUB_BIN" migrate up --db-url "$DATABASE_URL"

echo "Bootstrapping owner account ($OWNER_EMAIL)..."
"$HUB_BIN" bootstrap \
  --db-url "$DATABASE_URL" \
  --owner-email "$OWNER_EMAIL" \
  --owner-name "Local Admin" \
  --owner-password "$OWNER_PASSWORD" \
  --workspace-name "Local Workspace"

export AGENT_MESH_ALLOW_LOOPBACK_DEVICE_AUTH=true
export AGENT_MESH_STORAGE_BACKEND=local
export AGENT_MESH_STORAGE_LOCAL_DIR="$STATE_DIR/objects"
export AGENT_MESH_STORAGE_LOCAL_BASE_URL="http://127.0.0.1:${PUBLIC_PORT}"
export AGENT_MESH_VAPID_ALLOW_EPHEMERAL=true

echo ""
echo "================================================================"
echo "Agent Mesh Hub is starting!"
echo "  Web Console : http://127.0.0.1:${PUBLIC_PORT}"
echo "  Login Email : ${OWNER_EMAIL}"
echo "  Password    : ${OWNER_PASSWORD}"
echo ""
echo "Next: enroll a local execution node in another terminal:"
echo "  cd /path/to/your/git-repo"
echo "  go run ./cmd/agent-node setup --hub http://127.0.0.1:${PUBLIC_PORT}"
echo "================================================================"
echo ""

exec "$HUB_BIN" serve \
  --db-url "$DATABASE_URL" \
  --public-addr "127.0.0.1:${PUBLIC_PORT}" \
  --internal-addr "127.0.0.1:${INTERNAL_PORT}" \
  --allow-insecure-http
