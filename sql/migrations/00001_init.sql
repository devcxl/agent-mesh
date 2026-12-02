-- ============================================================================
-- Multi-Device AI Coding Agent Schema (PostgreSQL 16+ & pgvector)
-- Topology: Public Hub (Control Plane + Star WireGuard Relay 10.66.0.1/16)
-- Note: 推荐在 Go 应用层生成 UUIDv7 写入主键，DB 默认 gen_random_uuid() 兜底
-- ============================================================================

CREATE EXTENSION IF NOT EXISTS vector;
CREATE EXTENSION IF NOT EXISTS pg_trgm;

-- 通用 updated_at 自动维护触发器
CREATE OR REPLACE FUNCTION set_updated_at()
RETURNS TRIGGER AS $$
BEGIN
    NEW.updated_at = now();
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

-- ============================================================================
-- 一、安全凭证、设备与星型 WireGuard 中继层
-- ============================================================================

-- 1. 加密凭证库（应用层 AES-256-GCM 加密，绝不明文存密钥）
CREATE TABLE secrets (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id    UUID, -- NULL 表示全局凭证；外键在 workspaces 创建后追加
    name            VARCHAR(128) NOT NULL,
    secret_type     VARCHAR(32)  NOT NULL CHECK (secret_type IN (
                        'api_key', 'oauth_token', 'git_token', 'ssh_key',
                        'wg_preshared_key', 'endpoint_token', 'env_var'
                    )),
    encrypted_value BYTEA        NOT NULL,
    iv_nonce        BYTEA        NOT NULL,
    key_version     VARCHAR(32)  NOT NULL DEFAULT 'v1',
    expires_at      TIMESTAMPTZ,
    created_at      TIMESTAMPTZ  NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ  NOT NULL DEFAULT now(),
    UNIQUE NULLS NOT DISTINCT (workspace_id, name)
);

-- 2. 设备与星型 WireGuard 节点（合并原 devices + wg_peers）
-- Web/手机端可不走 WireGuard（wg_ip 与 wg_public_key 同为 NULL）；
-- 凡是入网节点必须同时具备网段内 /32 主机 IP 与公钥，且私钥永不离开端侧。
CREATE TABLE devices (
    id                   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    device_fingerprint   VARCHAR(255) NOT NULL UNIQUE,
    name                 VARCHAR(128) NOT NULL,
    device_type          VARCHAR(32)  NOT NULL CHECK (device_type IN (
                             'desktop', 'server_node', 'mobile', 'web', 'wearable'
                         )),
    acl_role             VARCHAR(32)  NOT NULL DEFAULT 'worker_node' CHECK (acl_role IN (
                             'owner_device', 'worker_node', 'mobile_client', 'readonly_client'
                         )),
    -- Star WireGuard 字段（假设 Hub 固定占用 10.66.0.1，网段 10.66.0.0/16）
    wg_ip                INET UNIQUE,
    wg_public_key        VARCHAR(64) UNIQUE,
    wg_psk_secret_id     UUID REFERENCES secrets(id) ON DELETE SET NULL,
    wg_last_handshake_at TIMESTAMPTZ,

    os_info              JSONB        NOT NULL DEFAULT '{}',
    capabilities         JSONB        NOT NULL DEFAULT '{}', -- {"shell":true,"git":true,"gpu":true}
    status               VARCHAR(32)  NOT NULL DEFAULT 'offline' CHECK (status IN (
                             'online', 'offline', 'busy', 'revoked'
                         )),
    last_seen_at         TIMESTAMPTZ,
    created_at           TIMESTAMPTZ  NOT NULL DEFAULT now(),
    updated_at           TIMESTAMPTZ  NOT NULL DEFAULT now(),

    CONSTRAINT chk_devices_wg_config CHECK (
        (wg_ip IS NULL AND wg_public_key IS NULL)
        OR (
            wg_ip IS NOT NULL
            AND wg_public_key IS NOT NULL
            AND masklen(wg_ip) = 32
            AND wg_ip << inet '10.66.0.0/16'
            AND wg_ip <> inet '10.66.0.1'
        )
    )
);

