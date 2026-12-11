-- ============================================================================
-- 00011: Tagging policy revisioning, operator instructions and forced re-run.
--
-- The canonical workspace-scoped policy table already exists as
-- tag_classification_policies (00003, extended by 00005/00008): one row per
-- workspace, RLS FORCE enabled, composite (id, workspace_id) FK target and the
-- immutable workspace trigger. This migration evolves that table rather than
-- introducing a duplicate "tagging_policies" table:
--
--   * version             monotonic revision used by API optimistic concurrency
--                         and by the worker's short-lived policy cache;
--   * custom_instructions operator guidance stored with the policy (renamed
--                         from the never-populated prompt_template column). The
--                         v1 snapshot hash covers it, so changing it makes
--                         in-flight runs stale instead of silently reusing them.
--
-- It also extends enqueue_tag_classification_run with an explicit force flag.
-- Force bypasses only the trigger_events allow-list (manual reclassification);
-- archived-task and disabled-policy guards still apply. The additional argument
-- carries a default so every existing 3-argument caller keeps working.
-- ============================================================================

-- +goose Up

ALTER TABLE tag_classification_policies
    RENAME COLUMN prompt_template TO custom_instructions;

ALTER TABLE tag_classification_policies
    ALTER COLUMN custom_instructions SET DEFAULT '',
    ADD COLUMN version INTEGER NOT NULL DEFAULT 1 CHECK (version >= 1);

UPDATE tag_classification_policies
SET custom_instructions = ''
WHERE custom_instructions IS NULL;

ALTER TABLE tag_classification_policies
    ALTER COLUMN custom_instructions SET NOT NULL;

-- The v1 snapshot hashes to_jsonb(policy), so adding version and renaming
-- prompt_template changes every pre-00011 input hash. Active runs built under
-- the old hash can never complete without being marked stale, so settle them
-- explicitly with a re-entry hint instead of letting workers burn attempts.
UPDATE tag_classification_runs
SET status = 'skipped',
    finished_at = now(),
    claim_token = NULL,
    claim_expires_at = NULL,
    error_code = 'policy_schema_revision_requires_reentry',
    error = '00011 changed the policy snapshot hash; enqueue or ReclassifyTask again'
WHERE status IN ('queued', 'running');

-- Recreate with an extra force argument. DROP is required because PostgreSQL
-- cannot change a function signature with CREATE OR REPLACE.
DROP FUNCTION IF EXISTS enqueue_tag_classification_run(uuid, text, integer);
DROP FUNCTION IF EXISTS enqueue_tag_classification_run(uuid, text, integer, boolean);

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION enqueue_tag_classification_run(
    p_task_id UUID,
    p_trigger_event TEXT,
    p_max_attempts INTEGER,
    p_force BOOLEAN
) RETURNS UUID
LANGUAGE plpgsql
SET search_path = public, pg_temp
AS $$
DECLARE
    v_policy_id    UUID;
    v_workspace_id UUID;
    v_snapshot     JSONB;
    v_input_hash   TEXT;
    v_run_id       UUID;
BEGIN
    IF p_trigger_event IS NULL OR btrim(p_trigger_event) = '' THEN
        RAISE EXCEPTION 'p_trigger_event must not be empty' USING ERRCODE = '22023';
    END IF;
    IF p_max_attempts IS NULL OR p_max_attempts NOT BETWEEN 1 AND 20 THEN
        RAISE EXCEPTION 'p_max_attempts must be between 1 and 20' USING ERRCODE = '22023';
    END IF;
    IF p_force IS NULL THEN
        p_force := false;
    END IF;

    SELECT p.id, b.workspace_id, tag_classification_input_snapshot(t.id, p.id)
    INTO v_policy_id, v_workspace_id, v_snapshot
    FROM tasks t
    JOIN task_boards b ON b.id = t.board_id
    JOIN tag_classification_policies p ON p.workspace_id = b.workspace_id
    WHERE t.id = p_task_id
      AND t.archived_at IS NULL
      AND p.is_enabled
      AND (p_force OR p_trigger_event = ANY (p.trigger_events))
    LIMIT 1;

    IF NOT FOUND OR v_snapshot IS NULL THEN
        RETURN NULL;
    END IF;

    v_input_hash := encode(sha256(convert_to(v_snapshot::text, 'UTF8')), 'hex');

    INSERT INTO tag_classification_runs (
        policy_id, task_id, workspace_id, status, input_hash, input_snapshot,
        input_hash_version, attempt_count, max_attempts
    ) VALUES (
        v_policy_id, p_task_id, v_workspace_id, 'queued', v_input_hash, v_snapshot,
        1, 0, p_max_attempts
    )
    ON CONFLICT (task_id, input_hash) WHERE input_hash_version = 1
    DO UPDATE SET input_hash_version = EXCLUDED.input_hash_version
    RETURNING id INTO v_run_id;

    RETURN v_run_id;
