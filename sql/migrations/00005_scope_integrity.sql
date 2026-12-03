-- ============================================================================
-- 00005: Same-domain (workspace / task / session / message) integrity
-- ============================================================================
-- Adds denormalized scope keys and validated composite foreign keys so that:
--   * tasks board/column, task worktree/active session, session worktree/task,
--     and a worktree lease stay inside the owning workspace;
--   * tasks.active_session_id and sessions.task_id name the same task;
--   * a task-tag link's tag, and its classifier run, belong to the same task's
--     workspace/task; a run's policy and task share one workspace;
--   * an approval and its block share a session; the compaction watermark is a
--     message of that session.
--
-- Historical domain columns are never rewritten or deleted.  The migration
-- fails closed on legacy scope mismatches: the whole transaction rolls back,
-- original data stays intact, and the operator fixes the reported rows before
-- re-running the maintenance-window upgrade.  Key-changing parent UPDATEs are
-- RESTRICTed; nullable FKs use ON DELETE SET NULL (column) so those deletes
-- clear only the optional reference and keep the NOT NULL scope key.
-- ============================================================================

-- +goose Up

-- Serialize the backfill/DDL window: ALTER TABLE takes ACCESS EXCLUSIVE anyway;
-- locking parents first prevents a concurrent reparent racing the backfill.
LOCK TABLE
    task_boards, task_columns, tasks, sessions, worktrees, messages,
    message_blocks, tool_approvals, task_tags, task_tag_links,
    tag_classification_policies, tag_classification_runs
IN ACCESS EXCLUSIVE MODE;

-- ----------------------------------------------------------------------------
-- 1. Denormalized scope keys (backfilled only; domain columns are untouched)
-- ----------------------------------------------------------------------------
ALTER TABLE tasks ADD COLUMN workspace_id UUID;
ALTER TABLE message_blocks ADD COLUMN session_id UUID;
ALTER TABLE tag_classification_runs ADD COLUMN workspace_id UUID;
ALTER TABLE task_tag_links ADD COLUMN workspace_id UUID;

UPDATE tasks t SET workspace_id = b.workspace_id
FROM task_boards b WHERE b.id = t.board_id;
UPDATE message_blocks mb SET session_id = m.session_id
FROM messages m WHERE m.id = mb.message_id;
UPDATE task_tag_links l SET workspace_id = t.workspace_id
FROM tasks t WHERE t.id = l.task_id;
UPDATE tag_classification_runs r SET workspace_id = t.workspace_id
FROM tasks t WHERE t.id = r.task_id;

ALTER TABLE tasks ALTER COLUMN workspace_id SET NOT NULL;
ALTER TABLE message_blocks ALTER COLUMN session_id SET NOT NULL;
ALTER TABLE tag_classification_runs ALTER COLUMN workspace_id SET NOT NULL;
ALTER TABLE task_tag_links ALTER COLUMN workspace_id SET NOT NULL;

-- ----------------------------------------------------------------------------
-- 2. Fill helpers: callers may omit the derived key; explicit values are
--    always checked by the composite FK.
-- ----------------------------------------------------------------------------
-- +goose StatementBegin
CREATE FUNCTION scope_set_task_workspace() RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    NEW.workspace_id := (SELECT b.workspace_id FROM task_boards b WHERE b.id = NEW.board_id);
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE FUNCTION scope_set_message_block_session() RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    NEW.session_id := (SELECT m.session_id FROM messages m WHERE m.id = NEW.message_id);
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE FUNCTION scope_set_classification_run_workspace() RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    NEW.workspace_id := (SELECT t.workspace_id FROM tasks t WHERE t.id = NEW.task_id);
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE FUNCTION scope_set_task_tag_link_workspace() RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    NEW.workspace_id := (SELECT t.workspace_id FROM tasks t WHERE t.id = NEW.task_id);
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER trg_tasks_scope_workspace BEFORE INSERT ON tasks
    FOR EACH ROW WHEN (NEW.workspace_id IS NULL) EXECUTE FUNCTION scope_set_task_workspace();
CREATE TRIGGER trg_message_blocks_scope_session BEFORE INSERT ON message_blocks
    FOR EACH ROW WHEN (NEW.session_id IS NULL) EXECUTE FUNCTION scope_set_message_block_session();
