-- ============================================================================
-- message_blocks_autovacuum.sql — per-table autovacuum baseline
-- ----------------------------------------------------------------------------
-- Tables: message_blocks (primary), plus messages, task_events,
--         tag_classification_runs, memory_extraction_runs.
--
-- WHY: append-heavy, delete-heavy tables (streaming blocks, audit rows, queue
-- runs) accumulate dead tuples far faster than the cluster-wide defaults
-- (vacuum 20% / analyze 10% of the table). On a small 2C4G Hub VPS the default
-- thresholds either fire too late (bloat, slow index scans) or too rarely
-- (stale planner stats after archival).
--
-- WHAT THIS DOES: sets storage parameters on existing tables only. It does NOT
-- change columns, constraints, indexes or RLS. All statements are idempotent
-- (ALTER TABLE ... SET storage_param overwrites the prior value).
--
-- BASELINE (tune with pg_stat_user_tables):
--   scale_factor = 0.02  -> vacuum after ~2% dead tuples instead of 20%
--   threshold    = 500   -> floor so tiny tables still get analyzed
--   analyze      = 0.01 / 100
--   cost delay   = 2ms   -> gentler than 20ms default under concurrent traffic
--
-- RESET (return to cluster defaults):
--   ALTER TABLE message_blocks RESET (autovacuum_vacuum_scale_factor,
--       autovacuum_vacuum_threshold, autovacuum_analyze_scale_factor,
--       autovacuum_analyze_threshold, autovacuum_vacuum_cost_delay);
--   ...repeat per table.
--
-- Apply with:  psql -X -v ON_ERROR_STOP=1 -f sql/maintenance/message_blocks_autovacuum.sql
-- ============================================================================

\set ON_ERROR_STOP on

-- ----------------------------------------------------------------------------
-- message_blocks: highest churn (streaming append + archival delete).
-- ----------------------------------------------------------------------------
ALTER TABLE message_blocks SET (
    autovacuum_vacuum_scale_factor    = 0.02,
    autovacuum_vacuum_threshold       = 500,
    autovacuum_analyze_scale_factor   = 0.01,
    autovacuum_analyze_threshold      = 100,
    autovacuum_vacuum_cost_delay      = 2
);

-- TOAST (large thinking/tool_result content) benefits from its own thresholds.
ALTER TABLE message_blocks SET (
    toast.autovacuum_vacuum_scale_factor  = 0.02,
    toast.autovacuum_vacuum_threshold     = 500,
    toast.autovacuum_vacuum_cost_delay    = 2
);

-- ----------------------------------------------------------------------------
-- messages: billed/append rows; lighter churn than blocks.
-- ----------------------------------------------------------------------------
ALTER TABLE messages SET (
    autovacuum_vacuum_scale_factor    = 0.05,
    autovacuum_vacuum_threshold       = 200,
    autovacuum_analyze_scale_factor   = 0.02,
    autovacuum_analyze_threshold      = 100,
    autovacuum_vacuum_cost_delay      = 2
);

-- ----------------------------------------------------------------------------
-- task_events: append-only audit; large deletes only via archival.
-- ----------------------------------------------------------------------------
ALTER TABLE task_events SET (
    autovacuum_vacuum_scale_factor    = 0.05,
    autovacuum_vacuum_threshold       = 500,
    autovacuum_analyze_scale_factor   = 0.02,
    autovacuum_analyze_threshold      = 200,
    autovacuum_vacuum_cost_delay      = 2
);

-- ----------------------------------------------------------------------------
-- tag_classification_runs: queue + audit, claim/heartbeat update churn.
-- ----------------------------------------------------------------------------
ALTER TABLE tag_classification_runs SET (
    autovacuum_vacuum_scale_factor    = 0.05,
    autovacuum_vacuum_threshold       = 500,
    autovacuum_analyze_scale_factor   = 0.02,
    autovacuum_analyze_threshold      = 200,
    autovacuum_vacuum_cost_delay      = 2
);

-- ----------------------------------------------------------------------------
-- memory_extraction_runs: same queue/lease churn pattern as classification.
-- ----------------------------------------------------------------------------
ALTER TABLE memory_extraction_runs SET (
    autovacuum_vacuum_scale_factor    = 0.05,
    autovacuum_vacuum_threshold       = 500,
    autovacuum_analyze_scale_factor   = 0.02,
    autovacuum_analyze_threshold      = 200,
    autovacuum_vacuum_cost_delay      = 2
);
