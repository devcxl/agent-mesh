# 数据库设计（PostgreSQL 16+ / pgvector）

> **一句话总结**：这张“总地图”说明 Agent Mesh 把用户、设备、项目、任务、对话和记忆分别放进哪些表，以及这些表之间怎样互相约束。
>
> **读完你会知道**：
> 1. 45 张核心表分成哪十层，各层负责什么；
> 2. 工作空间、任务看板、会话、审批、记忆之间怎么连起来；
> 3. 哪些字段和索引是为了防串数据、防重复扣费、方便恢复而设计的。
>
> **适合谁**：第一次接手数据库的后端工程师、需要查表定位问题的运维、写迁移前想确认影响面的开发者。新手先读[核心概念](../guide/core-concepts.md)与[术语表](../guide/glossary.md)。

**生活类比**：把数据库想成一本 Excel 工作簿——每张表是一张工作表，一行是一条记录。`workspace_id` 像每行都写的“部门编号”；主键（primary key）是行的“身份证号”；外键（foreign key，FK）是“这个编号必须在另一张表里真实存在”。RLS（Row Level Security，行级安全）像给每个人只发自己抽屉的钥匙：大家连的是同一个库，但只能看到属于自己的行。迁移（migration）像游戏版本更新包，按编号一包包打上去；回滚（rollback）像读档，但正式环境更可靠的做法是回到完整备份，而不是倒着拆更新包。

> 唯一事实来源：[按版本顺序应用的 goose 迁移](../../sql/migrations/)（`00001`~`00027`，当前 schema **v27**；`00017` 为空号）。本文描述最新版本，不是逐条重放的建库脚本。带数据升级见[数据库升级说明](migrations.md)。

四个核心写入与隔离契约：[同域复合外键（00005）](scope-integrity.md)（复合外键 = 两列一起指向另一张表，保证两个编号属于同一个空间）、[执行生命周期与结算（00006）](execution-lifecycle.md)、[分类队列（00007）](classification-queue.md)、[身份 RBAC / RLS / 租约对账（00008 · ADR-0012~0015）](../adr/0014-composite-fk-and-rls-isolation.md)。

## 1. 总览

共 **45 张核心表**（含 `00013` 新增 2 张 Passkey 表、`00018`~`00020` 历史与观测表、`00022`/`00023` 审批 waiter/执行声明表、`00025` 全局幂等表；**41 张表**启用 `ENABLE + FORCE ROW LEVEL SECURITY`，即 RLS：数据库按当前用户/空间自动过滤行，应用忘了写 `WHERE` 也不会串数据），按职责划分为十层，实施分期见 [roadmap.md](../architecture/roadmap.md)：

| 层 | 表 | 阶段 | 作用 |
|---|---|---|---|
| 身份与权限 | `users`、`workspace_members`、`auth_refresh_tokens`、`device_workspaces`、`passkey_credentials`、`passkey_challenges` | P1 | 个人/小团队统一账号、工作空间 RBAC、JWT Refresh 轮换吊销、设备-空间授权、Passkey/WebAuthn 凭据与挑战（`00013`） |
| 网络与安全 | `secrets`、`devices`、`enrollment_tokens`、`device_endpoints`、`notification_channels` | P1 | 凭证加密（AES-256-GCM + AAD）、星型 WireGuard 节点、一次性入网、内网服务注册、自托管通知通道 |
| 模型目录 | `model_providers`、`models` | P1 | 云端/本地推理供应商（含 TypeSafe/OpenCode）与模型能力、计价 |
| 项目与能力 | `workspaces`、`worktrees`、`tools`、`agents`、`agent_tools`、`hub_idempotency_keys` | P1 | 项目边界与预算、Git 工作树（租约锁）、工具注册、智能体角色授权、控制面幂等键（同一个请求重复提交也只生效一次） |
| 任务看板 | `task_boards`、`task_columns`、`tasks`、`task_events`、`task_dependencies` | P1（依赖 P2） | 每空间一看板、列与 WIP、任务卡片、活动审计、任务依赖 DAG |
| 标签与分类 | `task_tags`、`task_tag_links`、`task_tag_dismissals`、`tag_classification_policies`、`tag_classification_runs` | P2 | 标签词表、多标签关联、人工拒绝反馈、自动分类策略与 v1 幂等执行队列 |
| 对话与产物 | `sessions`、`messages`、`message_blocks`、`storage_objects`、`attachments`、`tool_approvals`、`approval_waiters`、`approval_execution_claims` | P1 | 会话树（租约+分支头）、消息分支、原子块、按空间去重对象引用计数、附件上传状态机、人工审批、审批等待者租约与 Hub 权威执行声明（`00022`/`00023`） |
| 时光机与协作 | `checkpoints`、`agent_delegations` | P1 / P2 | 对话-代码联合快照（安全/`summary` 快照）、跨设备双向 Git 委派（Ticket + 租约） |
| 长期记忆 | `memories`、`memory_extraction_runs` | P3 | 语义向量 + 全文混合检索、模型版本绑定、带租约持久化提炼队列 |
| 历史与观测 | `notification_deliveries`、`audit_events`、`usage_period_snapshots` | P2/P3 | 脱敏通知投递尝试、持久审计事件/回填、已关闭预算周期的只追加快照（`00018`~`00020`） |

## 2. 核心实体关系

```mermaid
erDiagram
    workspaces ||--|| task_boards : "默认看板"
    workspaces ||--o{ task_tags : "标签词表"
    workspaces ||--|| tag_classification_policies : "分类策略"
    task_boards ||--o{ task_columns : "列配置"
    task_columns ||--o{ tasks : "卡片"
    tasks ||--o{ task_events : "活动日志"
    tasks ||--o{ task_tag_links : "打标"
    task_tags ||--o{ task_tag_links : "被引用"
    tag_classification_policies ||--o{ tag_classification_runs : "执行记录"
    tasks ||--o{ tag_classification_runs : "被分类"
    tag_classification_runs ||--o{ task_tag_links : "产出"
    tasks ||--o{ sessions : "执行会话"
    workspaces ||--o{ worktrees : "拥有"
    workspaces ||--o{ tools : "注册"
    workspaces ||--o{ agents : "配置"
    workspaces ||--o{ memories : "沉淀"
    devices ||--o{ worktrees : "承载"
    devices ||--o{ device_endpoints : "暴露"
    devices ||--o{ enrollment_tokens : "签发/使用"
    model_providers ||--o{ models : "提供"
    agents }o--|| models : "默认模型"
    agents ||--o{ agent_tools : "授权"
    tools ||--o{ agent_tools : "被授权"
    sessions }o--|| workspaces : "归属"
    sessions }o--o| worktrees : "绑定"
    sessions ||--o{ messages : "消息流"
    messages ||--o{ message_blocks : "原子块"
    message_blocks ||--o| tool_approvals : "待审批"
    sessions ||--o{ checkpoints : "时光机"
    sessions ||--o{ agent_delegations : "发起委派"
    agent_delegations }o--o| sessions : "子会话"
    memories }o--o| messages : "溯源"
```