CREATE TRIGGER trg_tag_classification_runs_scope_workspace BEFORE INSERT ON tag_classification_runs
    FOR EACH ROW WHEN (NEW.workspace_id IS NULL) EXECUTE FUNCTION scope_set_classification_run_workspace();
CREATE TRIGGER trg_task_tag_links_scope_workspace BEFORE INSERT ON task_tag_links
    FOR EACH ROW WHEN (NEW.workspace_id IS NULL) EXECUTE FUNCTION scope_set_task_tag_link_workspace();

-- ----------------------------------------------------------------------------
-- 3. Unique keys used as composite-FK targets.  Each pair starts with an
--    already-unique id, so these only add the second scope column.
-- ----------------------------------------------------------------------------
ALTER TABLE task_boards ADD CONSTRAINT uq_task_boards_id_workspace UNIQUE (id, workspace_id);
ALTER TABLE task_columns ADD CONSTRAINT uq_task_columns_board_id UNIQUE (board_id, id);
ALTER TABLE tasks ADD CONSTRAINT uq_tasks_id_workspace UNIQUE (id, workspace_id);
ALTER TABLE sessions
    ADD CONSTRAINT uq_sessions_id_workspace UNIQUE (id, workspace_id),
    ADD CONSTRAINT uq_sessions_id_task UNIQUE (id, task_id);
ALTER TABLE worktrees ADD CONSTRAINT uq_worktrees_id_workspace UNIQUE (id, workspace_id);
ALTER TABLE messages ADD CONSTRAINT uq_messages_id_session UNIQUE (id, session_id);
ALTER TABLE message_blocks ADD CONSTRAINT uq_message_blocks_id_session UNIQUE (id, session_id);
ALTER TABLE task_tags ADD CONSTRAINT uq_task_tags_id_workspace UNIQUE (id, workspace_id);
ALTER TABLE tag_classification_policies
    ADD CONSTRAINT uq_tag_classification_policies_id_workspace UNIQUE (id, workspace_id);
ALTER TABLE tag_classification_runs
    ADD CONSTRAINT uq_tag_classification_runs_id_task UNIQUE (id, task_id);

-- ----------------------------------------------------------------------------
-- 4. Composite foreign keys (validated; dirty data aborts the migration)
-- ----------------------------------------------------------------------------
ALTER TABLE tasks
    ADD CONSTRAINT fk_tasks_board_scope
        FOREIGN KEY (board_id, workspace_id) REFERENCES task_boards (id, workspace_id)
        ON DELETE CASCADE ON UPDATE RESTRICT,
    ADD CONSTRAINT fk_tasks_board_column
        FOREIGN KEY (board_id, column_id) REFERENCES task_columns (board_id, id)
        ON DELETE RESTRICT ON UPDATE RESTRICT,
    ADD CONSTRAINT fk_tasks_worktree_scope
        FOREIGN KEY (worktree_id, workspace_id) REFERENCES worktrees (id, workspace_id)
        ON DELETE SET NULL (worktree_id) ON UPDATE RESTRICT,
    ADD CONSTRAINT fk_tasks_active_session_scope
        FOREIGN KEY (active_session_id, workspace_id) REFERENCES sessions (id, workspace_id)
        ON DELETE SET NULL (active_session_id) ON UPDATE RESTRICT,
    ADD CONSTRAINT fk_tasks_active_session_task
        FOREIGN KEY (active_session_id, id) REFERENCES sessions (id, task_id)
        ON DELETE SET NULL (active_session_id) ON UPDATE RESTRICT;

ALTER TABLE sessions
    ADD CONSTRAINT fk_sessions_worktree_scope
        FOREIGN KEY (worktree_id, workspace_id) REFERENCES worktrees (id, workspace_id)
        ON DELETE SET NULL (worktree_id) ON UPDATE RESTRICT,
    ADD CONSTRAINT fk_sessions_task_scope
        FOREIGN KEY (task_id, workspace_id) REFERENCES tasks (id, workspace_id)
        ON DELETE SET NULL (task_id) ON UPDATE RESTRICT,
    ADD CONSTRAINT fk_sessions_compacted_message_scope
        FOREIGN KEY (compacted_up_to_message_id, id) REFERENCES messages (id, session_id)
        ON DELETE SET NULL (compacted_up_to_message_id) ON UPDATE RESTRICT;

