# 中心控制面：agent-hub

> **一句话总结**：Hub 是整个系统的“前台 + 总账房”，所有设备先来报到，所有正式状态也由它统一记账。
>
> **读完你会知道**：
> 1. Hub 对外开哪些入口、分别给谁用；
> 2. 内部各业务包分别管什么；
> 3. Hub 宕机后靠什么自愈，以及有哪些部署底线。
>
> **适合谁**：要部署、运维或排查 Hub 的后端同学。先看[核心概念](../guide/core-concepts.md)，查词用[术语表](../guide/glossary.md)。

## 0. 先打个比方

Hub 像一家公司的前台兼档案室：访客登记（新设备入网）、门禁（加密隧道与防火墙）、收发室（云端模型代理、审批推送）、档案柜（PostgreSQL）都在这里。真正干活的员工（node）坐在各自工位，但所有“正式记录”都必须交回前台归档。

所以 Hub 本身**不保存不可重建的本地状态**：把它整个换掉，只要档案柜和钥匙还在，就能重新开张。

## 1. 定位

`agent-hub` 是部署在公网 VPS 上的**无状态 Go 单体服务**，同时承担两个角色：

1. **控制中心**：数据库、凭证、审批、调度编排、记忆检索的唯一写入口；
2. **WireGuard 星型中继**：所有设备的加密隧道都终结在 Hub，节点间流量经 Hub 内核三层转发。

进程不持有任何不可重建的本地状态：重启后从 PostgreSQL 重放 WireGuard Peer 列表与 nftables 规则即可自愈。

## 2. 监听端口与入口