核心链路：

- 工作空间是数据隔离边界，拥有唯一任务看板、标签词表、分类策略、会话、记忆与工具；
- 看板列可配置并支持拖拽排序（`position`）与 WIP 上限；卡片可指定执行 Agent 与 Worktree；
- 任务支持**多标签**：标签定义在 `task_tags`，关联在 `task_tag_links`；
- 自动分类由 `tag_classification_policies` 配置，执行记录写入 `tag_classification_runs`，结果按阈值落为 `task_tag_links(source='classifier')`；
- 任务执行经 `sessions.task_id` 关联（保留历史），`tasks.active_session_id` 指向当前执行会话，流转写入 `task_events`；
- 内置工具在 `tools` 注册（`execution_target` 区分 Hub / Node / Endpoint），经 `agent_tools` 授权给 Agent；
- 设备既可作为会话发起端，也可作为 Worktree / 工具 / 内网端点的宿主；
- 记忆可溯源到具体消息，支持被新记忆 `superseded_by_id` 覆盖。

## 3. 关键设计决策（表级）

| 决策 | 落点 |
|---|---|
| 星型 WireGuard 字段合并进 `devices`，不再单独建 `wg_networks` / `wg_peers` | `devices.wg_ip` / `wg_public_key` / `acl_role` / `wg_last_handshake_at` |
| 租约锁替代静态互斥索引，防节点崩溃死锁 | `worktrees.lease_session_id` / `lease_expires_at` / `fencing_token` |
| 对话-代码联合快照，树对象用自定义 ref 锚定 | `checkpoints.git_ref_name` |
| 审批独立状态机，脱离消息 JSONB（JSONB = PostgreSQL 的二进制 JSON 字段，适合存结构不固定的数据） | `tool_approvals`（`message_block_id` 唯一） |
| 上下文压缩精确水位线 | `sessions.compacted_up_to_message_id` |
| 费用熔断双字段 | `sessions.max_budget_usd` / `spent_usd`；`agent_delegations.budget_limit_usd` |
| 委派防死循环 | `agent_delegations.delegation_depth` / `call_chain`（UUID[]） |
| 跨机脏代码同步原语 | `agent_delegations.git_sync_ref` / `git_patch_attachment_id` |
| 记忆迭代覆盖 | `memories.superseded_by_id` / `confidence` |
| 流式计费不扫 JSONB | `messages.cost_usd` 独立列 + 局部索引 |
| 每工作空间 1:1 任务看板 | `task_boards.workspace_id UNIQUE` |
| 任务-会话联动与历史审计 | `sessions.task_id`（历史）+ `tasks.active_session_id`（当前）+ `task_events` |
| 工作空间标签词表 + 任务多标签 | `task_tags (workspace_id, name)` + `task_tag_links (task_id, tag_id)` |
| 标签自动分类可插拔且可审计 | `task_tags.description` 作为 criteria；`tag_classification_policies` + `tag_classification_runs` |
| 内置控制面工具与执行目标 | `tools.execution_target` / `tools.builtin_key` |

## 4. 各表要点

### 4.1 网络与安全层

**`secrets`** — 加密凭证库（AES-256-GCM）

- `encrypted_value BYTEA` + `iv_nonce BYTEA` + `key_version` 支持主密钥轮换；
- `secret_type` 覆盖 `api_key`、`oauth_token`、`git_token`、`ssh_key`、`wg_preshared_key`、`endpoint_token`、`env_var`；
- `UNIQUE NULLS NOT DISTINCT (workspace_id, name)`：全局凭证与工作空间凭证互不冲突；
- 对 `workspaces` 的外键在建表后补齐（避免循环依赖）。

**`devices`** — 设备 + WireGuard 节点（合并原 `devices` 与 `wg_peers`）

- `CHECK` 约束保证 `wg_ip` 与 `wg_public_key` 同时为空或同时存在；入网节点必须为 `/32`、落在 `10.66.0.0/16`、且不能占用 Hub 的 `10.66.0.1`；
- `acl_role`：`owner_device` / `worker_node` / `mobile_client` / `readonly_client`，驱动 nftables 互通策略；
- Web/手机端可以不进内网：`wg_ip` 与 `wg_public_key` 同时为 NULL；
- `wg_last_handshake_at` 由 Hub 每 30 秒批量刷新。

**`enrollment_tokens`** — 一次性入网令牌

- 只存 `token_hash`（SHA-256），不存明文；默认 10 分钟过期、单次使用；
- 解决「新设备尚未入网时如何安全注册公钥」的鸡生蛋问题。

**`device_endpoints`** — 内网服务注册表

- `service_type`：`agent_runtime`（A2A）、`mcp_server`、`local_llm`、`shell_daemon`；
- `UNIQUE (device_id, port, base_path)`；`health_status` 支持服务发现时过滤不可达节点；
- `auth_secret_id` 提供二次鉴权，防内网横向越权。

### 4.2 模型目录层

**`model_providers`**

- `provider_type` 覆盖 `anthropic` / `openai_compatible` / `google` / `ollama` / `bedrock` / `typesafe` / `opencode`；
- `CHECK`：`base_url` 与 `device_endpoint_id` 至少填一个——本地 Ollama/vLLM 通过内网端点接入时无需硬编码 IP；
- `secret_id` 可为 NULL（本地无鉴权推理）；TypeSafe / Gemini / OpenCode 的 API Key 统一存 `secrets`；
- OpenCode Console 的 System One 端点 `https://opencode.ai/inference/systemone/v1/systemone` 与 TypeSafe 协议一致，`provider_type='opencode'`；默认开发模型 `jev-1.13-free`（限时免费），付费备选 `jev-1.13` / `jev-1.14` / `gemini-decision-1`；System One 提供方的 `base_url` 保存完整端点，适配器不再拼接路径。

