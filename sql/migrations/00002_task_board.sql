-- ============================================================================
-- 00002: Task Board Layer
-- One board per workspace (V1). Cards link to sessions and worktrees.
-- Depends on 00001_init.sql (workspaces, devices, agents, worktrees, sessions).
-- ============================================================================

-- +goose Up

-- 20. 任务看板（V1 每工作空间恰好一个）
CREATE TABLE task_boards (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id UUID         NOT NULL UNIQUE REFERENCES workspaces(id) ON DELETE CASCADE,
    name         VARCHAR(128) NOT NULL DEFAULT 'Task Board',
    description  TEXT,
    -- 自动流转策略示例:
    -- {"auto_start_on_ready":false,"auto_move_on_session_start":true,
    --  "auto_move_on_session_complete":true,"completion_column":"review",
    --  "failure_column":"ready"}
    automation   JSONB        NOT NULL DEFAULT '{}',
    created_at   TIMESTAMPTZ  NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ  NOT NULL DEFAULT now()
);

-- 21. 看板列（拖拽顺序 + WIP 上限）
CREATE TABLE task_columns (
    id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    board_id   UUID          NOT NULL REFERENCES task_boards(id) ON DELETE CASCADE,
    name       VARCHAR(64)   NOT NULL,
    category   VARCHAR(16)   NOT NULL CHECK (category IN (
                   'backlog', 'ready', 'active', 'review', 'done'
               )),
    position   NUMERIC(20, 10) NOT NULL,
    wip_limit  INTEGER CHECK (wip_limit IS NULL OR wip_limit > 0),
    is_default BOOLEAN       NOT NULL DEFAULT false,
    created_at TIMESTAMPTZ   NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ   NOT NULL DEFAULT now(),
    UNIQUE (board_id, name)
);

-- 22. 任务卡片
CREATE TABLE tasks (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    board_id            UUID         NOT NULL REFERENCES task_boards(id) ON DELETE CASCADE,
    column_id           UUID         NOT NULL REFERENCES task_columns(id) ON DELETE RESTRICT,
    title               VARCHAR(255) NOT NULL,
    description         TEXT,
    priority            VARCHAR(8)   NOT NULL DEFAULT 'P2' CHECK (priority IN (
                            'P0', 'P1', 'P2', 'P3'
                        )),
    position            NUMERIC(20, 10) NOT NULL,
    labels              TEXT[]       NOT NULL DEFAULT '{}',
    assignee_agent_id   UUID REFERENCES agents(id) ON DELETE SET NULL,
    worktree_id         UUID REFERENCES worktrees(id) ON DELETE SET NULL,
    -- 当前执行会话；外键在 sessions.task_id 建立后补齐
    active_session_id   UUID,
    due_at              TIMESTAMPTZ,
    created_by_device_id UUID REFERENCES devices(id) ON DELETE SET NULL,
    metadata            JSONB        NOT NULL DEFAULT '{}',
    archived_at         TIMESTAMPTZ,
    created_at          TIMESTAMPTZ  NOT NULL DEFAULT now(),
    updated_at          TIMESTAMPTZ  NOT NULL DEFAULT now()
);

-- 会话侧：保留任务执行历史（一个任务可多次执行）
ALTER TABLE sessions
    ADD COLUMN task_id UUID;
ALTER TABLE sessions
    ADD CONSTRAINT fk_sessions_task
    FOREIGN KEY (task_id) REFERENCES tasks(id) ON DELETE SET NULL;

-- 补齐 tasks -> sessions 的当前执行会话外键
ALTER TABLE tasks
    ADD CONSTRAINT fk_tasks_active_session
    FOREIGN KEY (active_session_id) REFERENCES sessions(id) ON DELETE SET NULL;

-- 23. 任务活动时间线（Append-only 审计）
CREATE TABLE task_events (
    id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    task_id        UUID        NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    actor_type     VARCHAR(16) NOT NULL CHECK (actor_type IN ('user', 'agent', 'system')),
    actor_agent_id UUID REFERENCES agents(id) ON DELETE SET NULL,
    actor_device_id UUID REFERENCES devices(id) ON DELETE SET NULL,
    event_type     VARCHAR(32) NOT NULL CHECK (event_type IN (
                       'created', 'updated', 'moved', 'assigned',
                       'session_started', 'session_waiting_approval',
                       'session_completed', 'session_failed', 'archived'
                   )),
    from_column_id UUID REFERENCES task_columns(id) ON DELETE SET NULL,
    to_column_id   UUID REFERENCES task_columns(id) ON DELETE SET NULL,
    payload        JSONB       NOT NULL DEFAULT '{}',
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- ============================================================================
-- 索引
-- ============================================================================

-- 看板列排序与默认列唯一性
CREATE INDEX idx_task_columns_board_position
    ON task_columns (board_id, position);
CREATE UNIQUE INDEX idx_task_columns_default
    ON task_columns (board_id) WHERE is_default;

-- 列内卡片排序（拖拽）、看板增量刷新
CREATE INDEX idx_tasks_column_position
    ON tasks (column_id, position) WHERE archived_at IS NULL;
CREATE INDEX idx_tasks_board_updated
    ON tasks (board_id, updated_at DESC);

-- 指派与运行中任务查询
CREATE INDEX idx_tasks_assignee
    ON tasks (assignee_agent_id)
    WHERE assignee_agent_id IS NOT NULL AND archived_at IS NULL;
CREATE INDEX idx_tasks_active_session
    ON tasks (active_session_id) WHERE active_session_id IS NOT NULL;

-- 任务执行历史与活动时间线
CREATE INDEX idx_sessions_task
    ON sessions (task_id) WHERE task_id IS NOT NULL;
CREATE INDEX idx_task_events_task_created
    ON task_events (task_id, created_at DESC);

-- ============================================================================
-- updated_at 触发器（复用 00001 的 set_updated_at）
-- ============================================================================

-- +goose StatementBegin
DO $$
DECLARE
    t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY['task_boards', 'task_columns', 'tasks']
    LOOP
        EXECUTE format(
            'CREATE TRIGGER trg_%I_updated_at BEFORE UPDATE ON %I FOR EACH ROW EXECUTE FUNCTION set_updated_at();',
            t, t
        );
    END LOOP;
END $$;
-- +goose StatementEnd

-- +goose Down

DROP TABLE IF EXISTS task_events;

-- 先解除 sessions -> tasks 的反向外键，再删任务表。
ALTER TABLE IF EXISTS sessions
    DROP CONSTRAINT IF EXISTS fk_sessions_task;
ALTER TABLE IF EXISTS tasks
    DROP CONSTRAINT IF EXISTS fk_tasks_active_session;

DROP TABLE IF EXISTS tasks;
DROP TABLE IF EXISTS task_columns;
DROP TABLE IF EXISTS task_boards;

ALTER TABLE IF EXISTS sessions
    DROP COLUMN IF EXISTS task_id;
