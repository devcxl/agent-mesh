-- ============================================================================
-- 00003: Workspace-scoped Tags, Tag Auto-Classification, Built-in Tool Metadata
-- Depends on 00001_init.sql and 00002_task_board.sql.
-- Applied after 00002; this migration replaces tasks.labels with a normalized
-- workspace tag vocabulary and adds classification audit tables.
-- ============================================================================

-- ----------------------------------------------------------------------------
-- 1. 模型供应商类型扩展：TypeSafe System One 与 OpenCode 网关
-- ----------------------------------------------------------------------------
ALTER TABLE model_providers
    DROP CONSTRAINT IF EXISTS model_providers_provider_type_check;
ALTER TABLE model_providers
    ADD CONSTRAINT model_providers_provider_type_check
    CHECK (provider_type IN (
        'anthropic', 'openai_compatible', 'google', 'ollama', 'bedrock',
        'typesafe', 'opencode'
    ));

-- ----------------------------------------------------------------------------
-- 2. 工具执行目标与内置工具标识
--    execution_target: hub（Hub 域服务）/ node（本地执行）/ endpoint（MCP/HTTP）
--    builtin_key: 代码内注册表键，全局唯一，用于幂等 upsert 与默认授权
-- ----------------------------------------------------------------------------
ALTER TABLE tools
    ADD COLUMN execution_target VARCHAR(16) NOT NULL DEFAULT 'node'
    CHECK (execution_target IN ('hub', 'node', 'endpoint'));
ALTER TABLE tools
    ADD COLUMN builtin_key VARCHAR(64);

CREATE UNIQUE INDEX idx_tools_builtin_key
    ON tools (builtin_key) WHERE builtin_key IS NOT NULL;
CREATE INDEX idx_tools_execution_target
    ON tools (execution_target) WHERE is_enabled;

-- ----------------------------------------------------------------------------
-- 3. 任务标签：废弃自由文本 labels，改为工作空间级标签 + 多对多关联
-- ----------------------------------------------------------------------------
ALTER TABLE tasks DROP COLUMN labels;

-- 24. 工作空间标签定义（description 直接作为分类器的判定标准）
CREATE TABLE task_tags (
    id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id   UUID         NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    name           VARCHAR(64)  NOT NULL,
    description    TEXT         NOT NULL DEFAULT '',
    color          VARCHAR(16)  NOT NULL DEFAULT '#64748b' CHECK (color ~ '^#[0-9a-fA-F]{6}$'),
    parent_tag_id  UUID REFERENCES task_tags(id) ON DELETE SET NULL,
    is_archived    BOOLEAN      NOT NULL DEFAULT false,
    metadata       JSONB        NOT NULL DEFAULT '{}',
    created_at     TIMESTAMPTZ  NOT NULL DEFAULT now(),
    updated_at     TIMESTAMPTZ  NOT NULL DEFAULT now(),
    UNIQUE (workspace_id, name)
);

-- 25. 标签自动分类策略（V1 每工作空间一条）
CREATE TABLE tag_classification_policies (
    id                       UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id             UUID         NOT NULL UNIQUE REFERENCES workspaces(id) ON DELETE CASCADE,
    is_enabled               BOOLEAN      NOT NULL DEFAULT true,
    classifier_kind          VARCHAR(32)  NOT NULL CHECK (classifier_kind IN (
                                 'typesafe_systemone', 'llm_structured'
                             )),
    strategy                 VARCHAR(32)  NOT NULL CHECK (strategy IN (
                                 'per_tag_noul', 'single_choice', 'json_multi_label'
                             )),
    model_id                 UUID REFERENCES models(id) ON DELETE SET NULL,
    prompt_template          TEXT,
    -- 结构化输出（llm_structured 策略使用；TypeSafe 策略由标签 description 生成 questions）
    output_schema            JSONB        NOT NULL DEFAULT '{}',
    trigger_events           TEXT[]       NOT NULL DEFAULT '{task.created}',
    min_confidence           NUMERIC(4,3) NOT NULL DEFAULT 0.600
                                 CHECK (min_confidence >= 0 AND min_confidence <= 1),
    max_tags                 SMALLINT     NOT NULL DEFAULT 5 CHECK (max_tags BETWEEN 1 AND 20),
    auto_apply               BOOLEAN      NOT NULL DEFAULT true,
    allow_new_tag_suggestions BOOLEAN     NOT NULL DEFAULT false,
    metadata                 JSONB        NOT NULL DEFAULT '{}',
    created_at               TIMESTAMPTZ  NOT NULL DEFAULT now(),
    updated_at               TIMESTAMPTZ  NOT NULL DEFAULT now(),
    CONSTRAINT chk_classifier_strategy CHECK (
        (classifier_kind = 'typesafe_systemone' AND strategy IN ('per_tag_noul', 'single_choice'))
        OR (classifier_kind = 'llm_structured' AND strategy = 'json_multi_label')
    )
);