**`models`**

- `UNIQUE (provider_id, model_code)`；
- `context_window` / `max_output_tokens` 驱动压缩阈值；`capabilities` 标注 vision/tools/reasoning/prompt_cache 与分类能力；`pricing_per_1m` 用于费用熔断。

### 4.3 项目与能力层

**`workspaces`** — 项目隔离边界

- `repo_url` / `default_branch` / `git_secret_id` 作为 Worktree 创建的默认配置源；
- `system_prompt` 等价于项目级 CLAUDE.md / AGENTS.md；
- `status` 软删除（`active` / `archived` / `deleted`）；
- 创建工作空间时由应用层在同一事务内初始化默认看板、列模板、标签词表与分类策略。

**`worktrees`** — Git 工作树

- `UNIQUE (device_id, local_path)`：同一路径只能属于一台设备，多设备克隆互不冲突；
- `is_main` 标记仓库主目录，禁止随会话自动清理；
- 租约字段：`lease_session_id` + `lease_device_id` + `lease_expires_at` + `fencing_token`；
- `status`：`creating` / `active` / `merged` / `pruned` / `deleted`，`pruned` 保留历史审计。

**`tools`** — 工具注册表（内置 / MCP / HTTP / 本地 CLI）

- 全局（`workspace_id IS NULL`）与工作空间级并存，`UNIQUE NULLS NOT DISTINCT (workspace_id, name)`；
- `tool_type`：`builtin` / `mcp` / `http_api` / `local_cli`；
- `execution_target`：`hub`（控制面域服务）/ `node`（本地执行）/ `endpoint`（MCP/HTTP 端点）；
- `builtin_key` 唯一（部分索引），代码注册表据此幂等 upsert 与默认授权；
- `risk_level`（`safe` / `moderate` / `high`）决定默认审批路径；
- `device_endpoint_id`：远端 MCP / local_cli 通过内网端点调用；`secret_id` 统一引用凭证。

**`agents`** — 智能体角色

- `model_id` 用 `ON DELETE RESTRICT`，防止删除模型时静默破坏角色；
- `max_steps`（1~200）防工具循环死锁；`default_budget_usd` 作为会话默认预算；
- `memory_policy` 控制记忆读写作用域。

**`agent_tools`** — 角色-工具授权（多对多）

- 复合主键 `(agent_id, tool_id)`；
- `approval_policy`：`auto` / `rule_based` / `require_approval` / `deny`；
- `policy_rules` 示例：`{"allow_cmd_prefixes":["git status","go test"],"deny_patterns":["rm -rf","--force"],"allowed_paths":["."]}`。

### 4.4 任务看板层

**`task_boards`** — 任务看板

- `workspace_id UNIQUE`：V1 每个工作空间恰好一个看板（后续放宽需迁移）；
- `automation JSONB` 保存自动流转策略，例如：
  `{"auto_start_on_ready":false,"auto_move_on_session_start":true,"auto_move_on_session_complete":true,"completion_column":"review","failure_column":"ready"}`；
- 默认列模板（Backlog / Ready / In Progress / Review / Done）由应用层在创建工作空间时事务初始化。

**`task_columns`** — 看板列

- `category`：`backlog` / `ready` / `active` / `review` / `done`；
- `position NUMERIC(20,10)`（定点小数：总共 20 位、小数点后 10 位）支持拖拽中点插入；`wip_limit` 为空表示不限；
- `is_default` 由部分唯一索引保证每板仅一个默认列。

**`tasks`** — 任务卡片

- `priority`：`P0`~`P3`；`position` 决定列内排序；
- 标签通过 `task_tag_links` 关联（不再使用 `tasks.labels`）；
- `assignee_agent_id` / `worktree_id` 指定执行角色与目录；
- `active_session_id` 指向当前执行会话；`sessions.task_id` 保留历史（一个任务可多次执行）；
- `archived_at` 软归档；`created_by_device_id` 记录来源设备；`metadata` 存扩展字段。

**`task_events`** — 活动时间线（Append-only）

- `event_type` 覆盖创建、更新、移动、指派、会话开始 / 等待审批 / 完成 / 失败、归档，以及 `tag_added` / `tag_removed` / `classification_applied`；
- `from_column_id` / `to_column_id` 记录流转；`payload` 存补充信息；
- 用于桌面端时间线回放与审计，不参与业务状态判定。

### 4.5 标签与分类层

**`task_tags`** — 工作空间标签词表

- `UNIQUE (workspace_id, name)`；`description` 直接作为分类器的判定标准（必须可区分）；
- `color` 为 `#RRGGBB`（CHECK 约束）；`parent_tag_id` 支持分组；
- `is_archived` 归档而不物理删除，避免历史 `task_tag_links` 断裂。

**`task_tag_links`** — 任务多标签关联

- 复合主键 `(task_id, tag_id)`；`source`：`user` / `agent` / `classifier`；
- `confidence`（0~1，人工与 Agent 可为 NULL）；`classifier_run_id` 溯源到分类执行；`reason` 保存判定理由；
- 同一任务可有多个标签；数据库拒绝跨工作空间的任务—标签关联。Hub 仍需验证调用者是否有权读写该工作空间；外键不是授权。

**`tag_classification_policies`** — 分类策略（V1 每工作空间一条）

- `classifier_kind`：`typesafe_systemone` / `llm_structured`；
- `strategy`：`per_tag_noul`（每个标签一个 noul 问题，多标签）、`single_choice`（选一个主标签）、`json_multi_label`（LLM 结构化输出多标签）；
- `model_id` 复用 `models`（TypeSafe Jev 或 Gemini/OpenCode 模型）；
- `prompt_template` / `output_schema` / `trigger_events`；
- `min_confidence` / `max_tags` / `auto_apply` / `allow_new_tag_suggestions`。

**`tag_classification_runs`** — 分类执行记录（队列 + 审计）

