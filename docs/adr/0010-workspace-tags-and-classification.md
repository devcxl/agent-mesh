# ADR-0010: 工作空间级标签 + 多标签自动分类

- 状态：已采纳
- 日期：2026-12-03
- 关联：[数据库设计](../database/schema.md)、[桌面端设计](../architecture/desktop.md)、[内置工具](0011-builtin-control-plane-tools.md)

## 背景

V1 早期用 `tasks.labels TEXT[]` 保存自由文本标签，评审发现无法支撑真实使用：

- 标签不是工作空间级词汇表，同一概念会出现多种写法，无法复用与统计；
- 无法记录来源（人工 / Agent / 分类器）、置信度与判定理由；
- 无法自动分类：Agent 每创建一个任务都要求用户手动打标；
- 标签描述无法作为分类器的判定标准，分类结果不可审计。

同时，主流分类 API 已能提供**类型化决策结果**：

- **TypeSafe System One**（`POST /v1/systemone`）：一次请求可包含多个具名问题，题型包括 `noul`（0–1 概率的是/否判断）、`choice`（从 1–255 个选项选一个，返回 confidence 与 probabilities）、`score`（有序等级评分）；无流式输出；
- **Gemini API**：原生结构化输出（JSON Schema）；
- **OpenCode Go**：通过 OpenCode Go SDK 调用模型路由，配合 JSON Schema 约束输出。

## 决策

1. **标签是工作空间级实体**：新增 `task_tags`，字段含 `name`、`description`（直接作为分类器 criteria）、`color`、`parent_tag_id`、`is_archived`；`UNIQUE (workspace_id, name)`。
2. **任务多标签**：新增 `task_tag_links (task_id, tag_id)` 多对多关联，记录 `source`（user / agent / classifier）、`confidence`、`classifier_run_id`、`assigned_by_agent_id`、`reason`；删除 `tasks.labels`，避免双写。
3. **分类策略按工作空间配置**：`tag_classification_policies`（V1 每工作空间一条），字段含：
   - `classifier_kind`：`typesafe_systemone` / `llm_structured`；
   - `strategy`：`per_tag_noul`（每个标签一个是/否问题，天然多标签）、`single_choice`（只选一个主标签）、`json_multi_label`（LLM 结构化输出多标签）；
   - `model_id`：复用 `model_providers` + `models`；供应商类型扩展 `typesafe`、`opencode`；
   - `prompt_template`、`output_schema`、`trigger_events`、`min_confidence`、`max_tags`、`auto_apply`、`allow_new_tag_suggestions`。
4. **Provider 抽象**：统一 `TagClassifier` 接口，结果映射为类型化 `TagSuggestion`（tag_id、confidence、reason）并在落库前做 JSON Schema 校验；TypeSafe 的 `noul`/`choice` 与 Gemini/OpenCode 的 JSON 输出都收敛到同一结构。
5. **异步执行与审计**：任务创建/更新触发 `tag_classification_runs`（queued），Hub 后台 worker 用 `FOR UPDATE SKIP LOCKED` 领取；记录模型、token、延迟、原始 suggestions、applied_tag_ids；低置信度结果保留为建议，不落 `task_tag_links`。
6. **自动应用**：仅当 `auto_apply = true` 且 `confidence >= min_confidence`、标签数不超过 `max_tags` 时写入；否则在桌面端卡片详情中展示"待确认"建议。
7. **新标签建议**：`allow_new_tag_suggestions` 打开时，分类器可返回 `proposed_name`，但只作为草稿，必须人工确认后才创建 `task_tags`（`tag_create` 工具默认 require_approval）。

## 后果

**正向**

- 标签成为可治理、可统计、可复用的工作空间资产；
- 多标签分类一次请求即可完成（TypeSafe 对多个 `noul` 问题几乎不增加响应时间）；
- 来源、置信度、模型与理由全程可审计；
- 分类后端可插拔，不被单一供应商锁定。

**代价**

- 新增 4 张表与后台分类 worker；
- 标签词表质量直接决定分类质量，需要治理（描述必须可区分）；
- 分类有延迟与成本，需为每个工作空间配置预算与阈值；
- TypeSafe 的置信度是校准信号而非正确率保证，低置信度必须留人工复核；
- 标签数量多时 `per_tag_noul` 请求的 questions 会变多（上限受 API 约束，需要分批）。

## 备选方案

| 方案 | 否决原因 |
|---|---|
| 保留 `tasks.labels TEXT[]` | 无词汇表、无审计、无法自动分类 |
| 用 embedding 聚类自动发现标签 | 结果不稳定，难以解释，冷启动差 |
| 只用规则（关键词匹配） | 覆盖不了语义分类，维护成本高 |
| 分类结果直接写死标签 | 无法回滚、无法区分人工与自动来源 |

