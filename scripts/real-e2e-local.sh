#!/usr/bin/env bash
# Run the opt-in real-binary E2E suite against a throwaway pgvector container.
#
# Usage:
#   scripts/real-e2e-local.sh [go test flags]
#
# If DATABASE_URL is already set, this script uses it and does not start Docker.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"

export AGENT_MESH_REAL_E2E=1

if [[ -n "${DATABASE_URL:-}" ]]; then
  exec go test -race -count=1 ./tests/e2e/real/... -v -timeout 20m "$@"
fi

if ! command -v docker >/dev/null 2>&1; then
  echo "error: docker is required when DATABASE_URL is not set" >&2
  exit 1
fi

name="agent-mesh-real-e2e-$$-$RANDOM"
cleanup() {
  docker rm -f "$name" >/dev/null 2>&1 || true
}
trap cleanup EXIT

docker run -d --rm --name "$name" \
  -e POSTGRES_USER=agent_mesh \
  -e POSTGRES_PASSWORD=agent_mesh \
  -e POSTGRES_DB=agent_mesh_e2e_admin \
  -p 127.0.0.1::5432 \
  pgvector/pgvector:0.8.7-pg16 >/dev/null

for _ in $(seq 1 60); do
  if docker exec "$name" pg_isready -U agent_mesh -d agent_mesh_e2e_admin >/dev/null 2>&1; then
    break
  fi
  sleep 1
done
if ! docker exec "$name" pg_isready -U agent_mesh -d agent_mesh_e2e_admin >/dev/null 2>&1; then
  echo "error: PostgreSQL did not become ready" >&2
  exit 1
fi

hostport="$(docker port "$name" 5432/tcp | head -n 1 | sed 's/.*://')"
if [[ -z "$hostport" ]]; then
  echo "error: could not resolve the published PostgreSQL port" >&2
  exit 1
fi

export DATABASE_URL="postgres://agent_mesh:agent_mesh@127.0.0.1:${hostport}/agent_mesh_e2e_admin?sslmode=disable"
go test -race -count=1 ./tests/e2e/real/... -v -timeout 20m "$@"
