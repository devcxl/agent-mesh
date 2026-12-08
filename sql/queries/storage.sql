-- name: LockStorageObjectByHash :one
SELECT
    id,
    workspace_id,
    storage_backend,
    sha256,
    size_bytes,
    storage_uri,
    ref_count,
    gc_status,
    pending_delete_at,
    created_at,
    updated_at
FROM storage_objects
WHERE workspace_id = $1
  AND storage_backend = $2
  AND sha256 = $3
FOR UPDATE;

-- name: UpsertStorageObjectActive :one
INSERT INTO storage_objects (
    workspace_id,
    storage_backend,
    sha256,
    size_bytes,
    storage_uri,
    ref_count,
    gc_status,
    pending_delete_at
) VALUES (
    $1, $2, $3, $4, $5, 0, 'active', NULL
)
ON CONFLICT (workspace_id, storage_backend, sha256) DO UPDATE
SET size_bytes = EXCLUDED.size_bytes,
    storage_uri = EXCLUDED.storage_uri,
    gc_status = 'active',
    pending_delete_at = NULL
RETURNING
    id,
    workspace_id,
    storage_backend,
    sha256,
    size_bytes,
    storage_uri,
    ref_count,
    gc_status,
    pending_delete_at,
    created_at,
    updated_at;

-- name: GetStorageObjectByID :one
SELECT
    id,
    workspace_id,
    storage_backend,
    sha256,
    size_bytes,
    storage_uri,
    ref_count,
    gc_status,
    pending_delete_at,
    created_at,
    updated_at
FROM storage_objects
WHERE id = $1
  AND workspace_id = $2;

-- name: CreateAttachment :one
INSERT INTO attachments (
    workspace_id,
    session_id,
    uploaded_by_device_id,
    uploaded_by_user_id,
    kind,
    filename,
    mime_type,
    size_bytes,
    sha256,
    storage_backend,
    storage_uri,
    storage_object_id,
    upload_status,
    metadata,
    verified_at,
    expires_at
) VALUES (
    $1, $2, $3, $4,
    $5, $6, $7, $8, $9,
    $10, $11, $12,
    $13, $14, $15, $16
)
RETURNING
    id,
    workspace_id,
    session_id,
    uploaded_by_device_id,
    kind,
    filename,
    mime_type,
    size_bytes,
    sha256,
    storage_backend,
    storage_uri,
    metadata,
    expires_at,
    created_at,
    storage_object_id,
    upload_status,
    verified_at,
    uploaded_by_user_id;

-- name: GetAttachmentByID :one
SELECT
    id,
    workspace_id,
    session_id,
    uploaded_by_device_id,
    kind,
    filename,
    mime_type,
    size_bytes,
    sha256,
    storage_backend,
    storage_uri,
    metadata,
    expires_at,
    created_at,
    storage_object_id,
    upload_status,
    verified_at,
    uploaded_by_user_id
FROM attachments
WHERE id = $1
  AND workspace_id = $2;

-- name: GetAttachmentForUpdate :one
SELECT
    id,
    workspace_id,
    session_id,
    uploaded_by_device_id,
    kind,
    filename,
    mime_type,
    size_bytes,
    sha256,
    storage_backend,
    storage_uri,
    metadata,
    expires_at,
    created_at,
    storage_object_id,
    upload_status,
    verified_at,
    uploaded_by_user_id
FROM attachments
WHERE id = $1
  AND workspace_id = $2
FOR UPDATE;

-- name: MarkAttachmentVerified :one
UPDATE attachments
SET storage_object_id = $3,
    upload_status = 'verified',
    verified_at = now()
WHERE id = $1
  AND workspace_id = $2
RETURNING
    id,
    workspace_id,
    session_id,
    uploaded_by_device_id,
    kind,
    filename,
    mime_type,
    size_bytes,
    sha256,
    storage_backend,
    storage_uri,
    metadata,
    expires_at,
    created_at,
    storage_object_id,
    upload_status,
    verified_at,
    uploaded_by_user_id;

-- name: MarkAttachmentFailed :exec
UPDATE attachments
SET upload_status = 'failed'
WHERE id = $1
  AND workspace_id = $2
  AND upload_status IN ('pending', 'uploaded');

-- name: DeleteAttachment :execrows
DELETE FROM attachments
WHERE id = $1
  AND workspace_id = $2;

-- name: SweepExpiredPendingAttachments :many
UPDATE attachments a
SET upload_status = 'failed'
WHERE a.id IN (
    SELECT x.id
    FROM attachments x
    WHERE x.upload_status = 'pending'
      AND x.expires_at IS NOT NULL
      AND x.expires_at < $1
    ORDER BY x.expires_at, x.id
    FOR UPDATE SKIP LOCKED
    LIMIT $2
)
RETURNING a.id, a.workspace_id;

-- name: ListPendingDeleteStorageObjectIDs :many
SELECT id
FROM storage_objects
WHERE gc_status = 'pending_delete'
  AND ref_count = 0
  AND pending_delete_at IS NOT NULL
  AND pending_delete_at <= $1
ORDER BY pending_delete_at, id
LIMIT $2;

-- name: LockStorageObjectForDelete :one
SELECT
    id,
    workspace_id,
    storage_backend,
    sha256,
    size_bytes,
    storage_uri,
    ref_count,
    gc_status,
    pending_delete_at
FROM storage_objects
WHERE id = $1
  AND gc_status = 'pending_delete'
  AND ref_count = 0
FOR UPDATE SKIP LOCKED;

-- name: MarkStorageObjectDeleted :exec
UPDATE storage_objects
SET gc_status = 'deleted',
    pending_delete_at = NULL
WHERE id = $1;
