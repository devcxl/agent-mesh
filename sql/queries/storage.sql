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
  AND workspace_id = $2
  AND deleted_at IS NULL;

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
  AND deleted_at IS NULL
FOR UPDATE;

-- name: MarkAttachmentVerified :one
UPDATE attachments
SET storage_object_id = $3,
    upload_status = 'verified',
    verified_at = now()
WHERE id = $1
  AND workspace_id = $2
  AND deleted_at IS NULL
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
      AND x.deleted_at IS NULL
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

-- name: ListAttachments :many
SELECT
    a.id,
    a.workspace_id,
    a.session_id,
    a.kind,
    a.filename,
    a.mime_type,
    a.size_bytes,
    a.sha256,
    a.storage_backend,
    a.storage_uri,
    a.storage_object_id,
    a.upload_status,
    a.metadata,
    a.verified_at,
    a.expires_at,
    a.created_at
FROM attachments a
WHERE a.workspace_id = sqlc.arg(workspace_id)
  AND a.deleted_at IS NULL
  AND (sqlc.narg(session_id)::uuid IS NULL OR a.session_id = sqlc.narg(session_id)::uuid)
  AND (
      sqlc.narg(task_id)::uuid IS NULL
      OR EXISTS (
          SELECT 1 FROM sessions s
          WHERE s.id = a.session_id
            AND s.task_id = sqlc.narg(task_id)::uuid
      )
      OR EXISTS (
          SELECT 1
          FROM message_blocks mb
          JOIN messages m ON m.id = mb.message_id
          JOIN sessions s2 ON s2.id = m.session_id
          WHERE mb.attachment_id = a.id
            AND s2.task_id = sqlc.narg(task_id)::uuid
      )
  )
  AND (sqlc.narg(kind)::text IS NULL OR a.kind = sqlc.narg(kind)::text)
  AND (sqlc.narg(upload_status)::text IS NULL OR a.upload_status = sqlc.narg(upload_status)::text)
  AND (
      sqlc.narg(cursor_created_at)::timestamptz IS NULL
      OR (a.created_at, a.id) < (sqlc.narg(cursor_created_at)::timestamptz, sqlc.narg(cursor_id)::uuid)
  )
ORDER BY a.created_at DESC, a.id DESC
LIMIT sqlc.arg(page_size)::int;

-- name: CountAttachments :one
SELECT count(*)::bigint
FROM attachments a
WHERE a.workspace_id = sqlc.arg(workspace_id)
  AND a.deleted_at IS NULL
  AND (sqlc.narg(session_id)::uuid IS NULL OR a.session_id = sqlc.narg(session_id)::uuid)
  AND (
      sqlc.narg(task_id)::uuid IS NULL
      OR EXISTS (
          SELECT 1 FROM sessions s
          WHERE s.id = a.session_id
            AND s.task_id = sqlc.narg(task_id)::uuid
      )
      OR EXISTS (
          SELECT 1
          FROM message_blocks mb
          JOIN messages m ON m.id = mb.message_id
          JOIN sessions s2 ON s2.id = m.session_id
          WHERE mb.attachment_id = a.id
            AND s2.task_id = sqlc.narg(task_id)::uuid
      )
  )
  AND (sqlc.narg(kind)::text IS NULL OR a.kind = sqlc.narg(kind)::text)
  AND (sqlc.narg(upload_status)::text IS NULL OR a.upload_status = sqlc.narg(upload_status)::text);

-- name: GetAttachmentForDelete :one
SELECT
    id,
    workspace_id,
    session_id,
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
    expires_at,
    created_at,
    deleted_at
FROM attachments
WHERE id = $1
  AND workspace_id = $2
FOR UPDATE;

-- name: TombstoneAttachment :one
WITH target AS (
    SELECT storage_object_id
    FROM attachments
    WHERE id = $1
      AND workspace_id = $2
      AND deleted_at IS NULL
    FOR UPDATE
)
UPDATE attachments a
SET deleted_at = now(),
    storage_object_id = NULL
FROM target
WHERE a.id = $1
  AND a.workspace_id = $2
RETURNING target.storage_object_id AS released_object_id;

-- name: GetAttachmentStorageUsage :one
SELECT
    COALESCE(sum(size_bytes), 0)::bigint AS total_bytes,
    count(*) FILTER (WHERE upload_status = 'verified')::bigint AS verified_count,
    count(*) FILTER (WHERE upload_status IN ('pending', 'uploaded'))::bigint AS pending_count
FROM attachments
WHERE workspace_id = $1
  AND deleted_at IS NULL
  AND upload_status IN ('pending', 'uploaded', 'verified')
  AND (sqlc.narg(exclude_attachment_id)::uuid IS NULL OR id <> sqlc.narg(exclude_attachment_id)::uuid);

-- name: GetWorkspaceStorageSettings :one
SELECT settings
FROM workspaces
WHERE id = $1;

-- name: GetStorageObjectForCleanup :one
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
  AND workspace_id = $2
FOR UPDATE;

-- name: MarkStorageObjectDeletedIfUnreferenced :execrows
UPDATE storage_objects
SET gc_status = 'deleted',
    pending_delete_at = NULL
WHERE id = $1
  AND workspace_id = $2
  AND ref_count = 0;
