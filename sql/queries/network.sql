-- Network, WireGuard Star Relay, Enrollment & Device Endpoints queries.

-- name: CreateEnrollmentToken :one
INSERT INTO enrollment_tokens (
    token_hash,
    acl_role,
    note,
    created_by_device_id,
    created_by_user_id,
    target_user_id,
    workspace_ids,
    expires_at
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8
)
RETURNING *;

-- name: GetEnrollmentTokenByHashForUpdate :one
SELECT *
FROM enrollment_tokens
WHERE token_hash = $1
FOR UPDATE;

-- name: MarkEnrollmentTokenUsed :one
UPDATE enrollment_tokens
SET used_at = now(),
    used_by_device_id = $2
WHERE id = $1
  AND used_at IS NULL
  AND expires_at > now()
RETURNING *;

-- name: GetDeviceByID :one
SELECT *
FROM devices
WHERE id = $1;

-- name: GetDeviceByIDForUpdate :one
SELECT *
FROM devices
WHERE id = $1
FOR UPDATE;

-- name: GetDeviceByFingerprintForUpdate :one
SELECT *
FROM devices
WHERE device_fingerprint = $1
FOR UPDATE;

-- name: GetDeviceByWGIP :one
SELECT *
FROM devices
WHERE wg_ip = $1
  AND status <> 'revoked';

-- name: ListAllocatedWGIPs :many
SELECT wg_ip
FROM devices
WHERE wg_ip IS NOT NULL
ORDER BY wg_ip ASC;

-- name: ListActiveWGPeers :many
SELECT *
FROM devices
WHERE wg_ip IS NOT NULL
  AND wg_public_key IS NOT NULL
  AND status <> 'revoked'
ORDER BY wg_ip ASC;

-- name: ListDevicesByWorkspace :many
SELECT d.*
FROM devices d
INNER JOIN device_workspaces dw ON dw.device_id = d.id
WHERE dw.workspace_id = $1
ORDER BY d.created_at ASC;

-- name: InsertDevice :one
INSERT INTO devices (
    device_fingerprint,
    name,
    device_type,
    acl_role,
    wg_ip,
    wg_public_key,
    os_info,
    capabilities,
    status,
    last_seen_at,
    owner_user_id,
    protocol_version,
    supported_builtin_keys
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13
)
RETURNING *;

-- name: UpdateDeviceEnrollment :one
UPDATE devices
SET name                   = $2,
    device_type            = $3,
    acl_role               = $4,
    wg_ip                  = $5,
    wg_public_key          = $6,
    os_info                = $7,
    capabilities           = $8,
    status                 = $9,
    last_seen_at           = $10,
    owner_user_id          = COALESCE($11, owner_user_id),
    auth_token_version     = auth_token_version + 1,
    protocol_version       = $12,
    supported_builtin_keys = $13
WHERE id = $1
RETURNING *;

-- name: UpdateDeviceWGHandshake :exec
UPDATE devices
SET wg_last_handshake_at = $2,
    last_seen_at         = GREATEST(COALESCE(last_seen_at, $2), $2),
    status               = CASE WHEN status = 'offline' THEN 'online' ELSE status END
WHERE wg_public_key = $1
  AND status <> 'revoked';

-- name: RevokeDeviceByID :one
UPDATE devices
SET status             = 'revoked',
    auth_token_version = auth_token_version + 1
WHERE id = $1
RETURNING *;

-- name: UpsertDeviceWorkspace :one
INSERT INTO device_workspaces (
    device_id,
    workspace_id,
    access_mode,
    granted_by_user_id
) VALUES (
    $1, $2, $3, $4
)
ON CONFLICT (device_id, workspace_id) DO UPDATE
SET access_mode        = EXCLUDED.access_mode,
    granted_by_user_id = COALESCE(EXCLUDED.granted_by_user_id, device_workspaces.granted_by_user_id)
RETURNING *;

-- name: DeleteDeviceWorkspace :exec
DELETE FROM device_workspaces
WHERE device_id = $1
  AND workspace_id = $2;

-- name: ListDeviceWorkspacesByDevice :many
SELECT *
FROM device_workspaces
WHERE device_id = $1
ORDER BY created_at ASC;

-- name: ListDeviceWorkspacesByWorkspace :many
SELECT *
FROM device_workspaces
WHERE workspace_id = $1
ORDER BY created_at ASC;

-- name: UpsertDeviceEndpoint :one
INSERT INTO device_endpoints (
    device_id,
    service_type,
    protocol,
    port,
    base_path,
    auth_secret_id,
    capabilities,
    health_status
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8
)
ON CONFLICT (device_id, port, base_path) DO UPDATE
SET service_type   = EXCLUDED.service_type,
    protocol       = EXCLUDED.protocol,
    auth_secret_id = EXCLUDED.auth_secret_id,
    capabilities   = EXCLUDED.capabilities,
    health_status  = EXCLUDED.health_status
RETURNING *;

-- name: ListDeviceEndpointsByDevice :many
SELECT *
FROM device_endpoints
WHERE device_id = $1
ORDER BY port ASC, base_path ASC;

-- name: ListActiveMeshEndpoints :many
SELECT
    de.id,
    de.device_id,
    d.wg_ip,
    d.acl_role,
    de.service_type,
    de.protocol,
    de.port,
    de.base_path,
    de.health_status
FROM device_endpoints de
INNER JOIN devices d ON d.id = de.device_id
WHERE d.status <> 'revoked'
  AND d.wg_ip IS NOT NULL
ORDER BY d.wg_ip ASC, de.port ASC;
