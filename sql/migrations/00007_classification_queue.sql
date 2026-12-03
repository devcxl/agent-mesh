-- 00007: classification queue idempotency, bounded recovery and CAS completion.
-- Depends on 00003 + 00005. Permanent v1 key (task_id, input_hash); legacy rows
-- are retained as skipped. No raw policy metadata; no advisory lock.

-- +goose Up
ALTER TABLE tag_classification_runs
    ADD COLUMN input_snapshot JSONB NOT NULL DEFAULT '{}',
    ADD COLUMN input_hash_version SMALLINT,
    ADD COLUMN attempt_count INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN max_attempts SMALLINT NOT NULL DEFAULT 3,
    ADD COLUMN claim_token UUID,
    ADD COLUMN claimed_by VARCHAR(128),
    ADD COLUMN claimed_at TIMESTAMPTZ,
    ADD COLUMN claim_expires_at TIMESTAMPTZ,
    ADD COLUMN error_code VARCHAR(64);

UPDATE tag_classification_runs
SET status      = 'skipped',
    finished_at = COALESCE(finished_at, now()),
    error_code  = 'legacy_queue_requires_reentry',
    error       = 'pre-00007 active run has no v1 snapshot; row retained and requires explicit re-entry'
WHERE status IN ('queued', 'running');

UPDATE tag_classification_runs
SET finished_at = COALESCE(finished_at, created_at)
WHERE status IN ('succeeded', 'failed', 'skipped')
  AND finished_at IS NULL;

-- Only terminal legacy rows stay NULL; new rows default to v1. Active rows
-- without a version are forbidden by the constraint below.
ALTER TABLE tag_classification_runs
    ALTER COLUMN input_hash_version SET DEFAULT 1;

ALTER TABLE tag_classification_runs
    ADD CONSTRAINT chk_tag_classification_runs_attempts
        CHECK (attempt_count >= 0 AND attempt_count <= max_attempts AND max_attempts BETWEEN 1 AND 20),
    ADD CONSTRAINT chk_tag_classification_runs_hash_version
        CHECK (
            (input_hash_version IS NULL OR input_hash_version = 1)
            AND (status NOT IN ('queued', 'running') OR input_hash_version IS NOT NULL)
        ),
    ADD CONSTRAINT chk_tag_classification_runs_claim_state
        CHECK (status <> 'running' OR (
            claim_token IS NOT NULL AND claimed_by IS NOT NULL
            AND claimed_at IS NOT NULL AND claim_expires_at IS NOT NULL
        )),
    ADD CONSTRAINT chk_tag_classification_runs_expiry
        CHECK (claim_expires_at IS NULL OR claimed_at IS NULL OR claim_expires_at > claimed_at),
    ADD CONSTRAINT chk_tag_classification_runs_terminal_finished
        CHECK (status NOT IN ('succeeded', 'failed', 'skipped') OR finished_at IS NOT NULL);

-- Permanent key: identical v1 input can never create a second run, even after
-- a terminal failure. New content/policy/vocabulary produces a new hash.
CREATE UNIQUE INDEX uq_tag_classification_runs_v1_input
    ON tag_classification_runs (task_id, input_hash)
    WHERE input_hash_version = 1;

CREATE INDEX idx_tag_classification_runs_claim_expiry
    ON tag_classification_runs (claim_expires_at)
    WHERE status = 'running' AND claim_expires_at IS NOT NULL;

