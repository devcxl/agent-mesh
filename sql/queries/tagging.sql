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

-- name: TaggingEnqueueRun :one
SELECT enqueue_tag_classification_run(
    sqlc.arg(task_id)::uuid,
    sqlc.arg(trigger_event)::text,
    sqlc.arg(max_attempts)::integer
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
    id,
    workspace_id,
    is_enabled,
    classifier_kind,
    strategy,
    model_id,
    trigger_events,
    min_confidence,
    max_tags,
    auto_apply,
    allow_new_tag_suggestions,
    metadata,
    requests_per_minute,
    consecutive_failures,
    circuit_open_until
FROM tag_classification_policies
WHERE id = sqlc.arg(id)::uuid;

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
  AND task_id = sqlc.arg(task_id)::uuid;

-- name: TaggingWorkspaceVocabVersion :one
-- Exposed for observability and for tests that prove a vocabulary change does
-- not auto-enqueue historical tasks.
SELECT tag_vocab_version
FROM workspaces
WHERE id = sqlc.arg(id)::uuid;