END $$;
-- +goose StatementEnd

-- Compatibility overload for the 00007 contract and any pre-00011 callers.
-- It forwards to the force-aware implementation with force=false.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION enqueue_tag_classification_run(
    p_task_id UUID,
    p_trigger_event TEXT DEFAULT 'task.updated',
    p_max_attempts INTEGER DEFAULT 3
) RETURNS UUID
LANGUAGE sql
SET search_path = public, pg_temp
AS $$
    SELECT enqueue_tag_classification_run($1, $2, $3, false);
$$;
-- +goose StatementEnd

-- +goose Down

DROP FUNCTION IF EXISTS enqueue_tag_classification_run(uuid, text, integer);
DROP FUNCTION IF EXISTS enqueue_tag_classification_run(uuid, text, integer, boolean);

-- Restore the 00007 3-argument contract (force did not exist).
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION enqueue_tag_classification_run(
    p_task_id UUID,
    p_trigger_event TEXT DEFAULT 'task.updated',
    p_max_attempts INTEGER DEFAULT 3
) RETURNS UUID
LANGUAGE plpgsql
SET search_path = public, pg_temp
AS $$
DECLARE
    v_policy_id    UUID;
    v_workspace_id UUID;
    v_snapshot     JSONB;
    v_input_hash   TEXT;
    v_run_id       UUID;
BEGIN
    IF p_trigger_event IS NULL OR btrim(p_trigger_event) = '' THEN
        RAISE EXCEPTION 'p_trigger_event must not be empty' USING ERRCODE = '22023';
    END IF;
    IF p_max_attempts IS NULL OR p_max_attempts NOT BETWEEN 1 AND 20 THEN
        RAISE EXCEPTION 'p_max_attempts must be between 1 and 20' USING ERRCODE = '22023';
    END IF;

    SELECT p.id, b.workspace_id, tag_classification_input_snapshot(t.id, p.id)
    INTO v_policy_id, v_workspace_id, v_snapshot
    FROM tasks t
    JOIN task_boards b ON b.id = t.board_id
    JOIN tag_classification_policies p ON p.workspace_id = b.workspace_id
    WHERE t.id = p_task_id
      AND t.archived_at IS NULL
      AND p.is_enabled
      AND p_trigger_event = ANY (p.trigger_events)
    LIMIT 1;

    IF NOT FOUND OR v_snapshot IS NULL THEN
        RETURN NULL;
    END IF;

    v_input_hash := encode(sha256(convert_to(v_snapshot::text, 'UTF8')), 'hex');

    INSERT INTO tag_classification_runs (
        policy_id, task_id, workspace_id, status, input_hash, input_snapshot,
        input_hash_version, attempt_count, max_attempts
    ) VALUES (
        v_policy_id, p_task_id, v_workspace_id, 'queued', v_input_hash, v_snapshot,
        1, 0, p_max_attempts
    )
    ON CONFLICT (task_id, input_hash) WHERE input_hash_version = 1
    DO UPDATE SET input_hash_version = EXCLUDED.input_hash_version
    RETURNING id INTO v_run_id;

    RETURN v_run_id;
END $$;
-- +goose StatementEnd

ALTER TABLE tag_classification_policies
    DROP CONSTRAINT IF EXISTS tag_classification_policies_version_check,
    DROP COLUMN IF EXISTS version;

ALTER TABLE tag_classification_policies
    ALTER COLUMN custom_instructions DROP NOT NULL,
    ALTER COLUMN custom_instructions DROP DEFAULT;

ALTER TABLE tag_classification_policies
    RENAME COLUMN custom_instructions TO prompt_template;
