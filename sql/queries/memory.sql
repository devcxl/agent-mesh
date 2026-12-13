-- ============================================================================
-- Long-Term Memory Extraction Queue & Hybrid Search (Issue #23 / T6.1)
--
-- All queries are prefixed with `Memory` and only touch objects introduced by
-- 00001 (memories) and 00008 (memory_extraction_runs, claim/reap functions,
-- embedding model binding + trust_level columns, RLS policies).
--
-- Queue mutations are claim-token guarded so that a stale worker can never
-- complete, fail, or extend a lease it no longer owns. Cross-workspace queue
-- access (claim/reap) must run inside db.WithSystemTx; memory rows themselves
-- stay protected by FORCE ROW LEVEL SECURITY.
-- ============================================================================

-- ============================================================================
-- Session input snapshot (system worker / enqueue path)
-- ============================================================================

-- name: MemorySessionSnapshot :one
SELECT
    id,
    workspace_id,
    agent_id,
    status
FROM sessions
WHERE id = sqlc.arg(session_id)::uuid;

-- name: MemoryLatestSessionMessage :one
SELECT
    id,
    created_at
FROM messages
WHERE session_id = sqlc.arg(session_id)::uuid
  AND status = 'completed'
ORDER BY created_at DESC, id DESC
LIMIT 1;

-- name: MemoryCountSessionMessages :one
SELECT count(*)::bigint AS message_count
FROM messages
WHERE session_id = sqlc.arg(session_id)::uuid
  AND status = 'completed';

-- name: MemoryExtractionBlocks :many
SELECT
    m.id                    AS message_id,
    m.role                  AS role,
    m.created_at            AS created_at,
    b.seq_index             AS seq_index,
    b.block_type            AS block_type,
    COALESCE(b.content, '')::text AS content
FROM messages m
JOIN message_blocks b ON b.message_id = m.id
WHERE m.session_id = sqlc.arg(session_id)::uuid
  AND m.status = 'completed'
  AND m.role IN ('user', 'assistant')
  AND b.block_type IN ('text', 'tool_result')
  AND (
      sqlc.narg(up_to_message_id)::uuid IS NULL
      OR m.created_at <= (
          SELECT anchor.created_at
          FROM messages anchor
          WHERE anchor.id = sqlc.narg(up_to_message_id)::uuid
      )
  )
ORDER BY m.created_at DESC, m.id DESC, b.seq_index DESC
LIMIT sqlc.arg(limit_count)::integer;

-- ============================================================================
-- Extraction queue: enqueue / claim / heartbeat / fail / complete / reap
-- ============================================================================

-- name: MemoryTerminalSessionsMissingExtraction :many
-- Startup reconciliation for the post-session enqueue hook. It returns terminal
-- sessions whose latest completed message has no extraction run at all, which
-- is exactly the window where the Hub crashed (or the in-memory hook was
-- saturated) between the finish transaction and the enqueue.
SELECT s.id
FROM sessions s
WHERE s.status IN ('completed', 'failed', 'aborted')
  AND s.updated_at >= sqlc.arg(updated_since)::timestamptz
  AND EXISTS (
      SELECT 1 FROM messages m
      WHERE m.session_id = s.id AND m.status = 'completed'
  )
  AND NOT EXISTS (
      SELECT 1 FROM memory_extraction_runs r
      WHERE r.session_id = s.id
        AND r.up_to_message_id IS NOT DISTINCT FROM (
            SELECT m.id FROM messages m
            WHERE m.session_id = s.id AND m.status = 'completed'
            ORDER BY m.created_at DESC, m.id DESC
            LIMIT 1
        )
  )
ORDER BY s.updated_at DESC, s.id
LIMIT sqlc.arg(limit_count)::integer;

-- name: MemoryEnqueueExtractionRun :one
INSERT INTO memory_extraction_runs (
    workspace_id,
    session_id,
    up_to_message_id,
    input_hash,
    status,
    next_retry_at,
    max_attempts
) VALUES (
    sqlc.arg(workspace_id)::uuid,
    sqlc.arg(session_id)::uuid,
    sqlc.narg(up_to_message_id)::uuid,
    sqlc.arg(input_hash)::text,
    'queued',
    clock_timestamp(),
    sqlc.arg(max_attempts)::smallint
)
ON CONFLICT (session_id, input_hash) WHERE status IN ('queued', 'running')
DO NOTHING
RETURNING *;

-- name: MemoryClaimExtractionRuns :many
SELECT *
FROM claim_memory_extraction_runs(
    sqlc.arg(worker_id)::text,
    sqlc.arg(batch_size)::integer,
    sqlc.arg(lease_seconds)::integer
);

-- name: MemoryHeartbeatExtractionRun :one
UPDATE memory_extraction_runs
SET last_heartbeat_at = clock_timestamp(),
    claim_expires_at  = clock_timestamp() + make_interval(secs => sqlc.arg(lease_seconds)::integer)
WHERE id = sqlc.arg(id)::uuid
  AND claim_token = sqlc.arg(claim_token)::uuid
  AND status = 'running'
RETURNING *;

-- name: MemoryFailExtractionRun :one
UPDATE memory_extraction_runs
SET status = CASE WHEN attempt_count >= max_attempts THEN 'dead_letter' ELSE 'queued' END,
    finished_at = CASE WHEN attempt_count >= max_attempts THEN clock_timestamp() ELSE NULL END,
    claim_token = NULL,
    claim_expires_at = NULL,
    next_retry_at = CASE WHEN attempt_count >= max_attempts
                         THEN next_retry_at
                         ELSE clock_timestamp() + (interval '10 seconds' * power(2, attempt_count))
                    END,
    error_code = sqlc.arg(error_code)::text,
    error = sqlc.arg(error)::text
WHERE id = sqlc.arg(id)::uuid
  AND claim_token = sqlc.arg(claim_token)::uuid
  AND status = 'running'
RETURNING *;

-- name: MemoryCompleteExtractionRun :one
UPDATE memory_extraction_runs
SET status = 'succeeded',
    finished_at = clock_timestamp(),
    claim_token = NULL,
    claim_expires_at = NULL,
    last_heartbeat_at = clock_timestamp(),
    extracted_memory_ids = sqlc.arg(extracted_memory_ids)::uuid[],
    token_usage = sqlc.arg(token_usage)::jsonb,
    cost_usd = sqlc.arg(cost_usd)::numeric,
    model_id = sqlc.narg(model_id)::uuid,
    error_code = NULL,
    error = NULL
WHERE id = sqlc.arg(id)::uuid
  AND claim_token = sqlc.arg(claim_token)::uuid
  AND status = 'running'
RETURNING *;

-- name: MemoryReapExtractionClaims :one
SELECT reap_memory_extraction_claims(sqlc.arg(limit_count)::integer) AS reaped;

-- name: MemoryGetExtractionRun :one
SELECT *
FROM memory_extraction_runs
WHERE id = sqlc.arg(id)::uuid;

-- ============================================================================
-- Memory writes (workspace-scoped; global rows stay system-only via RLS)
-- ============================================================================

-- name: MemoryInsert :one
INSERT INTO memories (
    workspace_id,
    agent_id,
    source_session_id,
    source_message_id,
    memory_type,
    content,
    embedding,
    importance,
    confidence,
    metadata,
    embedding_model_id,
    embedding_model_code,
    trust_level,
    expires_at
) VALUES (
    sqlc.arg(workspace_id)::uuid,
    sqlc.narg(agent_id)::uuid,
    sqlc.narg(source_session_id)::uuid,
    sqlc.narg(source_message_id)::uuid,
    sqlc.arg(memory_type)::varchar,
    sqlc.arg(content)::text,
    sqlc.narg(embedding)::vector,
    sqlc.arg(importance)::smallint,
    sqlc.arg(confidence)::real,
    sqlc.arg(metadata)::jsonb,
    sqlc.narg(embedding_model_id)::uuid,
    sqlc.narg(embedding_model_code)::text,
    sqlc.arg(trust_level)::varchar,
    sqlc.narg(expires_at)::timestamptz
)
RETURNING *;

-- name: MemoryGetActive :one
SELECT *
FROM memories
WHERE id = sqlc.arg(id)::uuid
  AND workspace_id = sqlc.arg(workspace_id)::uuid
  AND superseded_by_id IS NULL;

-- name: MemoryFindDuplicate :one
SELECT *
FROM memories
WHERE workspace_id = sqlc.arg(workspace_id)::uuid
  AND memory_type = sqlc.arg(memory_type)::varchar
  AND content = sqlc.arg(content)::text
  AND superseded_by_id IS NULL
  AND (expires_at IS NULL OR expires_at > clock_timestamp())
LIMIT 1;

-- name: MemoryFindSupersedeCandidates :many
SELECT
    id,
    content,
    importance,
    similarity(content, sqlc.arg(content)::text)::real AS content_similarity
FROM memories
WHERE workspace_id = sqlc.arg(workspace_id)::uuid
  AND memory_type = sqlc.arg(memory_type)::varchar
  AND superseded_by_id IS NULL
  AND id <> sqlc.arg(exclude_id)::uuid
  AND (expires_at IS NULL OR expires_at > clock_timestamp())
  AND similarity(content, sqlc.arg(content)::text) >= sqlc.arg(min_similarity)::real
ORDER BY content_similarity DESC, created_at DESC
LIMIT sqlc.arg(limit_count)::integer;

-- name: MemorySupersede :one
UPDATE memories
SET superseded_by_id = sqlc.arg(superseded_by_id)::uuid
WHERE id = sqlc.arg(id)::uuid
  AND workspace_id = sqlc.arg(workspace_id)::uuid
  AND superseded_by_id IS NULL
  AND id <> sqlc.arg(superseded_by_id)::uuid
RETURNING *;

-- name: MemoryEmbeddingModelByCode :one
SELECT
    id,
    model_code
FROM models
WHERE id = sqlc.arg(id)::uuid
  AND model_code = sqlc.arg(model_code)::text;

-- name: MemorySetEmbeddingStatus :execrows
UPDATE memories
SET embedding_status = sqlc.arg(embedding_status)::text,
    embedding_error_redacted = sqlc.arg(embedding_error_redacted)::text,
    embedding_attempted_at = sqlc.narg(embedding_attempted_at)::timestamptz,
    updated_at = now()
WHERE id = sqlc.arg(id)::uuid;

-- ============================================================================
-- Hybrid retrieval candidates (HNSW cosine + pg_trgm, superseded filtered)
-- ============================================================================

-- name: MemorySearchVectorCandidates :many
SELECT
    id,
    workspace_id,
    memory_type,
    content,
    importance,
    confidence,
    trust_level,
    embedding_model_id,
    embedding_model_code,
    (1 - (embedding <=> sqlc.arg(query_embedding)::vector))::real AS vector_score
FROM memories
WHERE superseded_by_id IS NULL
  AND embedding IS NOT NULL
  AND embedding_model_id = sqlc.arg(embedding_model_id)::uuid
  AND embedding_model_code = sqlc.arg(embedding_model_code)::text
  AND (workspace_id = sqlc.arg(workspace_id)::uuid OR workspace_id IS NULL)
  AND (expires_at IS NULL OR expires_at > clock_timestamp())
  AND (sqlc.narg(memory_types)::text[] IS NULL OR memory_type = ANY(sqlc.narg(memory_types)::text[]))
  AND (sqlc.narg(trust_levels)::text[] IS NULL OR trust_level = ANY(sqlc.narg(trust_levels)::text[]))
  AND (sqlc.arg(min_importance)::smallint <= 0 OR importance >= sqlc.arg(min_importance)::smallint)
  AND (NOT sqlc.arg(exclude_global)::boolean OR workspace_id IS NOT NULL)
ORDER BY embedding <=> sqlc.arg(query_embedding)::vector
LIMIT sqlc.arg(limit_count)::integer;

-- name: MemorySearchTextCandidates :many
SELECT
    id,
    workspace_id,
    memory_type,
    content,
    importance,
    confidence,
    trust_level,
    embedding_model_id,
    embedding_model_code,
    similarity(content, sqlc.arg(query_text)::text)::real AS text_score
FROM memories
WHERE superseded_by_id IS NULL
  AND (workspace_id = sqlc.arg(workspace_id)::uuid OR workspace_id IS NULL)
  AND (expires_at IS NULL OR expires_at > clock_timestamp())
  AND (sqlc.narg(memory_types)::text[] IS NULL OR memory_type = ANY(sqlc.narg(memory_types)::text[]))
  AND (sqlc.narg(trust_levels)::text[] IS NULL OR trust_level = ANY(sqlc.narg(trust_levels)::text[]))
  AND (sqlc.arg(min_importance)::smallint <= 0 OR importance >= sqlc.arg(min_importance)::smallint)
  AND (NOT sqlc.arg(exclude_global)::boolean OR workspace_id IS NOT NULL)
  AND (
      content % sqlc.arg(query_text)::text
      OR content ILIKE '%' || sqlc.arg(query_text)::text || '%'
  )
ORDER BY text_score DESC, importance DESC, created_at DESC
LIMIT sqlc.arg(limit_count)::integer;

-- name: MemoryListGlobal :many
SELECT *
FROM memories
WHERE workspace_id IS NULL
  AND superseded_by_id IS NULL
  AND (expires_at IS NULL OR expires_at > clock_timestamp())
ORDER BY importance DESC, created_at DESC
LIMIT sqlc.arg(limit_count)::integer;
