-- ============================================================================
-- Vault Secrets & Model Catalog Queries (Issue #9 / T2.2)
-- ============================================================================

-- name: CreateSecret :one
INSERT INTO secrets (
    id,
    workspace_id,
    name,
    secret_type,
    encrypted_value,
    iv_nonce,
    key_version,
    aad_version,
    expires_at,
    created_by_user_id
) VALUES (
    $1,
    $2,
    $3,
    $4,
    $5,
    $6,
    $7,
    $8,
    $9,
    $10
)
RETURNING
    id,
    workspace_id,
    name,
    secret_type,
    key_version,
    aad_version,
    expires_at,
    created_at,
    updated_at;

-- name: GetSecretMetadata :one
SELECT
    id,
    workspace_id,
    name,
    secret_type,
    key_version,
    aad_version,
    expires_at,
    created_at,
    updated_at
FROM secrets
WHERE id = $1;

-- name: GetSecretForDecrypt :one
SELECT
    id,
    workspace_id,
    name,
    secret_type,
    encrypted_value,
    iv_nonce,
    key_version,
    aad_version,
    expires_at,
    created_at,
    updated_at
FROM secrets
WHERE id = $1;

-- name: ListSecretsMetadata :many
SELECT
    id,
    workspace_id,
    name,
    secret_type,
    key_version,
    aad_version,
    expires_at,
    created_at,
    updated_at
FROM secrets
WHERE (sqlc.narg(workspace_id)::uuid IS NULL OR workspace_id = sqlc.narg(workspace_id)::uuid)
ORDER BY name ASC, created_at ASC, id ASC;

-- name: DeleteSecret :execrows
DELETE FROM secrets
WHERE id = $1
  AND (sqlc.narg(workspace_id)::uuid IS NULL OR workspace_id = sqlc.narg(workspace_id)::uuid);

-- name: ListSecretsForRotation :many
SELECT
    id,
    workspace_id,
    name,
    secret_type,
    encrypted_value,
    iv_nonce,
    key_version,
    aad_version
FROM secrets
WHERE key_version <> $1
ORDER BY created_at ASC, id ASC
FOR UPDATE;

-- name: UpdateSecretRotated :exec
UPDATE secrets
SET encrypted_value = $2,
    iv_nonce        = $3,
    key_version     = $4,
    aad_version     = $5
WHERE id = $1;

-- ============================================================================
-- Model Providers
-- ============================================================================

-- name: UpsertModelProviderByID :one
INSERT INTO model_providers (
    id,
    workspace_id,
    name,
    provider_type,
    base_url,
    secret_id,
    device_endpoint_id,
    extra_headers,
    is_enabled
) VALUES (
    $1,
    $2,
    $3,
    $4,
    $5,
    $6,
    $7,
    $8,
    $9
)
ON CONFLICT (id) DO UPDATE SET
    name               = EXCLUDED.name,
    provider_type      = EXCLUDED.provider_type,
    base_url           = EXCLUDED.base_url,
    secret_id          = EXCLUDED.secret_id,
    device_endpoint_id = EXCLUDED.device_endpoint_id,
    extra_headers      = EXCLUDED.extra_headers,
    is_enabled         = EXCLUDED.is_enabled
RETURNING
    id,
    workspace_id,
    name,
    provider_type,
    base_url,
    secret_id,
    device_endpoint_id,
    extra_headers,
    is_enabled,
    created_at,
    updated_at;

-- name: UpsertModelProviderByName :one
INSERT INTO model_providers (
    id,
    workspace_id,
    name,
    provider_type,
    base_url,
    secret_id,
    device_endpoint_id,
    extra_headers,
    is_enabled
) VALUES (
    $1,
    $2,
    $3,
    $4,
    $5,
    $6,
    $7,
    $8,
    $9
)
ON CONFLICT (workspace_id, name) DO UPDATE SET
    provider_type      = EXCLUDED.provider_type,
    base_url           = EXCLUDED.base_url,
    secret_id          = EXCLUDED.secret_id,
    device_endpoint_id = EXCLUDED.device_endpoint_id,
    extra_headers      = EXCLUDED.extra_headers,
    is_enabled         = EXCLUDED.is_enabled
RETURNING
    id,
    workspace_id,
    name,
    provider_type,
    base_url,
    secret_id,
    device_endpoint_id,
    extra_headers,
    is_enabled,
    created_at,
    updated_at;

-- name: GetModelProvider :one
SELECT
    id,
    workspace_id,
    name,
    provider_type,
    base_url,
    secret_id,
    device_endpoint_id,
    extra_headers,
    is_enabled,
    created_at,
    updated_at
FROM model_providers
WHERE id = $1;

-- name: ListModelProviders :many
SELECT
    id,
    workspace_id,
    name,
    provider_type,
    base_url,
    secret_id,
    device_endpoint_id,
    extra_headers,
    is_enabled,
    created_at,
    updated_at
FROM model_providers
WHERE (NOT @enabled_only::boolean OR is_enabled = true)
ORDER BY name ASC, id ASC;

-- name: DeleteModelProvider :execrows
DELETE FROM model_providers
WHERE id = $1;

-- ============================================================================
-- Models
-- ============================================================================

-- name: UpsertModelByID :one
INSERT INTO models (
    id,
    provider_id,
    model_code,
    display_name,
    context_window,
    max_output_tokens,
    capabilities,
    pricing_per_1m,
    is_enabled
) VALUES (
    $1,
    $2,
    $3,
    $4,
    $5,
    $6,
    $7,
    $8,
    $9
)
ON CONFLICT (id) DO UPDATE SET
    provider_id       = EXCLUDED.provider_id,
    model_code        = EXCLUDED.model_code,
    display_name      = EXCLUDED.display_name,
    context_window    = EXCLUDED.context_window,
    max_output_tokens = EXCLUDED.max_output_tokens,
    capabilities      = EXCLUDED.capabilities,
    pricing_per_1m    = EXCLUDED.pricing_per_1m,
    is_enabled        = EXCLUDED.is_enabled
RETURNING
    id,
    workspace_id,
    provider_id,
    model_code,
    display_name,
    context_window,
    max_output_tokens,
    capabilities,
    pricing_per_1m,
    is_enabled,
    created_at,
    updated_at;

-- name: UpsertModelByCode :one
INSERT INTO models (
    id,
    provider_id,
    model_code,
    display_name,
    context_window,
    max_output_tokens,
    capabilities,
    pricing_per_1m,
    is_enabled
) VALUES (
    $1,
    $2,
    $3,
    $4,
    $5,
    $6,
    $7,
    $8,
    $9
)
ON CONFLICT (provider_id, model_code) DO UPDATE SET
    display_name      = EXCLUDED.display_name,
    context_window    = EXCLUDED.context_window,
    max_output_tokens = EXCLUDED.max_output_tokens,
    capabilities      = EXCLUDED.capabilities,
    pricing_per_1m    = EXCLUDED.pricing_per_1m,
    is_enabled        = EXCLUDED.is_enabled
RETURNING
    id,
    workspace_id,
    provider_id,
    model_code,
    display_name,
    context_window,
    max_output_tokens,
    capabilities,
    pricing_per_1m,
    is_enabled,
    created_at,
    updated_at;

-- name: GetModel :one
SELECT
    id,
    workspace_id,
    provider_id,
    model_code,
    display_name,
    context_window,
    max_output_tokens,
    capabilities,
    pricing_per_1m,
    is_enabled,
    created_at,
    updated_at
FROM models
WHERE id = $1;

-- name: ListModels :many
SELECT
    id,
    workspace_id,
    provider_id,
    model_code,
    display_name,
    context_window,
    max_output_tokens,
    capabilities,
    pricing_per_1m,
    is_enabled,
    created_at,
    updated_at
FROM models
WHERE (sqlc.narg(provider_id)::uuid IS NULL OR provider_id = sqlc.narg(provider_id)::uuid)
  AND (NOT @enabled_only::boolean OR is_enabled = true)
ORDER BY model_code ASC, id ASC;

-- name: DeleteModel :execrows
DELETE FROM models
WHERE id = $1;
