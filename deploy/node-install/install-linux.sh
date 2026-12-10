#!/usr/bin/env bash
# Install agent-node as a hardened systemd service on Linux.
#
# Usage:
#   sudo ./install-linux.sh [/path/to/agent-node]
#
# No secrets are embedded. The device token is expected in
# /etc/agent-node/token (0600, owned by the service account) at runtime.
set -euo pipefail

BIN_SOURCE="${1:-./agent-node}"
BIN_DEST="/usr/local/bin/agent-node"
SERVICE_USER="agent-mesh-node"
SERVICE_GROUP="agent-mesh-node"
CONFIG_DIR="/etc/agent-node"
STATE_DIR="/var/lib/agent-node"
RUNTIME_DIR="/run/agent-node"
UNIT_SOURCE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/agent-node.service"
UNIT_DEST="/etc/systemd/system/agent-node.service"

if [[ "${EUID}" -ne 0 ]]; then
  echo "install-linux.sh: must run as root" >&2
  exit 1
fi
if [[ ! -f "${BIN_SOURCE}" ]]; then
  echo "install-linux.sh: binary not found: ${BIN_SOURCE}" >&2
  exit 1
fi
if [[ ! -f "${UNIT_SOURCE}" ]]; then
  echo "install-linux.sh: unit file not found: ${UNIT_SOURCE}" >&2
  exit 1
fi

if ! getent group "${SERVICE_GROUP}" >/dev/null; then
  groupadd --system "${SERVICE_GROUP}"
fi
if ! id -u "${SERVICE_USER}" >/dev/null 2>&1; then
  useradd --system --gid "${SERVICE_GROUP}" --home-dir "${STATE_DIR}" \
    --no-create-home --shell /usr/sbin/nologin "${SERVICE_USER}"
fi

install -d -m 0755 -o root -g root /usr/local/bin
install -d -m 0750 -o root -g "${SERVICE_GROUP}" "${CONFIG_DIR}"
install -d -m 0700 -o "${SERVICE_USER}" -g "${SERVICE_GROUP}" "${STATE_DIR}"
install -d -m 0700 -o "${SERVICE_USER}" -g "${SERVICE_GROUP}" "${RUNTIME_DIR}"

install -m 0755 -o root -g root "${BIN_SOURCE}" "${BIN_DEST}"
install -m 0644 -o root -g root "${UNIT_SOURCE}" "${UNIT_DEST}"

# Runtime environment (non-secret). Secrets go in separate 0600 files.
if [[ ! -f "${CONFIG_DIR}/node.env" ]]; then
  cat >"${CONFIG_DIR}/node.env" <<'EOF'
# agent-node non-secret runtime environment.
# Adjust these placeholders for your deployment.
# The internal plane (10.66.0.1:7443) is plaintext h2c over WireGuard, so the
# scheme must be http://. The public 443 plane is HTTPS and is used only for
# enrollment and the optional AGENT_MESH_FALLBACK_URL.
AGENT_MESH_HUB_URL=http://10.66.0.1:7443
AGENT_MESH_WORKSPACE_ID=00000000-0000-0000-0000-000000000000
AGENT_MESH_SESSION_ID=00000000-0000-0000-0000-000000000000
AGENT_MESH_WORKTREE_ID=00000000-0000-0000-0000-000000000000
AGENT_MESH_WORKTREE_DIR=/srv/agent-worktrees/example
AGENT_MESH_STATE_DIR=/var/lib/agent-node
AGENT_MESH_NODE_SOCKET=/run/agent-node/agent-node.sock
AGENT_MESH_TOKEN_FILE=/etc/agent-node/token
AGENT_MESH_PROTOCOL_VERSION=v1
EOF
  chmod 0640 "${CONFIG_DIR}/node.env"
  chgrp "${SERVICE_GROUP}" "${CONFIG_DIR}/node.env"
fi

if [[ ! -f "${CONFIG_DIR}/token" ]]; then
  install -m 0600 -o "${SERVICE_USER}" -g "${SERVICE_GROUP}" /dev/null "${CONFIG_DIR}/token"
fi

# The node reads the token file as-is; require 0600 before anyone starts it.
TOKEN_MODE="$(stat -c '%a' "${CONFIG_DIR}/token")"
TOKEN_OWNER="$(stat -c '%U' "${CONFIG_DIR}/token")"
if [[ "${TOKEN_MODE}" != "600" || "${TOKEN_OWNER}" != "${SERVICE_USER}" ]]; then
  echo "install-linux.sh: fixing ${CONFIG_DIR}/token permissions (was ${TOKEN_OWNER} ${TOKEN_MODE})" >&2
  chown "${SERVICE_USER}:${SERVICE_GROUP}" "${CONFIG_DIR}/token"
  chmod 0600 "${CONFIG_DIR}/token"
fi

warn_bubblewrap_conflict() {
  if ! command -v bwrap >/dev/null 2>&1; then
    echo "install-linux.sh: bubblewrap (bwrap) not found; sandboxed Linux execution will be unavailable." >&2
    return
  fi
  local userns=1
  if [[ -r /proc/sys/kernel/unprivileged_userns_clone ]]; then
    userns="$(cat /proc/sys/kernel/unprivileged_userns_clone)"
  elif [[ -r /proc/sys/user/max_user_namespaces ]]; then
    [[ "$(cat /proc/sys/user/max_user_namespaces)" -gt 0 ]] || userns=0
  fi
  if [[ "${userns}" = "0" ]]; then
    echo "install-linux.sh: WARNING unprivileged user namespaces are disabled." >&2
    echo "  agent-node.service sets NoNewPrivileges + an empty CapabilityBoundingSet," >&2
    echo "  so a setuid bwrap cannot create the sandbox. Enable unprivileged userns" >&2
    echo "  (sysctl kernel.unprivileged_userns_clone=1) or relax those unit settings." >&2
  fi
}

warn_bubblewrap_conflict

systemctl daemon-reload
# Enable only: the service config still has placeholder IDs and an empty token.
# Starting now would crash-loop every 5s (see RestartSec above).
systemctl enable agent-node.service

echo "agent-node installed but NOT started."
echo "  1. Set real values in ${CONFIG_DIR}/node.env"
echo "  2. Write the device token to ${CONFIG_DIR}/token (mode 0600, owner ${SERVICE_USER})"
echo "  3. Add the worktree path to ReadWritePaths in ${UNIT_DEST}"
echo "  4. systemctl daemon-reload && systemctl start agent-node"
echo "     (one process per session; see docs/ops/self-hosting.md §4.5)"
