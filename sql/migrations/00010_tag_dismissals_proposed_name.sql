-- ============================================================================
-- 00010: Dismiss classifier suggestions that only carry a proposed tag name.
--
-- 00008 defined task_tag_dismissals as a (task_id, tag_id) negative-feedback row.
-- A classifier draft with allow_new_tag_suggestions has no task_tags row yet, so
-- tag_id NOT NULL made those rows impossible to dismiss and they reappeared on
-- every classification pass.
--
-- New contract: exactly one identity per dismissal.
--   * tag_id IS NOT NULL              -> existing vocabulary tag
--   * tag_id IS NULL, proposed_name   -> normalized (trimmed + lower-case) draft
--
-- Uniqueness/idempotency stays per task and target kind:
--   * unique (task_id, tag_id) WHERE tag_id IS NOT NULL
--   * unique (task_id, lower(proposed_name))
--         WHERE tag_id IS NULL AND proposed_name <> ''
--
-- The composite FKs, workspace-scoped RLS policies and workspace immutability
-- trigger from 00008 remain in force. A NULL tag_id simply bypasses the tag FK
-- while the task/workspace FK still scopes the row.
-- ============================================================================

-- +goose Up

ALTER TABLE task_tag_dismissals
    DROP CONSTRAINT IF EXISTS task_tag_dismissals_pkey,
    ALTER COLUMN tag_id DROP NOT NULL,
    ADD COLUMN proposed_name TEXT;

ALTER TABLE task_tag_dismissals
    ADD CONSTRAINT chk_task_tag_dismissals_identity
        CHECK ((tag_id IS NOT NULL) <> (proposed_name IS NOT NULL AND proposed_name <> '')),
    -- Store only the normalized form; direct SQL writers cannot smuggle in
    -- padding or a second case variant that defeats the functional unique index.
    ADD CONSTRAINT chk_task_tag_dismissals_proposed_name_normalized
        CHECK (
            proposed_name IS NULL
            OR (
                proposed_name = lower(btrim(proposed_name))
                AND char_length(proposed_name) <= 64
            )
        );

CREATE UNIQUE INDEX uq_task_tag_dismissals_task_tag
    ON task_tag_dismissals (task_id, tag_id)
    WHERE tag_id IS NOT NULL;

CREATE UNIQUE INDEX uq_task_tag_dismissals_task_proposed_name
    ON task_tag_dismissals (task_id, lower(proposed_name))
    WHERE tag_id IS NULL AND proposed_name <> '';

-- Supports workspace-scoped lookups in the suggestion listing without scanning
-- both identity kinds; the existing (workspace_id, tag_id) index still covers
-- tag-id rows.
CREATE INDEX idx_task_tag_dismissals_ws_proposed_name
    ON task_tag_dismissals (workspace_id, lower(proposed_name))
    WHERE tag_id IS NULL AND proposed_name <> '';

-- +goose Down

-- The 00008 shape cannot represent a proposed-name dismissal at all. Dropping
-- those rows is intentional: a rollback is a schema downgrade and loses the
-- feature's data rather than failing mid-transaction. Tag-id dismissals survive
-- unchanged.
DELETE FROM task_tag_dismissals WHERE tag_id IS NULL;

ALTER TABLE task_tag_dismissals
    DROP CONSTRAINT IF EXISTS chk_task_tag_dismissals_proposed_name_normalized,
    DROP CONSTRAINT IF EXISTS chk_task_tag_dismissals_identity;

DROP INDEX IF EXISTS idx_task_tag_dismissals_ws_proposed_name;
DROP INDEX IF EXISTS uq_task_tag_dismissals_task_proposed_name;
DROP INDEX IF EXISTS uq_task_tag_dismissals_task_tag;

ALTER TABLE task_tag_dismissals
    DROP COLUMN IF EXISTS proposed_name,
    ALTER COLUMN tag_id SET NOT NULL;

ALTER TABLE task_tag_dismissals
    ADD CONSTRAINT task_tag_dismissals_pkey PRIMARY KEY (task_id, tag_id);