-- 26. 分类执行记录（队列 + 审计；suggestions 保存模型原始结构化结果）
CREATE TABLE tag_classification_runs (
    id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    policy_id      UUID         NOT NULL REFERENCES tag_classification_policies(id) ON DELETE CASCADE,
    task_id        UUID         NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    model_id       UUID REFERENCES models(id) ON DELETE SET NULL,
    status         VARCHAR(16)  NOT NULL DEFAULT 'queued' CHECK (status IN (
                       'queued', 'running', 'succeeded', 'failed', 'skipped'
                   )),
    input_hash     VARCHAR(64)  NOT NULL,
    -- [{tag_id, tag_name, confidence, reason, proposed_name?}]
    suggestions    JSONB        NOT NULL DEFAULT '[]',
    applied_tag_ids UUID[]      NOT NULL DEFAULT '{}',
    error          TEXT,
    latency_ms     INTEGER      CHECK (latency_ms IS NULL OR latency_ms >= 0),
    token_usage    JSONB        NOT NULL DEFAULT '{}',
    created_at     TIMESTAMPTZ  NOT NULL DEFAULT now(),
    finished_at    TIMESTAMPTZ
);

-- 27. 任务-标签关联（多标签；区分人工/Agent/分类器来源与置信度）
CREATE TABLE task_tag_links (
    task_id              UUID        NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    tag_id               UUID        NOT NULL REFERENCES task_tags(id) ON DELETE CASCADE,
    source               VARCHAR(16) NOT NULL DEFAULT 'user' CHECK (source IN (
                              'user', 'agent', 'classifier'
                          )),
    confidence           NUMERIC(4,3) CHECK (
                              confidence IS NULL OR (confidence >= 0 AND confidence <= 1)
                          ),
    classifier_run_id    UUID REFERENCES tag_classification_runs(id) ON DELETE SET NULL,
    assigned_by_agent_id UUID REFERENCES agents(id) ON DELETE SET NULL,
    reason               TEXT,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (task_id, tag_id)
);

-- ----------------------------------------------------------------------------
-- 4. 任务活动时间线扩展：标签与自动分类事件
-- ----------------------------------------------------------------------------
ALTER TABLE task_events
    DROP CONSTRAINT IF EXISTS task_events_event_type_check;
ALTER TABLE task_events
    ADD CONSTRAINT task_events_event_type_check CHECK (event_type IN (
        'created', 'updated', 'moved', 'assigned',
        'session_started', 'session_waiting_approval',
        'session_completed', 'session_failed', 'archived',
        'tag_added', 'tag_removed', 'classification_applied'
    ));

-- ----------------------------------------------------------------------------
-- 5. 索引
-- ----------------------------------------------------------------------------
CREATE INDEX idx_task_tags_workspace
    ON task_tags (workspace_id, name) WHERE is_archived = false;
CREATE INDEX idx_task_tag_links_tag
    ON task_tag_links (tag_id);
CREATE INDEX idx_tag_classification_runs_task
    ON tag_classification_runs (task_id, created_at DESC);
CREATE INDEX idx_tag_classification_runs_queue
    ON tag_classification_runs (created_at) WHERE status = 'queued';
CREATE INDEX idx_tag_classification_runs_policy
    ON tag_classification_runs (policy_id, created_at DESC);

-- ----------------------------------------------------------------------------
-- 6. updated_at 触发器
-- ----------------------------------------------------------------------------
DO $$
DECLARE
    t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY['task_tags', 'tag_classification_policies']
    LOOP
        EXECUTE format(
            'CREATE TRIGGER trg_%I_updated_at BEFORE UPDATE ON %I FOR EACH ROW EXECUTE FUNCTION set_updated_at();',
            t, t
        );
    END LOOP;
END $$;
