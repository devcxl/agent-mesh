-- ============================================================================
-- 00008: Personal/Team Auth & RBAC, Fail-Closed PostgreSQL RLS, Residual
--        Composite FKs, Delegation & Memory Queue Lifecycles, Startup
--        Reconcile, Budget Reservation, Branching Checkpoints & Bidirectional
--        Git Sync, Storage Object Refcounting, Notification Channels
-- Depends on: 00001..00007 (preserves all 00005 composite FKs, 00006 execution
--             lifecycle functions & NUMERIC(18,6) precision, and 00007 queue
--             v1 contract).
-- Target: PostgreSQL 16+
-- ============================================================================

-- +goose Up

-- ============================================================================
-- 1. 个人与小团队统一身份、RBAC 与认证层（新增 4 表：28~31）
-- ============================================================================

CREATE TABLE users (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    email            VARCHAR(255) UNIQUE,
    display_name     VARCHAR(128) NOT NULL,
    system_role      VARCHAR(32)  NOT NULL DEFAULT 'member' CHECK (system_role IN (
                         'owner', 'admin', 'member'
                     )),
    status           VARCHAR(32)  NOT NULL DEFAULT 'active' CHECK (status IN (
                         'active', 'disabled'
                     )),
    auth_provider    VARCHAR(32)  NOT NULL DEFAULT 'local' CHECK (auth_provider IN (
                         'local', 'oidc', 'passkey'
                     )),
    external_subject VARCHAR(255),
    password_hash    TEXT,
    token_version    INTEGER      NOT NULL DEFAULT 1 CHECK (token_version >= 1),
    created_at       TIMESTAMPTZ  NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ  NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX idx_users_external_subject
    ON users (auth_provider, external_subject)
    WHERE external_subject IS NOT NULL;

CREATE TABLE workspace_members (
    workspace_id UUID        NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    user_id      UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    role         VARCHAR(32) NOT NULL DEFAULT 'member' CHECK (role IN (
                     'owner', 'admin', 'member', 'viewer'
                 )),
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, user_id)
);

CREATE INDEX idx_workspace_members_user
    ON workspace_members (user_id, workspace_id);

CREATE TABLE auth_refresh_tokens (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id         UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    device_id       UUID        NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    token_hash      VARCHAR(64) NOT NULL UNIQUE, -- SHA-256
    family_id       UUID        NOT NULL,        -- 轮换家族；检测到重放时整族吊销
    rotated_from_id UUID REFERENCES auth_refresh_tokens(id) ON DELETE SET NULL,
    expires_at      TIMESTAMPTZ NOT NULL,
    revoked_at      TIMESTAMPTZ,
    last_used_at    TIMESTAMPTZ,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_auth_refresh_tokens_user_active
    ON auth_refresh_tokens (user_id, device_id)
    WHERE revoked_at IS NULL;
CREATE INDEX idx_auth_refresh_tokens_family
    ON auth_refresh_tokens (family_id)
    WHERE revoked_at IS NULL;

CREATE TABLE device_workspaces (
    device_id          UUID        NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    workspace_id       UUID        NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    access_mode        VARCHAR(32) NOT NULL DEFAULT 'execute' CHECK (access_mode IN (
                           'execute', 'read_only'
                       )),
    granted_by_user_id UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (device_id, workspace_id)
);

CREATE INDEX idx_device_workspaces_workspace
    ON device_workspaces (workspace_id, device_id);

-- ============================================================================
-- 2. 基础设施与工作流补齐表（新增 6 表：32~37）
-- ============================================================================

-- 32. 按工作空间隔离的对象存储物理实体 + 引用计数（防跨空间侧信道与 GC 误删）
CREATE TABLE storage_objects (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id      UUID        NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    storage_backend   VARCHAR(32) NOT NULL DEFAULT 's3' CHECK (storage_backend IN (
                          'local', 's3', 'r2', 'minio'
                      )),
    sha256            VARCHAR(64) NOT NULL,
    size_bytes        BIGINT      NOT NULL CHECK (size_bytes >= 0),
    storage_uri       TEXT        NOT NULL UNIQUE, -- workspaces/<workspace_id>/blobs/<sha256>
    ref_count         INTEGER     NOT NULL DEFAULT 0 CHECK (ref_count >= 0),
    gc_status         VARCHAR(16) NOT NULL DEFAULT 'active' CHECK (gc_status IN (
                          'active', 'pending_delete', 'deleted'
                      )),
    pending_delete_at TIMESTAMPTZ,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (workspace_id, storage_backend, sha256),
    CONSTRAINT uq_storage_objects_id_workspace UNIQUE (id, workspace_id)
);

CREATE INDEX idx_storage_objects_gc
    ON storage_objects (pending_delete_at)
    WHERE gc_status = 'pending_delete';

-- 33. 自托管推送与通知通道（Web Push VAPID / Webhook / ntfy / Bark / IM / Email）
CREATE TABLE notification_channels (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id      UUID         NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    workspace_id UUID REFERENCES workspaces(id) ON DELETE CASCADE, -- NULL 为用户全局默认
    device_id    UUID REFERENCES devices(id) ON DELETE CASCADE,
    channel_type VARCHAR(32)  NOT NULL CHECK (channel_type IN (
                     'web_push', 'webhook', 'ntfy', 'bark',
                     'telegram', 'slack', 'feishu', 'wecom', 'email'
                 )),
    name         VARCHAR(128) NOT NULL,
    config       JSONB        NOT NULL DEFAULT '{}',
    secret_id    UUID REFERENCES secrets(id) ON DELETE SET NULL,
    is_enabled   BOOLEAN      NOT NULL DEFAULT true,
    created_at   TIMESTAMPTZ  NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ  NOT NULL DEFAULT now()
);

CREATE INDEX idx_notification_channels_user_enabled
    ON notification_channels (user_id, workspace_id)
    WHERE is_enabled;

-- 34. 控制面写 RPC 幂等键（builtin/execute 防重试重复建卡/建会话）
CREATE TABLE hub_idempotency_keys (
    workspace_id     UUID         NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    idempotency_key  VARCHAR(160) NOT NULL,
    operation        VARCHAR(64)  NOT NULL,
    request_hash     VARCHAR(64)  NOT NULL,
    status           VARCHAR(16)  NOT NULL DEFAULT 'in_progress' CHECK (status IN (
                         'in_progress', 'completed', 'failed'
                     )),
    response_payload JSONB,
    expires_at       TIMESTAMPTZ  NOT NULL,
    created_at       TIMESTAMPTZ  NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ  NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, idempotency_key)
);

CREATE INDEX idx_hub_idempotency_expires
    ON hub_idempotency_keys (expires_at);

-- 35. 任务依赖 DAG
CREATE TABLE task_dependencies (
    workspace_id       UUID        NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    task_id            UUID        NOT NULL,
    depends_on_task_id UUID        NOT NULL,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (task_id, depends_on_task_id),
    CHECK (task_id <> depends_on_task_id)
);

CREATE INDEX idx_task_dependencies_dep
    ON task_dependencies (workspace_id, depends_on_task_id);

-- 36. 标签分类人工拒绝反馈（防重跑打回 + 评测负样本）
CREATE TABLE task_tag_dismissals (
    workspace_id          UUID        NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    task_id               UUID        NOT NULL,
    tag_id                UUID        NOT NULL,
    dismissed_by_user_id  UUID REFERENCES users(id) ON DELETE SET NULL,
    dismissed_from_run_id UUID,
    reason                TEXT,
    created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (task_id, tag_id)
);

CREATE INDEX idx_task_tag_dismissals_ws_tag
    ON task_tag_dismissals (workspace_id, tag_id);

-- 37. 异步记忆提炼持久化队列（沿用 00007 claim_token + 租约 + 心跳 + 死信模式）
CREATE TABLE memory_extraction_runs (
    id                   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id         UUID           NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    session_id           UUID           NOT NULL,
    up_to_message_id     UUID,
    status               VARCHAR(16)    NOT NULL DEFAULT 'queued' CHECK (status IN (
                             'queued', 'running', 'succeeded', 'failed', 'skipped', 'dead_letter'
                         )),
    input_hash           VARCHAR(64)    NOT NULL,
    claim_token          UUID,
    claimed_by           VARCHAR(128),
    claimed_at           TIMESTAMPTZ,
    claim_expires_at     TIMESTAMPTZ,
    last_heartbeat_at    TIMESTAMPTZ,
    attempt_count        INTEGER        NOT NULL DEFAULT 0,
    max_attempts         SMALLINT       NOT NULL DEFAULT 3,
    next_retry_at        TIMESTAMPTZ    NOT NULL DEFAULT now(),
    model_id             UUID REFERENCES models(id) ON DELETE SET NULL,
    token_usage          JSONB          NOT NULL DEFAULT '{}',
    cost_usd             NUMERIC(18, 6) NOT NULL DEFAULT 0.000000 CHECK (cost_usd >= 0),
    extracted_memory_ids UUID[]         NOT NULL DEFAULT '{}',
    error_code           VARCHAR(64),
    error                TEXT,
    finished_at          TIMESTAMPTZ,
    created_at           TIMESTAMPTZ    NOT NULL DEFAULT now(),
    updated_at           TIMESTAMPTZ    NOT NULL DEFAULT now(),
    CONSTRAINT chk_mem_runs_attempts
        CHECK (attempt_count >= 0 AND attempt_count <= max_attempts AND max_attempts BETWEEN 1 AND 20),
    CONSTRAINT chk_mem_runs_claim_state
        CHECK (status <> 'running' OR (
            claim_token IS NOT NULL AND claimed_by IS NOT NULL
            AND claimed_at IS NOT NULL AND claim_expires_at IS NOT NULL
        )),
    CONSTRAINT chk_mem_runs_expiry
        CHECK (claim_expires_at IS NULL OR claimed_at IS NULL OR claim_expires_at > claimed_at),
    CONSTRAINT chk_mem_runs_terminal_finished
        CHECK (status NOT IN ('succeeded', 'failed', 'skipped', 'dead_letter') OR finished_at IS NOT NULL)
);

CREATE UNIQUE INDEX uq_mem_runs_active_dedup
    ON memory_extraction_runs (session_id, input_hash)
    WHERE status IN ('queued', 'running');
CREATE INDEX idx_mem_runs_queue_ready
    ON memory_extraction_runs (next_retry_at, created_at)
    WHERE status = 'queued';
CREATE INDEX idx_mem_runs_claim_expiry
    ON memory_extraction_runs (claim_expires_at)
    WHERE status = 'running' AND claim_expires_at IS NOT NULL;

-- ============================================================================
-- 3. 现有表增量扩展（复用 00005 scope 列、00006 NUMERIC(18,6)/生命周期、00007 队列）
-- ============================================================================

-- 3.1 devices：归属用户、token 版本、协议/工具能力协商、排除网络/广播地址
ALTER TABLE devices
    ADD COLUMN owner_user_id           UUID REFERENCES users(id) ON DELETE SET NULL,
    ADD COLUMN auth_token_version      INTEGER     NOT NULL DEFAULT 1 CHECK (auth_token_version >= 1),
    ADD COLUMN protocol_version        VARCHAR(32) NOT NULL DEFAULT 'v1',
    ADD COLUMN supported_builtin_keys  TEXT[]      NOT NULL DEFAULT '{}',
    ADD COLUMN max_concurrent_sessions INTEGER     NOT NULL DEFAULT 4 CHECK (max_concurrent_sessions BETWEEN 1 AND 100);

ALTER TABLE devices DROP CONSTRAINT IF EXISTS chk_devices_wg_config;
ALTER TABLE devices
    ADD CONSTRAINT chk_devices_wg_config CHECK (
        (wg_ip IS NULL AND wg_public_key IS NULL)
        OR (
            wg_ip IS NOT NULL
            AND wg_public_key IS NOT NULL
            AND masklen(wg_ip) = 32
            AND wg_ip << inet '10.66.0.0/16'
            AND wg_ip <> inet '10.66.0.0/32'
            AND wg_ip <> inet '10.66.0.1/32'
            AND wg_ip <> inet '10.66.255.255/32'
        )
    );

-- 3.2 enrollment_tokens
ALTER TABLE enrollment_tokens
    ADD COLUMN created_by_user_id UUID REFERENCES users(id) ON DELETE SET NULL,
    ADD COLUMN target_user_id     UUID REFERENCES users(id) ON DELETE SET NULL,
    ADD COLUMN workspace_ids      UUID[] NOT NULL DEFAULT '{}';

-- 3.3 secrets：AES-256-GCM AAD 版本标记
ALTER TABLE secrets
    ADD COLUMN aad_version        SMALLINT NOT NULL DEFAULT 1 CHECK (aad_version >= 1),
    ADD COLUMN created_by_user_id UUID REFERENCES users(id) ON DELETE SET NULL;

-- 3.4 workspaces：个人/团队模式、词表版本、周期预算（NUMERIC(18,6)）与并发上限
ALTER TABLE workspaces
    ADD COLUMN owner_user_id           UUID REFERENCES users(id) ON DELETE SET NULL,
    ADD COLUMN workspace_mode          VARCHAR(16)    NOT NULL DEFAULT 'personal' CHECK (workspace_mode IN ('personal', 'team')),
    ADD COLUMN tag_vocab_version       BIGINT         NOT NULL DEFAULT 1 CHECK (tag_vocab_version >= 1),
    ADD COLUMN monthly_budget_usd      NUMERIC(18, 6) CHECK (monthly_budget_usd IS NULL OR monthly_budget_usd >= 0),
    ADD COLUMN budget_period_start     TIMESTAMPTZ    NOT NULL DEFAULT date_trunc('month', now()),
    ADD COLUMN budget_period_spent_usd NUMERIC(18, 6) NOT NULL DEFAULT 0.000000 CHECK (budget_period_spent_usd >= 0),
    ADD COLUMN max_concurrent_sessions INTEGER        NOT NULL DEFAULT 10 CHECK (max_concurrent_sessions BETWEEN 1 AND 200);

-- 3.5 agents：全局及每工作空间至多一个默认 Agent
CREATE UNIQUE INDEX idx_agents_default_per_workspace
    ON agents (workspace_id) NULLS NOT DISTINCT
    WHERE is_default;