- 状态：`queued` / `running` / `succeeded` / `failed` / `skipped`；
- `input_hash` 标识实际分类输入（含看板列、策略和词表内容或版本），与任务和策略共同标识一次逻辑请求；`suggestions JSONB` 保存结构化建议；
- `applied_tag_ids UUID[]` 记录最终落库的标签；
- `model_id` / `token_usage` / `latency_ms` / `error` 用于可观测与成本核算。

### 4.6 对话与产物层

**`sessions`** — 会话（含子会话树）

- `worktree_id` 可空：纯聊天会话为 NULL，编码会话指向具体 Worktree；
- `task_id` 可空：由看板任务拉起的会话填写，保留执行历史；
- `parent_session_id` 支持 Sub-Agent 子会话溯源；
- `status` 含 `waiting_approval`，配合审批状态机挂起；
- `summary` + `compacted_up_to_message_id` 实现精确的上下文压缩水位线；
- `max_budget_usd` / `spent_usd` 实现会话级费用熔断。

**`messages`** — 消息

- `parent_id` 自引用支持对话分支（重新生成、编辑重发）；
- `token_usage JSONB` 记录 input/output/cache_read；`cost_usd` 独立列用于账单聚合；
- `model_id` 记录实际生成模型快照。

**`attachments`** — 附件与产物

- `kind`：`user_upload`、`agent_artifact`、`tool_output`、`checkpoint_diff`、`git_patch`；
- `sha256` 建索引，支持内容寻址去重与多端校验；
- `storage_backend`：`local` / `s3` / `r2` / `minio`；`expires_at` 到期回收。

**`message_blocks`** — 消息原子块

- `UNIQUE (message_id, seq_index)` 保证顺序唯一；
- `block_type`：`text`、`thinking`、`tool_use`、`tool_result`、`attachment`；
- `tool_call_id` 用于配对调用与结果；大输出通过 `attachment_id` 外置。

**`tool_approvals`** — 人工审批状态机

- `message_block_id UNIQUE`：一个工具块最多一条审批，天然幂等；
- 状态：`pending` / `approved` / `modified_approved` / `rejected` / `expired` / `cancelled`；
- `arguments_snapshot` 冻结审批时的参数；`modified_arguments` 保存「修改后批准」的最终入参；
- 决策 SQL 以 `status = 'pending' AND expires_at > now()` 为条件，返回空行即表示已被其他端处理。

**`approval_waiters`**（`00022`）— 审批等待者短 TTL 租约

- 主键 `session_id`，记录 `workspace_id`、`device_id`、`approval_batch_id`、`expires_at`、`updated_at`；
- 节点阻塞在 `ApprovalService.Wait` 时每 5s 通过 `SessionHeartbeat(approval_batch_id=...)` upsert（TTL 15s）；Hub 校验调用者是会话的已分配执行设备且批次存在绑定当前分支 head 的 pending 审批；
- `WaitForWork` 仅把匹配当前设备与当前审批批次的未过期行视为 live waiter；过期行由独立维护事务以 `FOR UPDATE SKIP LOCKED` 有界清理，节点崩溃后 TTL 到期即可恢复为 `APPROVAL_RESUME`；
- ENABLE + FORCE RLS（4 条工作空间策略），迁移时若 `agent_mesh_app` 已存在则条件授予 DML。

**`approval_execution_claims`**（`00023`、`00024`）— Hub 权威审批执行声明

- 主键 `approval_id`（FK `tool_approvals`），绑定 `workspace_id`、`session_id`、`device_id`、`message_block_id`、`tool_call_id`、`tool_name` 与 `arguments_fingerprint`（SHA-256 canonical redacted 参数）；
- 状态 `authorized` / `claimed` / `completed`：v1 claim-protocol 节点在 `CreateApprovalBatch` 时原子写入 `authorized`；执行前 `ClaimApprovalExecution` 需校验当前 assistant head、已分配设备、活且未过期匹配的 worktree lease/epoch 等转为 `claimed`；`CompleteApprovalExecution` 持久化有界/脱敏结果与 `completed_at`；`chk_approval_execution_claim_completion` 保证 `authorized`/`claimed` 无 result/completed_at，`completed` 两者非空；
- `00024` 添加 4 条同域复合外键（session/workspace、approval/session、approval/block、block/session）与 `tool_approvals` 唯一目标、`(session_id, status)` 索引；Down 在存在任何 `authorized` 行时拒绝（见 §13）；
- ENABLE + FORCE RLS（4 条工作空间策略）；legacy/pre-cutover 批次没有行且永不回填，fail closed。

### 4.7 时光机与协作层

**`checkpoints`** — 对话-代码联合快照

- `git_head_sha` 记录 HEAD；`git_tree_sha` 为 `git write-tree` 生成的树对象（含未提交变更）；
- `git_ref_name`（如 `refs/agent-checkpoints/<id>`）锚定树对象，避免 `git gc` 回收；
- `agent_state` 保存可恢复的 Agent 内部状态（计划、待办、环境变量快照）。

**`agent_delegations`** — 跨设备多 AI 委派

- `delegation_depth` 1~5；`call_chain UUID[]` 祖先会话链，防 A → B → A；
- `budget_limit_usd` / `spent_usd` 子任务预算；
- `git_sync_ref` / `git_patch_attachment_id` 解决跨机脏代码同步；
- `status`：`pending` / `dispatched` / `running` / `waiting_approval` / `completed` / `failed` / `timed_out` / `cancelled`。

### 4.8 长期记忆层

**`memories`**

- `embedding VECTOR(1536)`（维度随 Embedding 模型调整）；
- `memory_type`：`fact` / `preference` / `episodic` / `procedural`；
- `importance`（1~10）+ `confidence`（0~1）+ `last_accessed_at` 支撑检索加权与衰减；
- `superseded_by_id` 指向取代它的新记忆；查询必须过滤 `superseded_by_id IS NULL`；
- 溯源：`source_session_id` / `source_message_id` 均为 `ON DELETE SET NULL`，避免删会话破坏审计；`00021` 新增 `embedding_status`（`pending`/`ready`/`failed`/`skipped`/`stale`）、脱敏 `embedding_error`、`embedding_attempted_at` 与活动行回填/模型索引。

### 4.9 历史与观测层