-- snapshot = {schema, task: actual content columns, policy: {hash + knobs},
--             vocabulary_hash}. policy_hash hashes the full policy row minus
-- timestamps but stores only the digest; prompt_template/output_schema/metadata
-- are never duplicated or sent to the provider by this layer.
-- input_hash = lower(hex(sha256(snapshot::text))).
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION tag_classification_input_snapshot(
    p_task_id UUID,
    p_policy_id UUID
) RETURNS JSONB
LANGUAGE sql
STABLE
SET search_path = public, pg_temp
AS $$
    SELECT jsonb_build_object(
        'schema', 'tag-classification-input.v1',
        'task', jsonb_build_object(
            'id', t.id,
            'workspace_id', b.workspace_id,
            'title', t.title,
            'description', COALESCE(t.description, ''),
            'column', jsonb_build_object('id', c.id, 'name', c.name, 'category', c.category),
            'priority', t.priority,
            'archived', t.archived_at IS NOT NULL
        ),
        'policy', jsonb_build_object(
            'id', p.id,
            'hash', encode(sha256(convert_to((to_jsonb(p) - 'created_at' - 'updated_at')::text, 'UTF8')), 'hex'),
            'classifier_kind', p.classifier_kind,
            'strategy', p.strategy,
            'model_id', p.model_id,
            'min_confidence', p.min_confidence,
            'max_tags', p.max_tags,
            'auto_apply', p.auto_apply,
            'allow_new_tag_suggestions', p.allow_new_tag_suggestions
        ),
        'vocabulary_hash', encode(sha256(convert_to(COALESCE((
            SELECT jsonb_agg(jsonb_build_object(
                'id', g.id, 'name', g.name, 'description', g.description,
                'parent_tag_id', g.parent_tag_id
            ) ORDER BY g.id)
            FROM task_tags g
            WHERE g.workspace_id = b.workspace_id AND NOT g.is_archived
        ), '[]'::jsonb)::text, 'UTF8')), 'hex')
    )
    FROM tasks t
    JOIN task_boards b ON b.id = t.board_id
    JOIN task_columns c ON c.id = t.column_id AND c.board_id = b.id
    JOIN tag_classification_policies p ON p.id = p_policy_id AND p.workspace_id = b.workspace_id
    WHERE t.id = p_task_id;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION tag_classification_input_hash(
    p_task_id UUID,
    p_policy_id UUID
) RETURNS TEXT
LANGUAGE sql
STABLE
SET search_path = public, pg_temp
AS $$
    SELECT encode(sha256(convert_to(tag_classification_input_snapshot(p_task_id, p_policy_id)::text, 'UTF8')), 'hex');
$$;
-- +goose StatementEnd

--    only to RETURNING the existing row; status/attempts are never reset.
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

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION reap_tag_classification_claims(
    p_limit INTEGER DEFAULT 100
) RETURNS VOID
LANGUAGE plpgsql
SET search_path = public, pg_temp
AS $$
BEGIN
    IF p_limit IS NULL OR p_limit < 1 OR p_limit > 1000 THEN
        RAISE EXCEPTION 'p_limit must be between 1 and 1000' USING ERRCODE = '22023';
    END IF;

    UPDATE tag_classification_runs r
    SET status = 'failed', finished_at = now(),
        claim_token = NULL, claim_expires_at = NULL,
        error_code = 'max_attempts_exhausted',
        error = 'classification claim expired after the maximum number of attempts'
    WHERE r.id IN (
        SELECT c.id FROM tag_classification_runs c
        WHERE c.status = 'running'
          AND c.claim_expires_at < clock_timestamp()
          AND c.attempt_count >= c.max_attempts
        ORDER BY c.created_at, c.id
        FOR UPDATE SKIP LOCKED
        LIMIT p_limit
    );

    UPDATE tag_classification_runs r
    SET status = 'queued', finished_at = NULL,
        claim_token = NULL, claim_expires_at = NULL,
        error_code = 'claim_expired_requeued',
        error = 'classification claim lease expired; requeued while attempts remain'
    WHERE r.id IN (
        SELECT c.id FROM tag_classification_runs c
        WHERE c.status = 'running'
          AND c.claim_expires_at < clock_timestamp()
          AND c.attempt_count < c.max_attempts
        ORDER BY c.claim_expires_at, c.id
        FOR UPDATE SKIP LOCKED
        LIMIT p_limit
    );
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION claim_tag_classification_runs(
    p_worker_id TEXT,
    p_batch_size INTEGER DEFAULT 1,
    p_lease_seconds INTEGER DEFAULT 300
) RETURNS SETOF tag_classification_runs
LANGUAGE plpgsql
SET search_path = public, pg_temp
AS $$
BEGIN
    IF p_worker_id IS NULL OR btrim(p_worker_id) = '' OR char_length(p_worker_id) > 128 THEN
        RAISE EXCEPTION 'p_worker_id must be a non-empty string up to 128 chars' USING ERRCODE = '22023';
    END IF;
    IF p_batch_size IS NULL OR p_batch_size < 1 OR p_batch_size > 100 THEN
        RAISE EXCEPTION 'p_batch_size must be between 1 and 100' USING ERRCODE = '22023';
    END IF;
    IF p_lease_seconds IS NULL OR p_lease_seconds < 1 OR p_lease_seconds > 86400 THEN
        RAISE EXCEPTION 'p_lease_seconds must be between 1 and 86400' USING ERRCODE = '22023';
    END IF;

    PERFORM reap_tag_classification_claims(p_batch_size);

    RETURN QUERY
    UPDATE tag_classification_runs r
    SET status = 'running',
        attempt_count = r.attempt_count + 1,
        claim_token = gen_random_uuid(),
        claimed_by = p_worker_id,
        claimed_at = clock_timestamp(),
        claim_expires_at = clock_timestamp() + make_interval(secs => p_lease_seconds),
        finished_at = NULL
    WHERE r.id IN (
        SELECT c.id FROM tag_classification_runs c
        WHERE (c.status = 'queued' AND c.attempt_count < c.max_attempts)
           OR (c.status = 'running' AND c.claim_expires_at < clock_timestamp()
               AND c.attempt_count < c.max_attempts)
        ORDER BY c.created_at, c.id
        FOR UPDATE SKIP LOCKED
        LIMIT p_batch_size
    )
    RETURNING *;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION fail_tag_classification_run(
    p_run_id UUID,
    p_claim_token UUID,
    p_error_code TEXT,
    p_error TEXT,
    p_retry BOOLEAN DEFAULT false
) RETURNS TEXT
LANGUAGE plpgsql
SET search_path = public, pg_temp
AS $$
DECLARE
    v_status TEXT;