ALTER TABLE worktrees
    ADD CONSTRAINT fk_worktrees_lease_session_scope
        FOREIGN KEY (lease_session_id, workspace_id) REFERENCES sessions (id, workspace_id)
        ON DELETE SET NULL (lease_session_id) ON UPDATE RESTRICT;

ALTER TABLE message_blocks
    ADD CONSTRAINT fk_message_blocks_message_scope
        FOREIGN KEY (message_id, session_id) REFERENCES messages (id, session_id)
        ON DELETE CASCADE ON UPDATE RESTRICT;

ALTER TABLE tool_approvals
    ADD CONSTRAINT fk_tool_approvals_block_scope
        FOREIGN KEY (message_block_id, session_id) REFERENCES message_blocks (id, session_id)
        ON DELETE CASCADE ON UPDATE RESTRICT;

ALTER TABLE task_tags
    ADD CONSTRAINT fk_task_tags_parent_scope
        FOREIGN KEY (parent_tag_id, workspace_id) REFERENCES task_tags (id, workspace_id)
        ON DELETE SET NULL (parent_tag_id) ON UPDATE RESTRICT;

ALTER TABLE task_tag_links
    ADD CONSTRAINT fk_task_tag_links_task_scope
        FOREIGN KEY (task_id, workspace_id) REFERENCES tasks (id, workspace_id)
        ON DELETE CASCADE ON UPDATE RESTRICT,
    ADD CONSTRAINT fk_task_tag_links_tag_scope
        FOREIGN KEY (tag_id, workspace_id) REFERENCES task_tags (id, workspace_id)
        ON DELETE CASCADE ON UPDATE RESTRICT,
    ADD CONSTRAINT fk_task_tag_links_classifier_run_task
        FOREIGN KEY (classifier_run_id, task_id) REFERENCES tag_classification_runs (id, task_id)
        ON DELETE SET NULL (classifier_run_id) ON UPDATE RESTRICT;

ALTER TABLE tag_classification_runs
    ADD CONSTRAINT fk_tag_classification_runs_policy_scope
        FOREIGN KEY (policy_id, workspace_id) REFERENCES tag_classification_policies (id, workspace_id)
        ON DELETE CASCADE ON UPDATE RESTRICT,
    ADD CONSTRAINT fk_tag_classification_runs_task_scope
        FOREIGN KEY (task_id, workspace_id) REFERENCES tasks (id, workspace_id)
        ON DELETE CASCADE ON UPDATE RESTRICT;

-- ----------------------------------------------------------------------------
-- 5. Child-side indexes for FK actions.  tasks.column_id already has a partial
--    index; FK actions also inspect archived rows, hence the full composite.
-- ----------------------------------------------------------------------------
CREATE INDEX idx_tasks_column_board_scope ON tasks (column_id, board_id);
CREATE INDEX idx_tasks_worktree_scope ON tasks (worktree_id, workspace_id)
    WHERE worktree_id IS NOT NULL;
CREATE INDEX idx_sessions_worktree_scope ON sessions (worktree_id, workspace_id)
    WHERE worktree_id IS NOT NULL;
CREATE INDEX idx_sessions_compacted_scope ON sessions (compacted_up_to_message_id, id)
    WHERE compacted_up_to_message_id IS NOT NULL;
CREATE INDEX idx_worktrees_lease_session_scope ON worktrees (lease_session_id, workspace_id)
    WHERE lease_session_id IS NOT NULL;
CREATE INDEX idx_task_tag_links_run_task ON task_tag_links (classifier_run_id, task_id)
    WHERE classifier_run_id IS NOT NULL;

-- +goose Down

DROP INDEX IF EXISTS idx_task_tag_links_run_task;
DROP INDEX IF EXISTS idx_worktrees_lease_session_scope;
DROP INDEX IF EXISTS idx_sessions_compacted_scope;
DROP INDEX IF EXISTS idx_sessions_worktree_scope;
DROP INDEX IF EXISTS idx_tasks_worktree_scope;
DROP INDEX IF EXISTS idx_tasks_column_board_scope;

