-- ============================================================================
-- archive_high_freq.sql — bounded archival/pruning for high-frequency tables
-- ----------------------------------------------------------------------------
-- Tables: messages, message_blocks, task_events, tag_classification_runs,
--         memory_extraction_runs
--
-- Design rules:
--   * NEVER unbounded: each table is pruned in ctid batches of p_batch_size,
--     one COMMIT per batch, so autovacuum keeps up and locks stay short.
--   * Idempotent: re-running only removes rows older than the cutoff that still
--     satisfy the safety predicates; a second run is a no-op.
--   * Safety predicates protect live/anchored data:
--       - streaming messages are never deleted;
--       - only terminal sessions (completed/failed/aborted/archived) are pruned;
--       - messages referenced by checkpoints or session head/compaction anchors
--         are kept;
--       - message_blocks with approvals or delegation triggers are kept;
--       - classification runs referenced by task_tag_links / dismissals are
--         kept, and only archived tasks are pruned;
--       - task_events are pruned only for archived tasks.
--
-- RETENTION PARAMETERS (defaults below; override at CALL time):
--   p_messages_retention         90 days   messages of terminal sessions
--   p_message_blocks_retention   90 days   atomic blocks of the same sessions
--   p_task_events_retention     180 days   audit timeline of archived tasks
--   p_classification_retention   90 days   terminal classification runs
--   p_memory_runs_retention      90 days   terminal memory-extraction runs
--   p_batch_size                 5000      rows per batch (1..100000)
--   p_dry_run                    false     preview eligible counts, delete none
--
-- OPERATIONAL NOTES:
--   * Run as a superuser or a role with BYPASSRLS. FORCE ROW LEVEL SECURITY is
--     enabled on these tables; a plain owner role would silently match 0 rows.
--   * Invoke through psql (autocommit is required for per-batch COMMIT):
--       psql -X -v ON_ERROR_STOP=1 -f sql/maintenance/archive_high_freq.sql
--       psql -X -v ON_ERROR_STOP=1 \
--         -c "CALL agent_mesh_archive_high_freq(p_dry_run => true)"
--   * Schedule during low traffic. Each batch sets lock_timeout=5s, so a busy
--     table fails that batch and is retried on the next run instead of blocking
--     writers.
--   * Retention must exceed the longest expected task/session lifetime. Pruning
--     terminal classification runs relaxes the permanent v1 idempotency key for
--     those inputs; keep the window generous and prune only archived tasks.
-- ============================================================================

\set ON_ERROR_STOP on

-- ----------------------------------------------------------------------------
-- Helper: delete at most one batch of rows matching p_where (alias "t").
-- Returns the number of rows removed. No transaction control here.
-- ----------------------------------------------------------------------------
CREATE OR REPLACE FUNCTION agent_mesh_archive_batch(
    p_table      regclass,
    p_where      text,
    p_batch_size integer
) RETURNS bigint
LANGUAGE plpgsql
AS $$
DECLARE
    v_deleted bigint;
BEGIN
    -- Transaction-local: reset automatically after the caller's COMMIT.
    PERFORM set_config('lock_timeout', '5s', true);

    EXECUTE format(
        'DELETE FROM %s WHERE ctid IN ('
        '  SELECT t.ctid FROM %s t WHERE (%s) LIMIT %s'
        ')',
        p_table, p_table, p_where, p_batch_size);

    GET DIAGNOSTICS v_deleted = ROW_COUNT;
    RETURN v_deleted;
END $$;

-- ----------------------------------------------------------------------------
-- Main entry point. Loops per table until a batch returns 0, committing each
-- batch so the operation is restart-safe and vacuum friendly.
-- ----------------------------------------------------------------------------
CREATE OR REPLACE PROCEDURE agent_mesh_archive_high_freq(
    IN p_messages_retention        interval DEFAULT interval '90 days',
    IN p_message_blocks_retention  interval DEFAULT interval '90 days',
    IN p_task_events_retention     interval DEFAULT interval '180 days',
    IN p_classification_retention  interval DEFAULT interval '90 days',
    IN p_memory_runs_retention     interval DEFAULT interval '90 days',
    IN p_batch_size                integer  DEFAULT 5000,
    IN p_dry_run                   boolean  DEFAULT false
)
LANGUAGE plpgsql
AS $$
DECLARE
    v_deleted  bigint;
    v_batches  integer;
    v_total    bigint;
    v_pred     text;