-- 3.6 worktrees：进程实例 ID 与心跳观测
ALTER TABLE worktrees
    ADD COLUMN lease_owner_id    VARCHAR(128),
    ADD COLUMN last_heartbeat_at TIMESTAMPTZ;

-- 3.7 sessions：扩展 queued 状态、分支头指针、预算预扣、统一防环、进程实例与心跳
ALTER TABLE sessions DROP CONSTRAINT IF EXISTS chk_sessions_lifecycle_status;
ALTER TABLE sessions
    ADD CONSTRAINT chk_sessions_lifecycle_status CHECK (status IN (
        'queued', 'active', 'waiting_approval', 'paused',
        'completed', 'failed', 'aborted', 'archived'
    ));

ALTER TABLE sessions
    ADD COLUMN created_by_user_id  UUID REFERENCES users(id) ON DELETE SET NULL,
    ADD COLUMN head_message_id     UUID,
    ADD COLUMN reserved_budget_usd NUMERIC(18, 6) NOT NULL DEFAULT 0.000000 CHECK (reserved_budget_usd >= 0),
    ADD COLUMN session_depth       SMALLINT       NOT NULL DEFAULT 0 CHECK (session_depth BETWEEN 0 AND 5),
    ADD COLUMN call_chain          UUID[]         NOT NULL DEFAULT '{}',
    ADD COLUMN lease_owner_id      VARCHAR(128),
    ADD COLUMN last_heartbeat_at   TIMESTAMPTZ;

-- 3.8 messages / message_blocks（00005 已添加 message_blocks.session_id，00006 已添加 messages.settled_at）
ALTER TABLE messages
    ADD COLUMN workspace_id       UUID,
    ADD COLUMN created_by_user_id UUID REFERENCES users(id) ON DELETE SET NULL;

ALTER TABLE message_blocks
    ADD COLUMN workspace_id    UUID,
    ADD COLUMN idempotency_key VARCHAR(160);

ALTER TABLE message_blocks SET (fillfactor = 70);

-- 3.9 attachments：支持 git_bundle、关联 storage_objects、上传确认状态机
ALTER TABLE attachments DROP CONSTRAINT IF EXISTS attachments_kind_check;
ALTER TABLE attachments
    ADD CONSTRAINT attachments_kind_check CHECK (kind IN (
        'user_upload', 'agent_artifact', 'tool_output',
        'checkpoint_diff', 'git_patch', 'git_bundle'
    ));

ALTER TABLE attachments
    ADD COLUMN storage_object_id   UUID,
    ADD COLUMN upload_status       VARCHAR(16) NOT NULL DEFAULT 'pending' CHECK (upload_status IN (
                                       'pending', 'uploaded', 'verified', 'failed'
                                   )),
    ADD COLUMN verified_at         TIMESTAMPTZ,
    ADD COLUMN uploaded_by_user_id UUID REFERENCES users(id) ON DELETE SET NULL;

-- 3.10 tool_approvals：冗余 workspace_id、审批人、TOCTOU 树校验与批次 ID
ALTER TABLE tool_approvals
    ADD COLUMN workspace_id           UUID,
    ADD COLUMN requested_by_user_id   UUID REFERENCES users(id) ON DELETE SET NULL,
    ADD COLUMN decided_by_user_id     UUID REFERENCES users(id) ON DELETE SET NULL,
    ADD COLUMN checkpoint_id          UUID,
    ADD COLUMN expected_git_tree_sha  VARCHAR(64),
    ADD COLUMN expected_fencing_token BIGINT,
    ADD COLUMN approval_batch_id      UUID;

-- 3.11 checkpoints：完整分支、安全快照、summary 快照、bundle 兜底与 ref 清理状态
ALTER TABLE checkpoints
    ADD COLUMN workspace_id                        UUID,
    ADD COLUMN git_branch_name                     VARCHAR(255),
    ADD COLUMN git_head_detached                   BOOLEAN     NOT NULL DEFAULT false,
    ADD COLUMN git_stage_tree_sha                  VARCHAR(64),
    ADD COLUMN is_safety_snapshot                  BOOLEAN     NOT NULL DEFAULT false,
    ADD COLUMN session_summary_snapshot            TEXT,
    ADD COLUMN compacted_up_to_message_id_snapshot UUID,
    ADD COLUMN bundle_attachment_id                UUID,
    ADD COLUMN ref_status                          VARCHAR(16) NOT NULL DEFAULT 'active' CHECK (ref_status IN (
                                                       'active', 'pending_prune', 'pruned'
                                                   ));

-- 3.12 agent_delegations：预算预扣、Delegation Ticket、租约/心跳/重试与双向 Git 同步
ALTER TABLE agent_delegations
    ADD COLUMN reserved_budget_usd        NUMERIC(18, 6) NOT NULL DEFAULT 0.000000 CHECK (reserved_budget_usd >= 0),
    ADD COLUMN ticket_jti                 UUID UNIQUE,
    ADD COLUMN ticket_expires_at          TIMESTAMPTZ,
    ADD COLUMN claim_token                UUID,
    ADD COLUMN lease_owner_id             VARCHAR(128),
    ADD COLUMN lease_expires_at           TIMESTAMPTZ,
    ADD COLUMN last_heartbeat_at          TIMESTAMPTZ,
    ADD COLUMN fencing_token              BIGINT         NOT NULL DEFAULT 0 CHECK (fencing_token >= 0),
    ADD COLUMN attempt_count              INTEGER        NOT NULL DEFAULT 0,
    ADD COLUMN max_attempts               SMALLINT       NOT NULL DEFAULT 1,
    ADD COLUMN next_retry_at              TIMESTAMPTZ,
    ADD COLUMN deadline_at                TIMESTAMPTZ,
    ADD COLUMN base_commit_sha            VARCHAR(64),
    ADD COLUMN git_bundle_attachment_id   UUID,
    ADD COLUMN return_git_sync_ref        VARCHAR(255),
    ADD COLUMN return_patch_attachment_id UUID,
    ADD COLUMN return_commit_sha          VARCHAR(64),
    ADD COLUMN merge_status               VARCHAR(24)    NOT NULL DEFAULT 'none' CHECK (merge_status IN (
                                              'none', 'pending', 'applied', 'conflict', 'rejected'
                                          )),
    ADD COLUMN updated_at                 TIMESTAMPTZ    NOT NULL DEFAULT now(),
    ADD CONSTRAINT chk_delegations_attempts
        CHECK (attempt_count >= 0 AND attempt_count <= max_attempts AND max_attempts BETWEEN 1 AND 5);

-- 3.13 memories：绑定 embedding 模型版本、信任等级、防自环
ALTER TABLE memories
    ADD COLUMN embedding_model_id   UUID REFERENCES models(id) ON DELETE NO ACTION,
    ADD COLUMN embedding_model_code VARCHAR(128),
    ADD COLUMN trust_level          VARCHAR(16) NOT NULL DEFAULT 'unverified' CHECK (trust_level IN (
                                        'verified', 'agent_inferred', 'unverified'
                                    )),
    ADD CONSTRAINT chk_memories_no_self_supersede CHECK (
        superseded_by_id IS NULL OR superseded_by_id <> id
    );

-- 3.14 task_columns / tasks / task_events（00005 已添加 tasks.workspace_id）
ALTER TABLE task_columns
    ADD COLUMN workspace_id UUID;

ALTER TABLE tasks
    ADD COLUMN parent_task_id      UUID,
    ADD COLUMN created_by_user_id  UUID REFERENCES users(id) ON DELETE SET NULL,
    ADD COLUMN preferred_device_id UUID REFERENCES devices(id) ON DELETE SET NULL,
    ADD COLUMN review_note         TEXT,
    ADD COLUMN auto_retry_count    SMALLINT NOT NULL DEFAULT 0 CHECK (auto_retry_count >= 0),
    ADD COLUMN last_auto_failed_at TIMESTAMPTZ,
    ADD CONSTRAINT chk_tasks_no_self_parent CHECK (
        parent_task_id IS NULL OR parent_task_id <> id
    );

CREATE UNIQUE INDEX idx_tasks_active_session_unique
    ON tasks (active_session_id)
    WHERE active_session_id IS NOT NULL;

ALTER TABLE task_events
    ADD COLUMN workspace_id  UUID,
    ADD COLUMN actor_user_id UUID REFERENCES users(id) ON DELETE SET NULL;

ALTER TABLE task_events DROP CONSTRAINT IF EXISTS chk_task_events_event_type;
ALTER TABLE task_events
    ADD CONSTRAINT chk_task_events_event_type CHECK (event_type IN (
        'created', 'updated', 'moved', 'assigned',
        'session_started', 'session_waiting_approval',
        'session_completed', 'session_failed', 'session_aborted',
        'session_cancelled', 'session_reaped',
        'wip_override', 'review_rejected',
        'archived', 'unarchived',
        'tag_added', 'tag_removed', 'tag_dismissed',
        'classification_applied', 'classification_failed'
    ));

-- 3.15 标签与分类增量（保留 00007 全部列/约束/索引/函数）
ALTER TABLE task_tags
    ADD CONSTRAINT chk_task_tags_no_self_parent CHECK (
        parent_tag_id IS NULL OR parent_tag_id <> id
    );

ALTER TABLE task_tag_links
    ADD COLUMN assigned_by_user_id UUID REFERENCES users(id) ON DELETE SET NULL;

ALTER TABLE tag_classification_policies
    ALTER COLUMN auto_apply SET DEFAULT false,
    ADD COLUMN requests_per_minute  INTEGER        NOT NULL DEFAULT 30 CHECK (requests_per_minute > 0),
    ADD COLUMN monthly_budget_usd   NUMERIC(18, 6) CHECK (monthly_budget_usd IS NULL OR monthly_budget_usd >= 0),
    ADD COLUMN consecutive_failures SMALLINT       NOT NULL DEFAULT 0 CHECK (consecutive_failures >= 0),
    ADD COLUMN circuit_open_until   TIMESTAMPTZ;

ALTER TABLE tag_classification_runs
    ADD COLUMN last_heartbeat_at TIMESTAMPTZ,
    ADD COLUMN next_retry_at     TIMESTAMPTZ    NOT NULL DEFAULT now(),
    ADD COLUMN cost_usd          NUMERIC(18, 6) NOT NULL DEFAULT 0.000000 CHECK (cost_usd >= 0);

-- ============================================================================
-- 4. 回填新增派生 workspace_id 列 + 沿用 00005 模式提供自动填充触发器
-- ============================================================================

UPDATE task_columns tc SET workspace_id = b.workspace_id
FROM task_boards b WHERE b.id = tc.board_id AND tc.workspace_id IS NULL;
ALTER TABLE task_columns ALTER COLUMN workspace_id SET NOT NULL;

UPDATE task_events te SET workspace_id = t.workspace_id
FROM tasks t WHERE t.id = te.task_id AND te.workspace_id IS NULL;
ALTER TABLE task_events ALTER COLUMN workspace_id SET NOT NULL;

UPDATE messages m SET workspace_id = s.workspace_id
FROM sessions s WHERE s.id = m.session_id AND m.workspace_id IS NULL;
ALTER TABLE messages ALTER COLUMN workspace_id SET NOT NULL;

UPDATE message_blocks mb SET workspace_id = s.workspace_id
FROM sessions s WHERE s.id = mb.session_id AND mb.workspace_id IS NULL;
ALTER TABLE message_blocks ALTER COLUMN workspace_id SET NOT NULL;

UPDATE tool_approvals ta SET workspace_id = s.workspace_id
FROM sessions s WHERE s.id = ta.session_id AND ta.workspace_id IS NULL;
ALTER TABLE tool_approvals ALTER COLUMN workspace_id SET NOT NULL;

UPDATE checkpoints c SET workspace_id = s.workspace_id
FROM sessions s WHERE s.id = c.session_id AND c.workspace_id IS NULL;
ALTER TABLE checkpoints ALTER COLUMN workspace_id SET NOT NULL;

-- +goose StatementBegin
CREATE FUNCTION scope_set_task_column_workspace() RETURNS TRIGGER
LANGUAGE plpgsql SET search_path = public, pg_temp AS $$
BEGIN
    NEW.workspace_id := (SELECT b.workspace_id FROM task_boards b WHERE b.id = NEW.board_id);
    RETURN NEW;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE FUNCTION scope_set_task_child_workspace() RETURNS TRIGGER
LANGUAGE plpgsql SET search_path = public, pg_temp AS $$
BEGIN
    NEW.workspace_id := (SELECT t.workspace_id FROM tasks t WHERE t.id = NEW.task_id);
    RETURN NEW;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE FUNCTION scope_set_session_child_workspace() RETURNS TRIGGER
LANGUAGE plpgsql SET search_path = public, pg_temp AS $$
BEGIN
    NEW.workspace_id := (SELECT s.workspace_id FROM sessions s WHERE s.id = NEW.session_id);
    RETURN NEW;
END $$;
-- +goose StatementEnd

-- 注意触发器名按字母序：trg_message_blocks_scope_session (00005) < trg_message_blocks_scope_workspace (00008)，
-- 因此同时省略 session_id 与 workspace_id 时先填 session_id 再由 session 填 workspace_id；
-- 若显式传入了错误的 session_id，则 workspace_id 随该 session 填充，使 00005 的 fk_message_blocks_message_scope 确定性报错。
CREATE TRIGGER trg_task_columns_scope_workspace BEFORE INSERT ON task_columns
    FOR EACH ROW WHEN (NEW.workspace_id IS NULL) EXECUTE FUNCTION scope_set_task_column_workspace();
CREATE TRIGGER trg_task_events_scope_workspace BEFORE INSERT ON task_events
    FOR EACH ROW WHEN (NEW.workspace_id IS NULL) EXECUTE FUNCTION scope_set_task_child_workspace();
CREATE TRIGGER trg_task_dependencies_scope_workspace BEFORE INSERT ON task_dependencies
    FOR EACH ROW WHEN (NEW.workspace_id IS NULL) EXECUTE FUNCTION scope_set_task_child_workspace();
CREATE TRIGGER trg_task_tag_dismissals_scope_workspace BEFORE INSERT ON task_tag_dismissals
    FOR EACH ROW WHEN (NEW.workspace_id IS NULL) EXECUTE FUNCTION scope_set_task_child_workspace();