-- 3. 一次性设备入网令牌（用于新设备零手工配置注册 WireGuard 公钥）
CREATE TABLE enrollment_tokens (
    id                   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    token_hash           VARCHAR(64) NOT NULL UNIQUE, -- SHA-256 哈希
    acl_role             VARCHAR(32) NOT NULL DEFAULT 'worker_node' CHECK (acl_role IN (
                             'owner_device', 'worker_node', 'mobile_client', 'readonly_client'
                         )),
    note                 VARCHAR(255),
    created_by_device_id UUID REFERENCES devices(id) ON DELETE SET NULL,
    used_by_device_id    UUID REFERENCES devices(id) ON DELETE SET NULL,
    expires_at           TIMESTAMPTZ NOT NULL,
    used_at              TIMESTAMPTZ,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 4. 设备在内网 IP 上暴露的服务端点（A2A / MCP / 本地 Ollama 等）
CREATE TABLE device_endpoints (
    id                   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    device_id            UUID        NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    service_type         VARCHAR(32) NOT NULL CHECK (service_type IN (
                             'agent_runtime', 'mcp_server', 'local_llm', 'shell_daemon'
                         )),
    protocol             VARCHAR(16) NOT NULL DEFAULT 'grpc' CHECK (protocol IN (
                             'grpc', 'https', 'http', 'wss'
                         )),
    port                 INTEGER     NOT NULL CHECK (port BETWEEN 1 AND 65535),
    base_path            VARCHAR(128) NOT NULL DEFAULT '',
    auth_secret_id       UUID REFERENCES secrets(id) ON DELETE SET NULL,
    capabilities         JSONB       NOT NULL DEFAULT '{}', -- A2A Agent Card / GPU 信息
    health_status        VARCHAR(32) NOT NULL DEFAULT 'unreachable' CHECK (health_status IN (
                             'healthy', 'degraded', 'unreachable'
                         )),
    last_health_check_at TIMESTAMPTZ,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (device_id, port, base_path)
);

-- ============================================================================
-- 二、模型供应商与目录层
-- ============================================================================

-- 5. 模型供应商（云端 API 或内网 GPU 节点上的 Ollama/vLLM）
CREATE TABLE model_providers (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name               VARCHAR(64) NOT NULL UNIQUE,
    provider_type      VARCHAR(32) NOT NULL CHECK (provider_type IN (
                           'anthropic', 'openai_compatible', 'google', 'ollama', 'bedrock'
                       )),
    base_url           TEXT, -- 若绑定 device_endpoint_id，可由运行时按 WireGuard IP 动态拼装
    secret_id          UUID REFERENCES secrets(id) ON DELETE SET NULL,
    device_endpoint_id UUID REFERENCES device_endpoints(id) ON DELETE SET NULL,
    extra_headers      JSONB       NOT NULL DEFAULT '{}',
    is_enabled         BOOLEAN     NOT NULL DEFAULT true,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT chk_provider_target CHECK (base_url IS NOT NULL OR device_endpoint_id IS NOT NULL)
);

-- 6. 模型目录与计价
CREATE TABLE models (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    provider_id       UUID         NOT NULL REFERENCES model_providers(id) ON DELETE CASCADE,
    model_code        VARCHAR(128) NOT NULL,
    display_name      VARCHAR(128) NOT NULL,
    context_window    INTEGER      NOT NULL CHECK (context_window > 0),
    max_output_tokens INTEGER      NOT NULL CHECK (max_output_tokens > 0),
    capabilities      JSONB        NOT NULL DEFAULT '{}', -- vision, tools, reasoning, prompt_cache
    pricing_per_1m    JSONB        NOT NULL DEFAULT '{}', -- input, output, cache_read, cache_write
    is_enabled        BOOLEAN      NOT NULL DEFAULT true,
    created_at        TIMESTAMPTZ  NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ  NOT NULL DEFAULT now(),
    UNIQUE (provider_id, model_code)
);

-- ============================================================================
-- 三、工作空间、Worktree（含租约锁）、工具与智能体层
-- ============================================================================

-- 7. 工作空间 / 项目
CREATE TABLE workspaces (
    id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name           VARCHAR(128) NOT NULL,
    description    TEXT,
    repo_url       TEXT,
    default_branch VARCHAR(128) NOT NULL DEFAULT 'main',
    git_secret_id  UUID REFERENCES secrets(id) ON DELETE SET NULL,
    system_prompt  TEXT, -- 项目级规则（类 CLAUDE.md / AGENTS.md）
    settings       JSONB        NOT NULL DEFAULT '{}',
    status         VARCHAR(32)  NOT NULL DEFAULT 'active' CHECK (status IN (
                       'active', 'archived', 'deleted'
                   )),
    created_at     TIMESTAMPTZ  NOT NULL DEFAULT now(),
    updated_at     TIMESTAMPTZ  NOT NULL DEFAULT now()
);

-- 补齐 secrets -> workspaces 外键
ALTER TABLE secrets
    ADD CONSTRAINT fk_secrets_workspace
    FOREIGN KEY (workspace_id) REFERENCES workspaces(id) ON DELETE CASCADE;

-- 8. Git 工作树（带 Lease 租约锁 + Fencing Token，防止节点崩溃死锁）
CREATE TABLE worktrees (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id     UUID         NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    device_id        UUID         NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    name             VARCHAR(128) NOT NULL,
    local_path       TEXT         NOT NULL,
    branch_name      VARCHAR(255) NOT NULL,
    base_branch      VARCHAR(255) NOT NULL,
    base_commit_sha  VARCHAR(64)  NOT NULL,
    is_main          BOOLEAN      NOT NULL DEFAULT false,
    status           VARCHAR(32)  NOT NULL DEFAULT 'active' CHECK (status IN (
                         'creating', 'active', 'merged', 'pruned', 'deleted'
                     )),
    -- 分布式租约锁字段（解决单点进程崩溃/合盖导致的永久锁死）
    lease_session_id UUID, -- 外键在 sessions 创建后追加
    lease_device_id  UUID REFERENCES devices(id) ON DELETE SET NULL,
    lease_expires_at TIMESTAMPTZ,
    fencing_token    BIGINT       NOT NULL DEFAULT 0,

    metadata         JSONB        NOT NULL DEFAULT '{}',
    created_at       TIMESTAMPTZ  NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ  NOT NULL DEFAULT now(),
    UNIQUE (device_id, local_path)
);

-- 9. 工具注册表
CREATE TABLE tools (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id       UUID REFERENCES workspaces(id) ON DELETE CASCADE, -- NULL 为全局工具
    device_endpoint_id UUID REFERENCES device_endpoints(id) ON DELETE SET NULL,
    secret_id          UUID REFERENCES secrets(id) ON DELETE SET NULL,
    name               VARCHAR(128) NOT NULL,
    description        TEXT         NOT NULL,
    tool_type          VARCHAR(32)  NOT NULL CHECK (tool_type IN (
                           'builtin', 'mcp', 'http_api', 'local_cli'
                       )),
    risk_level         VARCHAR(16)  NOT NULL DEFAULT 'moderate' CHECK (risk_level IN (
                           'safe', 'moderate', 'high'
                       )),
    input_schema       JSONB        NOT NULL DEFAULT '{}',
    execution_config   JSONB        NOT NULL DEFAULT '{}',
    is_enabled         BOOLEAN      NOT NULL DEFAULT true,
    created_at         TIMESTAMPTZ  NOT NULL DEFAULT now(),
    updated_at         TIMESTAMPTZ  NOT NULL DEFAULT now(),
    UNIQUE NULLS NOT DISTINCT (workspace_id, name)
);

-- 10. 智能体角色配置
CREATE TABLE agents (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id       UUID REFERENCES workspaces(id) ON DELETE CASCADE, -- NULL 为全局预设
    name               VARCHAR(128)   NOT NULL,
    role_type          VARCHAR(32)    NOT NULL DEFAULT 'primary' CHECK (role_type IN (
                           'primary', 'subagent', 'reviewer'
                       )),
    model_id           UUID           NOT NULL REFERENCES models(id) ON DELETE RESTRICT,
    system_prompt      TEXT           NOT NULL DEFAULT '',
    model_params       JSONB          NOT NULL DEFAULT '{}',
    memory_policy      JSONB          NOT NULL DEFAULT '{}',
    max_steps          INTEGER        NOT NULL DEFAULT 30 CHECK (max_steps BETWEEN 1 AND 200),
    default_budget_usd NUMERIC(10, 4) NOT NULL DEFAULT 3.0000 CHECK (default_budget_usd >= 0),
    is_default         BOOLEAN        NOT NULL DEFAULT false,
    created_at         TIMESTAMPTZ    NOT NULL DEFAULT now(),
    updated_at         TIMESTAMPTZ    NOT NULL DEFAULT now(),
    UNIQUE NULLS NOT DISTINCT (workspace_id, name)
);

-- 11. Agent-工具授权与细粒度参数规则（防止 bash 类万能工具越权）
CREATE TABLE agent_tools (
    agent_id        UUID        NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
    tool_id         UUID        NOT NULL REFERENCES tools(id) ON DELETE CASCADE,
    approval_policy VARCHAR(32) NOT NULL DEFAULT 'require_approval' CHECK (approval_policy IN (
                        'auto', 'rule_based', 'require_approval', 'deny'
                    )),
    -- 规则示例: {"allow_cmd_prefixes":["git status","go test"],"deny_patterns":["rm -rf","--force"],"allowed_paths":["."]}
    policy_rules    JSONB       NOT NULL DEFAULT '{}',
    PRIMARY KEY (agent_id, tool_id)
);

-- ============================================================================
-- 四、会话、消息流、产物与人工审批层
-- ============================================================================

-- 12. 会话（含上下文压缩水位线与预算熔断）
CREATE TABLE sessions (
    id                         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id               UUID           NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    worktree_id                UUID REFERENCES worktrees(id) ON DELETE SET NULL,
    agent_id                   UUID           NOT NULL REFERENCES agents(id) ON DELETE RESTRICT,
    device_id                  UUID REFERENCES devices(id) ON DELETE SET NULL,
    parent_session_id          UUID REFERENCES sessions(id) ON DELETE SET NULL,
    title                      VARCHAR(255)   NOT NULL DEFAULT 'New Session',
    model_override_id          UUID REFERENCES models(id) ON DELETE SET NULL,
    -- 上下文压缩水位线：精确记录 summary 覆盖到了哪一条消息
    summary                    TEXT,
    compacted_up_to_message_id UUID, -- 外键在 messages 创建后追加
    -- 费用熔断控制
    max_budget_usd             NUMERIC(10, 4) NOT NULL DEFAULT 5.0000 CHECK (max_budget_usd >= 0),
    spent_usd                  NUMERIC(10, 4) NOT NULL DEFAULT 0.0000 CHECK (spent_usd >= 0),
    status                     VARCHAR(32)    NOT NULL DEFAULT 'active' CHECK (status IN (
                                   'active', 'waiting_approval', 'paused', 'completed', 'archived'
                               )),
    created_at                 TIMESTAMPTZ    NOT NULL DEFAULT now(),
    updated_at                 TIMESTAMPTZ    NOT NULL DEFAULT now()
);

-- 补齐 worktrees -> sessions 租约外键
ALTER TABLE worktrees
    ADD CONSTRAINT fk_worktrees_lease_session
    FOREIGN KEY (lease_session_id) REFERENCES sessions(id) ON DELETE SET NULL;

-- 13. 消息（支持树状分支与直接账单聚合）
CREATE TABLE messages (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    session_id  UUID           NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    parent_id   UUID REFERENCES messages(id) ON DELETE SET NULL,
    device_id   UUID REFERENCES devices(id) ON DELETE SET NULL,
    model_id    UUID REFERENCES models(id) ON DELETE SET NULL,
    role        VARCHAR(32)    NOT NULL CHECK (role IN ('system', 'user', 'assistant', 'tool')),
    status      VARCHAR(32)    NOT NULL DEFAULT 'completed' CHECK (status IN (
                    'streaming', 'completed', 'failed', 'aborted'
                )),
    token_usage JSONB          NOT NULL DEFAULT '{}', -- {"input":0,"output":0,"cache_read":0}
    cost_usd    NUMERIC(10, 6) NOT NULL DEFAULT 0.000000 CHECK (cost_usd >= 0),
    created_at  TIMESTAMPTZ    NOT NULL DEFAULT now()
);

-- 补齐 sessions 压缩水位线外键
ALTER TABLE sessions
    ADD CONSTRAINT fk_sessions_compacted_message
    FOREIGN KEY (compacted_up_to_message_id) REFERENCES messages(id) ON DELETE SET NULL;

-- 14. 附件与大体积产物（存对象存储 S3/R2/MinIO，不占 WireGuard 隧道带宽）
CREATE TABLE attachments (
    id                    UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id          UUID         NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    session_id            UUID REFERENCES sessions(id) ON DELETE SET NULL,
    uploaded_by_device_id UUID REFERENCES devices(id) ON DELETE SET NULL,
    kind                  VARCHAR(32)  NOT NULL CHECK (kind IN (
                              'user_upload', 'agent_artifact', 'tool_output', 'checkpoint_diff', 'git_patch'
                          )),
    filename              VARCHAR(255) NOT NULL,
    mime_type             VARCHAR(128) NOT NULL,
    size_bytes            BIGINT       NOT NULL CHECK (size_bytes >= 0),
    sha256                VARCHAR(64)  NOT NULL,
    storage_backend       VARCHAR(32)  NOT NULL DEFAULT 's3' CHECK (storage_backend IN (
                              'local', 's3', 'r2', 'minio'
                          )),
    storage_uri           TEXT         NOT NULL,
    metadata              JSONB        NOT NULL DEFAULT '{}',
    expires_at            TIMESTAMPTZ,
    created_at            TIMESTAMPTZ  NOT NULL DEFAULT now()
);

-- 15. 消息块（解耦文本、思考链、工具调用与附件）
CREATE TABLE message_blocks (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    message_id    UUID        NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    seq_index     INTEGER     NOT NULL CHECK (seq_index >= 0),
    block_type    VARCHAR(32) NOT NULL CHECK (block_type IN (
                      'text', 'thinking', 'tool_use', 'tool_result', 'attachment'
                  )),
    content       TEXT,
    payload       JSONB       NOT NULL DEFAULT '{}', -- 工具入参/耗时/退出码等
    tool_id       UUID REFERENCES tools(id) ON DELETE SET NULL,
    tool_call_id  VARCHAR(128),
    attachment_id UUID REFERENCES attachments(id) ON DELETE SET NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (message_id, seq_index)
);

-- 16. 独立人工审批状态机（支持手机端一屏聚合所有设备待审批请求与幂等防重）
CREATE TABLE tool_approvals (
    id                     UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    session_id             UUID         NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    message_block_id       UUID         NOT NULL UNIQUE REFERENCES message_blocks(id) ON DELETE CASCADE,
    tool_id                UUID REFERENCES tools(id) ON DELETE SET NULL,
    requested_by_device_id UUID REFERENCES devices(id) ON DELETE SET NULL,
    tool_name              VARCHAR(128) NOT NULL,
    arguments_snapshot     JSONB        NOT NULL,
    risk_reason            TEXT,
    status                 VARCHAR(32)  NOT NULL DEFAULT 'pending' CHECK (status IN (
                               'pending', 'approved', 'modified_approved', 'rejected', 'expired', 'cancelled'
                           )),
    modified_arguments     JSONB,
    decision_note          TEXT,
    decided_by_device_id   UUID REFERENCES devices(id) ON DELETE SET NULL,
    expires_at             TIMESTAMPTZ  NOT NULL,
    created_at             TIMESTAMPTZ  NOT NULL DEFAULT now(),
    decided_at             TIMESTAMPTZ
);

-- ============================================================================
-- 五、代码时光机、跨设备多 AI 协作与长期记忆层
-- ============================================================================

-- 17. 对话-代码联合快照（使用自定义 Git Ref 锚定树对象，免疫 git gc）
CREATE TABLE checkpoints (
    id                   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    session_id           UUID         NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    message_id           UUID         NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    worktree_id          UUID REFERENCES worktrees(id) ON DELETE SET NULL,
    parent_checkpoint_id UUID REFERENCES checkpoints(id) ON DELETE SET NULL,
    label                VARCHAR(128),
    git_head_sha         VARCHAR(64),
    git_tree_sha         VARCHAR(64),
    git_ref_name         VARCHAR(255), -- 如 refs/agent-checkpoints/<checkpoint_id>
    diff_attachment_id   UUID REFERENCES attachments(id) ON DELETE SET NULL,
    agent_state          JSONB        NOT NULL DEFAULT '{}',
    created_at           TIMESTAMPTZ  NOT NULL DEFAULT now()
);

-- 18. 跨设备多 AI 任务委派（含深度上限、防环检测、代码同步引用与子预算）
CREATE TABLE agent_delegations (
    id                      UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id            UUID           NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    parent_session_id       UUID           NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    child_session_id        UUID REFERENCES sessions(id) ON DELETE SET NULL,
    trigger_block_id        UUID REFERENCES message_blocks(id) ON DELETE SET NULL,
    source_agent_id         UUID           NOT NULL REFERENCES agents(id) ON DELETE RESTRICT,
    source_device_id        UUID           NOT NULL REFERENCES devices(id) ON DELETE RESTRICT,
    target_agent_id         UUID           NOT NULL REFERENCES agents(id) ON DELETE RESTRICT,
    target_device_id        UUID           NOT NULL REFERENCES devices(id) ON DELETE RESTRICT,
    target_endpoint_id      UUID REFERENCES device_endpoints(id) ON DELETE SET NULL,
    collaboration_mode      VARCHAR(32)    NOT NULL DEFAULT 'delegate' CHECK (collaboration_mode IN (
                                'delegate', 'handoff', 'consult', 'broadcast'
                            )),
    -- 防死循环与费用失控
    delegation_depth        SMALLINT       NOT NULL DEFAULT 1 CHECK (delegation_depth BETWEEN 1 AND 5),
    call_chain              UUID[]         NOT NULL DEFAULT '{}', -- 祖先 session_id 链，防 A->B->A
    budget_limit_usd        NUMERIC(10, 4) NOT NULL DEFAULT 1.0000 CHECK (budget_limit_usd >= 0),
    spent_usd               NUMERIC(10, 4) NOT NULL DEFAULT 0.0000 CHECK (spent_usd >= 0),
    -- 跨设备未提交代码同步原语（临时 Git Ref 或对象存储 Patch）
    git_sync_ref            VARCHAR(255),
    git_patch_attachment_id UUID REFERENCES attachments(id) ON DELETE SET NULL,
    input_payload           JSONB          NOT NULL DEFAULT '{}',
    output_payload          JSONB          NOT NULL DEFAULT '{}',
    status                  VARCHAR(32)    NOT NULL DEFAULT 'pending' CHECK (status IN (
                                'pending', 'dispatched', 'running', 'waiting_approval',
                                'completed', 'failed', 'timed_out', 'cancelled'
                            )),
    timeout_seconds         INTEGER        NOT NULL DEFAULT 600 CHECK (timeout_seconds > 0),
    dispatched_at           TIMESTAMPTZ,
    completed_at            TIMESTAMPTZ,
    created_at              TIMESTAMPTZ    NOT NULL DEFAULT now()
);

-- 19. 长期记忆（支持语义向量 + 模糊全文混合检索 + 记忆迭代取代）
CREATE TABLE memories (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id      UUID REFERENCES workspaces(id) ON DELETE CASCADE, -- NULL 为全局记忆
    agent_id          UUID REFERENCES agents(id) ON DELETE SET NULL,
    source_session_id UUID REFERENCES sessions(id) ON DELETE SET NULL,
    source_message_id UUID REFERENCES messages(id) ON DELETE SET NULL,
    superseded_by_id  UUID REFERENCES memories(id) ON DELETE SET NULL, -- 被新结论覆盖时指向新记录
    memory_type       VARCHAR(32)  NOT NULL CHECK (memory_type IN (
                          'fact', 'preference', 'episodic', 'procedural'
                      )),
    content           TEXT         NOT NULL,
    embedding         VECTOR(1536), -- 维度按实际 Embedding 模型调整
    importance        SMALLINT     NOT NULL DEFAULT 5 CHECK (importance BETWEEN 1 AND 10),
    confidence        REAL         NOT NULL DEFAULT 1.0 CHECK (confidence >= 0 AND confidence <= 1),
    metadata          JSONB        NOT NULL DEFAULT '{}',
    last_accessed_at  TIMESTAMPTZ  NOT NULL DEFAULT now(),
    expires_at        TIMESTAMPTZ,
    created_at        TIMESTAMPTZ  NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ  NOT NULL DEFAULT now()
);

-- ============================================================================
-- 六、核心索引
-- ============================================================================

-- WireGuard 与端点发现
CREATE INDEX idx_devices_active_wg
    ON devices (wg_ip) WHERE wg_ip IS NOT NULL AND status <> 'revoked';
CREATE INDEX idx_device_endpoints_discovery
    ON device_endpoints (service_type, health_status);

-- Worktree 查询与租约过期扫描
CREATE INDEX idx_worktrees_workspace_device ON worktrees (workspace_id, device_id);
CREATE INDEX idx_worktrees_lease_expiry
    ON worktrees (lease_expires_at) WHERE lease_session_id IS NOT NULL;

-- 会话、消息与账单聚合
CREATE INDEX idx_sessions_workspace_updated ON sessions (workspace_id, updated_at DESC);
CREATE INDEX idx_messages_session_created   ON messages (session_id, created_at ASC);
CREATE INDEX idx_messages_created_cost      ON messages (created_at DESC) WHERE cost_usd > 0;
CREATE INDEX idx_message_blocks_tool_call   ON message_blocks (tool_call_id) WHERE tool_call_id IS NOT NULL;
CREATE INDEX idx_attachments_sha256         ON attachments (sha256);

-- 审批待办队列（手机端秒查所有待审批项）
CREATE INDEX idx_tool_approvals_pending
    ON tool_approvals (created_at DESC) WHERE status = 'pending';
CREATE INDEX idx_tool_approvals_session ON tool_approvals (session_id);

-- Checkpoint 与跨机委托
CREATE INDEX idx_checkpoints_session_created ON checkpoints (session_id, created_at DESC);
CREATE INDEX idx_delegations_parent_session  ON agent_delegations (parent_session_id);
CREATE INDEX idx_delegations_target_active
    ON agent_delegations (target_device_id, status)
    WHERE status IN ('pending', 'dispatched', 'running', 'waiting_approval');

-- 记忆混合检索（仅索引未被覆盖的有效记忆；查询时必须带 WHERE superseded_by_id IS NULL）
CREATE INDEX idx_memories_active_scope
    ON memories (workspace_id, memory_type) WHERE superseded_by_id IS NULL;
CREATE INDEX idx_memories_embedding_hnsw
    ON memories USING hnsw (embedding vector_cosine_ops)
    WHERE superseded_by_id IS NULL AND embedding IS NOT NULL;
CREATE INDEX idx_memories_content_trgm
    ON memories USING gin (content gin_trgm_ops)
    WHERE superseded_by_id IS NULL;

-- ============================================================================
-- 七、自动维护 updated_at 触发器绑定
-- ============================================================================

DO $$
DECLARE
    t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY[
        'secrets', 'devices', 'device_endpoints', 'model_providers', 'models',
        'workspaces', 'worktrees', 'tools', 'agents', 'sessions', 'memories'
    ]
    LOOP
        EXECUTE format(
            'CREATE TRIGGER trg_%I_updated_at BEFORE UPDATE ON %I FOR EACH ROW EXECUTE FUNCTION set_updated_at();',
            t, t
        );
    END LOOP;
END $$;
