-- ============================================================================
-- 00021: Durable memory embedding status
--
-- Until now `memories.embedding` was the only signal that a vector existed.
-- Persisting a candidate without a vector (provider outage, missing model
-- binding, wrong response shape) was silent and indistinguishable from
-- "not embedded yet", so admins could not see or repair the gap.
--
-- Status semantics (`memories.embedding_status`):
--   pending  - no vector yet; eligible for the re-embed backfill.
--   ready    - a vector is stored and bound to embedding_model_id/code.
--   failed   - the last embedding attempt failed; `embedding_error_redacted`
--              carries the bounded, redacted reason and `embedding_attempted_at`
--              records when it happened. Eligible for re-embed.
--   skipped  - embeddings are disabled in this Hub configuration, so extraction
--              intentionally persisted text only. No provider call was made.
--   stale    - a vector exists but is not bound to the currently configured
--              model (e.g. model rotation); eligible for re-embed.
--
-- Backfill: rows that already have a vector become `ready`; rows without one
-- stay `pending`. A Hub that runs without an embedding model marks *new*
-- writes `skipped`, but pre-existing NULL rows are left `pending` so enabling
-- embeddings later lets `AdminService.ReembedMemories` fill them. The migration
-- cannot know the runtime embedder configuration, so it never writes `skipped`.
--
-- RLS is unchanged: these columns live on `memories` and inherit its existing
-- workspace/global policies. Indexes are partial on active rows because only
-- active memories are retrievable or re-embedded.
-- ============================================================================

-- +goose Up

ALTER TABLE memories
    ADD COLUMN embedding_status TEXT NOT NULL DEFAULT 'pending',
    ADD COLUMN embedding_error_redacted TEXT NOT NULL DEFAULT '',
    ADD COLUMN embedding_attempted_at TIMESTAMPTZ,
    ADD CONSTRAINT chk_memories_embedding_status CHECK (embedding_status IN (
        'pending', 'ready', 'failed', 'skipped', 'stale'
    ));

UPDATE memories
SET embedding_status = 'ready'
WHERE embedding IS NOT NULL;

-- Re-embed selection: workspace-scoped active rows by status.
CREATE INDEX idx_memories_embedding_backfill
    ON memories (workspace_id, embedding_status)
    WHERE superseded_by_id IS NULL;

-- Model-rotation scan: find rows still bound to an older embedding_model_code.
CREATE INDEX idx_memories_embedding_model_status
    ON memories (embedding_model_code, embedding_status)
    WHERE superseded_by_id IS NULL;

-- +goose Down

DROP INDEX IF EXISTS idx_memories_embedding_model_status;
DROP INDEX IF EXISTS idx_memories_embedding_backfill;

ALTER TABLE memories
    DROP CONSTRAINT IF EXISTS chk_memories_embedding_status,
    DROP COLUMN IF EXISTS embedding_attempted_at,
    DROP COLUMN IF EXISTS embedding_error_redacted,
    DROP COLUMN IF EXISTS embedding_status;