CREATE TRIGGER trg_messages_scope_workspace BEFORE INSERT ON messages
    FOR EACH ROW WHEN (NEW.workspace_id IS NULL) EXECUTE FUNCTION scope_set_session_child_workspace();
CREATE TRIGGER trg_message_blocks_scope_workspace BEFORE INSERT ON message_blocks
    FOR EACH ROW WHEN (NEW.workspace_id IS NULL) EXECUTE FUNCTION scope_set_session_child_workspace();
CREATE TRIGGER trg_tool_approvals_scope_workspace BEFORE INSERT ON tool_approvals
    FOR EACH ROW WHEN (NEW.workspace_id IS NULL) EXECUTE FUNCTION scope_set_session_child_workspace();
CREATE TRIGGER trg_checkpoints_scope_workspace BEFORE INSERT ON checkpoints
    FOR EACH ROW WHEN (NEW.workspace_id IS NULL) EXECUTE FUNCTION scope_set_session_child_workspace();
CREATE TRIGGER trg_memory_extraction_runs_scope_ws BEFORE INSERT ON memory_extraction_runs
    FOR EACH ROW WHEN (NEW.workspace_id IS NULL) EXECUTE FUNCTION scope_set_session_child_workspace();

-- ============================================================================
-- 5. 补齐 00005 之外的残余复合外键（保留 00005 全部 17 条 FK 与 11 条 UNIQUE）
--    并将阻断 DELETE FROM workspaces 级联的 RESTRICT 改为 ON DELETE NO ACTION
-- ============================================================================

-- 5.1 修复 RESTRICT 阻断整空间 CASCADE 删除（单删被引用列/Agent 仍在语句结束时 23503 拒绝）
ALTER TABLE tasks
    DROP CONSTRAINT IF EXISTS tasks_column_id_fkey,
    DROP CONSTRAINT IF EXISTS fk_tasks_board_column;
ALTER TABLE tasks
    ADD CONSTRAINT tasks_column_id_fkey
        FOREIGN KEY (column_id) REFERENCES task_columns (id) ON DELETE NO ACTION,
    ADD CONSTRAINT fk_tasks_board_column
        FOREIGN KEY (board_id, column_id) REFERENCES task_columns (board_id, id)
        ON DELETE NO ACTION ON UPDATE RESTRICT;

ALTER TABLE sessions DROP CONSTRAINT IF EXISTS sessions_agent_id_fkey;
ALTER TABLE sessions
    ADD CONSTRAINT sessions_agent_id_fkey
        FOREIGN KEY (agent_id) REFERENCES agents (id) ON DELETE NO ACTION;

ALTER TABLE agent_delegations
    DROP CONSTRAINT IF EXISTS agent_delegations_source_agent_id_fkey,
    DROP CONSTRAINT IF EXISTS agent_delegations_target_agent_id_fkey;
ALTER TABLE agent_delegations
    ADD CONSTRAINT agent_delegations_source_agent_id_fkey
        FOREIGN KEY (source_agent_id) REFERENCES agents (id) ON DELETE NO ACTION,
    ADD CONSTRAINT agent_delegations_target_agent_id_fkey
        FOREIGN KEY (target_agent_id) REFERENCES agents (id) ON DELETE NO ACTION;

-- 5.2 新增父表复合 UNIQUE 键（沿用 00005 的 (id, workspace_id) / (id, session_id) 顺序）
ALTER TABLE task_columns ADD CONSTRAINT uq_task_columns_id_workspace UNIQUE (id, workspace_id);
ALTER TABLE attachments  ADD CONSTRAINT uq_attachments_id_workspace  UNIQUE (id, workspace_id);
ALTER TABLE checkpoints  ADD CONSTRAINT uq_checkpoints_id_session    UNIQUE (id, session_id);

-- 5.3 新增复合外键
ALTER TABLE task_columns
    ADD CONSTRAINT fk_task_columns_board_scope
        FOREIGN KEY (board_id, workspace_id) REFERENCES task_boards (id, workspace_id)
        ON DELETE CASCADE ON UPDATE RESTRICT;

ALTER TABLE tasks
    ADD CONSTRAINT fk_tasks_parent_scope
        FOREIGN KEY (parent_task_id, workspace_id) REFERENCES tasks (id, workspace_id)
        ON DELETE SET NULL (parent_task_id) ON UPDATE RESTRICT;

ALTER TABLE task_events
    ADD CONSTRAINT fk_task_events_task_scope
        FOREIGN KEY (task_id, workspace_id) REFERENCES tasks (id, workspace_id)
        ON DELETE CASCADE ON UPDATE RESTRICT,
    ADD CONSTRAINT fk_task_events_from_col_scope
        FOREIGN KEY (from_column_id, workspace_id) REFERENCES task_columns (id, workspace_id)
        ON DELETE SET NULL (from_column_id) ON UPDATE RESTRICT,
    ADD CONSTRAINT fk_task_events_to_col_scope
        FOREIGN KEY (to_column_id, workspace_id) REFERENCES task_columns (id, workspace_id)
        ON DELETE SET NULL (to_column_id) ON UPDATE RESTRICT;

ALTER TABLE task_dependencies
    ADD CONSTRAINT fk_task_deps_task_scope
        FOREIGN KEY (task_id, workspace_id) REFERENCES tasks (id, workspace_id)
        ON DELETE CASCADE ON UPDATE RESTRICT,
    ADD CONSTRAINT fk_task_deps_dep_scope
        FOREIGN KEY (depends_on_task_id, workspace_id) REFERENCES tasks (id, workspace_id)
        ON DELETE CASCADE ON UPDATE RESTRICT;

ALTER TABLE task_tag_dismissals
    ADD CONSTRAINT fk_tag_dismiss_task_scope
        FOREIGN KEY (task_id, workspace_id) REFERENCES tasks (id, workspace_id)
        ON DELETE CASCADE ON UPDATE RESTRICT,
    ADD CONSTRAINT fk_tag_dismiss_tag_scope
        FOREIGN KEY (tag_id, workspace_id) REFERENCES task_tags (id, workspace_id)
        ON DELETE CASCADE ON UPDATE RESTRICT,
    ADD CONSTRAINT fk_tag_dismiss_run_task
        FOREIGN KEY (dismissed_from_run_id, task_id) REFERENCES tag_classification_runs (id, task_id)
        ON DELETE SET NULL (dismissed_from_run_id) ON UPDATE RESTRICT;

ALTER TABLE sessions
    ADD CONSTRAINT fk_sessions_parent_scope
        FOREIGN KEY (parent_session_id, workspace_id) REFERENCES sessions (id, workspace_id)
        ON DELETE SET NULL (parent_session_id) ON UPDATE RESTRICT,
    ADD CONSTRAINT fk_sessions_head_message_scope
        FOREIGN KEY (head_message_id, id) REFERENCES messages (id, session_id)
        ON DELETE SET NULL (head_message_id) ON UPDATE RESTRICT;

ALTER TABLE messages
    ADD CONSTRAINT fk_messages_session_scope
        FOREIGN KEY (session_id, workspace_id) REFERENCES sessions (id, workspace_id)
        ON DELETE CASCADE ON UPDATE RESTRICT,
    ADD CONSTRAINT fk_messages_parent_scope
        FOREIGN KEY (parent_id, session_id) REFERENCES messages (id, session_id)
        ON DELETE SET NULL (parent_id) ON UPDATE RESTRICT;

ALTER TABLE message_blocks
    ADD CONSTRAINT fk_msg_blocks_session_ws_scope
        FOREIGN KEY (session_id, workspace_id) REFERENCES sessions (id, workspace_id)
        ON DELETE CASCADE ON UPDATE RESTRICT,
    ADD CONSTRAINT fk_msg_blocks_attachment_scope
        FOREIGN KEY (attachment_id, workspace_id) REFERENCES attachments (id, workspace_id)
        ON DELETE SET NULL (attachment_id) ON UPDATE RESTRICT;

ALTER TABLE attachments
    ADD CONSTRAINT fk_attachments_session_scope
        FOREIGN KEY (session_id, workspace_id) REFERENCES sessions (id, workspace_id)
        ON DELETE SET NULL (session_id) ON UPDATE RESTRICT,
    ADD CONSTRAINT fk_attachments_storage_obj_scope
        FOREIGN KEY (storage_object_id, workspace_id) REFERENCES storage_objects (id, workspace_id)
        ON DELETE NO ACTION ON UPDATE RESTRICT;

ALTER TABLE tool_approvals
    ADD CONSTRAINT fk_approvals_session_ws_scope
        FOREIGN KEY (session_id, workspace_id) REFERENCES sessions (id, workspace_id)
        ON DELETE CASCADE ON UPDATE RESTRICT,
    ADD CONSTRAINT fk_approvals_checkpoint_scope
        FOREIGN KEY (checkpoint_id, session_id) REFERENCES checkpoints (id, session_id)
        ON DELETE SET NULL (checkpoint_id) ON UPDATE RESTRICT;

ALTER TABLE checkpoints
    ADD CONSTRAINT fk_checkpoints_session_scope
        FOREIGN KEY (session_id, workspace_id) REFERENCES sessions (id, workspace_id)
        ON DELETE CASCADE ON UPDATE RESTRICT,
    ADD CONSTRAINT fk_checkpoints_message_scope
        FOREIGN KEY (message_id, session_id) REFERENCES messages (id, session_id)
        ON DELETE CASCADE ON UPDATE RESTRICT,
    ADD CONSTRAINT fk_checkpoints_worktree_scope
        FOREIGN KEY (worktree_id, workspace_id) REFERENCES worktrees (id, workspace_id)
        ON DELETE SET NULL (worktree_id) ON UPDATE RESTRICT,
    ADD CONSTRAINT fk_checkpoints_parent_scope
        FOREIGN KEY (parent_checkpoint_id, session_id) REFERENCES checkpoints (id, session_id)
        ON DELETE SET NULL (parent_checkpoint_id) ON UPDATE RESTRICT,
    ADD CONSTRAINT fk_checkpoints_diff_att_scope
        FOREIGN KEY (diff_attachment_id, workspace_id) REFERENCES attachments (id, workspace_id)
        ON DELETE SET NULL (diff_attachment_id) ON UPDATE RESTRICT,
    ADD CONSTRAINT fk_checkpoints_bundle_att_scope
        FOREIGN KEY (bundle_attachment_id, workspace_id) REFERENCES attachments (id, workspace_id)
        ON DELETE SET NULL (bundle_attachment_id) ON UPDATE RESTRICT,
    ADD CONSTRAINT fk_checkpoints_compacted_msg_scope
        FOREIGN KEY (compacted_up_to_message_id_snapshot, session_id) REFERENCES messages (id, session_id)
        ON DELETE SET NULL (compacted_up_to_message_id_snapshot) ON UPDATE RESTRICT;

ALTER TABLE agent_delegations
    ADD CONSTRAINT fk_delegations_parent_sess_scope
        FOREIGN KEY (parent_session_id, workspace_id) REFERENCES sessions (id, workspace_id)
        ON DELETE CASCADE ON UPDATE RESTRICT,
    ADD CONSTRAINT fk_delegations_child_sess_scope
        FOREIGN KEY (child_session_id, workspace_id) REFERENCES sessions (id, workspace_id)
        ON DELETE SET NULL (child_session_id) ON UPDATE RESTRICT,
    ADD CONSTRAINT fk_delegations_trigger_blk_scope
        FOREIGN KEY (trigger_block_id, parent_session_id) REFERENCES message_blocks (id, session_id)
        ON DELETE SET NULL (trigger_block_id) ON UPDATE RESTRICT,
    ADD CONSTRAINT fk_delegations_patch_att_scope
        FOREIGN KEY (git_patch_attachment_id, workspace_id) REFERENCES attachments (id, workspace_id)
        ON DELETE SET NULL (git_patch_attachment_id) ON UPDATE RESTRICT,
    ADD CONSTRAINT fk_delegations_bundle_att_scope
        FOREIGN KEY (git_bundle_attachment_id, workspace_id) REFERENCES attachments (id, workspace_id)
        ON DELETE SET NULL (git_bundle_attachment_id) ON UPDATE RESTRICT,
    ADD CONSTRAINT fk_delegations_ret_patch_scope
        FOREIGN KEY (return_patch_attachment_id, workspace_id) REFERENCES attachments (id, workspace_id)
        ON DELETE SET NULL (return_patch_attachment_id) ON UPDATE RESTRICT;

ALTER TABLE memories
    ADD CONSTRAINT fk_memories_source_msg_scope
        FOREIGN KEY (source_message_id, source_session_id) REFERENCES messages (id, session_id)
        ON DELETE SET NULL (source_message_id) ON UPDATE RESTRICT;

ALTER TABLE memory_extraction_runs
    ADD CONSTRAINT fk_mem_runs_session_scope
        FOREIGN KEY (session_id, workspace_id) REFERENCES sessions (id, workspace_id)
        ON DELETE CASCADE ON UPDATE RESTRICT,
    ADD CONSTRAINT fk_mem_runs_up_to_msg_scope
        FOREIGN KEY (up_to_message_id, session_id) REFERENCES messages (id, session_id)
        ON DELETE SET NULL (up_to_message_id) ON UPDATE RESTRICT;

-- ============================================================================
-- 6. 不变量触发器（workspace_id 不可变、可全局表作用域校验、防环、词表版本、引用计数）
-- ============================================================================

