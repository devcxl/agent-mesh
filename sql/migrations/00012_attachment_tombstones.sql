-- ============================================================================
-- 00012: Attachment tombstones for DeleteAttachment
--
-- DeleteAttachment must be idempotent and must not physically remove a row that
-- a live message_blocks row still references. A tombstone (deleted_at) keeps the
-- row addressable for FK integrity and replay, while:
--   * ListAttachments / GetStorageUsage / CreateDownloadURL ignore tombstones;
--   * quota accounting counts only deleted_at IS NULL rows;
--   * the storage_objects ref-count trigger sees the storage_object_id becoming
--     NULL and releases the blob for GC.
--
-- The index order matches ListAttachments ordering (created_at DESC, id DESC)
-- so pagination stays index-backed and stable under concurrent inserts.
-- ============================================================================

-- +goose Up

ALTER TABLE attachments
    ADD COLUMN deleted_at TIMESTAMPTZ;

CREATE INDEX idx_attachments_live_ws_created
    ON attachments (workspace_id, created_at DESC, id DESC)
    WHERE deleted_at IS NULL;

CREATE INDEX idx_attachments_live_ws_session_created
    ON attachments (workspace_id, session_id, created_at DESC, id DESC)
    WHERE deleted_at IS NULL AND session_id IS NOT NULL;

CREATE INDEX idx_attachments_live_status
    ON attachments (workspace_id, upload_status)
    WHERE deleted_at IS NULL;

-- +goose Down

DROP INDEX IF EXISTS idx_attachments_live_status;
DROP INDEX IF EXISTS idx_attachments_live_ws_session_created;
DROP INDEX IF EXISTS idx_attachments_live_ws_created;

ALTER TABLE attachments
    DROP COLUMN IF EXISTS deleted_at;