## 补充：OpenCode Console System One（2026-12-03）

OpenCode 控制台提供与 TypeSafe wire-compatible 的 System One 端点：

- **端点**：`https://opencode.ai/inference/systemone/v1/systemone`
- **认证**：`Authorization: Bearer <OpenCode Console API Key>`（存入 `secrets`）
- **可用模型**：`jev-1.13-free`（限时免费，运行 Jev 1.13）、`jev-1.13` / `jev-1.14`（输入约 $0.042/1M）、`gemini-decision-1`（约 $0.10/1M）、`gpt-6-luna-decision`
- **适配方式**：`provider_type='opencode'` + `classifier_kind='typesafe_systemone'`；协议与 TypeSafe 官方一致，仅 `base_url` 与凭证不同。

因此把 OpenCode Console 作为 V1 默认分类后端：开发环境用 `jev-1.13-free`，生产使用付费 Jev 模型并配置 `gemini-decision-1` 作为 fallback。免费模型为限时提供，第三方客户端可用性以 OpenCode 控制台条款为准。

该补充不改变本 ADR 的决策，仅固化具体接入方式。

## 补充：队列幂等与故障恢复（00007，2026-12-03）

状态：已采纳（补充，不改变上文决策）。

**背景**：00003 只有 `input_hash` 与 `SKIP LOCKED` 领取，缺少唯一逻辑键、租约、领取代次与 CAS 结算；多实例/崩溃/超时会造成重复分类、永久 `running`，或结果与链接/事件不一致。

**补充决策**：

1. **永久 v1 逻辑键**：`(task_id, input_hash)` 在 `input_hash_version = 1` 上唯一，不以状态作为键。同一输入无论成功、失败、跳过都只有一条 v1 run；失败后重复事件不能新建 run 绕过 `max_attempts`。旧终态 hash（`version IS NULL`）保留且不参与约束；新行默认 `version=1`，约束禁止 `queued/running` 使用 NULL 版本绕过唯一键。
2. **hash v1**：覆盖任务实际内容列、策略整行 hash（不复制原始 `prompt_template/output_schema/metadata`）与词表 hash；使用 PostgreSQL 内置 `sha256(convert_to(...,'UTF8'))`，不依赖 `pgcrypto`。时间戳、位置、当前标签关联不参与，避免无意义重跑与反馈环。
3. **原子领取与有界恢复**：单条 `FOR UPDATE SKIP LOCKED` 领取，生成 `claim_token`/租约/`attempt_count`。租约过期且未达上限回 `queued`，达到上限终态 `failed`；不自动续命，不删除行。
4. **CAS 完成与 stale 拒绝**：完成必须匹配 token 且租约未过期；完成前重算当前 hash，任务修改/归档、策略禁用/修改、词表变化时标记 `skipped(stale_input)`，不按旧 `auto_apply` 写标签。`applied_tag_ids` 必须在 `suggestions` 中有相同 tag 的实际 suggestion，confidence 取自 suggestion；链接、run 结果与 `classification_applied` 事件在同一事务，`applied_tag_ids` 只记录本次新插入的链接。
5. **历史升级**：旧 `queued`/`running` 原行置 `skipped(legacy_queue_requires_reentry)`，不伪装 v1、不自动重领；下一次事件按当前内容生成新 v1 run。终态缺失 `finished_at` 用 `created_at` 回填，全程不 DELETE。

**后果**：同一 v1 输入失败后不会自动重试，只能通过修改任务/策略/词表产生新 hash；旧 active 历史需显式重新入队。stale 被 `skipped` 的同 hash 输入同样不会自动重跑，恢复原内容/策略后也需改变输入或由运维处理历史行。Hub 必须部署配套 worker，升级窗口暂停旧 worker。详见[分类队列](../database/classification-queue.md)与[标签分类 §9](../architecture/tag-classification.md#9-队列幂等领取与故障恢复00007)。

## 状态变更（2026-12-08）：00008 补齐默认策略、心跳、拒绝反馈与熔断字段

由 [ADR-0013](0013-unified-lease-heartbeat-and-reconciliation.md)（`00008`）在保留 `00007` v1 契约基础上增补：

- `tag_classification_policies.auto_apply` 默认值修正为 `false`，新增 `requests_per_minute`、`monthly_budget_usd`、`consecutive_failures`、`circuit_open_until`（均已从 `tag_classification_input_snapshot` 的 `policy.hash` 剥离，不破坏 v1 幂等键）；
- 新增 `heartbeat_tag_classification_run`、`tag_classification_runs.last_heartbeat_at`/`next_retry_at`/`cost_usd`；
- 新增 `task_tag_dismissals`，`complete_tag_classification_run` 自动跳过人工已拒绝的标签；`workspaces.tag_vocab_version` 自动递增。