-- 6.1 禁止修改 workspace_id：使用 AFTER UPDATE 且以 z_trg_ 命名，确保 00005 的
--     RI_ConstraintTrigger_* ON UPDATE RESTRICT 优先触发并返回精确约束名；
--     对无子行的孤立行同样阻止跨空间迁移。
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION forbid_workspace_id_change() RETURNS TRIGGER
LANGUAGE plpgsql SET search_path = public, pg_temp AS $$
BEGIN
    IF NEW.workspace_id IS DISTINCT FROM OLD.workspace_id THEN
        RAISE EXCEPTION 'workspace_id is immutable on table %', TG_TABLE_NAME
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NULL;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
DO $$
DECLARE
    t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY[
        'secrets', 'worktrees', 'tools', 'agents', 'sessions', 'messages',
        'message_blocks', 'attachments', 'storage_objects', 'tool_approvals',
        'checkpoints', 'agent_delegations', 'memories', 'memory_extraction_runs',
        'task_boards', 'task_columns', 'tasks', 'task_events', 'task_dependencies',
        'task_tags', 'task_tag_links', 'task_tag_dismissals',
        'tag_classification_policies', 'tag_classification_runs',
        'notification_channels', 'hub_idempotency_keys'
    ]
    LOOP
        EXECUTE format(
            'CREATE TRIGGER z_trg_%I_immutable_ws AFTER UPDATE OF workspace_id ON %I FOR EACH ROW EXECUTE FUNCTION forbid_workspace_id_change();',
            t, t
        );
    END LOOP;
END $$;
-- +goose StatementEnd

-- 6.2 校验指向可全局实体（agents / tools / secrets）的同域或全局作用域
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION assert_same_or_global_ws(
    target_table TEXT,
    target_id    UUID,
    expected_ws  UUID
) RETURNS VOID
LANGUAGE plpgsql SET search_path = public, pg_temp AS $$
DECLARE
    actual_ws UUID;
    found_row BOOLEAN;
BEGIN
    IF target_id IS NULL THEN
        RETURN;
    END IF;
    EXECUTE format('SELECT workspace_id, true FROM %I WHERE id = $1', target_table)
        INTO actual_ws, found_row
        USING target_id;
    IF NOT COALESCE(found_row, false) THEN
        RETURN;
    END IF;
    IF actual_ws IS NOT NULL AND actual_ws IS DISTINCT FROM expected_ws THEN
        RAISE EXCEPTION 'cross-workspace reference to %.% (target ws=%, row ws=%)',
            target_table, target_id, actual_ws, expected_ws
            USING ERRCODE = 'foreign_key_violation';
    END IF;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION trg_validate_nullable_ws_refs() RETURNS TRIGGER
LANGUAGE plpgsql SET search_path = public, pg_temp AS $$
DECLARE
    a_ws   UUID;
    t_ws   UUID;
    s_ws   UUID;
    sup_ws UUID;
BEGIN
    CASE TG_TABLE_NAME
        WHEN 'devices' THEN
            PERFORM assert_same_or_global_ws('secrets', NEW.wg_psk_secret_id, NULL);
        WHEN 'device_endpoints' THEN
            PERFORM assert_same_or_global_ws('secrets', NEW.auth_secret_id, NULL);
        WHEN 'model_providers' THEN
            PERFORM assert_same_or_global_ws('secrets', NEW.secret_id, NULL);
        WHEN 'workspaces' THEN
            PERFORM assert_same_or_global_ws('secrets', NEW.git_secret_id, NEW.id);
        WHEN 'tools' THEN
            PERFORM assert_same_or_global_ws('secrets', NEW.secret_id, NEW.workspace_id);
        WHEN 'sessions' THEN
            PERFORM assert_same_or_global_ws('agents', NEW.agent_id, NEW.workspace_id);
        WHEN 'tasks' THEN
            PERFORM assert_same_or_global_ws('agents', NEW.assignee_agent_id, NEW.workspace_id);
        WHEN 'task_events' THEN
            PERFORM assert_same_or_global_ws('agents', NEW.actor_agent_id, NEW.workspace_id);
        WHEN 'task_tag_links' THEN
            PERFORM assert_same_or_global_ws('agents', NEW.assigned_by_agent_id, NEW.workspace_id);
        WHEN 'message_blocks' THEN
            PERFORM assert_same_or_global_ws('tools', NEW.tool_id, NEW.workspace_id);
        WHEN 'tool_approvals' THEN
            PERFORM assert_same_or_global_ws('tools', NEW.tool_id, NEW.workspace_id);
        WHEN 'agent_delegations' THEN
            PERFORM assert_same_or_global_ws('agents', NEW.source_agent_id, NEW.workspace_id);
            PERFORM assert_same_or_global_ws('agents', NEW.target_agent_id, NEW.workspace_id);
        WHEN 'notification_channels' THEN
            PERFORM assert_same_or_global_ws('secrets', NEW.secret_id, NEW.workspace_id);
        WHEN 'agent_tools' THEN
            SELECT workspace_id INTO a_ws FROM agents WHERE id = NEW.agent_id;
            SELECT workspace_id INTO t_ws FROM tools WHERE id = NEW.tool_id;
            IF t_ws IS NOT NULL AND t_ws IS DISTINCT FROM a_ws THEN
                RAISE EXCEPTION 'agent_tools cross-workspace grant (agent ws=%, tool ws=%)', a_ws, t_ws
                    USING ERRCODE = 'foreign_key_violation';
            END IF;
        WHEN 'memories' THEN
            PERFORM assert_same_or_global_ws('agents', NEW.agent_id, NEW.workspace_id);
            IF NEW.source_session_id IS NOT NULL THEN
                SELECT workspace_id INTO s_ws FROM sessions WHERE id = NEW.source_session_id;
                IF NEW.workspace_id IS NOT NULL AND s_ws IS DISTINCT FROM NEW.workspace_id THEN
                    RAISE EXCEPTION 'memories.source_session_id belongs to another workspace'
                        USING ERRCODE = 'foreign_key_violation';
                END IF;
            ELSIF NEW.source_message_id IS NOT NULL
                  AND (TG_OP = 'INSERT' OR NEW.source_message_id IS DISTINCT FROM OLD.source_message_id) THEN
                RAISE EXCEPTION 'memories.source_message_id requires source_session_id'
                    USING ERRCODE = 'check_violation';
            END IF;
            IF NEW.superseded_by_id IS NOT NULL THEN
                SELECT workspace_id INTO sup_ws FROM memories WHERE id = NEW.superseded_by_id;
                IF sup_ws IS DISTINCT FROM NEW.workspace_id THEN
                    RAISE EXCEPTION 'memories.superseded_by_id crosses workspace boundary'
                        USING ERRCODE = 'foreign_key_violation';
                END IF;
            END IF;
    END CASE;
    RETURN NEW;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
DO $$
DECLARE
    t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY[
        'devices', 'device_endpoints', 'model_providers',
        'workspaces', 'tools', 'sessions', 'tasks', 'task_events',
        'task_tag_links', 'message_blocks', 'tool_approvals',
        'agent_delegations', 'notification_channels', 'agent_tools', 'memories'
    ]
    LOOP
        -- 命名以 z_trg_ 开头，保证所有 scope_set_* BEFORE INSERT 触发器先填充 NEW.workspace_id
        EXECUTE format(
            'CREATE TRIGGER z_trg_%I_scope_refs BEFORE INSERT OR UPDATE ON %I FOR EACH ROW EXECUTE FUNCTION trg_validate_nullable_ws_refs();',
            t, t
        );
    END LOOP;
END $$;
-- +goose StatementEnd

-- 6.3 防树/链/DAG 成环
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION prevent_parent_cycle() RETURNS TRIGGER
LANGUAGE plpgsql SET search_path = public, pg_temp AS $$
DECLARE
    col_name  TEXT := TG_ARGV[0];
    parent_id UUID;
    has_cycle BOOLEAN;
BEGIN
    EXECUTE format('SELECT ($1).%I', col_name) INTO parent_id USING NEW;
    IF parent_id IS NULL THEN
        RETURN NEW;
    END IF;
    EXECUTE format(
        'WITH RECURSIVE chain(id, depth) AS (
             SELECT $1::uuid, 1
             UNION ALL
             SELECT t.%I, c.depth + 1
             FROM %I t
             JOIN chain c ON t.id = c.id
             WHERE t.%I IS NOT NULL AND c.depth < 64
         )
         SELECT EXISTS (SELECT 1 FROM chain WHERE id = $2)',
        col_name, TG_TABLE_NAME, col_name
    ) INTO has_cycle USING parent_id, NEW.id;
    IF has_cycle THEN
        RAISE EXCEPTION 'cycle detected on %.%', TG_TABLE_NAME, col_name
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END $$;
-- +goose StatementEnd

CREATE TRIGGER trg_task_tags_no_cycle
    BEFORE INSERT OR UPDATE OF parent_tag_id ON task_tags
    FOR EACH ROW EXECUTE FUNCTION prevent_parent_cycle('parent_tag_id');
CREATE TRIGGER trg_tasks_no_cycle
    BEFORE INSERT OR UPDATE OF parent_task_id ON tasks
    FOR EACH ROW EXECUTE FUNCTION prevent_parent_cycle('parent_task_id');
CREATE TRIGGER trg_memories_no_cycle
    BEFORE INSERT OR UPDATE OF superseded_by_id ON memories
    FOR EACH ROW EXECUTE FUNCTION prevent_parent_cycle('superseded_by_id');

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION prevent_task_dependency_cycle() RETURNS TRIGGER
LANGUAGE plpgsql SET search_path = public, pg_temp AS $$
DECLARE
    has_cycle BOOLEAN;
BEGIN
    WITH RECURSIVE walk(id, depth) AS (
        SELECT NEW.depends_on_task_id, 1
        UNION ALL
        SELECT d.depends_on_task_id, w.depth + 1
        FROM task_dependencies d
        JOIN walk w ON d.task_id = w.id
        WHERE d.workspace_id = NEW.workspace_id AND w.depth < 64
    )
    SELECT EXISTS (SELECT 1 FROM walk WHERE id = NEW.task_id) INTO has_cycle;
    IF has_cycle THEN
        RAISE EXCEPTION 'cycle detected in task_dependencies'
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END $$;
-- +goose StatementEnd

CREATE TRIGGER z_trg_task_dependencies_no_cycle
    BEFORE INSERT OR UPDATE ON task_dependencies
    FOR EACH ROW EXECUTE FUNCTION prevent_task_dependency_cycle();

-- 6.4 标签词表变更自动递增 workspaces.tag_vocab_version
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION bump_workspace_tag_vocab_version() RETURNS TRIGGER
LANGUAGE plpgsql SET search_path = public, pg_temp AS $$
DECLARE
    ws_id UUID;
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF NEW.name = OLD.name
           AND NEW.description = OLD.description
           AND NEW.is_archived = OLD.is_archived THEN
            RETURN NEW;
        END IF;
        ws_id := NEW.workspace_id;
    ELSIF TG_OP = 'DELETE' THEN
        ws_id := OLD.workspace_id;
    ELSE
        ws_id := NEW.workspace_id;
    END IF;
    UPDATE workspaces SET tag_vocab_version = tag_vocab_version + 1 WHERE id = ws_id;
    RETURN COALESCE(NEW, OLD);
END $$;
-- +goose StatementEnd

CREATE TRIGGER trg_task_tags_bump_vocab
    AFTER INSERT OR UPDATE OR DELETE ON task_tags
    FOR EACH ROW EXECUTE FUNCTION bump_workspace_tag_vocab_version();

-- 6.5 storage_objects 引用计数自动维护
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION sync_storage_object_ref_count() RETURNS TRIGGER
LANGUAGE plpgsql SET search_path = public, pg_temp AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.storage_object_id IS NOT NULL THEN
            UPDATE storage_objects
            SET ref_count = ref_count + 1, gc_status = 'active', pending_delete_at = NULL
            WHERE id = NEW.storage_object_id;
        END IF;
    ELSIF TG_OP = 'DELETE' THEN
        IF OLD.storage_object_id IS NOT NULL THEN
            UPDATE storage_objects
            SET ref_count         = GREATEST(ref_count - 1, 0),
                gc_status         = CASE WHEN ref_count <= 1 THEN 'pending_delete' ELSE gc_status END,
                pending_delete_at = CASE WHEN ref_count <= 1 THEN now() ELSE pending_delete_at END
            WHERE id = OLD.storage_object_id;
        END IF;
    ELSIF TG_OP = 'UPDATE' AND NEW.storage_object_id IS DISTINCT FROM OLD.storage_object_id THEN
        IF OLD.storage_object_id IS NOT NULL THEN
            UPDATE storage_objects
            SET ref_count         = GREATEST(ref_count - 1, 0),
                gc_status         = CASE WHEN ref_count <= 1 THEN 'pending_delete' ELSE gc_status END,
                pending_delete_at = CASE WHEN ref_count <= 1 THEN now() ELSE pending_delete_at END
            WHERE id = OLD.storage_object_id;
        END IF;
        IF NEW.storage_object_id IS NOT NULL THEN
            UPDATE storage_objects
            SET ref_count = ref_count + 1, gc_status = 'active', pending_delete_at = NULL
            WHERE id = NEW.storage_object_id;
        END IF;
    END IF;
    RETURN COALESCE(NEW, OLD);
END $$;
-- +goose StatementEnd

CREATE TRIGGER trg_attachments_sync_ref_count
    AFTER INSERT OR UPDATE OF storage_object_id OR DELETE ON attachments
    FOR EACH ROW EXECUTE FUNCTION sync_storage_object_ref_count();

-- 6.6 updated_at 触发器
-- +goose StatementBegin
DO $$
DECLARE
    t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY[
        'users', 'storage_objects', 'notification_channels',
        'hub_idempotency_keys', 'memory_extraction_runs', 'agent_delegations'
    ]
    LOOP
        EXECUTE format(
            'CREATE TRIGGER trg_%I_updated_at BEFORE UPDATE ON %I FOR EACH ROW EXECUTE FUNCTION set_updated_at();',
            t, t
        );
    END LOOP;
END $$;
-- +goose StatementEnd

-- ============================================================================
-- 7. 扩展运行时函数：预算预扣、Delegation/记忆/分类心跳回收与统一启动对账
-- ============================================================================

-- 7.1 更新 00007 的 tag_classification_input_snapshot：剔除运行态熔断/配额字段，避免改变 v1 hash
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
            'hash', encode(sha256(convert_to((
                to_jsonb(p)
                - 'created_at'
                - 'updated_at'
                - 'requests_per_minute'
                - 'monthly_budget_usd'
                - 'consecutive_failures'
                - 'circuit_open_until'
            )::text, 'UTF8')), 'hex'),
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