**`notification_deliveries`**（`00018`）— 脱敏通知投递尝试（pending→sending→delivered/failed/dead_letter、attempt/duration/HTTP/error 分类、掩码 recipient hint、next_retry_at）；只追加，无重试 worker（[#155](https://github.com/devcxl/agent-mesh/issues/155)）。

**`audit_events`**（`00019`）— 只追加审计事件（workspace/global 行、`(source, source_id, event_type)` 去重、RLS、从 `task_events` + `tool_approvals` 回填），记录工作空间/成员/设备/密钥/目录/记忆/通知渠道变更钩子，内容经统一脱敏与截断。

**`usage_period_snapshots`**（`00020`）— 只追加的已关闭预算周期快照（唯一 `(workspace_id, period_kind, period_start, period_end)`、成员可读 RLS、`(workspace_id, period_start DESC)` 索引），结算/预检在重置 `budget_period_spent_usd` 前同事务写入。

## 5. 索引策略

| 索引 | 目的 |
|---|---|
| `idx_devices_active_wg (wg_ip) WHERE ...` | Hub 启动恢复/健康巡检 |
| `idx_device_endpoints_discovery (service_type, health_status)` | 委派选址 |
| `idx_worktrees_workspace_device` | 项目内工作树列表 |
| `idx_worktrees_lease_expiry (lease_expires_at) WHERE lease_session_id IS NOT NULL` | 过期租约扫描 |
| `idx_task_columns_board_position` | 看板列排序 |
| `idx_task_columns_default`（部分唯一） | 每板仅一个默认列 |
| `idx_tasks_column_position (column_id, position) WHERE archived_at IS NULL` | 列内卡片排序（拖拽） |
| `idx_tasks_board_updated` | 看板卡片增量刷新 |
| `idx_tasks_active_session` | 运行中任务查询 |
| `idx_task_tags_workspace (workspace_id, name) WHERE is_archived = false` | 标签词表查询/筛选 |
| `idx_task_tag_links_tag (tag_id)` | 按标签筛选任务 |
| `idx_tag_classification_runs_queue (created_at) WHERE status = 'queued'` | 分类队列领取 |
| `idx_tag_classification_runs_task` / `_policy` | 任务/策略的执行历史 |
| `idx_tools_builtin_key`（部分唯一） | 内置工具幂等 upsert |
| `idx_tools_execution_target` | 工具按执行目标过滤 |
| `idx_sessions_task` | 任务执行历史 |
| `idx_task_events_task_created` | 卡片活动时间线 |
| `idx_sessions_workspace_updated (workspace_id, updated_at DESC)` | 工作空间会话列表 |
| `idx_messages_session_created (session_id, created_at ASC)` | 消息回放 |
| `idx_messages_created_cost (created_at DESC) WHERE cost_usd > 0` | 账单聚合 |
| `idx_message_blocks_tool_call (tool_call_id) WHERE ...` | 工具调用配对 |
| `idx_attachments_sha256` | 内容去重 |
| `idx_tool_approvals_pending (created_at DESC) WHERE status='pending'` | 手机/桌面端待审批聚合 |
| `idx_checkpoints_session_created` | 时光机列表 |
| `idx_delegations_target_active` | 目标设备活跃委派 |
| `idx_memories_active_scope (workspace_id, memory_type) WHERE superseded_by_id IS NULL` | 有效记忆过滤 |
| `idx_memories_embedding_hnsw`（HNSW，一种近似最近邻向量索引；`vector_cosine_ops`，部分索引） | 语义检索 |
| `idx_memories_content_trgm`（GIN `gin_trgm_ops`，即 `pg_trgm` 三元组模糊匹配索引，部分索引） | 关键词/模糊检索 |

### 5.1 常见错误

- 把外键当授权：外键只保证“两个 ID 都存在且同域”，不保证“调用者有权访问”。Hub 仍要校验工作空间成员与设备 scope。
- 绕过契约直接改字段：手写 `UPDATE tasks.active_session_id`、`UPDATE sessions.spent_usd` 或直接删租约字段，会跳过 CAS、幂等结算和事件审计。
- 用业务角色跑迁移：迁移需要建扩展、改 Schema；业务连接池应使用 `NOBYPASSRLS` 的 `agent_mesh_app`，两者不要混用。

### 5.2 怎么确认成功

```sql
-- 迁移到最新版本后：业务表数量应为 45（排除 goose 自己的版本表），41 张 FORCE RLS
SELECT count(*) FROM information_schema.tables
WHERE table_schema = 'public' AND table_type = 'BASE TABLE'
  AND table_name <> 'goose_db_version';

-- 抽查核心契约表是否存在
SELECT to_regclass('public.tag_classification_runs'),
       to_regclass('public.tool_approvals'),
       to_regclass('public.agent_delegations'),
       to_regclass('public.approval_waiters'),
       to_regclass('public.approval_execution_claims');

SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = 'public' AND c.relkind = 'r'
  AND c.relrowsecurity AND c.relforcerowsecurity;  -- 期望 38
```

`goose status` 应显示版本 24；`tests/db/check_*.sql`（含 `check_auth_rls.sql` 的 44/38 与授权断言）全部通过即表示约束、触发器与函数按本文生效。

## 6. 关键运行时 SQL

### 6.1 Worktree 租约

获取和续期是不同操作。过期后即使原会话重新获取，也必须产生新 token；续期必须提交当前 token，不能只凭会话 ID 续期。权威 SQL 见 [00006](../../sql/migrations/00006_execution_lifecycle.sql)，调用约束见[执行生命周期](execution-lifecycle.md)。

### 6.2 审批决策幂等更新

```sql
-- name: ResolveToolApproval :one
UPDATE tool_approvals
SET status               = sqlc.arg(status),
    modified_arguments   = sqlc.narg(modified_arguments),
    decision_note        = sqlc.narg(decision_note),
    decided_by_device_id = sqlc.arg(decided_by_device_id),
    decided_at           = now()
WHERE id = sqlc.arg(id)
  AND status = 'pending'
  AND expires_at > now()
RETURNING *;
```

### 6.3 Hub 启动恢复 WireGuard Peer 列表

```sql
-- name: ListActiveWireGuardPeers :many
SELECT d.id, d.name, d.acl_role, d.wg_ip, d.wg_public_key,
       s.encrypted_value AS psk_ciphertext, s.iv_nonce AS psk_nonce, s.key_version
FROM devices d
LEFT JOIN secrets s ON s.id = d.wg_psk_secret_id
WHERE d.wg_ip IS NOT NULL
  AND d.wg_public_key IS NOT NULL
  AND d.status <> 'revoked';
```

### 6.4 任务执行与消息结算

不要独立更新 `active_session_id` 或直接累加 `spent_usd`。任务的认领、心跳、终态与超时回收，以及一条消息的一次性结算，都走[执行生命周期](execution-lifecycle.md)所列事务契约；不可把外部 RPC 放在持锁事务内。

### 6.5 分类队列

`SKIP LOCKED`（多 worker 抢队列时，跳过已被别人锁住的行，避免排队等待）只避免两个 worker 同时抢一行，不能代替入队幂等、超时回收和完成时的领取校验。当前契约见 [00007](../../sql/migrations/00007_classification_queue.sql) 和[执行管线](../architecture/tag-classification.md#5-执行管线)。

## 7. 删除与归档语义

| 关系 | 策略 |
|---|---|
| `messages → message_blocks` | `ON DELETE CASCADE`（块随消息原子删除） |
| `message_blocks → tool_approvals` | `ON DELETE CASCADE`（审批依附于块） |
| `model_providers → models` | `ON DELETE CASCADE`（供应商删除即失效目录） |
| `device_endpoints → model_providers` | `ON DELETE RESTRICT`：先将使用该端点的供应商改绑；有备用 `base_url` 时可先显式解除端点绑定。停用供应商并不会解除外键。 |
| `agents → agent_tools`、`tools → agent_tools` | `ON DELETE CASCADE`（授权随之失效） |
| `workspaces → worktrees / sessions / tools / agents / memories / attachments` | `ON DELETE CASCADE`（项目物理删除时整域清理） |
| `workspaces → task_boards → task_columns → tasks → task_events` | `ON DELETE CASCADE`（看板随项目删除） |
| `task_columns → tasks.column_id` | `ON DELETE RESTRICT`（删列前必须先迁移卡片） |
| `workspaces → task_tags → task_tag_links` | `ON DELETE CASCADE`（标签随项目删除，关联随之清理） |
| `workspaces → tag_classification_policies → tag_classification_runs` | `ON DELETE CASCADE`（策略删除清空执行记录） |
| `tag_classification_runs → task_tag_links.classifier_run_id` | `ON DELETE SET NULL`（保留人工/Agent 标签，弱化溯源） |
| `sessions.task_id`、`tasks.active_session_id` | `ON DELETE SET NULL`（不破坏另一侧历史） |
| `sessions → checkpoints / agent_delegations` | `ON DELETE CASCADE`（会话删除则快照与委派不可用） |
| `memories.source_session_id / source_message_id` | `ON DELETE SET NULL`（保留记忆，弱化溯源） |
| `sessions.worktree_id`、`checkpoints.worktree_id` | `ON DELETE SET NULL`（Worktree 清理不破坏历史） |
| `workspaces / sessions / worktrees` | 业务上用 `status` 软删除，避免误删破坏审计；物理 DELETE 需显式运维操作 |

## 8. Schema 演进记录（22 表 → 19 表 → 23 表 → 27 表）

| 变更 | 原因 |
|---|---|
| 删除 `wg_networks`、`wg_peers`，字段合并进 `devices` | 星型中继只需要单 Peer + Hub 分发，无需网段拓扑广播 |
| 删除 `mesh_messages` | V1 不做离线信箱；内网直连 + 系统推送已覆盖 |
| 删除 `scheduled_jobs`、`job_runs` | 定时调度延后到 V2，避免首版范围失控 |
| 新增 `enrollment_tokens` | 解决未入网设备的安全注册问题 |
| 新增 `tool_approvals` | 审批从 JSONB 中独立为可查询状态机 |
| `worktrees` 新增 Lease / Fencing 字段 | 进程崩溃不再永久死锁目录 |
| `sessions` 新增 `parent_session_id`、预算字段、压缩水位线 | Sub-Agent、费用熔断、精确上下文压缩 |
| `agent_delegations` 新增深度、`call_chain`、预算、Git 同步字段 | 防环、防烧钱、跨机代码一致性 |
| `checkpoints` 新增 `git_ref_name` | 树对象免疫 `git gc` |
| `memories` 新增 `superseded_by_id`、`confidence`、`last_accessed_at` | 记忆迭代与检索加权 |
| `messages` 新增 `cost_usd` | 账单聚合不再扫 JSONB |
| 新增 `task_boards` / `task_columns` / `tasks` / `task_events`（00002），`sessions` 新增 `task_id` | 每工作空间看板与任务-会话联动 |
| 新增 `task_tags` / `task_tag_links`，删除 `tasks.labels`（00003） | 工作空间标签词表与多标签关联 |
| 新增 `tag_classification_policies` / `tag_classification_runs`（00003） | 可插拔自动分类与执行审计 |
| `tools` 新增 `execution_target` / `builtin_key`，`model_providers` 扩展 `typesafe` / `opencode`（00003） | 内置控制面工具与分类后端 |
| [00004](../../sql/migrations/00004_provider_endpoint.sql) 明确端点删除为 `RESTRICT` | 不让设备退役隐式改变模型供应商的调用目标 |
| [00005](../../sql/migrations/00005_scope_integrity.sql) 校验关联归属 | 引用的实体必须同时符合看板、工作空间或会话边界，而不只是两个 ID 各自存在 |
| [00006](../../sql/migrations/00006_execution_lifecycle.sql) 修订租约、任务终态、执行期限与结算 | 同一会话过期重获时拒绝旧 token，任务可对账释放，小额回报不逐次舍入 |
| [00007](../../sql/migrations/00007_classification_queue.sql) 增加分类幂等键和领取期限 | 重复事件不重复入队，worker 崩溃可恢复，迟到的完成回报不能二次写入 |

## 9. 待定事项

- **Embedding 维度**：`VECTOR(1536)` 需与实际模型绑定；更换维度时建议新增列或独立表并双写过渡。
- **中文全文检索**：`pg_trgm` 对中文按三字组切分效果一般，可按需评估 `zhparser` 或 `pg_bigm`；向量检索仍为主路径。
- **UUID 生成位置**：应用层 `google/uuid`（UUIDv7）生成，数据库 `gen_random_uuid()` 仅兜底。
- **软删除策略**：当前物理删除为运维级操作；若后续启用 `workspaces` 软删除，需审查 `ON DELETE CASCADE` 的误删风险。
- **默认列模板**：Backlog / Ready / In Progress / Review / Done 由应用层在创建 workspace 时事务初始化，DDL 不内置种子数据。
- **WIP 校验位置**：Hub 端硬校验（已采纳），桌面端做即时提示；如需临时超限必须在 UI 二次确认并记录 `task_events`。
- **标签词表治理**：`task_tags.description` 是分类质量的关键；建议提供词表健康检查（重名语义、描述过短、长期未使用）。
- **分类评测**：以人工标注样本定期评估 TypeSafe / Gemini / OpenCode 的一致率与置信度校准，阈值按业务调优。
- **标签数量上限**：TypeSafe `per_tag_noul` 受单请求问题数限制，标签较多时需分批请求或切换 `single_choice`。
- **内置工具默认矩阵**：随产品迭代维护；新增高危工具必须先落到 `agent_tools` 的显式授权，禁止默认开启。

## 10. `00008` 增量加固摘要（27 → 37 表，RLS + 全量复合外键 + 统一对账）

对应迁移：[00008_auth_rls_delegation_hardening.sql](../../sql/migrations/00008_auth_rls_delegation_hardening.sql)；CI 契约测试：[tests/db/check_auth_rls.sql](../../tests/db/check_auth_rls.sql)（在完整保留 `00004`~`00007` 全部约束、函数与 `NUMERIC(18,6)` 精度基础上增量扩展；`NUMERIC(18,6)` = 定点小数，总共 18 位、小数点后 6 位，金额不会像浮点数那样“丢一分钱”）。

- **新增 10 表**：`users`、`workspace_members`、`auth_refresh_tokens`、`device_workspaces`、`storage_objects`（触发器维护 `ref_count`/`pending_delete`）、`notification_channels`、`hub_idempotency_keys`、`task_dependencies`、`task_tag_dismissals`、`memory_extraction_runs`。
- **三层防串数据**（[ADR-0014](../adr/0014-composite-fk-and-rls-isolation.md)）：
  - 补齐 `task_columns`/`task_events`/`messages`/`message_blocks`/`tool_approvals`/`checkpoints` 派生 `workspace_id` + 自动填充触发器，以及 `00005` 之外的全部残余复合外键（含 `attachments`/`checkpoints`/`agent_delegations`/`memories`）；
  - 将阻断 `DELETE FROM workspaces` 的 `RESTRICT`（`tasks.column_id`、`fk_tasks_board_column`、`sessions.agent_id`、`agent_delegations.*_agent_id`）改为 `ON DELETE NO ACTION`；
  - `z_trg_*_immutable_ws` 禁止修改 `workspace_id`；`z_trg_*_scope_refs` 校验指向可全局表（`agents`/`tools`/`secrets`）的同域或全局引用，并禁止全局表引用私有空间 `secrets`；防 `task_tags`/`tasks`/`memories`/`task_dependencies` 成环；
  - **Fail-Closed RLS（00008 当时为 33 张表；当前 v27 为 41 张表 `ENABLE + FORCE ROW LEVEL SECURITY`，见 §13）**：业务连接池使用 `NOBYPASSRLS` 角色（`agent_mesh_app`），每事务开头通过 `set_config(..., true)`（`SET LOCAL`，把 GUC 当作“当前请求上下文”临时变量；GUC = PostgreSQL 运行时配置参数）注入 `app.current_user_id` / `app.current_device_id` / `app.current_workspace_id`（内部后台任务走 `app.rls_mode = 'system'`）；遗漏注入返回 0 行并拒绝写入；`viewer` 与 `read_only` 设备禁写；全局 `tools`/`agents`/`memories` 行只读；`secrets` 仅 `system` 或工作空间 `owner`/`admin` 可见。
- **全执行体租约、心跳与启动对账**（[ADR-0013](../adr/0013-unified-lease-heartbeat-and-reconciliation.md)）：
  - 新增 `session_budget_reserve` / `session_budget_release`、`delegation_lease_heartbeat` / `delegation_lifecycle_converge`、`claim_memory_extraction_runs` / `reap_memory_extraction_claims`（支持 `dead_letter`）、`heartbeat_tag_classification_run` 与统一入口 `hub_startup_reconcile(p_limit, p_lease_grace_seconds)`；
  - `tag_classification_policies.auto_apply` 默认值改为 `false`，运行态配额/熔断列已从 `tag_classification_input_snapshot` 的 `policy.hash` 剥离；`complete_tag_classification_run` 自动跳过 `task_tag_dismissals`；
  - `sessions` 补 `'queued'` 状态、`head_message_id`（非破坏性分支回滚）、`reserved_budget_usd`、`session_depth`/`call_chain`、`lease_owner_id`/`last_heartbeat_at`；`devices` 排除 `10.66.0.0/32` 与 `10.66.255.255/32`；`message_blocks` 设 `fillfactor = 70`；`checkpoints` 与 `agent_delegations` 补齐双向 `git bundle` 与安全/`summary` 快照字段（[ADR-0015](../adr/0015-bidirectional-git-sync-and-branching-checkpoints.md)）。

```sql
-- WithScopeTx RLS 注入模板（pgx/v5，必须 is_local = true）
SELECT set_config('app.current_user_id',      sqlc.narg(user_id)::text,      true),
       set_config('app.current_device_id',    sqlc.narg(device_id)::text,    true),
       set_config('app.current_workspace_id', sqlc.narg(workspace_id)::text, true);

-- 活跃分支消息回放（非破坏性回滚）
WITH RECURSIVE branch AS (
    SELECT m.*, 0 AS depth
    FROM messages m
    JOIN sessions s ON s.id = m.session_id
    WHERE s.id = sqlc.arg(session_id) AND m.id = s.head_message_id
    UNION ALL
    SELECT p.*, b.depth + 1
    FROM messages p
    JOIN branch b ON p.session_id = b.session_id AND p.id = b.parent_id
    WHERE p.id IS DISTINCT FROM sqlc.narg(compacted_up_to_message_id)
)
SELECT * FROM branch ORDER BY depth DESC;
```

## 11. `00009` RLS 助手函数递归修复（表结构不变）

对应迁移：[00009_fix_rls_helper_recursion.sql](../../sql/migrations/00009_fix_rls_helper_recursion.sql)。

- `app_can_read_workspace(uuid)` / `app_can_write_workspace(uuid)` / `app_is_workspace_admin(uuid)` 由 `SECURITY INVOKER` 改为 `SECURITY DEFINER`，切断「策略 → 助手 → 同一策略」的递归链，避免应用角色访问其他设备已授权工作空间时触发 SQLSTATE 54001（`stack depth limit exceeded`）；
- **部署要求**：迁移角色必须拥有超级用户或 `BYPASSRLS`（本项目为 `agent_mesh`），使函数所有者能绕过 `FORCE ROW LEVEL SECURITY`；若以无 `BYPASSRLS` 的普通角色执行，递归会重新出现；
- 不新增/删除表（当时仍为 37 张；后续演进见 §13），不改业务字段；`search_path` 仍固定为 `public, pg_temp`，助手只读成员关系并返回布尔值，不泄露行数据。

## 12. `00010` 新提案标签的 dismiss（`task_tag_dismissals` 双身份）

对应迁移：[00010_tag_dismissals_proposed_name.sql](../../sql/migrations/00010_tag_dismissals_proposed_name.sql)。

- `task_tag_dismissals.tag_id` 改为可空，新增 `proposed_name TEXT`；`chk_task_tag_dismissals_identity` 要求二者恰好一个有效（`(tag_id IS NOT NULL) <> (proposed_name IS NOT NULL AND proposed_name <> '')`）；
- `proposed_name` 只存 trim + lower-case 形式，`chk_task_tag_dismissals_proposed_name_normalized` 拒绝未归一化或超过 64 字符的直接写入；
- 唯一性按目标类型拆分：`(task_id, tag_id) WHERE tag_id IS NOT NULL` 与 `(task_id, lower(proposed_name)) WHERE tag_id IS NULL AND proposed_name <> ''`；原有 `(workspace_id, tag_id)` 索引保留，另增 `(workspace_id, lower(proposed_name))`；
- 00008 的复合外键、工作空间 RLS 与 `workspace_id` 不可变触发器继续生效；`tag_id IS NULL` 行只受任务/工作空间外键约束；
- Down 无法表示提案名行，会先删除这些行再恢复 `tag_id NOT NULL` 与 `(task_id, tag_id)` 主键；`tag_id` 拒绝记录不受影响。

## 13. `00011`–`00027` 演进摘要（schema v27，45 表 / 41 FORCE RLS）

当前迁移链：`00001`~`00027`，其中 **`00017` 是刻意保留的空号**；最终 **45 张核心表 / 41 张 FORCE RLS 表**（[`check_auth_rls.sql`](../../tests/db/check_auth_rls.sql) 断言一致）。

| 迁移 | 变更 |
| --- | --- |
| `00011_tagging_policies.sql` | 标签分类策略与执行队列契约表/索引 |
| `00012_attachment_tombstones.sql` | 附件墓碑/删除语义 |
| `00013_passkey_credentials.sql` | 新增 `passkey_credentials`、`passkey_challenges`（2 张 Passkey 表） |
| `00014_multiturn_sessions.sql` | `sessions.waiting_input` 状态、`pending_turn_at` 部分索引、租约获取提升/`awaiting_input`、reaper/并发排除；有 `waiting_input` 会话时 down 受保护 |
| `00015_admin_audit_indexes.sql` | 管理审计索引（`idx_task_events_ws_created`、审批决策表达式索引），无新表 |
| `00016_unified_session_start.sql` | 统一启动：`uq_sessions_open_task` 部分唯一索引、`session_start_admit`、`session_execution_claim_guarded`；已有重复 open 会话会让迁移 fail loudly |
| `00017` | 空号（intentional gap） |
| `00018_notification_deliveries.sql` | 新增 `notification_deliveries`（脱敏投递历史，FORCE RLS） |
| `00019_audit_events.sql` | 新增 `audit_events`（只追加审计事件、去重、RLS、从 `task_events` + `tool_approvals` 回填） |
| `00020_usage_period_snapshots.sql` | 新增 `usage_period_snapshots`（已关闭预算周期快照，唯一周期键、RLS） |
| `00021_embedding_status.sql` | `memories` 新增 `embedding_status`/脱敏 error/attempted-at、活动行回填与模型索引 |
| `00022_approval_waiters.sql` | 新增 `approval_waiters`（短 TTL 审批等待者租约、4 条 FORCE RLS 策略、条件 `agent_mesh_app` DML 授权） |
| `00023_approval_execution_claims.sql` | 新增 `approval_execution_claims`（Hub 权威执行声明、4 条 FORCE RLS 策略、条件 `agent_mesh_app` 授权） |
| `00024_approval_claim_cutover.sql` | 声明状态新增 `authorized`、更新完成一致性 CHECK、增加 4 条同域复合外键与 `tool_approvals` 唯一目标、`(session_id, status)` 索引；无新表/策略。Down 在存在任何 `authorized` 行时显式 `RAISE EXCEPTION` 拒绝降级 |
| `00025_workspace_scoped_catalog.sql` | 工作区级 `model_providers`/`models`（可空 `workspace_id`、FORCE RLS、跨工作区守卫）与 `global_idempotency_keys`（FORCE RLS） |
| `00026_session_heartbeat_fencing.sql` | 仅替换 `session_execution_heartbeat` 函数：可选 fencing token 校验、拒绝无 pending turn 的 `waiting_input` 心跳；无新表/策略 |
| `00027_fix_usage_snapshot_token_keys.sql` | 仅替换 `usage_period_snapshot_capture` 函数：优先 `input_tokens`/`output_tokens` 并兼容旧字段；无新表/策略 |

升级/回滚注意：`00022`/`00023` 的条件 GRANT 只在迁移时 `agent_mesh_app` 已存在才执行，否则部署后按 §5.2/升级指南重新 GRANT；`00024 down` 需要先人工处理/核对 `authorized` 声明或恢复升级前备份，不能把 `goose down` 当数据恢复。详细操作见[自托管升级指南](../ops/self-hosting.md#61-升级)与[数据库升级与恢复](migrations.md)。