ALTER TABLE tag_classification_runs
    DROP CONSTRAINT IF EXISTS fk_tag_classification_runs_task_scope,
    DROP CONSTRAINT IF EXISTS fk_tag_classification_runs_policy_scope;
ALTER TABLE task_tag_links
    DROP CONSTRAINT IF EXISTS fk_task_tag_links_classifier_run_task,
    DROP CONSTRAINT IF EXISTS fk_task_tag_links_tag_scope,
    DROP CONSTRAINT IF EXISTS fk_task_tag_links_task_scope;
ALTER TABLE task_tags DROP CONSTRAINT IF EXISTS fk_task_tags_parent_scope;
ALTER TABLE tool_approvals DROP CONSTRAINT IF EXISTS fk_tool_approvals_block_scope;
ALTER TABLE message_blocks DROP CONSTRAINT IF EXISTS fk_message_blocks_message_scope;
ALTER TABLE worktrees DROP CONSTRAINT IF EXISTS fk_worktrees_lease_session_scope;
ALTER TABLE sessions
    DROP CONSTRAINT IF EXISTS fk_sessions_compacted_message_scope,
    DROP CONSTRAINT IF EXISTS fk_sessions_task_scope,
    DROP CONSTRAINT IF EXISTS fk_sessions_worktree_scope;
ALTER TABLE tasks
    DROP CONSTRAINT IF EXISTS fk_tasks_active_session_task,
    DROP CONSTRAINT IF EXISTS fk_tasks_active_session_scope,
    DROP CONSTRAINT IF EXISTS fk_tasks_worktree_scope,
    DROP CONSTRAINT IF EXISTS fk_tasks_board_column,
    DROP CONSTRAINT IF EXISTS fk_tasks_board_scope;

ALTER TABLE tag_classification_runs DROP CONSTRAINT IF EXISTS uq_tag_classification_runs_id_task;
ALTER TABLE tag_classification_policies DROP CONSTRAINT IF EXISTS uq_tag_classification_policies_id_workspace;
ALTER TABLE task_tags DROP CONSTRAINT IF EXISTS uq_task_tags_id_workspace;
ALTER TABLE message_blocks DROP CONSTRAINT IF EXISTS uq_message_blocks_id_session;
ALTER TABLE messages DROP CONSTRAINT IF EXISTS uq_messages_id_session;
ALTER TABLE worktrees DROP CONSTRAINT IF EXISTS uq_worktrees_id_workspace;
ALTER TABLE sessions
    DROP CONSTRAINT IF EXISTS uq_sessions_id_task,
    DROP CONSTRAINT IF EXISTS uq_sessions_id_workspace;
ALTER TABLE tasks DROP CONSTRAINT IF EXISTS uq_tasks_id_workspace;
ALTER TABLE task_columns DROP CONSTRAINT IF EXISTS uq_task_columns_board_id;
ALTER TABLE task_boards DROP CONSTRAINT IF EXISTS uq_task_boards_id_workspace;

DROP TRIGGER IF EXISTS trg_task_tag_links_scope_workspace ON task_tag_links;
DROP TRIGGER IF EXISTS trg_tag_classification_runs_scope_workspace ON tag_classification_runs;
DROP TRIGGER IF EXISTS trg_message_blocks_scope_session ON message_blocks;
DROP TRIGGER IF EXISTS trg_tasks_scope_workspace ON tasks;
DROP FUNCTION IF EXISTS scope_set_task_tag_link_workspace();
DROP FUNCTION IF EXISTS scope_set_classification_run_workspace();
DROP FUNCTION IF EXISTS scope_set_message_block_session();
DROP FUNCTION IF EXISTS scope_set_task_workspace();

ALTER TABLE task_tag_links DROP COLUMN IF EXISTS workspace_id;
ALTER TABLE tag_classification_runs DROP COLUMN IF EXISTS workspace_id;
ALTER TABLE message_blocks DROP COLUMN IF EXISTS session_id;
ALTER TABLE tasks DROP COLUMN IF EXISTS workspace_id;