-- 7.2 更新 00007 的 complete_tag_classification_run：自动跳过 task_tag_dismissals 中人工拒绝的标签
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
    v_task_id        UUID;
    v_policy_id      UUID;
    v_workspace_id   UUID;
    v_input_hash     TEXT;
    v_snapshot       JSONB;
    v_current_hash   TEXT;
    v_auto_apply     BOOLEAN;
    v_min_confidence NUMERIC(4,3);
    v_max_tags       INTEGER;
    v_applied        UUID[];
    v_applied_ids    UUID[];
    v_model_id       UUID;
    v_task_event_id  UUID;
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
        WHERE NOT EXISTS (
            SELECT 1 FROM task_tag_dismissals d
            WHERE d.workspace_id = v_workspace_id
              AND d.task_id      = v_task_id
              AND d.tag_id       = a.tag_id
        )
        ON CONFLICT (task_id, tag_id) DO NOTHING
        RETURNING tag_id
    )
    SELECT COALESCE(array_agg(tag_id ORDER BY tag_id), '{}'::uuid[]) INTO v_applied_ids FROM inserted;

    UPDATE tag_classification_runs r SET applied_tag_ids = v_applied_ids WHERE r.id = p_run_id;

    IF cardinality(v_applied_ids) > 0 THEN
        INSERT INTO task_events (task_id, workspace_id, actor_type, event_type, payload)
        VALUES (v_task_id, v_workspace_id, 'system', 'classification_applied', jsonb_build_object(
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

-- 7.3 分类队列心跳续期（用于多标签分批长请求）
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION heartbeat_tag_classification_run(
    p_run_id UUID,
    p_claim_token UUID,
    p_lease_seconds INTEGER DEFAULT 300
) RETURNS TABLE (renewed BOOLEAN, claim_expires_at TIMESTAMPTZ)
LANGUAGE plpgsql
SET search_path = public, pg_temp
AS $$
DECLARE v_expires TIMESTAMPTZ;
BEGIN
    IF p_lease_seconds IS NULL OR p_lease_seconds NOT BETWEEN 1 AND 86400 THEN
        RAISE EXCEPTION 'p_lease_seconds must be between 1 and 86400' USING ERRCODE = '22023';
    END IF;
    UPDATE tag_classification_runs r
    SET last_heartbeat_at = clock_timestamp(),
        claim_expires_at  = clock_timestamp() + make_interval(secs => p_lease_seconds)
    WHERE r.id = p_run_id
      AND r.status = 'running'
      AND r.claim_token = p_claim_token
      AND r.claim_expires_at > clock_timestamp()
    RETURNING r.claim_expires_at INTO v_expires;
    IF NOT FOUND THEN
        RETURN QUERY SELECT false, NULL::timestamptz;
    ELSE
        RETURN QUERY SELECT true, v_expires;
    END IF;
END $$;
-- +goose StatementEnd

-- 7.4 父会话预算预扣与释放（防并行子委派超支）
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION session_budget_reserve(
    p_session_id UUID,
    p_amount NUMERIC(18, 6)
) RETURNS TABLE (reserved BOOLEAN, reserved_budget_usd NUMERIC(18, 6), reason TEXT)
LANGUAGE plpgsql
SET search_path = public, pg_temp
AS $$
DECLARE s sessions%ROWTYPE; v_new NUMERIC(18, 6);
BEGIN
    IF p_amount IS NULL OR p_amount <= 0 THEN
        RETURN QUERY SELECT false, NULL::numeric(18,6), 'invalid_amount'::text; RETURN;
    END IF;
    SELECT * INTO s FROM sessions WHERE id = p_session_id FOR UPDATE;
    IF NOT FOUND THEN
        RETURN QUERY SELECT false, NULL::numeric(18,6), 'session_not_found'::text; RETURN;
    END IF;
    IF s.status IN ('completed', 'failed', 'aborted', 'archived') THEN
        RETURN QUERY SELECT false, s.reserved_budget_usd, 'session_terminal'::text; RETURN;
    END IF;
    IF s.spent_usd + s.reserved_budget_usd + p_amount > s.max_budget_usd THEN
        RETURN QUERY SELECT false, s.reserved_budget_usd, 'budget_exceeded'::text; RETURN;
    END IF;
    UPDATE sessions x
    SET reserved_budget_usd = x.reserved_budget_usd + p_amount
    WHERE x.id = p_session_id
    RETURNING x.reserved_budget_usd INTO v_new;
    RETURN QUERY SELECT true, v_new, 'reserved'::text;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION session_budget_release(
    p_session_id UUID,
    p_reserved_amount NUMERIC(18, 6),
    p_actual_spent NUMERIC(18, 6) DEFAULT 0
) RETURNS TABLE (released BOOLEAN, reserved_budget_usd NUMERIC(18, 6), spent_usd NUMERIC(18, 6))
LANGUAGE plpgsql
SET search_path = public, pg_temp
AS $$
DECLARE v_res NUMERIC(18, 6); v_spent NUMERIC(18, 6);
BEGIN
    IF p_reserved_amount IS NULL OR p_reserved_amount < 0 OR p_actual_spent IS NULL OR p_actual_spent < 0 THEN
        RAISE EXCEPTION 'amounts must be non-negative' USING ERRCODE = '22023';
    END IF;
    UPDATE sessions x
    SET reserved_budget_usd = GREATEST(x.reserved_budget_usd - p_reserved_amount, 0),
        spent_usd           = x.spent_usd + p_actual_spent
    WHERE x.id = p_session_id
    RETURNING x.reserved_budget_usd, x.spent_usd INTO v_res, v_spent;
    IF NOT FOUND THEN
        RETURN QUERY SELECT false, NULL::numeric(18,6), NULL::numeric(18,6);
    ELSE
        RETURN QUERY SELECT true, v_res, v_spent;
    END IF;
END $$;
-- +goose StatementEnd

-- 7.5 Delegation 领取/心跳/超时收敛（自动退还预扣预算）
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION delegation_lease_heartbeat(
    p_delegation_id UUID,
    p_claim_token UUID,
    p_lease_owner_id TEXT,
    p_lease_seconds INTEGER DEFAULT 60
) RETURNS TABLE (renewed BOOLEAN, lease_expires_at TIMESTAMPTZ, reason TEXT)
LANGUAGE plpgsql
SET search_path = public, pg_temp
AS $$
DECLARE d agent_delegations%ROWTYPE; v_now TIMESTAMPTZ; v_expires TIMESTAMPTZ;
BEGIN
    IF p_lease_seconds IS NULL OR p_lease_seconds NOT BETWEEN 1 AND 3600 THEN
        RETURN QUERY SELECT false, NULL::timestamptz, 'invalid_ttl'::text; RETURN;
    END IF;
    SELECT * INTO d FROM agent_delegations WHERE id = p_delegation_id FOR UPDATE;
    IF NOT FOUND THEN
        RETURN QUERY SELECT false, NULL::timestamptz, 'delegation_not_found'::text; RETURN;
    END IF;
    IF d.status NOT IN ('dispatched', 'running') THEN
        RETURN QUERY SELECT false, NULL::timestamptz, 'delegation_not_active'::text; RETURN;
    END IF;
    v_now := clock_timestamp();
    IF d.deadline_at IS NOT NULL AND d.deadline_at <= v_now THEN
        RETURN QUERY SELECT false, d.lease_expires_at, 'deadline_exceeded'::text; RETURN;
    END IF;
    IF d.claim_token IS DISTINCT FROM p_claim_token OR d.lease_owner_id IS DISTINCT FROM p_lease_owner_id THEN
        RETURN QUERY SELECT false, d.lease_expires_at, 'holder_mismatch'::text; RETURN;
    END IF;
    IF d.lease_expires_at IS NULL OR d.lease_expires_at <= v_now THEN
        RETURN QUERY SELECT false, d.lease_expires_at, 'lease_expired'::text; RETURN;
    END IF;
    v_expires := v_now + make_interval(secs => p_lease_seconds);
    UPDATE agent_delegations x
    SET lease_expires_at = v_expires, last_heartbeat_at = v_now
    WHERE x.id = p_delegation_id;
    RETURN QUERY SELECT true, v_expires, 'renewed'::text;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION delegation_lifecycle_converge(
    p_limit INTEGER DEFAULT 100
) RETURNS TABLE (delegation_id UUID, new_status VARCHAR(32), released_budget NUMERIC(18, 6))
LANGUAGE plpgsql
SET search_path = public, pg_temp
AS $$
DECLARE d RECORD; v_now TIMESTAMPTZ; v_retry BOOLEAN; v_new VARCHAR(32); v_rel NUMERIC(18, 6);
BEGIN
    IF p_limit IS NULL OR p_limit NOT BETWEEN 1 AND 1000 THEN
        RAISE EXCEPTION 'p_limit must be between 1 and 1000' USING ERRCODE = '22023';
    END IF;
    v_now := clock_timestamp();
    FOR d IN
        SELECT x.id, x.parent_session_id, x.attempt_count, x.max_attempts,
               x.deadline_at, x.reserved_budget_usd
        FROM agent_delegations x
        WHERE x.status IN ('dispatched', 'running')
          AND (
              (x.lease_expires_at IS NOT NULL AND x.lease_expires_at <= v_now)
              OR (x.deadline_at IS NOT NULL AND x.deadline_at <= v_now)
          )
        ORDER BY COALESCE(x.deadline_at, x.lease_expires_at), x.id
        FOR UPDATE OF x SKIP LOCKED
        LIMIT p_limit
    LOOP
        v_retry := d.attempt_count < d.max_attempts AND (d.deadline_at IS NULL OR d.deadline_at > v_now);
        v_new := CASE WHEN v_retry THEN 'pending' ELSE 'timed_out' END;
        v_rel := CASE WHEN v_retry THEN 0 ELSE d.reserved_budget_usd END;
        UPDATE agent_delegations x
        SET status              = v_new,
            claim_token         = NULL,
            lease_owner_id      = NULL,
            lease_expires_at    = NULL,
            next_retry_at       = CASE WHEN v_retry THEN v_now + (interval '5 seconds' * power(2, d.attempt_count)) ELSE NULL END,
            completed_at        = CASE WHEN v_retry THEN NULL ELSE v_now END,
            reserved_budget_usd = CASE WHEN v_retry THEN x.reserved_budget_usd ELSE 0 END
        WHERE x.id = d.id;
        IF v_rel > 0 THEN
            PERFORM session_budget_release(d.parent_session_id, v_rel, 0);
        END IF;
        RETURN QUERY SELECT d.id, v_new, v_rel;
    END LOOP;
END $$;
-- +goose StatementEnd

-- 7.6 记忆提炼队列领取、心跳与僵尸回收（含 dead_letter）
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION reap_memory_extraction_claims(
    p_limit INTEGER DEFAULT 100
) RETURNS INTEGER
LANGUAGE plpgsql
SET search_path = public, pg_temp
AS $$
DECLARE v_dead INTEGER; v_requeued INTEGER;
BEGIN
    IF p_limit IS NULL OR p_limit NOT BETWEEN 1 AND 1000 THEN
        RAISE EXCEPTION 'p_limit must be between 1 and 1000' USING ERRCODE = '22023';
    END IF;
    UPDATE memory_extraction_runs r
    SET status = 'dead_letter', finished_at = now(),
        claim_token = NULL, claim_expires_at = NULL,
        error_code = 'max_attempts_exhausted',
        error = COALESCE(error, 'memory extraction claim expired after max attempts')
    WHERE r.id IN (
        SELECT c.id FROM memory_extraction_runs c
        WHERE c.status = 'running'
          AND c.claim_expires_at <= clock_timestamp()
          AND c.attempt_count >= c.max_attempts
        ORDER BY c.claim_expires_at, c.id
        FOR UPDATE SKIP LOCKED
        LIMIT p_limit
    );
    GET DIAGNOSTICS v_dead = ROW_COUNT;

    UPDATE memory_extraction_runs r
    SET status = 'queued', finished_at = NULL,
        claim_token = NULL, claim_expires_at = NULL,
        next_retry_at = clock_timestamp() + (interval '10 seconds' * power(2, r.attempt_count)),
        error_code = 'claim_expired_requeued',
        error = 'memory extraction claim lease expired; requeued'
    WHERE r.id IN (
        SELECT c.id FROM memory_extraction_runs c
        WHERE c.status = 'running'
          AND c.claim_expires_at <= clock_timestamp()
          AND c.attempt_count < c.max_attempts
        ORDER BY c.claim_expires_at, c.id
        FOR UPDATE SKIP LOCKED
        LIMIT p_limit
    );
    GET DIAGNOSTICS v_requeued = ROW_COUNT;
    RETURN v_dead + v_requeued;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION claim_memory_extraction_runs(
    p_worker_id TEXT,
    p_batch_size INTEGER DEFAULT 5,
    p_lease_seconds INTEGER DEFAULT 90
) RETURNS SETOF memory_extraction_runs
LANGUAGE plpgsql
SET search_path = public, pg_temp
AS $$
BEGIN
    IF p_worker_id IS NULL OR btrim(p_worker_id) = '' OR char_length(p_worker_id) > 128 THEN
        RAISE EXCEPTION 'invalid p_worker_id' USING ERRCODE = '22023';
    END IF;
    IF p_batch_size IS NULL OR p_batch_size NOT BETWEEN 1 AND 100 THEN
        RAISE EXCEPTION 'p_batch_size must be between 1 and 100' USING ERRCODE = '22023';
    END IF;
    IF p_lease_seconds IS NULL OR p_lease_seconds NOT BETWEEN 1 AND 86400 THEN
        RAISE EXCEPTION 'p_lease_seconds must be between 1 and 86400' USING ERRCODE = '22023';
    END IF;
    PERFORM reap_memory_extraction_claims(p_batch_size);
    RETURN QUERY
    UPDATE memory_extraction_runs r
    SET status            = 'running',
        attempt_count     = r.attempt_count + 1,
        claim_token       = gen_random_uuid(),
        claimed_by        = p_worker_id,
        claimed_at        = clock_timestamp(),
        last_heartbeat_at = clock_timestamp(),
        claim_expires_at  = clock_timestamp() + make_interval(secs => p_lease_seconds),
        finished_at       = NULL
    WHERE r.id IN (
        SELECT c.id FROM memory_extraction_runs c
        WHERE c.status = 'queued'
          AND c.next_retry_at <= clock_timestamp()
          AND c.attempt_count < c.max_attempts
        ORDER BY c.next_retry_at, c.created_at, c.id
        FOR UPDATE SKIP LOCKED
        LIMIT p_batch_size
    )
    RETURNING *;
END $$;
-- +goose StatementEnd

-- 7.7 统一启动/周期对账入口（需在 app.rls_mode = 'system' 事务内调用）
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION hub_startup_reconcile(
    p_limit INTEGER DEFAULT 200,
    p_lease_grace_seconds INTEGER DEFAULT 30
) RETURNS TABLE (
    sessions_reconciled    INTEGER,
    delegations_reconciled INTEGER,
    memory_runs_reconciled INTEGER,
    approvals_expired      INTEGER,
    approvals_cancelled    INTEGER,
    idempotency_pruned     INTEGER
)
LANGUAGE plpgsql
SET search_path = public, pg_temp
AS $$
DECLARE
    v_sess   INTEGER := 0;
    v_deleg  INTEGER := 0;
    v_mem    INTEGER := 0;
    v_a_exp  INTEGER := 0;
    v_a_can  INTEGER := 0;
    v_idem   INTEGER := 0;
BEGIN
    SELECT count(*) INTO v_sess
    FROM execution_lifecycle_converge(p_limit, p_lease_grace_seconds);

    PERFORM reap_tag_classification_claims(p_limit);

    SELECT count(*) INTO v_deleg
    FROM delegation_lifecycle_converge(p_limit);

    v_mem := reap_memory_extraction_claims(p_limit);

    UPDATE tool_approvals a
    SET status = 'expired', decided_at = clock_timestamp()
    WHERE a.id IN (
        SELECT x.id FROM tool_approvals x
        WHERE x.status = 'pending' AND x.expires_at <= clock_timestamp()
        ORDER BY x.expires_at, x.id
        FOR UPDATE SKIP LOCKED
        LIMIT p_limit
    );
    GET DIAGNOSTICS v_a_exp = ROW_COUNT;

    UPDATE tool_approvals a
    SET status = 'cancelled', decided_at = clock_timestamp()
    WHERE a.id IN (
        SELECT x.id FROM tool_approvals x
        JOIN sessions s ON s.id = x.session_id
        WHERE x.status = 'pending'
          AND s.status IN ('completed', 'failed', 'aborted', 'archived')
        ORDER BY x.created_at, x.id
        FOR UPDATE OF x SKIP LOCKED
        LIMIT p_limit
    );
    GET DIAGNOSTICS v_a_can = ROW_COUNT;

    DELETE FROM hub_idempotency_keys k
    WHERE (k.workspace_id, k.idempotency_key) IN (
        SELECT x.workspace_id, x.idempotency_key FROM hub_idempotency_keys x
        WHERE x.expires_at <= clock_timestamp()
        LIMIT p_limit
    );
    GET DIAGNOSTICS v_idem = ROW_COUNT;

    RETURN QUERY SELECT v_sess, v_deleg, v_mem, v_a_exp, v_a_can, v_idem;
END $$;
-- +goose StatementEnd

-- ============================================================================
-- 8. 增量索引
-- ============================================================================

CREATE INDEX idx_sessions_queued
    ON sessions (workspace_id, created_at ASC)
    WHERE status = 'queued';
CREATE INDEX idx_delegations_lease_expiry
    ON agent_delegations (lease_expires_at)
    WHERE status IN ('dispatched', 'running') AND lease_expires_at IS NOT NULL;
CREATE INDEX idx_delegations_deadline
    ON agent_delegations (deadline_at)
    WHERE status IN ('pending', 'dispatched', 'running', 'waiting_approval') AND deadline_at IS NOT NULL;
CREATE INDEX idx_tool_approvals_ws_pending
    ON tool_approvals (workspace_id, created_at DESC)
    WHERE status = 'pending';
CREATE INDEX idx_tool_approvals_expiry
    ON tool_approvals (expires_at)
    WHERE status = 'pending';
CREATE INDEX idx_tool_approvals_batch
    ON tool_approvals (approval_batch_id)
    WHERE approval_batch_id IS NOT NULL;
CREATE UNIQUE INDEX idx_msg_blocks_idempotency
    ON message_blocks (session_id, idempotency_key)
    WHERE idempotency_key IS NOT NULL;
CREATE INDEX idx_attachments_ws_sha256
    ON attachments (workspace_id, sha256);
CREATE INDEX idx_attachments_pending_upload
    ON attachments (created_at)
    WHERE upload_status = 'pending';
CREATE INDEX idx_checkpoints_pending_prune
    ON checkpoints (worktree_id, created_at)
    WHERE ref_status = 'pending_prune';
CREATE INDEX idx_tasks_parent
    ON tasks (workspace_id, parent_task_id)
    WHERE parent_task_id IS NOT NULL;
CREATE INDEX idx_tag_runs_next_retry
    ON tag_classification_runs (next_retry_at, created_at)
    WHERE status = 'queued';

-- ============================================================================
-- 9. PostgreSQL Row-Level Security（Fail-Closed，31 张租户/用户表）
--
-- Hub 业务连接池必须使用非 superuser、NOBYPASSRLS 角色（如 agent_mesh_app），
-- 每个事务开头用 set_config(..., true)（SET LOCAL）注入：
--   * 人类客户端：app.current_user_id + app.current_workspace_id（跨空间只读聚合可省略 workspace_id）
--   * Node 内网 RPC：app.current_device_id + app.current_workspace_id
--   * 内部后台 Reaper/Worker：app.rls_mode = 'system'（严禁透传用户输入）
-- 遗漏设置任何变量时默认返回 0 行并拒绝写入。
-- ============================================================================

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION app_is_system() RETURNS BOOLEAN
LANGUAGE sql STABLE SET search_path = public, pg_temp AS $$
    SELECT COALESCE(current_setting('app.rls_mode', true), '') = 'system';
$$;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION app_current_workspace_id() RETURNS UUID
LANGUAGE sql STABLE SET search_path = public, pg_temp AS $$
    SELECT NULLIF(current_setting('app.current_workspace_id', true), '')::uuid;
$$;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION app_current_user_id() RETURNS UUID
LANGUAGE sql STABLE SET search_path = public, pg_temp AS $$
    SELECT NULLIF(current_setting('app.current_user_id', true), '')::uuid;
$$;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION app_current_device_id() RETURNS UUID
LANGUAGE sql STABLE SET search_path = public, pg_temp AS $$
    SELECT NULLIF(current_setting('app.current_device_id', true), '')::uuid;
$$;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION app_can_read_workspace(target_ws UUID) RETURNS BOOLEAN
LANGUAGE sql STABLE SET search_path = public, pg_temp AS $$
    SELECT app_is_system()
        OR (
            target_ws IS NOT NULL
            AND (app_current_workspace_id() IS NULL OR target_ws = app_current_workspace_id())
            AND (
                (app_current_user_id() IS NOT NULL AND EXISTS (
                    SELECT 1 FROM workspace_members wm
                    WHERE wm.workspace_id = target_ws
                      AND wm.user_id = app_current_user_id()
                ))
                OR (app_current_device_id() IS NOT NULL AND EXISTS (
                    SELECT 1 FROM device_workspaces dw
                    WHERE dw.workspace_id = target_ws
                      AND dw.device_id = app_current_device_id()
                ))
            )
        );
$$;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION app_can_write_workspace(target_ws UUID) RETURNS BOOLEAN
LANGUAGE sql STABLE SET search_path = public, pg_temp AS $$
    SELECT app_is_system()
        OR (
            target_ws IS NOT NULL
            AND app_current_workspace_id() IS NOT NULL
            AND target_ws = app_current_workspace_id()
            AND (
                (app_current_user_id() IS NOT NULL AND EXISTS (
                    SELECT 1 FROM workspace_members wm
                    WHERE wm.workspace_id = target_ws
                      AND wm.user_id = app_current_user_id()
                      AND wm.role IN ('owner', 'admin', 'member')
                ))
                OR (app_current_device_id() IS NOT NULL AND EXISTS (
                    SELECT 1 FROM device_workspaces dw
                    WHERE dw.workspace_id = target_ws
                      AND dw.device_id = app_current_device_id()
                      AND dw.access_mode = 'execute'
                ))
            )
        );
$$;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION app_is_workspace_admin(target_ws UUID) RETURNS BOOLEAN
LANGUAGE sql STABLE SET search_path = public, pg_temp AS $$
    SELECT app_is_system()
        OR (
            target_ws IS NOT NULL
            AND app_current_workspace_id() IS NOT NULL
            AND target_ws = app_current_workspace_id()
            AND app_current_user_id() IS NOT NULL
            AND EXISTS (
                SELECT 1 FROM workspace_members wm
                WHERE wm.workspace_id = target_ws
                  AND wm.user_id = app_current_user_id()
                  AND wm.role IN ('owner', 'admin')
            )
        );
$$;
-- +goose StatementEnd

-- 9.1 workspace_members / device_workspaces（无自递归）
ALTER TABLE workspace_members ENABLE ROW LEVEL SECURITY;
ALTER TABLE workspace_members FORCE ROW LEVEL SECURITY;
CREATE POLICY rls_workspace_members_select ON workspace_members
    FOR SELECT USING (app_is_system() OR user_id = app_current_user_id());
CREATE POLICY rls_workspace_members_write ON workspace_members
    FOR ALL USING (app_is_system()) WITH CHECK (app_is_system());

ALTER TABLE device_workspaces ENABLE ROW LEVEL SECURITY;
ALTER TABLE device_workspaces FORCE ROW LEVEL SECURITY;
CREATE POLICY rls_device_workspaces_select ON device_workspaces
    FOR SELECT USING (
        app_is_system()
        OR device_id = app_current_device_id()
        OR app_can_read_workspace(workspace_id)
    );
CREATE POLICY rls_device_workspaces_write ON device_workspaces
    FOR ALL
    USING (app_is_workspace_admin(workspace_id))
    WITH CHECK (app_is_workspace_admin(workspace_id));

-- 9.2 workspaces
ALTER TABLE workspaces ENABLE ROW LEVEL SECURITY;
ALTER TABLE workspaces FORCE ROW LEVEL SECURITY;
CREATE POLICY rls_workspaces_select ON workspaces
    FOR SELECT USING (app_can_read_workspace(id));
CREATE POLICY rls_workspaces_insert ON workspaces
    FOR INSERT WITH CHECK (app_is_system() OR app_current_user_id() IS NOT NULL);
CREATE POLICY rls_workspaces_update ON workspaces
    FOR UPDATE USING (app_can_write_workspace(id)) WITH CHECK (app_can_write_workspace(id));
CREATE POLICY rls_workspaces_delete ON workspaces
    FOR DELETE USING (app_is_workspace_admin(id));

-- 9.3 严格单工作空间归属表（21 张）
-- +goose StatementBegin
DO $$
DECLARE
    t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY[
        'worktrees',
        'task_boards', 'task_columns', 'tasks', 'task_events', 'task_dependencies',
        'task_tags', 'task_tag_links', 'task_tag_dismissals',
        'tag_classification_policies', 'tag_classification_runs',
        'sessions', 'messages', 'message_blocks',
        'storage_objects', 'attachments', 'tool_approvals',
        'checkpoints', 'agent_delegations',
        'memory_extraction_runs', 'hub_idempotency_keys'
    ]
    LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY;', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY;', t);
        EXECUTE format('CREATE POLICY rls_%I_select ON %I FOR SELECT USING (app_can_read_workspace(workspace_id));', t, t);
        EXECUTE format('CREATE POLICY rls_%I_insert ON %I FOR INSERT WITH CHECK (app_can_write_workspace(workspace_id));', t, t);
        EXECUTE format('CREATE POLICY rls_%I_update ON %I FOR UPDATE USING (app_can_write_workspace(workspace_id)) WITH CHECK (app_can_write_workspace(workspace_id));', t, t);
        EXECUTE format('CREATE POLICY rls_%I_delete ON %I FOR DELETE USING (app_can_write_workspace(workspace_id));', t, t);
    END LOOP;
END $$;
-- +goose StatementEnd

-- 9.4 可全局表（tools / agents / memories）：全局行只读，写入必须 system 模式
-- +goose StatementBegin
DO $$
DECLARE
    t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY['tools', 'agents', 'memories']
    LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY;', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY;', t);
        EXECUTE format(
            'CREATE POLICY rls_%I_select ON %I FOR SELECT USING (
                app_is_system()
                OR (workspace_id IS NULL AND (app_current_user_id() IS NOT NULL OR app_current_device_id() IS NOT NULL))
                OR app_can_read_workspace(workspace_id)
            );', t, t);
        EXECUTE format(
            'CREATE POLICY rls_%I_insert ON %I FOR INSERT WITH CHECK (
                app_is_system() OR (workspace_id IS NOT NULL AND app_can_write_workspace(workspace_id))
            );', t, t);
        EXECUTE format(
            'CREATE POLICY rls_%I_update ON %I FOR UPDATE
             USING (app_is_system() OR (workspace_id IS NOT NULL AND app_can_write_workspace(workspace_id)))
             WITH CHECK (app_is_system() OR (workspace_id IS NOT NULL AND app_can_write_workspace(workspace_id)));', t, t);
        EXECUTE format(
            'CREATE POLICY rls_%I_delete ON %I FOR DELETE USING (
                app_is_system() OR (workspace_id IS NOT NULL AND app_can_write_workspace(workspace_id))
            );', t, t);
    END LOOP;
END $$;
-- +goose StatementEnd

-- 9.5 secrets：全局凭证仅 system；工作空间凭证仅 owner/admin 或 system
ALTER TABLE secrets ENABLE ROW LEVEL SECURITY;
ALTER TABLE secrets FORCE ROW LEVEL SECURITY;
CREATE POLICY rls_secrets_select ON secrets
    FOR SELECT USING (app_is_system() OR (workspace_id IS NOT NULL AND app_is_workspace_admin(workspace_id)));
CREATE POLICY rls_secrets_write ON secrets
    FOR ALL
    USING (app_is_system() OR (workspace_id IS NOT NULL AND app_is_workspace_admin(workspace_id)))
    WITH CHECK (app_is_system() OR (workspace_id IS NOT NULL AND app_is_workspace_admin(workspace_id)));

-- 9.6 agent_tools：跟随所属 agent 作用域
ALTER TABLE agent_tools ENABLE ROW LEVEL SECURITY;
ALTER TABLE agent_tools FORCE ROW LEVEL SECURITY;
CREATE POLICY rls_agent_tools_select ON agent_tools
    FOR SELECT USING (
        app_is_system()
        OR EXISTS (
            SELECT 1 FROM agents a
            WHERE a.id = agent_tools.agent_id
              AND (a.workspace_id IS NULL OR app_can_read_workspace(a.workspace_id))
        )
    );
CREATE POLICY rls_agent_tools_write ON agent_tools
    FOR ALL
    USING (
        app_is_system()
        OR EXISTS (
            SELECT 1 FROM agents a
            WHERE a.id = agent_tools.agent_id
              AND a.workspace_id IS NOT NULL
              AND app_can_write_workspace(a.workspace_id)
        )
    )
    WITH CHECK (
        app_is_system()
        OR EXISTS (
            SELECT 1 FROM agents a
            WHERE a.id = agent_tools.agent_id
              AND a.workspace_id IS NOT NULL
              AND app_can_write_workspace(a.workspace_id)
        )
    );

-- 9.7 用户私有表（auth_refresh_tokens / notification_channels）
ALTER TABLE auth_refresh_tokens ENABLE ROW LEVEL SECURITY;
ALTER TABLE auth_refresh_tokens FORCE ROW LEVEL SECURITY;
CREATE POLICY rls_auth_refresh_tokens_self ON auth_refresh_tokens
    FOR ALL
    USING (app_is_system() OR user_id = app_current_user_id())
    WITH CHECK (app_is_system() OR user_id = app_current_user_id());

ALTER TABLE notification_channels ENABLE ROW LEVEL SECURITY;
ALTER TABLE notification_channels FORCE ROW LEVEL SECURITY;
CREATE POLICY rls_notification_channels_self ON notification_channels
    FOR ALL
    USING (
        app_is_system()
        OR (user_id = app_current_user_id() AND (workspace_id IS NULL OR app_can_read_workspace(workspace_id)))
    )
    WITH CHECK (
        app_is_system()
        OR (user_id = app_current_user_id() AND (workspace_id IS NULL OR app_can_read_workspace(workspace_id)))
    );

-- +goose Down

-- 安全护栏：存在 00008 新增状态/事件/附件类型时显式拒绝静默回退
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM sessions WHERE status = 'queued') THEN
        RAISE EXCEPTION '00008 down: queued sessions exist; resolve before rollback';
    END IF;
    IF EXISTS (SELECT 1 FROM task_events WHERE event_type IN (
        'session_cancelled', 'session_reaped', 'wip_override',
        'review_rejected', 'unarchived', 'tag_dismissed', 'classification_failed'
    )) THEN
        RAISE EXCEPTION '00008 down: new 00008 task_events exist; resolve before rollback';
    END IF;
    IF EXISTS (SELECT 1 FROM attachments WHERE kind = 'git_bundle') THEN
        RAISE EXCEPTION '00008 down: git_bundle attachments exist; resolve before rollback';
    END IF;