BEGIN
    IF p_batch_size < 1 OR p_batch_size > 100000 THEN
        RAISE EXCEPTION 'p_batch_size must be between 1 and 100000, got %', p_batch_size;
    END IF;
    IF p_messages_retention < interval '1 day'
       OR p_message_blocks_retention < interval '1 day'
       OR p_task_events_retention < interval '1 day'
       OR p_classification_retention < interval '1 day'
       OR p_memory_runs_retention < interval '1 day' THEN
        RAISE EXCEPTION 'each retention window must be >= 1 day';
    END IF;

    -- FORCE RLS means a non-bypass role would delete nothing silently.
    IF NOT EXISTS (
        SELECT 1 FROM pg_roles
        WHERE rolname = current_user AND (rolsuper OR rolbypassrls)
    ) THEN
        RAISE EXCEPTION
            'archive requires a superuser or BYPASSRLS role; current_user=% has neither',
            current_user;
    END IF;

    -- 1) message_blocks: heavy content first; reduces cascade work on messages.
    v_pred := format($pred$
        t.created_at < now() - interval %L
        AND EXISTS (
            SELECT 1 FROM messages m
            JOIN sessions s ON s.id = m.session_id
            WHERE m.id = t.message_id
              AND m.created_at < now() - interval %L
              AND s.status IN ('completed','failed','aborted','archived')
        )
        AND NOT EXISTS (SELECT 1 FROM tool_approvals a WHERE a.message_block_id = t.id)
        AND NOT EXISTS (SELECT 1 FROM agent_delegations d WHERE d.trigger_block_id = t.id)
    $pred$, p_message_blocks_retention, p_messages_retention);
    v_total := 0; v_batches := 0;
    LOOP
        IF p_dry_run THEN
            EXECUTE format('SELECT count(*) FROM (SELECT 1 FROM message_blocks t WHERE (%s) LIMIT %s) s',
                           v_pred, p_batch_size) INTO v_deleted;
        ELSE
            v_deleted := agent_mesh_archive_batch('message_blocks', v_pred, p_batch_size);
        END IF;
        EXIT WHEN v_deleted = 0;
        v_total := v_total + v_deleted;
        v_batches := v_batches + 1;
        EXIT WHEN p_dry_run;
        IF v_batches >= 10000 THEN
            RAISE NOTICE 'message_blocks: reached max batches (10000), will resume next run';
            EXIT;
        END IF;
        COMMIT;
    END LOOP;
    RAISE NOTICE 'message_blocks: % rows (% batches, dry_run=%)', v_total, v_batches, p_dry_run;

    -- 2) messages: terminal sessions only, excluding anchors.
    v_pred := format($pred$
        t.created_at < now() - interval %L
        AND t.status <> 'streaming'
        AND EXISTS (
            SELECT 1 FROM sessions s
            WHERE s.id = t.session_id
              AND s.status IN ('completed','failed','aborted','archived')
        )
        AND NOT EXISTS (SELECT 1 FROM checkpoints c WHERE c.message_id = t.id)
        AND NOT EXISTS (SELECT 1 FROM sessions s2 WHERE s2.head_message_id = t.id)
        AND NOT EXISTS (SELECT 1 FROM sessions s3 WHERE s3.compacted_up_to_message_id = t.id)
        -- Deleting a message cascades to its blocks; keep the message if any
        -- block carries an approval or a delegation trigger we must preserve.
        AND NOT EXISTS (
            SELECT 1 FROM message_blocks mb
            WHERE mb.message_id = t.id
              AND (
                  EXISTS (SELECT 1 FROM tool_approvals a WHERE a.message_block_id = mb.id)
                  OR EXISTS (SELECT 1 FROM agent_delegations d WHERE d.trigger_block_id = mb.id)
              )
        )
    $pred$, p_messages_retention);
    v_total := 0; v_batches := 0;
    LOOP
        IF p_dry_run THEN
            EXECUTE format('SELECT count(*) FROM (SELECT 1 FROM messages t WHERE (%s) LIMIT %s) s',
                           v_pred, p_batch_size) INTO v_deleted;
        ELSE
            v_deleted := agent_mesh_archive_batch('messages', v_pred, p_batch_size);
        END IF;
        EXIT WHEN v_deleted = 0;
        v_total := v_total + v_deleted;
        v_batches := v_batches + 1;
        EXIT WHEN p_dry_run;
        IF v_batches >= 10000 THEN
            RAISE NOTICE 'messages: reached max batches (10000), will resume next run';
            EXIT;
        END IF;
        COMMIT;
    END LOOP;
    RAISE NOTICE 'messages: % rows (% batches, dry_run=%)', v_total, v_batches, p_dry_run;

    -- 3) task_events: audit rows of archived tasks.
    v_pred := format($pred$
        t.created_at < now() - interval %L
        AND EXISTS (
            SELECT 1 FROM tasks tk
            WHERE tk.id = t.task_id AND tk.archived_at IS NOT NULL
        )
    $pred$, p_task_events_retention);
    v_total := 0; v_batches := 0;
    LOOP
        IF p_dry_run THEN
            EXECUTE format('SELECT count(*) FROM (SELECT 1 FROM task_events t WHERE (%s) LIMIT %s) s',
                           v_pred, p_batch_size) INTO v_deleted;
        ELSE
            v_deleted := agent_mesh_archive_batch('task_events', v_pred, p_batch_size);
        END IF;
        EXIT WHEN v_deleted = 0;
        v_total := v_total + v_deleted;
        v_batches := v_batches + 1;
        EXIT WHEN p_dry_run;
        IF v_batches >= 10000 THEN
            RAISE NOTICE 'task_events: reached max batches (10000), will resume next run';
            EXIT;
        END IF;
        COMMIT;
    END LOOP;
    RAISE NOTICE 'task_events: % rows (% batches, dry_run=%)', v_total, v_batches, p_dry_run;

    -- 4) tag_classification_runs: terminal runs of archived tasks, unreferenced.
    v_pred := format($pred$
        t.status IN ('succeeded','failed','skipped')
        AND t.created_at < now() - interval %L
        AND EXISTS (
            SELECT 1 FROM tasks tk
            WHERE tk.id = t.task_id AND tk.archived_at IS NOT NULL
        )
        AND NOT EXISTS (SELECT 1 FROM task_tag_links l WHERE l.classifier_run_id = t.id)
        AND NOT EXISTS (SELECT 1 FROM task_tag_dismissals d WHERE d.dismissed_from_run_id = t.id)
    $pred$, p_classification_retention);
    v_total := 0; v_batches := 0;
    LOOP
        IF p_dry_run THEN
            EXECUTE format('SELECT count(*) FROM (SELECT 1 FROM tag_classification_runs t WHERE (%s) LIMIT %s) s',
                           v_pred, p_batch_size) INTO v_deleted;
        ELSE
            v_deleted := agent_mesh_archive_batch('tag_classification_runs', v_pred, p_batch_size);
        END IF;
        EXIT WHEN v_deleted = 0;
        v_total := v_total + v_deleted;
        v_batches := v_batches + 1;
        EXIT WHEN p_dry_run;
        IF v_batches >= 10000 THEN
            RAISE NOTICE 'tag_classification_runs: reached max batches (10000), will resume next run';
            EXIT;
        END IF;
        COMMIT;
    END LOOP;
    RAISE NOTICE 'tag_classification_runs: % rows (% batches, dry_run=%)', v_total, v_batches, p_dry_run;

    -- 5) memory_extraction_runs: terminal runs only.
    v_pred := format($pred$
        t.status IN ('succeeded','failed','skipped','dead_letter')
        AND COALESCE(t.finished_at, t.created_at) < now() - interval %L
    $pred$, p_memory_runs_retention);
    v_total := 0; v_batches := 0;
    LOOP
        IF p_dry_run THEN
            EXECUTE format('SELECT count(*) FROM (SELECT 1 FROM memory_extraction_runs t WHERE (%s) LIMIT %s) s',
                           v_pred, p_batch_size) INTO v_deleted;
        ELSE
            v_deleted := agent_mesh_archive_batch('memory_extraction_runs', v_pred, p_batch_size);
        END IF;
        EXIT WHEN v_deleted = 0;
        v_total := v_total + v_deleted;
        v_batches := v_batches + 1;
        EXIT WHEN p_dry_run;
        IF v_batches >= 10000 THEN
            RAISE NOTICE 'memory_extraction_runs: reached max batches (10000), will resume next run';
            EXIT;
        END IF;
        COMMIT;
    END LOOP;
    RAISE NOTICE 'memory_extraction_runs: % rows (% batches, dry_run=%)', v_total, v_batches, p_dry_run;
END $$;

-- ----------------------------------------------------------------------------
-- Example invocations (the file itself only defines objects, so it is safe to
-- run via -f; uncomment the call you need).
-- ----------------------------------------------------------------------------
-- Dry run with defaults:
-- CALL agent_mesh_archive_high_freq(p_dry_run => true);
-- Real run with 60-day message retention and 500-row batches:
-- CALL agent_mesh_archive_high_freq(
--     p_messages_retention       => interval '60 days',
--     p_message_blocks_retention => interval '60 days',
--     p_batch_size               => 500);

-- Post-run, refresh planner statistics in a separate connection:
-- ANALYZE messages;
-- ANALYZE message_blocks;
-- ANALYZE task_events;
-- ANALYZE tag_classification_runs;
-- ANALYZE memory_extraction_runs;
