-- ============================================================================
-- Tag auto-classification queue & policy runtime (Issue #20 / T5.1)
--
-- This file is the only new query surface for the tagging worker. It leans on
-- the 00007/00008 SQL functions for the queue state machine:
--
--   enqueue_tag_classification_run (immutable v1 input_hash)
--   claim_tag_classification_runs (SKIP LOCKED + lease)
--   heartbeat_tag_classification_run (lease renewal, also marks dispatch)
--   complete_tag_classification_run (CAS + dismissals + classification_applied)
--   fail_tag_classification_run (retry / terminal failure)
--   reap_tag_classification_claims (expired lease recovery)
--
-- All of them run inside db.WithSystemTx because the tagging worker has no actor
-- and tag_classification_runs / tag_classification_policies are FORCE RLS.
--
-- Rate limiting and the circuit breaker are persisted on
-- tag_classification_policies (requests_per_minute / consecutive_failures /
-- circuit_open_until) and, for the sliding window, on
-- tag_classification_runs.last_heartbeat_at (one row = one dispatched request).
-- Nothing lives only in process memory, so a Hub restart or a second worker
-- observes the same budget.
-- ============================================================================

-- ============================================================================
-- Durable queue
-- ============================================================================

-- name: TaggingReconcileCandidates :many
-- Startup reconciliation for the post-commit tagging hook. A candidate is an
-- active task updated recently that has no classification run created at or
-- after that update; the durable enqueue function still applies the policy,
-- trigger allow-list and input-hash idempotency before creating a row.
SELECT t.id
FROM tasks t
WHERE t.archived_at IS NULL
  AND t.updated_at >= sqlc.arg(updated_since)::timestamptz
  AND NOT EXISTS (
      SELECT 1 FROM tag_classification_runs r
      WHERE r.task_id = t.id
        AND r.created_at >= t.updated_at
  )
ORDER BY t.updated_at DESC, t.id
LIMIT sqlc.arg(limit_count)::integer;

-- name: TaggingEnqueueRun :one
-- force bypasses only the trigger_events allow-list (manual reclassification).
SELECT enqueue_tag_classification_run(
    sqlc.arg(task_id)::uuid,
    sqlc.arg(trigger_event)::text,
    sqlc.arg(max_attempts)::integer,
    sqlc.arg(force)::boolean
)::uuid AS run_id;

-- reap_tag_classification_claims returns VOID; :exec discards the row.
-- name: TaggingReapClaims :exec
SELECT reap_tag_classification_claims(sqlc.arg(limit_count)::integer);

-- name: TaggingClaimRuns :many
SELECT *
FROM claim_tag_classification_runs(
    sqlc.arg(worker_id)::text,
    sqlc.arg(batch_size)::integer,
    sqlc.arg(lease_seconds)::integer
);

-- name: TaggingRunByID :one
SELECT *
FROM tag_classification_runs
WHERE id = sqlc.arg(id)::uuid;

-- name: TaggingHeartbeatRun :one
UPDATE tag_classification_runs
SET last_heartbeat_at = clock_timestamp(),
    claim_expires_at = clock_timestamp() + make_interval(secs => sqlc.arg(lease_seconds)::integer)
WHERE id = sqlc.arg(id)::uuid
  AND claim_token = sqlc.arg(claim_token)::uuid
  AND status = 'running'
  AND claim_expires_at > clock_timestamp()
RETURNING claim_expires_at;

-- name: TaggingFailRun :one
-- COALESCE turns a lost CAS (NULL) into an empty string so callers can tell a
-- successful transition from a stale claim without nullable scanning.
SELECT COALESCE(fail_tag_classification_run(
    sqlc.arg(id)::uuid,
    sqlc.arg(claim_token)::uuid,
    sqlc.arg(error_code)::text,
    sqlc.arg(error)::text,
    sqlc.arg(retry)::boolean
), '')::text AS status;

-- name: TaggingDeferRun :one
-- Draining dispatch backpressure (open circuit / rate limit) must not consume
-- the bounded attempt budget: the claim is returned to 'queued' and the claim
-- increment is rolled back. next_retry_at documents when the worker wanted the
-- row back; claim_tag_classification_runs still orders by created_at.
UPDATE tag_classification_runs r
SET status = 'queued',
    attempt_count = GREATEST(r.attempt_count - 1, 0),
    claim_token = NULL,
    claim_expires_at = NULL,
    finished_at = NULL,
    error_code = sqlc.arg(error_code)::text,
    error = sqlc.arg(error)::text,
    next_retry_at = clock_timestamp() + make_interval(secs => sqlc.arg(retry_after_seconds)::integer)
WHERE r.id = sqlc.arg(id)::uuid
  AND r.status = 'running'
  AND r.claim_token = sqlc.arg(claim_token)::uuid
  AND r.claim_expires_at > clock_timestamp()
RETURNING r.id;

-- name: TaggingCompleteRun :one
SELECT to_jsonb(done) AS result
FROM complete_tag_classification_run(
    sqlc.arg(id)::uuid,
    sqlc.arg(claim_token)::uuid,
    sqlc.arg(suggestions)::jsonb,
    sqlc.arg(applied_tag_ids)::uuid[],
    sqlc.narg(model_id)::uuid,
    sqlc.narg(latency_ms)::integer,
    sqlc.arg(token_usage)::jsonb
) AS done;

-- ============================================================================
-- Policy runtime: circuit breaker + persistent rate limit
-- ============================================================================

-- name: TaggingLockPolicy :exec
-- Session-scoped (transaction) advisory lock that serialises admission for one
-- policy across all worker processes: count-then-mark must be atomic.
SELECT pg_advisory_xact_lock(hashtext(sqlc.arg(lock_key)::text));

-- name: TaggingPolicyGate :one
-- Sliding-window admission. A run counts when it was dispatched (last_heartbeat_at)
-- within the last minute; the run being admitted is excluded so a stalled run can
-- always be resumed. The circuit is checked from the persisted policy columns.
SELECT
    p.is_enabled,
    p.requests_per_minute,
    p.circuit_open_until,
    (now())::timestamptz AS db_now,
    (SELECT count(*)::integer
       FROM tag_classification_runs r
      WHERE r.policy_id = p.id
        AND r.last_heartbeat_at IS NOT NULL
        AND r.last_heartbeat_at >= clock_timestamp() - interval '60 seconds'
        AND r.id <> sqlc.arg(id)::uuid) AS recent_dispatches
FROM tag_classification_policies p
WHERE p.id = sqlc.arg(policy_id)::uuid;

-- name: TaggingMarkDispatch :execrows
-- Admission mark: extends the lease and stamps the dispatch window in one CAS.
-- 0 rows means the lease/token was lost and the caller must not call the model.
UPDATE tag_classification_runs r
SET last_heartbeat_at = clock_timestamp(),
    claim_expires_at = clock_timestamp() + make_interval(secs => sqlc.arg(lease_seconds)::integer)
WHERE r.id = sqlc.arg(id)::uuid
  AND r.claim_token = sqlc.arg(claim_token)::uuid
  AND r.status = 'running'
  AND r.claim_expires_at > clock_timestamp();

-- name: TaggingRecordPolicyFailure :one
-- Persist the consecutive-failure count and open the circuit once the threshold
-- is reached. These columns are excluded from policy.hash by 00008, so changing
-- them never invalidates an enqueued run's v1 input hash.
UPDATE tag_classification_policies
SET consecutive_failures = consecutive_failures + 1,
    circuit_open_until = CASE
        WHEN consecutive_failures + 1 >= sqlc.arg(failure_threshold)::integer
        THEN clock_timestamp() + make_interval(secs => sqlc.arg(open_seconds)::integer)
        ELSE circuit_open_until
    END
WHERE id = sqlc.arg(policy_id)::uuid
RETURNING consecutive_failures, circuit_open_until;

-- name: TaggingResetPolicyCircuit :exec
UPDATE tag_classification_policies
SET consecutive_failures = 0,
    circuit_open_until = NULL
WHERE id = sqlc.arg(policy_id)::uuid;

-- ============================================================================
-- Policy / model / vocabulary configuration
-- ============================================================================

-- name: TaggingPolicyByID :one
SELECT
    p.id,
    p.workspace_id,
    p.is_enabled,
    p.classifier_kind,
    p.strategy,
    p.model_id,
    m.provider_id AS model_provider_id,
    p.trigger_events,
    p.min_confidence,
    p.max_tags,
    p.auto_apply,
    p.allow_new_tag_suggestions,
    p.metadata,
    p.custom_instructions,
    p.version,
    p.created_at,
    p.updated_at,
    p.requests_per_minute,
    p.consecutive_failures,
    p.circuit_open_until
FROM tag_classification_policies p
LEFT JOIN models m ON m.id = p.model_id
WHERE p.id = sqlc.arg(id)::uuid;

-- name: TaggingPolicyByWorkspace :one
SELECT
    p.id,
    p.workspace_id,
    p.is_enabled,
    p.classifier_kind,
    p.strategy,
    p.model_id,
    m.provider_id AS model_provider_id,
    p.trigger_events,
    p.min_confidence,
    p.max_tags,
    p.auto_apply,
    p.allow_new_tag_suggestions,
    p.metadata,
    p.custom_instructions,
    p.version,
    p.created_at,
    p.updated_at,
    p.requests_per_minute,
    p.consecutive_failures,
    p.circuit_open_until
FROM tag_classification_policies p
LEFT JOIN models m ON m.id = p.model_id
WHERE p.workspace_id = sqlc.arg(workspace_id)::uuid;

-- name: TaggingPolicyByWorkspaceForUpdate :one
-- Serialises concurrent upserts for one workspace and enables optimistic
-- version checks. The LEFT JOIN is not locked; only the policy row is.
SELECT
    p.id,
    p.workspace_id,
    p.is_enabled,
    p.classifier_kind,
    p.strategy,
    p.model_id,
    p.trigger_events,
    p.min_confidence,
    p.max_tags,
    p.auto_apply,
    p.allow_new_tag_suggestions,
    p.metadata,
    p.custom_instructions,
    p.version,
    p.created_at,
    p.updated_at,
    p.requests_per_minute,
    p.consecutive_failures,
    p.circuit_open_until
FROM tag_classification_policies p
WHERE p.workspace_id = sqlc.arg(workspace_id)::uuid
FOR UPDATE OF p;

-- name: TaggingListPolicies :many
SELECT
    p.id,
    p.workspace_id,
    p.is_enabled,
    p.classifier_kind,
    p.strategy,
    p.model_id,
    m.provider_id AS model_provider_id,
    p.trigger_events,
    p.min_confidence,
    p.max_tags,
    p.auto_apply,
    p.allow_new_tag_suggestions,
    p.metadata,
    p.custom_instructions,
    p.version,
    p.created_at,
    p.updated_at,
    p.requests_per_minute
FROM tag_classification_policies p
LEFT JOIN models m ON m.id = p.model_id
WHERE p.workspace_id = sqlc.arg(workspace_id)::uuid
ORDER BY p.created_at, p.id
LIMIT sqlc.arg(row_limit)::integer
OFFSET sqlc.arg(row_offset)::integer;

-- name: TaggingInsertPolicy :exec
INSERT INTO tag_classification_policies (
    id, workspace_id, is_enabled, classifier_kind, strategy, model_id,
    trigger_events, min_confidence, max_tags, auto_apply,
    allow_new_tag_suggestions, metadata, custom_instructions, requests_per_minute
) VALUES (
    sqlc.arg(id)::uuid,
    sqlc.arg(workspace_id)::uuid,
    sqlc.arg(is_enabled)::boolean,
    sqlc.arg(classifier_kind)::text,
    sqlc.arg(strategy)::text,
    sqlc.narg(model_id)::uuid,
    sqlc.arg(trigger_events)::text[],
    sqlc.arg(min_confidence)::numeric,
    sqlc.arg(max_tags)::integer,
    sqlc.arg(auto_apply)::boolean,
    sqlc.arg(allow_new_tag_suggestions)::boolean,
    sqlc.arg(metadata)::jsonb,
    sqlc.arg(custom_instructions)::text,
    sqlc.arg(requests_per_minute)::integer
);

-- name: TaggingUpdatePolicy :execrows
-- version = version + 1 is the cache/optimistic-concurrency revision. Runtime
-- circuit columns are updated by TaggingRecordPolicyFailure and do not bump it.
UPDATE tag_classification_policies
SET is_enabled = sqlc.arg(is_enabled)::boolean,
    classifier_kind = sqlc.arg(classifier_kind)::text,
    strategy = sqlc.arg(strategy)::text,
    model_id = sqlc.narg(model_id)::uuid,
    trigger_events = sqlc.arg(trigger_events)::text[],
    min_confidence = sqlc.arg(min_confidence)::numeric,
    max_tags = sqlc.arg(max_tags)::integer,
    auto_apply = sqlc.arg(auto_apply)::boolean,
    allow_new_tag_suggestions = sqlc.arg(allow_new_tag_suggestions)::boolean,
    metadata = sqlc.arg(metadata)::jsonb,
    custom_instructions = sqlc.arg(custom_instructions)::text,
    requests_per_minute = sqlc.arg(requests_per_minute)::integer,
    version = version + 1,
    updated_at = now()
WHERE workspace_id = sqlc.arg(workspace_id)::uuid
  AND (sqlc.arg(expected_version)::integer = 0 OR version = sqlc.arg(expected_version)::integer);

-- name: TaggingRunStatus :one
SELECT id, status
FROM tag_classification_runs
WHERE id = sqlc.arg(id)::uuid
  AND workspace_id = sqlc.arg(workspace_id)::uuid;

-- name: TaggingRequeueTerminalRun :execrows
-- Explicit operator re-run reuses the immutable (task_id, input_hash) row: a
-- terminal run is reset in place, never duplicated. Running/queued rows are
-- left alone so concurrent workers are not disturbed.
UPDATE tag_classification_runs
SET status = 'queued',
    attempt_count = 0,
    finished_at = NULL,
    claim_token = NULL,
    claimed_by = NULL,
    claimed_at = NULL,
    claim_expires_at = NULL,
    last_heartbeat_at = NULL,
    error = NULL,
    error_code = NULL,
    next_retry_at = now()
WHERE id = sqlc.arg(id)::uuid
  AND workspace_id = sqlc.arg(workspace_id)::uuid
  AND status IN ('succeeded', 'failed', 'skipped');

-- name: TaggingTagAncestryContains :one
-- Recursive ancestor walk for cycle prevention: would parent_tag_id=parent_id
-- put ancestor_id (the tag being edited) back into its own ancestry?
WITH RECURSIVE ancestry AS (
    SELECT t.id, t.parent_tag_id
    FROM task_tags t
    WHERE t.id = sqlc.arg(parent_id)::uuid
      AND t.workspace_id = sqlc.arg(workspace_id)::uuid
    UNION ALL
    SELECT t.id, t.parent_tag_id
    FROM task_tags t
    JOIN ancestry a ON t.id = a.parent_tag_id
    WHERE t.workspace_id = sqlc.arg(workspace_id)::uuid
)
SELECT EXISTS (
    SELECT 1 FROM ancestry WHERE id = sqlc.arg(ancestor_id)::uuid
)::boolean AS contains_ancestor;

-- name: TaggingModelConfigs :many
-- Resolves the primary model plus the ordered fallback chain in one round trip.
-- Secrets stay undecrypted here; the worker decrypts only the candidate it uses.
SELECT
    m.id,
    m.provider_id,
    m.model_code,
    m.capabilities,
    m.pricing_per_1m,
    m.is_enabled,
    p.provider_type,
    p.base_url,
    p.secret_id,
    p.device_endpoint_id,
    p.extra_headers,
    p.is_enabled AS provider_is_enabled
FROM models m
JOIN model_providers p ON p.id = m.provider_id
WHERE m.id = ANY(sqlc.arg(model_ids)::uuid[]);

-- name: TaggingActiveVocabulary :many
SELECT id, name, description, parent_tag_id
FROM task_tags
WHERE workspace_id = sqlc.arg(workspace_id)::uuid
  AND NOT is_archived
ORDER BY name, id;

-- name: TaggingDismissedTagIDs :many
SELECT tag_id
FROM task_tag_dismissals
WHERE workspace_id = sqlc.arg(workspace_id)::uuid
  AND task_id = sqlc.arg(task_id)::uuid
  AND tag_id IS NOT NULL;

-- name: TaggingWorkspaceVocabVersion :one
-- Exposed for observability and for tests that prove a vocabulary change does
-- not auto-enqueue historical tasks.
SELECT tag_vocab_version
FROM workspaces
WHERE id = sqlc.arg(id)::uuid;

-- ============================================================================
-- Desktop review surface (issue #20): pending suggestions, accept/dismiss and
-- tag vocabulary CRUD. All queries are workspace-scoped so they agree with the
-- FORCE RLS policies created by 00008/00009; handlers run them through
-- db.WithScopeTx with the authenticated principal.
-- ============================================================================

-- name: TaggingListSuggestionRows :many
-- Expands the latest succeeded run per task and drops suggestions that are
-- already linked, dismissed, reference archived tags, or belong to archived
-- tasks. Ordering is stable: newest classification first, then task_id, then
-- the suggestion's position inside the stored JSON array.
WITH latest AS (
    SELECT DISTINCT ON (r.task_id)
        r.id AS run_id,
        r.task_id,
        r.workspace_id,
        r.suggestions,
        r.finished_at,
        r.created_at
    FROM tag_classification_runs r
    WHERE r.workspace_id = sqlc.arg(workspace_id)::uuid
      AND r.status = 'succeeded'
      AND (sqlc.narg(task_id)::uuid IS NULL OR r.task_id = sqlc.narg(task_id)::uuid)
    ORDER BY r.task_id, r.finished_at DESC NULLS LAST, r.created_at DESC, r.id DESC
)
SELECT
    l.run_id AS classifier_run_id,
    l.task_id,
    t.title AS task_title,
    COALESCE(l.finished_at, l.created_at) AS classified_at,
    COALESCE(s.element->>'tag_id', '')::text AS tag_id,
    COALESCE(s.element->>'tag_name', '')::text AS tag_name,
    COALESCE(s.element->>'proposed_name', '')::text AS proposed_name,
    COALESCE(s.element->>'reason', '')::text AS reason,
    COALESCE(s.element->>'confidence', '')::text AS confidence
FROM latest l
JOIN tasks t
    ON t.id = l.task_id
   AND t.workspace_id = sqlc.arg(workspace_id)::uuid
CROSS JOIN LATERAL jsonb_array_elements(l.suggestions) WITH ORDINALITY AS s(element, ord)
LEFT JOIN task_tags g
    ON g.workspace_id = sqlc.arg(workspace_id)::uuid
   AND g.id = NULLIF(s.element->>'tag_id', '')::uuid
WHERE t.archived_at IS NULL
  AND (g.id IS NULL OR NOT g.is_archived)
  AND (
      COALESCE(s.element->>'tag_id', '') = ''
      OR NOT EXISTS (
          SELECT 1 FROM task_tag_links lk
          WHERE lk.workspace_id = l.workspace_id
            AND lk.task_id = l.task_id
            AND lk.tag_id = (s.element->>'tag_id')::uuid
      )
  )
  AND (
      COALESCE(s.element->>'tag_id', '') = ''
      OR NOT EXISTS (
          SELECT 1 FROM task_tag_dismissals d
          WHERE d.workspace_id = l.workspace_id
            AND d.task_id = l.task_id
            AND d.tag_id = (s.element->>'tag_id')::uuid
      )
  )
  AND (
      COALESCE(s.element->>'tag_id', '') <> ''
      OR NOT EXISTS (
          SELECT 1
          FROM task_tag_links lk
          JOIN task_tags g ON g.id = lk.tag_id AND g.workspace_id = lk.workspace_id
          WHERE lk.workspace_id = l.workspace_id
            AND lk.task_id = l.task_id
            AND lower(g.name) = lower(s.element->>'proposed_name')
      )
  )
  AND (
      COALESCE(s.element->>'tag_id', '') <> ''
      OR NOT EXISTS (
          SELECT 1 FROM task_tag_dismissals d
          WHERE d.workspace_id = l.workspace_id
            AND d.task_id = l.task_id
            AND d.tag_id IS NULL
            AND d.proposed_name <> ''
            AND lower(d.proposed_name) = lower(btrim(COALESCE(s.element->>'proposed_name', '')))
      )
  )
ORDER BY COALESCE(l.finished_at, l.created_at) DESC, l.task_id, s.ord
LIMIT sqlc.arg(row_limit)::integer
OFFSET sqlc.arg(row_offset)::integer;

-- name: TaggingTaskRow :one
SELECT id, workspace_id, board_id, column_id, title, archived_at
FROM tasks
WHERE id = sqlc.arg(id)::uuid
  AND workspace_id = sqlc.arg(workspace_id)::uuid;

-- name: TaggingRunForTask :one
SELECT id, task_id, workspace_id, status, suggestions, applied_tag_ids, finished_at, created_at
FROM tag_classification_runs
WHERE id = sqlc.arg(id)::uuid
  AND task_id = sqlc.arg(task_id)::uuid
  AND workspace_id = sqlc.arg(workspace_id)::uuid;

-- name: TaggingTagByID :one
SELECT id, workspace_id, name, description, color, parent_tag_id, is_archived, metadata, created_at, updated_at
FROM task_tags
WHERE id = sqlc.arg(id)::uuid
  AND workspace_id = sqlc.arg(workspace_id)::uuid;

-- name: TaggingTagByName :one
SELECT id, workspace_id, name, description, color, parent_tag_id, is_archived, metadata, created_at, updated_at
FROM task_tags
WHERE workspace_id = sqlc.arg(workspace_id)::uuid
  AND name = sqlc.arg(name)::text;

-- name: TaggingTagByNormalizedName :one
-- Case-insensitive lookup for proposed-name acceptance. The vocabulary unique
-- key is case-sensitive, so this deliberately returns a deterministic row
-- (oldest first) when legacy data contains both "Bug" and "bug".
SELECT id, workspace_id, name, description, color, parent_tag_id, is_archived, metadata, created_at, updated_at
FROM task_tags
WHERE workspace_id = sqlc.arg(workspace_id)::uuid
  AND lower(name) = lower(sqlc.arg(name)::text)
ORDER BY created_at, id
LIMIT 1;

-- name: TaggingListTags :many
SELECT id, workspace_id, name, description, color, parent_tag_id, is_archived, metadata, created_at, updated_at
FROM task_tags
WHERE workspace_id = sqlc.arg(workspace_id)::uuid
  AND (sqlc.arg(include_archived)::boolean OR NOT is_archived)
ORDER BY name ASC, id ASC;

-- name: TaggingInsertTag :one
INSERT INTO task_tags (id, workspace_id, name, description, color, parent_tag_id, metadata)
VALUES (
    sqlc.arg(id)::uuid,
    sqlc.arg(workspace_id)::uuid,
    sqlc.arg(name)::text,
    sqlc.arg(description)::text,
    sqlc.arg(color)::text,
    sqlc.narg(parent_tag_id)::uuid,
    sqlc.arg(metadata)::jsonb
)
RETURNING id, workspace_id, name, description, color, parent_tag_id, is_archived, metadata, created_at, updated_at;

-- name: TaggingUpdateTag :one
UPDATE task_tags
SET name = sqlc.arg(name)::text,
    description = sqlc.arg(description)::text,
    color = sqlc.arg(color)::text,
    parent_tag_id = sqlc.narg(parent_tag_id)::uuid,
    metadata = sqlc.arg(metadata)::jsonb,
    updated_at = now()
WHERE id = sqlc.arg(id)::uuid
  AND workspace_id = sqlc.arg(workspace_id)::uuid
RETURNING id, workspace_id, name, description, color, parent_tag_id, is_archived, metadata, created_at, updated_at;

-- name: TaggingUnarchiveTag :one
-- Reusing a name that was archived restores it; the 00008 trigger bumps
-- workspaces.tag_vocab_version so queued classifications freeze a new hash.
UPDATE task_tags
SET is_archived = false,
    updated_at = now()
WHERE id = sqlc.arg(id)::uuid
  AND workspace_id = sqlc.arg(workspace_id)::uuid
RETURNING id, workspace_id, name, description, color, parent_tag_id, is_archived, metadata, created_at, updated_at;

-- name: TaggingArchiveTag :one
UPDATE task_tags
SET is_archived = sqlc.arg(archive)::boolean,
    updated_at = now()
WHERE id = sqlc.arg(id)::uuid
  AND workspace_id = sqlc.arg(workspace_id)::uuid
RETURNING id, workspace_id, name, description, color, parent_tag_id, is_archived, metadata, created_at, updated_at;

-- name: TaggingUpsertClassifierLink :exec
-- classifier suggestions never overwrite a human/agent link, but re-accepting
-- refreshes confidence/run provenance.
INSERT INTO task_tag_links (
    task_id, tag_id, workspace_id, source, confidence, classifier_run_id,
    assigned_by_user_id, reason
) VALUES (
    sqlc.arg(task_id)::uuid,
    sqlc.arg(tag_id)::uuid,
    sqlc.arg(workspace_id)::uuid,
    'classifier',
    sqlc.arg(confidence_text)::text::numeric,
    sqlc.narg(classifier_run_id)::uuid,
    sqlc.narg(assigned_by_user_id)::uuid,
    sqlc.arg(reason)::text
)
ON CONFLICT (task_id, tag_id) DO UPDATE
SET confidence = EXCLUDED.confidence,
    classifier_run_id = EXCLUDED.classifier_run_id,
    reason = EXCLUDED.reason
WHERE task_tag_links.source <> 'user';

-- name: TaggingCanWriteWorkspace :one
-- Fail-closed authorization check for manual tag mutations. RLS already guards
-- every write, but DELETE silently affects zero rows when USING is false, so
-- handlers must reject non-writers explicitly instead of returning a no-op.
SELECT app_can_write_workspace(sqlc.arg(workspace_id)::uuid)::boolean AS can_write;

-- name: TaggingAddUserLink :execrows
-- Manual attach. The (task_id, tag_id) primary key makes this idempotent; a
-- classifier/agent link is promoted to source=user and loses classifier-only
-- provenance. A re-add of an existing user link changes nothing (0 rows).
INSERT INTO task_tag_links (
    task_id, tag_id, workspace_id, source, assigned_by_user_id
) VALUES (
    sqlc.arg(task_id)::uuid,
    sqlc.arg(tag_id)::uuid,
    sqlc.arg(workspace_id)::uuid,
    'user',
    sqlc.narg(assigned_by_user_id)::uuid
)
ON CONFLICT (task_id, tag_id) DO UPDATE
SET source = 'user',
    assigned_by_user_id = EXCLUDED.assigned_by_user_id,
    assigned_by_agent_id = NULL,
    confidence = NULL,
    classifier_run_id = NULL,
    reason = NULL
WHERE task_tag_links.source <> 'user';

-- name: TaggingDeleteLink :execrows
-- Manual detach, regardless of the link source. 0 rows means the link was
-- already absent (idempotent remove).
DELETE FROM task_tag_links
WHERE workspace_id = sqlc.arg(workspace_id)::uuid
  AND task_id = sqlc.arg(task_id)::uuid
  AND tag_id = sqlc.arg(tag_id)::uuid;

-- name: TaggingTouchTask :execrows
-- Manual tag mutations bump the task's activity timestamp so board reads and
-- reconcile see the change. RLS and the workspace filter keep this scoped.
UPDATE tasks
SET updated_at = now()
WHERE id = sqlc.arg(id)::uuid
  AND workspace_id = sqlc.arg(workspace_id)::uuid;

-- name: TaggingLinkByTaskTag :one
SELECT
    l.task_id,
    l.tag_id,
    g.name AS tag_name,
    g.color AS tag_color,
    l.source,
    COALESCE(l.confidence, 0)::text AS confidence_text,
    l.classifier_run_id,
    COALESCE(l.reason, '')::text AS reason,
    l.created_at
FROM task_tag_links l
JOIN task_tags g ON g.id = l.tag_id AND g.workspace_id = l.workspace_id
WHERE l.workspace_id = sqlc.arg(workspace_id)::uuid
  AND l.task_id = sqlc.arg(task_id)::uuid
  AND l.tag_id = sqlc.arg(tag_id)::uuid;

-- name: TaggingDeleteClassifierLink :execrows
DELETE FROM task_tag_links
WHERE workspace_id = sqlc.arg(workspace_id)::uuid
  AND task_id = sqlc.arg(task_id)::uuid
  AND tag_id = sqlc.arg(tag_id)::uuid
  AND source = 'classifier';

-- name: TaggingDeleteDismissal :execrows
DELETE FROM task_tag_dismissals
WHERE workspace_id = sqlc.arg(workspace_id)::uuid
  AND task_id = sqlc.arg(task_id)::uuid
  AND tag_id = sqlc.arg(tag_id)::uuid;

-- name: TaggingDeleteProposedDismissal :execrows
DELETE FROM task_tag_dismissals
WHERE workspace_id = sqlc.arg(workspace_id)::uuid
  AND task_id = sqlc.arg(task_id)::uuid
  AND tag_id IS NULL
  AND lower(proposed_name) = lower(btrim(sqlc.arg(proposed_name)::text));

-- name: TaggingUpsertDismissal :exec
INSERT INTO task_tag_dismissals (
    workspace_id, task_id, tag_id, dismissed_by_user_id, dismissed_from_run_id, reason
) VALUES (
    sqlc.arg(workspace_id)::uuid,
    sqlc.arg(task_id)::uuid,
    sqlc.arg(tag_id)::uuid,
    sqlc.narg(dismissed_by_user_id)::uuid,
    sqlc.narg(dismissed_from_run_id)::uuid,
    sqlc.narg(reason)::text
)
ON CONFLICT (task_id, tag_id) WHERE tag_id IS NOT NULL DO UPDATE
SET dismissed_by_user_id = EXCLUDED.dismissed_by_user_id,
    dismissed_from_run_id = EXCLUDED.dismissed_from_run_id,
    reason = EXCLUDED.reason;

-- name: TaggingUpsertProposedDismissal :exec
-- proposed_name is already trimmed + lower-cased by the API layer; the CHECK
-- constraint rejects any non-normalized direct write. Conflict inference uses
-- the partial functional unique index from 00010.
INSERT INTO task_tag_dismissals (
    workspace_id, task_id, proposed_name, dismissed_by_user_id, dismissed_from_run_id, reason
) VALUES (
    sqlc.arg(workspace_id)::uuid,
    sqlc.arg(task_id)::uuid,
    sqlc.arg(proposed_name)::text,
    sqlc.narg(dismissed_by_user_id)::uuid,
    sqlc.narg(dismissed_from_run_id)::uuid,
    sqlc.narg(reason)::text
)
ON CONFLICT (task_id, lower(proposed_name))
    WHERE tag_id IS NULL AND proposed_name <> ''
DO UPDATE
SET dismissed_by_user_id = EXCLUDED.dismissed_by_user_id,
    dismissed_from_run_id = EXCLUDED.dismissed_from_run_id,
    reason = EXCLUDED.reason;

-- name: TaggingAppendAppliedTag :exec
UPDATE tag_classification_runs AS r
SET applied_tag_ids = (
    SELECT ARRAY(
        SELECT DISTINCT unnest(r.applied_tag_ids || ARRAY[sqlc.arg(tag_id)::uuid])
    )
)
WHERE r.id = sqlc.arg(id)::uuid
  AND r.workspace_id = sqlc.arg(workspace_id)::uuid;