END $$;
-- +goose StatementEnd

-- 移除 RLS
-- +goose StatementBegin
DO $$
DECLARE
    t   TEXT;
    pol RECORD;
BEGIN
    FOREACH t IN ARRAY ARRAY[
        'workspace_members', 'device_workspaces', 'workspaces',
        'worktrees', 'task_boards', 'task_columns', 'tasks', 'task_events',
        'task_dependencies', 'task_tags', 'task_tag_links', 'task_tag_dismissals',
        'tag_classification_policies', 'tag_classification_runs',
        'sessions', 'messages', 'message_blocks',
        'storage_objects', 'attachments', 'tool_approvals',
        'checkpoints', 'agent_delegations', 'memory_extraction_runs',
        'hub_idempotency_keys', 'tools', 'agents', 'memories',
        'secrets', 'agent_tools', 'auth_refresh_tokens', 'notification_channels'
    ]
    LOOP
        FOR pol IN
            SELECT policyname FROM pg_policies WHERE schemaname = current_schema() AND tablename = t
        LOOP
            EXECUTE format('DROP POLICY IF EXISTS %I ON %I;', pol.policyname, t);
        END LOOP;
        EXECUTE format('ALTER TABLE %I NO FORCE ROW LEVEL SECURITY;', t);
        EXECUTE format('ALTER TABLE %I DISABLE ROW LEVEL SECURITY;', t);
    END LOOP;