BEGIN
    UPDATE tag_classification_runs r
    SET status = CASE WHEN p_retry AND r.attempt_count < r.max_attempts THEN 'queued' ELSE 'failed' END,
        finished_at = CASE WHEN p_retry AND r.attempt_count < r.max_attempts THEN NULL ELSE now() END,
        claim_token = NULL, claim_expires_at = NULL,
        error_code = COALESCE(NULLIF(btrim(p_error_code), ''), 'classification_worker_error'),
        error = p_error
    WHERE r.id = p_run_id
      AND r.status = 'running'
      AND r.claim_token = p_claim_token
      AND r.claim_expires_at > clock_timestamp()
    RETURNING r.status INTO v_status;

    RETURN v_status;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION complete_tag_classification_run(
    p_run_id UUID,
    p_claim_token UUID,
    p_suggestions JSONB DEFAULT '[]',
    p_applied_tag_ids UUID[] DEFAULT '{}',
    p_model_id UUID DEFAULT NULL,
    p_latency_ms INTEGER DEFAULT NULL,
    p_token_usage JSONB DEFAULT '{}'
) RETURNS TABLE (
    out_completed BOOLEAN,
    out_applied_tag_ids UUID[],
    out_task_event_id UUID
)
LANGUAGE plpgsql
SET search_path = public, pg_temp
AS $$
DECLARE
    v_task_id       UUID;
    v_policy_id     UUID;
    v_workspace_id  UUID;
    v_input_hash    TEXT;
    v_snapshot      JSONB;
    v_current_hash  TEXT;
    v_auto_apply    BOOLEAN;
    v_min_confidence NUMERIC(4,3);
    v_max_tags      INTEGER;
    v_applied       UUID[];
    v_applied_ids   UUID[];
    v_model_id      UUID;
    v_task_event_id UUID;