| 入口 | 地址 | 协议 | 用途 |
|---|---|---|---|
| WireGuard | `0.0.0.0:443/UDP`（`wg0`） | WireGuard | 全设备星型隧道；选 443/UDP 以穿透企业网对 51820 的封锁（**禁用 HTTP/3 QUIC、不可过 Cloudflare Proxy**） |
| 内网 RPC | `10.66.0.1:7443` | ConnectRPC（gRPC） | 节点心跳/租约、云端 LLM 代理流、任务下发、流式 BlockDelta、A2A 转发 |
| 公网接入 | `0.0.0.0:443/TCP` | HTTPS / WSS | 入网注册 + 11 个 ConnectRPC 服务 + `/objects` + SSE（`Last-Event-ID`）+ 受限 `HubControlService`（仅 `SubscribeSessionStream`）；ACME TLS + 限流 + 请求体上限；443/TCP WSS 弱网降级已交付（[#24](https://github.com/devcxl/agent-mesh/issues/24)） |
| 管理面 | 仅本机回环或 SSH 隧道 | — | 运维 CLI，不暴露公网 |

公网平面由 `mountBoth` 同时挂载 **11 个 ConnectRPC 服务**（`Auth`、`Enrollment`、
`Vault`、`Storage`、`Checkpoint`、`Approval`、`Notification`、`TaskBoard`、
`Tagging`、`TaskGraph`、`Delegation`）以及 `/objects`（预签名本地上传/下载）、
`/v1/streams/sessions/{id}`、`/v1/streams/workspaces/{id}/board` 两个 SSE 端点；
`HubControlService` 在公网只放行 `SubscribeSessionStream`，`ToolService` 仅内网。
也就是说“公网只有两个入口”不成立：公网是多服务 + 受限 Hub 控制面的组合，认证仍由
短效 JWT 与租户范围（RLS）约束。

> 登录方式现状：本地账号（`LoginLocal`）、OIDC（issuer discovery + JWKS + 授权码交换）
> 与 Passkey（WebAuthn，配置 RP 后）均已接入生产 RPC。完整矩阵见 §3.0。

## 3. 内部模块

所有业务数据库查询均经 `internal/db.WithScopeTx` 在事务内注入 `SET LOCAL` RLS（Row-Level Security，行级安全）上下文。连接池使用非 superuser、`NOBYPASSRLS` 角色 `agent_mesh_app`；遗漏注入即默认拒绝（Fail-Closed，见 [ADR-0014](../adr/0014-composite-fk-and-rls-isolation.md)）。

### 3.0 `auth` — 身份、RBAC 与 JWT 生命周期

- 同时支持**个人零配置**（`agent-hub bootstrap` 自动创建 1 个 `owner` 用户、默认 `personal` 工作空间与首个入网令牌）与**小团队多成员**（`workspace_members`、`device_workspaces`）。OIDC 是 OpenID Connect，一种第三方登录协议；Passkey 指指纹/面容等免密码登录。
- **认证方式矩阵**：

  | 方式 | RPC | 生产状态 | 用户标识 | 备注 |
  |---|---|---|---|---|
  | 本地账号 | `LoginLocal` | 可用 | 邮箱 + bcrypt 密码 | 默认路径；`bootstrap` 创建首个 owner |
  | Passkey | `Begin/FinishPasskeyRegistration`、`Begin/FinishPasskeyLogin` | 配置 RP 后可用 | 邮箱定位账号，公钥凭据认证 | 可选功能；未配置时返回 `FailedPrecondition`；一次挑战、计数器回退拒绝 |
  | OIDC | `LoginOIDC` | 可用（需配置 issuer/client） | 外部 issuer + subject | 支持 discovery、JWKS 与授权码交换；邮箱必须已验证 |

  三种方式最终都签发同一套 Access JWT + Refresh Token，并绑定 `device_id`/`device_fingerprint`；Passkey 注册与列表/删除仅能操作当前登录用户自己的凭据。
- 签发短效 Access JWT（15min，含 `sub`/`did`/`u_ver`/`d_ver`）+ `auth_refresh_tokens` 轮换令牌（SHA-256 摘要 + `family_id` 重放时整族吊销）；
- 改密/禁用递增 `users.token_version`，吊销设备递增 `devices.auth_token_version`；内网 RPC 校验 TCP 来源 IP == `devices.wg_ip` + `session_token`。

### 3.1 `wgrelay` — WireGuard 与防火墙控制器

- 启动时 `SELECT` 所有 `devices` 中 `wg_ip`/`wg_public_key` 非空且未 `revoked` 的节点，通过宿主机的 `wg` CLI / UAPI 一次性同步内核 `wg0`（不引入 `wgctrl-go` 依赖）；
- 新设备入网：校验 `enrollment_tokens`（SHA-256 哈希、10 分钟过期、单次使用），事务内加 `pg_advisory_xact_lock` 完成 IPAM（IP Address Management，地址分配）分配（`10.66.0.2` 起，排除 `.0.0`/`.0.1`/`.255.255`），写入 `devices` 与预授权 `device_workspaces` 后**热添加** Peer；
- ACL（Access Control List，访问控制列表）：使用独立命名空间 `table inet agent_mesh`（不清空宿主机已有 Docker/UFW/fail2ban 规则），禁用无关 IPv6；同时保护 **`INPUT` 链**（仅放行 `10.66.0.1:7443`，拦截访问 PostgreSQL 5432 / SSH 22 / metrics）与 **`FORWARD` 链**（默认拒绝，仅放行注册过的 `device_endpoints`）；
- 后台协程每 30 秒刷新 `devices.wg_last_handshake_at`；吊销或降权时同步清理 conntrack（连接跟踪表）中已建立的连接。

### 3.2 `vault` — 凭证加解密

- 启动时仅从环境变量或 KMS（Key Management Service，密钥管理服务）读取 KEK（Key Encryption Key，用来加密其他密钥的主密钥），不落库、不进日志；
- 对 `secrets` 使用 AES-256-GCM 加解密，`iv_nonce` 独立存储，`aad_version` 强制绑定 AAD（Additional Authenticated Data，附加认证数据，`id|workspace_id|name|secret_type`）防密文跨行替换；支持双 KEK 轮换与后台 re-encrypt；
- **云端模型 API Key 永不离开 Hub**：解密仅用于 Hub `llmgw` 代调云端模型、内网令牌校验与按需临时 Git 凭证注入；任何 API 响应不得返回明文。

### 3.2b `llmgw` — 云端 LLM 统一代理

- 统一代理 Anthropic / OpenAI / Gemini 等云端模型调用（[ADR-0012](../adr/0012-identity-rbac-and-hub-llm-proxy.md)），入参执行前置密钥脱敏；
- 内置 429/5xx 指数退避重试、熔断与 Provider Fallback（主供应商失败时切备用供应商）；
- 基于真实 `usage` 经 `message_cost_settle`（`NUMERIC(18,6)`，`messages.settled_at` 用 CAS（Compare-And-Swap，比较并交换）保证只结算一次）幂等结算；流式 `aborted` 没有 usage 时按已输出内容估算；
- **多模态附件转发**：调用供应商前通过工作空间隔离的 `AttachmentLoader` 把 `attachment` 块解析为内联字节（仅 `upload_status='verified'` 且未墓碑），再按供应商构造原生部件——OpenAI `image_url` data URL（PDF 需显式启用 `file` + base64 `file_data`）、Anthropic base64 `image` / `document` 块、Gemini `inlineData`（`mimeType` + base64）。Ollama 明确拒绝；不支持的 MIME/角色返回 `ErrUnsupportedAttachment`，绝不降级为文本占位。单附件上限 20 MiB、单轮合计 40 MiB，允许 `image/png|jpeg|gif|webp` 与 `application/pdf`；Hub 在加载后再次校验（与适配器双重限制），错误与日志不包含附件字节或预签名 URL；
- OpenAI 兼容 P3：`stream_options.include_usage`、`max_completion_tokens`、PDF `file_input` 均按模型 `capabilities` 中的 `stream_options` / `max_completion_tokens` / `file_input` 显式开启，默认关闭以兼容只实现基础 Chat Completions 的代理；`max_tokens` 仅在设置输出上限时发送。Anthropic 的 `cache_control: ephemeral` 只挂在最后一个可缓存的 `text` / `tool_use` / `tool_result` 块，绝不挂在 `thinking` 块。

### 3.3 `gateway` — 统一 API、实时流扇出与优雅停机

- 基于 ConnectRPC 同时服务节点（gRPC over WireGuard）与 Web/移动端/桌面端（HTTPS/JSON/SSE），`go:embed` 托管 `web/` 轻客户端；
- SSE 携带单调递增 cursor 与 `Last-Event-ID`，支持 Snapshot + Delta（先给全量快照，再补增量）断线续传；
- 提供任务看板 API 并按 `workspace_id` 扇出增量事件；
- **写入节流**：按 `(message_id, seq_index)` 内存聚合，每 500ms~1s 批量落盘（`message_blocks` `fillfactor = 70`）；收到 `SIGTERM` 优雅停机刷盘全部缓冲；
- 按消息 ID 一次性结算（`NUMERIC(18,6)`），金额在 RPC 和 Go 中不得先转为二进制浮点。

### 3.4 `approval` — 审批状态机与自托管推送引擎

- 管理 `tool_approvals` 全生命周期，按 `workspace_id` 隔离，记录 `decided_by_user_id` 与 `decided_by_device_id`；
- 多端点击幂等：条件更新 `WHERE workspace_id = ? AND id = ? AND status = 'pending' AND expires_at > now()`；
- 支持并行 `tool_use` 批次归组（`approval_batch_id`）：全部决断后才唤醒节点；「修改参数后批准」强制重检 `input_schema` 与硬策略；
- 推送由 `notification` 包负责，走 **`notification_channels`**（Web Push VAPID / Webhook / ntfy / Bark / Telegram / Slack / 飞书 / 企微 / Email），**载荷仅含脱敏摘要与深链接**。VAPID 是 Web Push 用来证明“推送来自本服务”的一套密钥协议。

### 3.5 `taskboard` / `delegation` — 看板、任务依赖图与 A2A 委派

- 创建 `agent_delegations` 或 `session_create` 派生子会话前执行统一硬校验：
  - `session_depth ≤ 5` / `delegation_depth ≤ 5`、`call_chain` 无环；
  - 调用 `session_budget_reserve` 原子预扣 `sessions.reserved_budget_usd`（`NUMERIC(18,6)`），终态通过 `session_budget_release` 结算退还；
  - 目标设备已授权到该工作空间（`device_workspaces` `execute`）、存在 `healthy` 端点且未达 `max_concurrent_sessions`；
  - 签发短时效 **Delegation Ticket（JWT，JSON Web Token，一种带签名的短效凭证；`ticket_jti` + `ticket_expires_at`）**；
- 通过[执行生命周期契约](../database/execution-lifecycle.md)认领任务并持久化执行期限；任务与请求都未指定 `worktree_id` 时，自动选择该工作空间下可用工作树（优先 `preferred_device_id` 所属、在线节点、主工作树），再按工作树宿主设备路由（节点离线入 `queued`）；
- 看板移动在事务内按 `column_id` 升序 `SELECT ... FOR UPDATE` 锁列，防 WIP（Work In Progress，在制品数量）并发幻读；系统自动流转采用 **Soft WIP**（软上限：超限只写 `wip_override` 事件，不硬性阻止）；`auto_start_on_ready` 仅响应人工移入，系统失败回退时递增 `auto_retry_count`，防死循环；
- 负责**取消传播**：沿 `call_chain`（调用链）级联下发取消信号。

### 3.5b `reaper` — 统一启动对账与周期巡检

- Hub 启动及每 15~30 秒在 `app.rls_mode = 'system'` 事务内调用 `hub_startup_reconcile(200, 30)`，幂等收敛：
  - `execution_lifecycle_converge`（`sessions`/`worktrees`/孤儿 `tasks.active_session_id`，保留 30s 租约宽限避免滚动重启误杀健康会话）；
  - `reap_tag_classification_claims`（00007 分类队列）；
  - `delegation_lifecycle_converge`（超时/断联委派并自动退还 `reserved_budget_usd`）；
  - `reap_memory_extraction_claims`（记忆提炼队列退避或 `dead_letter`）；
  - 超时/终态会话的 `pending` `tool_approvals` 与过期 `hub_idempotency_keys`。

### 3.6 `storage` — 对象存储代理与引用计数 GC

- 按工作空间隔离物理对象（`storage_objects`，路径 `workspaces/<workspace_id>/blobs/<sha256>`）；
- 签发短时效 Presigned PUT/GET URL（预签名链接：带临时授权的直传/直拉地址，不经 Hub 中转），通过 `attachments.upload_status`（`pending → uploaded → verified`）确认上传；
- 触发器维护 `ref_count`，归零置 `pending_delete` 后异步物理删除，防止过期临时附件误删共享对象；
- `ListAttachments` 支持 `session_id` / `task_id` / `kind` / `upload_status` 过滤与 `(created_at DESC, id DESC)` 复合游标分页（`page_size` 默认 50、上限 200），并发插入不会造成翻页重复或跳过；`total_count` 为过滤后的存活附件总数；
- `DeleteAttachment` 采用墓碑（`attachments.deleted_at`）而非物理删除：可重复调用且 `idempotency_key` 命中时原样回放；仍被存活 `message_blocks` 引用时返回 `FailedPrecondition`；提交事务后再按 `ref_count = 0` 删除物理对象（失败则留给 GC），避免对象存储 I/O 占用行锁；
- 附件配额按工作空间统计 `deleted_at IS NULL` 且 `upload_status IN ('pending','uploaded','verified')` 的 `size_bytes`（pending 与 verified 都预占额度）。默认额度由 `AGENT_MESH_ATTACHMENT_WORKSPACE_QUOTA_BYTES` 指定（空或 `0` 为不限额），可在 `workspaces.settings` 中用 `attachment_quota_bytes`（整数或数字字符串）按空间覆盖；`CreateUploadURL` / `ConfirmUpload` 以 `pg_advisory_xact_lock` 串行化同空间配额检查，超限返回 `ResourceExhausted`。`GetStorageUsage` 返回总字节、verified/pending 计数、有效额度与 `over_quota`。幂等重放先命中缓存再检查配额，不会重复计费；
- `storage.NewAttachmentLoader` 为 `llmgw` 提供只读字节加载：按 `(workspace_id, attachment_id)` 查询，拒绝墓碑、未 `verified`、后端不匹配与超大对象；通过 `PresignGet` 取回后校验实际长度与 SHA-256。跨工作空间 ID 与不存在的附件等价，避免泄露存在性；加载过程不改写 #97 的附件生命周期/引用计数状态。

### 3.7 `memory` — 持久化记忆提炼队列与混合检索

- 会话完成/空闲时写入 **`memory_extraction_runs`** 持久化队列（`claim_token` + 租约 + `dead_letter` 死信队列）；提炼前脱敏并标注 `trust_level`（防 Memory Poisoning，即恶意内容被当成长期记忆写回）；
- 提取器可配置：`AGENT_MESH_MEMORY_EXTRACTOR=deterministic|llm`（默认 `deterministic`）。`llm` 通过 `AGENT_MESH_MEMORY_MODEL_ID` / `AGENT_MESH_MEMORY_MODEL_CODE` + 可选 `AGENT_MESH_MEMORY_PROVIDER` 从 `models` / `model_providers` 解析模型，使用 `vault.Service.DecryptSecretSystem` 解密供应商密钥；供应商错误、超时、无效 JSON 或密钥缺失时回退到确定性提取并记录脱敏原因；
- 模型输出按 `memory_candidates.v1` JSON schema 校验，trust 强制 clamp 为 `agent_inferred`；token 用量、`model_id` 与 `cost_usd` 写入 `memory_extraction_runs`；
- 绑定 `embedding_model_id` / `embedding_model_code`；检索启用 `pgvector 0.8+` 的 `SET LOCAL hnsw.iterative_scan = relaxed_order` 防多空间过滤召回坍缩，融合 `pg_trgm`（按字符三元组做模糊匹配）并用 RRF（Reciprocal Rank Fusion，倒数排名融合）排序。HNSW 是一种近似最近邻向量索引，适合“意思相近”的语义检索。

配置、schema 与隐私边界见[长期记忆提炼](memory.md)。

### 3.8 `tagging` — 标签自动分类器

- 沿用 00007 永久 v1 逻辑键与短事务领取（`enqueue` / `claim` / `complete` / `fail`），00008 增补长批次心跳 `heartbeat_tag_classification_run`、持久化熔断（已从 `policy.hash` 剥离）与 `task_tag_dismissals` 人工拒绝过滤；
- `auto_apply` 默认 `false`；分类费用落 `tag_classification_runs.cost_usd`（`NUMERIC(18,6)`）。见[分类执行管线](tag-classification.md#5-执行管线)与[分类队列](../database/classification-queue.md)。

### 3.9 `builtin` — 内置工具目录与 Hub 执行器

- 启动时以 `builtin_key` 幂等 upsert 全局 `tools`；向模型下发 `node` 侧工具时与 `devices.supported_builtin_keys` 取交集防版本漂移；
- 强制校验 `idempotency_key`（幂等键，`hub_idempotency_keys`）、`fencing_token`（栅栏令牌）、`agent_tools` 授权与 RLS 作用域；
- `session_create` 纳入深度/防环/预算；`session_cancel` 仅限后代会话；`agent_create`/`agent_update` 禁止提权与修改全局 Agent；
- 当前目录共 21 个可执行 key，见[内置工具目录](builtin-tools.md#3-已实现工具目录21-个-builtin_key)。

另有支撑包：`modelcatalog`（模型供应商/模型目录 RPC 与计价解析）、`notification`（通知渠道与投递历史）、`connectx`（RPC 解析、哈希、分页与错误映射）与 `idempotency`（`hub_idempotency_keys` 幂等执行封装）；`wss` 承载 443/TCP WSS 降级隧道，`webui` 托管内嵌 Web/PWA 资源。`modelcatalog` 的 `ListModelProviders` / `ListModels` 支持 `page_size`（默认 50、上限 200）与 `page_token`，返回稳定的 `next_page_token`；新增 `DeleteModelProvider` / `DeleteModel` RPC，要求 `owner`/`admin` 系统角色，支持 `idempotency_key` 重放，删除供应商按外键级联其模型。

## 4. 状态与自愈

Hub 的所有状态都在 PostgreSQL 与对象存储中，进程本身无状态：

1. Hub 宕机重建：新机从**连续 WAL（Write-Ahead Log，数据库预写日志）归档（`pgBackRest` / `WAL-G`）**恢复数据库 + 离线保管的 Hub WireGuard 私钥与 Vault KEK；
2. 启动 `agent-hub`：`wgrelay` 重放全量 Peer 与 `table inet agent_mesh` 规则；`reaper` 调用 `hub_startup_reconcile(200, 30)` 对账；
3. 域名切换 A 记录指向新公网 IP（注意递归 DNS 缓存 TTL，可配备用 IP/DoH），节点 DNS 重解析器在 30 秒内重连；
4. 目标 RTO（Recovery Time Objective，恢复时间目标）< 5 分钟（不含运营商异常 DNS 缓存）。

## 5. 部署基线

| 项 | 基线 |
|---|---|
| 机器 | 单台 2C4G Linux VPS 可承载数十台个人/团队设备 |
| 内核参数 | `net.ipv4.ip_forward=1`；TCP BBR（Google 提出的拥塞控制算法）；`wg0` MTU（最大传输单元）固定 1280（防跨运营商分片丢包） |
| 权限 | 进程不以完整 root 常驻，systemd 仅授予 **`CAP_NET_ADMIN` + `CAP_NET_BIND_SERVICE`**（绑定 443/TCP 与 443/UDP） |
| 数据库 | PostgreSQL 16+（`NOBYPASSRLS` 应用角色 + `FORCE RLS`）+ pgvector 0.8+；连续 WAL 归档（`pgBackRest`/`WAL-G`） |
| 密钥 | Hub WireGuard 私钥 + Vault KEK 离线加密备份，与数据库备份分开保管 |
| 可观测 | `log/slog` + `internal/obs` 库与 OTel（OpenTelemetry，可观测性标准）Collector 配置。SDK/导出器已接线，`OTEL_EXPORTER_OTLP_ENDPOINT` 可启用；但端到端全链路 Trace 覆盖仍待补齐（[#48](https://github.com/devcxl/agent-mesh/issues/48)），当前不把它当作已交付能力 |