END $$;
-- +goose StatementEnd

DROP FUNCTION IF EXISTS app_is_workspace_admin(UUID);
DROP FUNCTION IF EXISTS app_can_write_workspace(UUID);
DROP FUNCTION IF EXISTS app_can_read_workspace(UUID);
DROP FUNCTION IF EXISTS app_current_device_id();
DROP FUNCTION IF EXISTS app_current_user_id();
DROP FUNCTION IF EXISTS app_current_workspace_id();
DROP FUNCTION IF EXISTS app_is_system();

-- 移除新增索引
DROP INDEX IF EXISTS idx_tag_runs_next_retry;
DROP INDEX IF EXISTS idx_tasks_parent;
DROP INDEX IF EXISTS idx_checkpoints_pending_prune;
DROP INDEX IF EXISTS idx_attachments_pending_upload;
DROP INDEX IF EXISTS idx_attachments_ws_sha256;
DROP INDEX IF EXISTS idx_msg_blocks_idempotency;
DROP INDEX IF EXISTS idx_tool_approvals_batch;
DROP INDEX IF EXISTS idx_tool_approvals_expiry;
DROP INDEX IF EXISTS idx_tool_approvals_ws_pending;
DROP INDEX IF EXISTS idx_delegations_deadline;
DROP INDEX IF EXISTS idx_delegations_lease_expiry;
DROP INDEX IF EXISTS idx_sessions_queued;
DROP INDEX IF EXISTS idx_tasks_active_session_unique;
DROP INDEX IF EXISTS idx_agents_default_per_workspace;