BEGIN
    IF p_latency_ms IS NOT NULL AND p_latency_ms < 0 THEN
        RAISE EXCEPTION 'p_latency_ms must be >= 0' USING ERRCODE = '22023';
    END IF;
    IF jsonb_typeof(p_suggestions) <> 'array' THEN
        RAISE EXCEPTION 'p_suggestions must be a JSON array' USING ERRCODE = '22023';
    END IF;
    IF p_token_usage IS NOT NULL AND jsonb_typeof(p_token_usage) <> 'object' THEN
        RAISE EXCEPTION 'p_token_usage must be a JSON object' USING ERRCODE = '22023';
    END IF;

    SELECT r.task_id, r.policy_id, r.workspace_id, r.input_hash, r.input_snapshot
    INTO v_task_id, v_policy_id, v_workspace_id, v_input_hash, v_snapshot
    FROM tag_classification_runs r
    WHERE r.id = p_run_id;

    IF NOT FOUND THEN
        RETURN QUERY SELECT false, '{}'::uuid[], NULL::uuid;
        RETURN;
    END IF;

    -- Prevent task/policy changes during the stale check and write.
    PERFORM 1 FROM tasks WHERE id = v_task_id FOR SHARE;
    PERFORM 1 FROM tag_classification_policies WHERE id = v_policy_id FOR SHARE;

    v_current_hash := tag_classification_input_hash(v_task_id, v_policy_id);
    IF v_current_hash IS DISTINCT FROM v_input_hash THEN
        UPDATE tag_classification_runs r
        SET status = 'skipped', finished_at = now(),
            claim_token = NULL, claim_expires_at = NULL,
            error_code = 'stale_input',
            error = 'task, policy or vocabulary changed before completion; result discarded'
        WHERE r.id = p_run_id AND r.status = 'running'
          AND r.claim_token = p_claim_token AND r.claim_expires_at > clock_timestamp();
        RETURN QUERY SELECT false, '{}'::uuid[], NULL::uuid;
        RETURN;
    END IF;

    v_applied := COALESCE(p_applied_tag_ids, '{}'::uuid[]);
    IF array_position(v_applied, NULL) IS NOT NULL THEN
        RAISE EXCEPTION 'p_applied_tag_ids must not contain NULL' USING ERRCODE = '22023';
    END IF;
    v_applied := ARRAY(SELECT DISTINCT x FROM unnest(v_applied) AS a(x) ORDER BY x);

    v_auto_apply := (v_snapshot #>> '{policy,auto_apply}')::boolean;
    v_min_confidence := (v_snapshot #>> '{policy,min_confidence}')::numeric(4,3);
    v_max_tags := (v_snapshot #>> '{policy,max_tags}')::integer;

    IF v_auto_apply IS FALSE AND cardinality(v_applied) > 0 THEN
        RAISE EXCEPTION 'run % has auto_apply=false; applied must be empty', p_run_id USING ERRCODE = '23514';
    END IF;
    IF cardinality(v_applied) > v_max_tags THEN
        RAISE EXCEPTION 'run % exceeds max_tags %', p_run_id, v_max_tags USING ERRCODE = '23514';
    END IF;
    -- Each applied id must be an active same-workspace tag AND have a matching
    -- suggestion with a real confidence in range. Applied confidence is never
    -- accepted from the caller; the link uses the suggestion value below.
    IF EXISTS (
        SELECT 1 FROM unnest(v_applied) AS a(tag_id)
        LEFT JOIN task_tags g
          ON g.id = a.tag_id AND g.workspace_id = v_workspace_id
        WHERE g.id IS NULL OR g.is_archived
           OR NOT EXISTS (
               SELECT 1 FROM jsonb_array_elements(p_suggestions) e
               WHERE jsonb_typeof(e) = 'object'
                 AND lower(COALESCE(e ->> 'tag_id', '')) = a.tag_id::text
                 AND (e ->> 'confidence') IS NOT NULL
                 AND (e ->> 'confidence')::numeric BETWEEN v_min_confidence AND 1
           )
    ) THEN
        RAISE EXCEPTION 'run % applied a tag without a matching suggestion/confidence', p_run_id USING ERRCODE = '23514';
    END IF;

    UPDATE tag_classification_runs r
    SET status = 'succeeded', suggestions = p_suggestions, applied_tag_ids = '{}'::uuid[],
        model_id = COALESCE(p_model_id, r.model_id),
        latency_ms = COALESCE(p_latency_ms, r.latency_ms),
        token_usage = COALESCE(p_token_usage, r.token_usage),
        error = NULL, error_code = NULL, finished_at = now(),
        claim_token = NULL, claim_expires_at = NULL
    WHERE r.id = p_run_id AND r.status = 'running'
      AND r.claim_token = p_claim_token AND r.claim_expires_at > clock_timestamp()
      AND tag_classification_input_hash(v_task_id, v_policy_id) = v_input_hash
    RETURNING r.model_id INTO v_model_id;

    IF NOT FOUND THEN
        UPDATE tag_classification_runs r
        SET status = 'skipped', finished_at = now(),
            claim_token = NULL, claim_expires_at = NULL,
            error_code = 'stale_input',
            error = 'input changed during completion CAS; result discarded'
        WHERE r.id = p_run_id AND r.status = 'running'
          AND r.claim_token = p_claim_token AND r.claim_expires_at > clock_timestamp();
        RETURN QUERY SELECT false, '{}'::uuid[], NULL::uuid;
        RETURN;
    END IF;

    WITH picked AS (
        SELECT DISTINCT ON (lower(e ->> 'tag_id'))
               (e ->> 'tag_id')::uuid AS tag_id,
               (e ->> 'confidence')::numeric(4,3) AS confidence,
               left(NULLIF(e ->> 'reason', ''), 500) AS reason
        FROM jsonb_array_elements(p_suggestions) e
        WHERE jsonb_typeof(e) = 'object'
          AND lower(COALESCE(e ->> 'tag_id', '')) IN (
              SELECT a.tag_id::text FROM unnest(v_applied) AS a(tag_id)
          )
          AND (e ->> 'confidence')::numeric BETWEEN v_min_confidence AND 1
        ORDER BY lower(e ->> 'tag_id'), (e ->> 'confidence')::numeric DESC
    ), inserted AS (
        INSERT INTO task_tag_links (
            task_id, tag_id, workspace_id, source, confidence, classifier_run_id, reason
        )
        SELECT v_task_id, a.tag_id, v_workspace_id, 'classifier',
               a.confidence, p_run_id, a.reason
        FROM picked a
        ON CONFLICT (task_id, tag_id) DO NOTHING
        RETURNING tag_id
    )
    SELECT COALESCE(array_agg(tag_id ORDER BY tag_id), '{}'::uuid[]) INTO v_applied_ids FROM inserted;

    UPDATE tag_classification_runs r SET applied_tag_ids = v_applied_ids WHERE r.id = p_run_id;

    IF cardinality(v_applied_ids) > 0 THEN
        INSERT INTO task_events (task_id, actor_type, event_type, payload)
        VALUES (v_task_id, 'system', 'classification_applied', jsonb_build_object(
            'run_id', p_run_id,
            'policy_id', v_policy_id,
            'model_id', v_model_id,
            'applied_tag_ids', to_jsonb(v_applied_ids),
            'applied_count', cardinality(v_applied_ids)
        ))
        RETURNING id INTO v_task_event_id;
    END IF;

    RETURN QUERY SELECT true, v_applied_ids, v_task_event_id;
END $$;
-- +goose StatementEnd
-- +goose Down

DROP FUNCTION IF EXISTS complete_tag_classification_run(uuid, uuid, jsonb, uuid[], uuid, integer, jsonb);
DROP FUNCTION IF EXISTS fail_tag_classification_run(uuid, uuid, text, text, boolean);
DROP FUNCTION IF EXISTS claim_tag_classification_runs(text, integer, integer);
DROP FUNCTION IF EXISTS reap_tag_classification_claims(integer);
DROP FUNCTION IF EXISTS enqueue_tag_classification_run(uuid, text, integer);
DROP FUNCTION IF EXISTS tag_classification_input_hash(uuid, uuid);
DROP FUNCTION IF EXISTS tag_classification_input_snapshot(uuid, uuid);

DROP INDEX IF EXISTS idx_tag_classification_runs_claim_expiry;
DROP INDEX IF EXISTS uq_tag_classification_runs_v1_input;

ALTER TABLE tag_classification_runs
    DROP CONSTRAINT IF EXISTS chk_tag_classification_runs_terminal_finished,
    DROP CONSTRAINT IF EXISTS chk_tag_classification_runs_expiry,
    DROP CONSTRAINT IF EXISTS chk_tag_classification_runs_claim_state,
    DROP CONSTRAINT IF EXISTS chk_tag_classification_runs_hash_version,
    DROP CONSTRAINT IF EXISTS chk_tag_classification_runs_attempts;

ALTER TABLE tag_classification_runs
    DROP COLUMN IF EXISTS error_code,
    DROP COLUMN IF EXISTS claim_expires_at,
    DROP COLUMN IF EXISTS claimed_at,
    DROP COLUMN IF EXISTS claimed_by,
    DROP COLUMN IF EXISTS claim_token,
    DROP COLUMN IF EXISTS max_attempts,
    DROP COLUMN IF EXISTS attempt_count,
    DROP COLUMN IF EXISTS input_hash_version,
    DROP COLUMN IF EXISTS input_snapshot;