-- 移除 00008 运行时函数，并还原 00007 的两个函数定义
DROP FUNCTION IF EXISTS hub_startup_reconcile(integer, integer);
DROP FUNCTION IF EXISTS claim_memory_extraction_runs(text, integer, integer);
DROP FUNCTION IF EXISTS reap_memory_extraction_claims(integer);
DROP FUNCTION IF EXISTS delegation_lifecycle_converge(integer);
DROP FUNCTION IF EXISTS delegation_lease_heartbeat(uuid, uuid, text, integer);
DROP FUNCTION IF EXISTS session_budget_release(uuid, numeric, numeric);
DROP FUNCTION IF EXISTS session_budget_reserve(uuid, numeric);
DROP FUNCTION IF EXISTS heartbeat_tag_classification_run(uuid, uuid, integer);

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
    FROM tag_classification_runs r WHERE r.id = p_run_id;
    IF NOT FOUND THEN
        RETURN QUERY SELECT false, '{}'::uuid[], NULL::uuid; RETURN;
    END IF;
    PERFORM 1 FROM tasks WHERE id = v_task_id FOR SHARE;
    PERFORM 1 FROM tag_classification_policies WHERE id = v_policy_id FOR SHARE;
    v_current_hash := tag_classification_input_hash(v_task_id, v_policy_id);
    IF v_current_hash IS DISTINCT FROM v_input_hash THEN
        UPDATE tag_classification_runs r
        SET status = 'skipped', finished_at = now(), claim_token = NULL, claim_expires_at = NULL,
            error_code = 'stale_input', error = 'task, policy or vocabulary changed before completion; result discarded'
        WHERE r.id = p_run_id AND r.status = 'running'
          AND r.claim_token = p_claim_token AND r.claim_expires_at > clock_timestamp();
        RETURN QUERY SELECT false, '{}'::uuid[], NULL::uuid; RETURN;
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
    IF EXISTS (
        SELECT 1 FROM unnest(v_applied) AS a(tag_id)
        LEFT JOIN task_tags g ON g.id = a.tag_id AND g.workspace_id = v_workspace_id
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
        model_id = COALESCE(p_model_id, r.model_id), latency_ms = COALESCE(p_latency_ms, r.latency_ms),
        token_usage = COALESCE(p_token_usage, r.token_usage), error = NULL, error_code = NULL,
        finished_at = now(), claim_token = NULL, claim_expires_at = NULL
    WHERE r.id = p_run_id AND r.status = 'running'
      AND r.claim_token = p_claim_token AND r.claim_expires_at > clock_timestamp()
      AND tag_classification_input_hash(v_task_id, v_policy_id) = v_input_hash
    RETURNING r.model_id INTO v_model_id;
    IF NOT FOUND THEN
        UPDATE tag_classification_runs r
        SET status = 'skipped', finished_at = now(), claim_token = NULL, claim_expires_at = NULL,
            error_code = 'stale_input', error = 'input changed during completion CAS; result discarded'
        WHERE r.id = p_run_id AND r.status = 'running'
          AND r.claim_token = p_claim_token AND r.claim_expires_at > clock_timestamp();
        RETURN QUERY SELECT false, '{}'::uuid[], NULL::uuid; RETURN;
    END IF;
    WITH picked AS (
        SELECT DISTINCT ON (lower(e ->> 'tag_id'))
               (e ->> 'tag_id')::uuid AS tag_id,
               (e ->> 'confidence')::numeric(4,3) AS confidence,
               left(NULLIF(e ->> 'reason', ''), 500) AS reason
        FROM jsonb_array_elements(p_suggestions) e
        WHERE jsonb_typeof(e) = 'object'
          AND lower(COALESCE(e ->> 'tag_id', '')) IN (SELECT a.tag_id::text FROM unnest(v_applied) AS a(tag_id))
          AND (e ->> 'confidence')::numeric BETWEEN v_min_confidence AND 1
        ORDER BY lower(e ->> 'tag_id'), (e ->> 'confidence')::numeric DESC
    ), inserted AS (
        INSERT INTO task_tag_links (task_id, tag_id, workspace_id, source, confidence, classifier_run_id, reason)
        SELECT v_task_id, a.tag_id, v_workspace_id, 'classifier', a.confidence, p_run_id, a.reason
        FROM picked a ON CONFLICT (task_id, tag_id) DO NOTHING RETURNING tag_id
    )
    SELECT COALESCE(array_agg(tag_id ORDER BY tag_id), '{}'::uuid[]) INTO v_applied_ids FROM inserted;
    UPDATE tag_classification_runs r SET applied_tag_ids = v_applied_ids WHERE r.id = p_run_id;
    IF cardinality(v_applied_ids) > 0 THEN
        INSERT INTO task_events (task_id, actor_type, event_type, payload)
        VALUES (v_task_id, 'system', 'classification_applied', jsonb_build_object(
            'run_id', p_run_id, 'policy_id', v_policy_id, 'model_id', v_model_id,
            'applied_tag_ids', to_jsonb(v_applied_ids), 'applied_count', cardinality(v_applied_ids)
        )) RETURNING id INTO v_task_event_id;
    END IF;
    RETURN QUERY SELECT true, v_applied_ids, v_task_event_id;
END $$;
-- +goose StatementEnd

-- 移除触发器与函数
DROP TRIGGER IF EXISTS trg_agent_delegations_updated_at ON agent_delegations;
DROP TRIGGER IF EXISTS trg_attachments_sync_ref_count ON attachments;
DROP TRIGGER IF EXISTS trg_task_tags_bump_vocab ON task_tags;
DROP TRIGGER IF EXISTS z_trg_task_dependencies_no_cycle ON task_dependencies;
DROP TRIGGER IF EXISTS trg_memories_no_cycle ON memories;
DROP TRIGGER IF EXISTS trg_tasks_no_cycle ON tasks;
DROP TRIGGER IF EXISTS trg_task_tags_no_cycle ON task_tags;

-- +goose StatementBegin
DO $$
DECLARE
    t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY[
        'devices', 'device_endpoints', 'model_providers',
        'workspaces', 'tools', 'sessions', 'tasks', 'task_events',
        'task_tag_links', 'message_blocks', 'tool_approvals',
        'agent_delegations', 'notification_channels', 'agent_tools', 'memories'
    ]
    LOOP
        EXECUTE format('DROP TRIGGER IF EXISTS z_trg_%I_scope_refs ON %I;', t, t);
    END LOOP;
    FOREACH t IN ARRAY ARRAY[
        'secrets', 'worktrees', 'tools', 'agents', 'sessions', 'messages',
        'message_blocks', 'attachments', 'storage_objects', 'tool_approvals',
        'checkpoints', 'agent_delegations', 'memories', 'memory_extraction_runs',
        'task_boards', 'task_columns', 'tasks', 'task_events', 'task_dependencies',
        'task_tags', 'task_tag_links', 'task_tag_dismissals',
        'tag_classification_policies', 'tag_classification_runs',
        'notification_channels', 'hub_idempotency_keys'
    ]
    LOOP
        EXECUTE format('DROP TRIGGER IF EXISTS z_trg_%I_immutable_ws ON %I;', t, t);
    END LOOP;
END $$;
-- +goose StatementEnd

DROP FUNCTION IF EXISTS sync_storage_object_ref_count();
DROP FUNCTION IF EXISTS bump_workspace_tag_vocab_version();
DROP FUNCTION IF EXISTS prevent_task_dependency_cycle();
DROP FUNCTION IF EXISTS prevent_parent_cycle();
DROP FUNCTION IF EXISTS trg_validate_nullable_ws_refs();
DROP FUNCTION IF EXISTS assert_same_or_global_ws(TEXT, UUID, UUID);
DROP FUNCTION IF EXISTS forbid_workspace_id_change();

-- 删除 00008 新增的复合外键与 UNIQUE 键，还原 00005/00001 RESTRICT
ALTER TABLE memories DROP CONSTRAINT IF EXISTS fk_memories_source_msg_scope;
ALTER TABLE agent_delegations
    DROP CONSTRAINT IF EXISTS fk_delegations_parent_sess_scope,
    DROP CONSTRAINT IF EXISTS fk_delegations_child_sess_scope,
    DROP CONSTRAINT IF EXISTS fk_delegations_trigger_blk_scope,
    DROP CONSTRAINT IF EXISTS fk_delegations_patch_att_scope,
    DROP CONSTRAINT IF EXISTS fk_delegations_bundle_att_scope,
    DROP CONSTRAINT IF EXISTS fk_delegations_ret_patch_scope,
    DROP CONSTRAINT IF EXISTS agent_delegations_source_agent_id_fkey,
    DROP CONSTRAINT IF EXISTS agent_delegations_target_agent_id_fkey;
ALTER TABLE agent_delegations
    ADD CONSTRAINT agent_delegations_source_agent_id_fkey
        FOREIGN KEY (source_agent_id) REFERENCES agents (id) ON DELETE RESTRICT,
    ADD CONSTRAINT agent_delegations_target_agent_id_fkey
        FOREIGN KEY (target_agent_id) REFERENCES agents (id) ON DELETE RESTRICT;

ALTER TABLE checkpoints
    DROP CONSTRAINT IF EXISTS fk_checkpoints_session_scope,
    DROP CONSTRAINT IF EXISTS fk_checkpoints_message_scope,
    DROP CONSTRAINT IF EXISTS fk_checkpoints_worktree_scope,
    DROP CONSTRAINT IF EXISTS fk_checkpoints_parent_scope,
    DROP CONSTRAINT IF EXISTS fk_checkpoints_diff_att_scope,
    DROP CONSTRAINT IF EXISTS fk_checkpoints_bundle_att_scope,
    DROP CONSTRAINT IF EXISTS fk_checkpoints_compacted_msg_scope;

ALTER TABLE tool_approvals
    DROP CONSTRAINT IF EXISTS fk_approvals_session_ws_scope,
    DROP CONSTRAINT IF EXISTS fk_approvals_checkpoint_scope;

ALTER TABLE attachments
    DROP CONSTRAINT IF EXISTS fk_attachments_session_scope,
    DROP CONSTRAINT IF EXISTS fk_attachments_storage_obj_scope;

ALTER TABLE message_blocks
    DROP CONSTRAINT IF EXISTS fk_msg_blocks_session_ws_scope,
    DROP CONSTRAINT IF EXISTS fk_msg_blocks_attachment_scope;

ALTER TABLE messages
    DROP CONSTRAINT IF EXISTS fk_messages_session_scope,
    DROP CONSTRAINT IF EXISTS fk_messages_parent_scope;

ALTER TABLE sessions
    DROP CONSTRAINT IF EXISTS fk_sessions_parent_scope,
    DROP CONSTRAINT IF EXISTS fk_sessions_head_message_scope,
    DROP CONSTRAINT IF EXISTS sessions_agent_id_fkey;
ALTER TABLE sessions
    ADD CONSTRAINT sessions_agent_id_fkey
        FOREIGN KEY (agent_id) REFERENCES agents (id) ON DELETE RESTRICT;

ALTER TABLE task_events
    DROP CONSTRAINT IF EXISTS fk_task_events_task_scope,
    DROP CONSTRAINT IF EXISTS fk_task_events_from_col_scope,
    DROP CONSTRAINT IF EXISTS fk_task_events_to_col_scope;

ALTER TABLE tasks
    DROP CONSTRAINT IF EXISTS fk_tasks_parent_scope,
    DROP CONSTRAINT IF EXISTS tasks_column_id_fkey,
    DROP CONSTRAINT IF EXISTS fk_tasks_board_column;
ALTER TABLE tasks
    ADD CONSTRAINT tasks_column_id_fkey
        FOREIGN KEY (column_id) REFERENCES task_columns (id) ON DELETE RESTRICT,
    ADD CONSTRAINT fk_tasks_board_column
        FOREIGN KEY (board_id, column_id) REFERENCES task_columns (board_id, id)
        ON DELETE RESTRICT ON UPDATE RESTRICT;

ALTER TABLE task_columns DROP CONSTRAINT IF EXISTS fk_task_columns_board_scope;

-- 删除新增 10 表（含各自约束/触发器）
DROP TABLE IF EXISTS memory_extraction_runs CASCADE;
DROP TABLE IF EXISTS task_tag_dismissals CASCADE;
DROP TABLE IF EXISTS task_dependencies CASCADE;
DROP TABLE IF EXISTS hub_idempotency_keys CASCADE;
DROP TABLE IF EXISTS notification_channels CASCADE;
DROP TABLE IF EXISTS storage_objects CASCADE;
DROP TABLE IF EXISTS device_workspaces CASCADE;
DROP TABLE IF EXISTS auth_refresh_tokens CASCADE;
DROP TABLE IF EXISTS workspace_members CASCADE;

ALTER TABLE checkpoints  DROP CONSTRAINT IF EXISTS uq_checkpoints_id_session;
ALTER TABLE attachments  DROP CONSTRAINT IF EXISTS uq_attachments_id_workspace;
ALTER TABLE task_columns DROP CONSTRAINT IF EXISTS uq_task_columns_id_workspace;

-- 移除自动填充触发器与函数
DROP TRIGGER IF EXISTS trg_checkpoints_scope_workspace ON checkpoints;
DROP TRIGGER IF EXISTS trg_tool_approvals_scope_workspace ON tool_approvals;
DROP TRIGGER IF EXISTS trg_message_blocks_scope_workspace ON message_blocks;
DROP TRIGGER IF EXISTS trg_messages_scope_workspace ON messages;
DROP TRIGGER IF EXISTS trg_task_events_scope_workspace ON task_events;
DROP TRIGGER IF EXISTS trg_task_columns_scope_workspace ON task_columns;
DROP FUNCTION IF EXISTS scope_set_session_child_workspace();
DROP FUNCTION IF EXISTS scope_set_task_child_workspace();
DROP FUNCTION IF EXISTS scope_set_task_column_workspace();

-- 移除扩展列并还原旧约束
ALTER TABLE tag_classification_runs
    DROP COLUMN IF EXISTS last_heartbeat_at,
    DROP COLUMN IF EXISTS next_retry_at,
    DROP COLUMN IF EXISTS cost_usd;

ALTER TABLE tag_classification_policies
    ALTER COLUMN auto_apply SET DEFAULT true,
    DROP COLUMN IF EXISTS requests_per_minute,
    DROP COLUMN IF EXISTS monthly_budget_usd,
    DROP COLUMN IF EXISTS consecutive_failures,
    DROP COLUMN IF EXISTS circuit_open_until;

ALTER TABLE task_tag_links DROP COLUMN IF EXISTS assigned_by_user_id;
ALTER TABLE task_tags DROP CONSTRAINT IF EXISTS chk_task_tags_no_self_parent;

ALTER TABLE task_events
    DROP COLUMN IF EXISTS workspace_id,
    DROP COLUMN IF EXISTS actor_user_id;
ALTER TABLE task_events DROP CONSTRAINT IF EXISTS chk_task_events_event_type;
ALTER TABLE task_events
    ADD CONSTRAINT chk_task_events_event_type CHECK (event_type IN (
        'created', 'updated', 'moved', 'assigned',
        'session_started', 'session_waiting_approval',
        'session_completed', 'session_failed', 'session_aborted',
        'archived', 'tag_added', 'tag_removed', 'classification_applied'
    ));

ALTER TABLE tasks
    DROP CONSTRAINT IF EXISTS chk_tasks_no_self_parent,
    DROP COLUMN IF EXISTS parent_task_id,
    DROP COLUMN IF EXISTS created_by_user_id,
    DROP COLUMN IF EXISTS preferred_device_id,
    DROP COLUMN IF EXISTS review_note,
    DROP COLUMN IF EXISTS auto_retry_count,
    DROP COLUMN IF EXISTS last_auto_failed_at;

ALTER TABLE task_columns DROP COLUMN IF EXISTS workspace_id;

ALTER TABLE memories
    DROP CONSTRAINT IF EXISTS chk_memories_no_self_supersede,
    DROP COLUMN IF EXISTS embedding_model_id,
    DROP COLUMN IF EXISTS embedding_model_code,
    DROP COLUMN IF EXISTS trust_level;

ALTER TABLE agent_delegations
    DROP CONSTRAINT IF EXISTS chk_delegations_attempts,
    DROP COLUMN IF EXISTS reserved_budget_usd,
    DROP COLUMN IF EXISTS ticket_jti,
    DROP COLUMN IF EXISTS ticket_expires_at,
    DROP COLUMN IF EXISTS claim_token,
    DROP COLUMN IF EXISTS lease_owner_id,
    DROP COLUMN IF EXISTS lease_expires_at,
    DROP COLUMN IF EXISTS last_heartbeat_at,
    DROP COLUMN IF EXISTS fencing_token,
    DROP COLUMN IF EXISTS attempt_count,
    DROP COLUMN IF EXISTS max_attempts,
    DROP COLUMN IF EXISTS next_retry_at,
    DROP COLUMN IF EXISTS deadline_at,
    DROP COLUMN IF EXISTS base_commit_sha,
    DROP COLUMN IF EXISTS git_bundle_attachment_id,
    DROP COLUMN IF EXISTS return_git_sync_ref,
    DROP COLUMN IF EXISTS return_patch_attachment_id,
    DROP COLUMN IF EXISTS return_commit_sha,
    DROP COLUMN IF EXISTS merge_status,
    DROP COLUMN IF EXISTS updated_at;

ALTER TABLE checkpoints
    DROP COLUMN IF EXISTS workspace_id,
    DROP COLUMN IF EXISTS git_branch_name,
    DROP COLUMN IF EXISTS git_head_detached,
    DROP COLUMN IF EXISTS git_stage_tree_sha,
    DROP COLUMN IF EXISTS is_safety_snapshot,
    DROP COLUMN IF EXISTS session_summary_snapshot,
    DROP COLUMN IF EXISTS compacted_up_to_message_id_snapshot,
    DROP COLUMN IF EXISTS bundle_attachment_id,
    DROP COLUMN IF EXISTS ref_status;

ALTER TABLE tool_approvals
    DROP COLUMN IF EXISTS workspace_id,
    DROP COLUMN IF EXISTS requested_by_user_id,
    DROP COLUMN IF EXISTS decided_by_user_id,
    DROP COLUMN IF EXISTS checkpoint_id,
    DROP COLUMN IF EXISTS expected_git_tree_sha,
    DROP COLUMN IF EXISTS expected_fencing_token,
    DROP COLUMN IF EXISTS approval_batch_id;

ALTER TABLE attachments
    DROP COLUMN IF EXISTS storage_object_id,
    DROP COLUMN IF EXISTS upload_status,
    DROP COLUMN IF EXISTS verified_at,
    DROP COLUMN IF EXISTS uploaded_by_user_id;
ALTER TABLE attachments DROP CONSTRAINT IF EXISTS attachments_kind_check;
ALTER TABLE attachments
    ADD CONSTRAINT attachments_kind_check CHECK (kind IN (
        'user_upload', 'agent_artifact', 'tool_output', 'checkpoint_diff', 'git_patch'
    ));

ALTER TABLE message_blocks RESET (fillfactor);
ALTER TABLE message_blocks
    DROP COLUMN IF EXISTS workspace_id,
    DROP COLUMN IF EXISTS idempotency_key;

ALTER TABLE messages
    DROP COLUMN IF EXISTS workspace_id,
    DROP COLUMN IF EXISTS created_by_user_id;

ALTER TABLE sessions
    DROP COLUMN IF EXISTS created_by_user_id,
    DROP COLUMN IF EXISTS head_message_id,
    DROP COLUMN IF EXISTS reserved_budget_usd,
    DROP COLUMN IF EXISTS session_depth,
    DROP COLUMN IF EXISTS call_chain,
    DROP COLUMN IF EXISTS lease_owner_id,
    DROP COLUMN IF EXISTS last_heartbeat_at;
ALTER TABLE sessions DROP CONSTRAINT IF EXISTS chk_sessions_lifecycle_status;
ALTER TABLE sessions
    ADD CONSTRAINT chk_sessions_lifecycle_status CHECK (status IN (
        'active', 'waiting_approval', 'paused', 'completed', 'failed', 'aborted', 'archived'
    ));

ALTER TABLE worktrees
    DROP COLUMN IF EXISTS lease_owner_id,
    DROP COLUMN IF EXISTS last_heartbeat_at;

ALTER TABLE workspaces
    DROP COLUMN IF EXISTS owner_user_id,
    DROP COLUMN IF EXISTS workspace_mode,
    DROP COLUMN IF EXISTS tag_vocab_version,
    DROP COLUMN IF EXISTS monthly_budget_usd,
    DROP COLUMN IF EXISTS budget_period_start,
    DROP COLUMN IF EXISTS budget_period_spent_usd,
    DROP COLUMN IF EXISTS max_concurrent_sessions;

ALTER TABLE secrets
    DROP COLUMN IF EXISTS aad_version,
    DROP COLUMN IF EXISTS created_by_user_id;

ALTER TABLE enrollment_tokens
    DROP COLUMN IF EXISTS created_by_user_id,
    DROP COLUMN IF EXISTS target_user_id,
    DROP COLUMN IF EXISTS workspace_ids;

ALTER TABLE devices
    DROP COLUMN IF EXISTS owner_user_id,
    DROP COLUMN IF EXISTS auth_token_version,
    DROP COLUMN IF EXISTS protocol_version,
    DROP COLUMN IF EXISTS supported_builtin_keys,
    DROP COLUMN IF EXISTS max_concurrent_sessions;
ALTER TABLE devices DROP CONSTRAINT IF EXISTS chk_devices_wg_config;
ALTER TABLE devices
    ADD CONSTRAINT chk_devices_wg_config CHECK (
        (wg_ip IS NULL AND wg_public_key IS NULL)
        OR (
            wg_ip IS NOT NULL
            AND wg_public_key IS NOT NULL
            AND masklen(wg_ip) = 32
            AND wg_ip << inet '10.66.0.0/16'
            AND wg_ip <> inet '10.66.0.1'
        )
    );

DROP TABLE IF EXISTS users CASCADE;
