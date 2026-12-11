# 标签自动分类（Tag Classification）

> **一句话总结**：标签自动分类就是让 AI 读完任务标题和描述，帮你贴上“后端 / 前端 / 安全”这类标签。
>
> **读完你会知道**：
> 1. 有哪些分类后端、默认用哪个；
> 2. 一次分类请求长什么样、结果怎么校验；
> 3. 队列怎么保证不重复调用、不乱写标签。
>
> **适合谁**：配置分类策略、调分类效果或排查队列问题的同学。先看[核心概念](../guide/core-concepts.md)，查词用[术语表](../guide/glossary.md)。

## 0. 先打个比方

像图书馆管理员给新书贴标签：先看封面和简介（标题 + 描述），再从**现有**分类表里挑（不能自己发明分类），不确定的先放“待确认”架。

管理员每次只拿一张借阅单（一个任务），贴完盖章结算；如果书在贴标签期间被换掉，这张单就作废重来——这就是下文说的 `stale_input`。

## 1. 目标与边界

- **输入**：任务标题、描述、看板列、已有标签词表（`task_tags.name` + `description`）；
- **输出**：带置信度（0~1，表示“有多确定”）的多标签建议（`TagSuggestion`）；
- **不生成文本**：分类后端只回答结构化决策问题，不产生自由文本；
- **不自动建标签**：分类器只能使用已有标签；新标签建议必须人工确认（`allow_new_tag_suggestions`）；
- **可插拔**：TypeSafe System One、OpenCode Console、Gemini、OpenCode Chat 统一到同一接口。

## 2. 可用后端（2026-12 现状）

| 后端 | 端点 | 认证 | 模型示例 | 特点 |
|---|---|---|---|---|
| TypeSafe 官方 | `https://api.typesafe.ai/v1/systemone` | `Authorization: Bearer <TypeSafe API Key>` | `jev-latest` | 原生 `noul` / `choice` / `score`，无流式 |
| **OpenCode Console（推荐默认）** | `https://opencode.ai/inference/systemone/v1/systemone` | `Authorization: Bearer <OpenCode Console API Key>` | `jev-1.13-free`（限时免费）、`jev-1.13`（$0.042/1M 输入）、`jev-1.14`、`gemini-decision-1`（$0.10/1M）、`gpt-6-luna-decision` | 与 TypeSafe 协议一致；同一端点托管多种决策模型 |
| Gemini API | `generativelanguage.googleapis.com` | `x-goog-api-key` / OAuth | `gemini-*` | 原生结构化输出（`responseSchema`） |
| OpenCode Chat | `https://opencode.ai/inference/openai/v1/chat/completions` | Bearer Console Key | `deepseek-v4.1-flash` 等 | OpenAI 兼容；JSON Schema 结构化输出 |
| 内网 Ollama / vLLM | 绑定 `device_endpoint_id` | 可选 `endpoint_token` | 本地开源小模型 | **数据不出内网**，适用于含敏感信息的私有工作空间 |

注意事项：

- `jev-1.13-free` 是**限时免费**模型，运行 Jev 1.13；免费层级对话模型仅限 OpenCode 客户端使用，System One 免费模型的第三方可用性以 OpenCode 控制台条款为准，生产环境必须配置付费 fallback。
- OpenCode Console 的可用模型与价格以 `https://opencode.ai/inference/v1/models` 和官方文档为准；本表只固化默认值。
- 决策模型不返回文本与推理过程，只返回类型化答案。`noul` / `choice` / `score` 是三种回答格式：`noul` 回答“是/否”的概率，`choice` 从选项里选一个，`score` 给每个选项打分；不要把 `noul` 概率当作正确率。

## 3. 配置模型

### 3.1 Provider 与 Model

`classifier_kind = 'typesafe_systemone'` 同时覆盖 TypeSafe 官方与 OpenCode Console（二者 wire-compatible，即请求/响应格式一致，换个地址就能用）；`provider_type` 区分端点与凭证：

```sql
-- OpenCode Console System One（默认分类后端）
INSERT INTO model_providers (id, name, provider_type, base_url, secret_id, is_enabled)
VALUES (
  '...provider-id...',
  'opencode-systemone',
  'opencode',
  'https://opencode.ai/inference/systemone/v1/systemone',
  '...secret-id...',  -- secrets.secret_type = 'api_key'，值为 OpenCode Console Key
  true
);

-- 免费开发模型
INSERT INTO models (id, provider_id, model_code, display_name, context_window, max_output_tokens, capabilities)
VALUES (
  '...model-id-free...',
  '...provider-id...',
  'jev-1.13-free',
  'Jev 1.13 Free',
  8192,     -- 以 /v1/models 元数据为准，此处为保守占位
  64,
  '{"decision": true, "primitives": ["noul","choice","score"]}'
);

-- 生产付费备选
INSERT INTO models (id, provider_id, model_code, display_name, context_window, max_output_tokens, capabilities)
VALUES
  ('...model-id-jev13...', '...provider-id...', 'jev-1.13', 'Jev 1.13', 8192, 64,
   '{"decision": true, "primitives": ["noul","choice","score"]}'),
  ('...model-id-gemini-decision...', '...provider-id...', 'gemini-decision-1', 'Gemini Decision 1', 8192, 64,
   '{"decision": true, "primitives": ["noul","choice","score"]}');
```

### 3.2 分类策略

```sql
INSERT INTO tag_classification_policies (
  workspace_id, is_enabled, classifier_kind, strategy, model_id,
  trigger_events, min_confidence, max_tags, auto_apply, allow_new_tag_suggestions, metadata
) VALUES (
  '...workspace-id...', true,
  'typesafe_systemone', 'per_tag_noul',
  '...model-id-free...',
  '{task.created, task.updated}',
  0.600, 5, false, false,
  '{"fallback_model_ids": ["...model-id-jev13...", "...model-id-gemini-decision..."],
    "max_questions_per_request": 64,
    "timeout_seconds": 8}'
);
```

- `auto_apply = false`（推荐初始值）：结果只作为建议，桌面端人工确认后再写 `task_tag_links`；
- 稳定后可对高置信度标签开启 `auto_apply`，但必须保留低置信度人工复核；
- fallback 链放在 `metadata.fallback_model_ids`，按顺序尝试；**不跨 `classifier_kind`**（决策模型 → 决策模型，结构化 LLM → 结构化 LLM）。

> **常见误解**：`auto_apply = false` 不是“分类没生效”，而是“只给建议、等人确认”。这是默认值，也是推荐的初始值。

### 3.3 策略 CRUD、手动重跑与自动钩子（API-only）

当前没有桌面/Web 配置界面，策略管理与手动重跑只通过 `tagging.v1.TaggingService` 提供；UI 落地前请用 `buf curl`/Connect 客户端或 CLI 调用：

| RPC | 语义 |
|---|---|
| `GetTaggingPolicy(workspace_id)` | 读取工作空间唯一策略；未创建返回 `NotFound` |
| `ListTaggingPolicies(workspace_id, page_size, page_token)` | 与建议列表一致的分页读接口（每工作空间最多一行） |
| `UpsertTaggingPolicy(...)` | 创建或整体替换策略；`expected_version` 非 0 时做乐观并发校验，冲突返回 `Aborted` |
| `ReclassifyTask(workspace_id, task_id, force, idempotency_key)` | 为单个任务入队/重跑一次分类 |
| `AddTaskTag(workspace_id, task_id, tag_id, idempotency_key)` | 人工给任务挂一个已存在的标签（`source=user`），无需分类器 |
| `RemoveTaskTag(workspace_id, task_id, tag_id, idempotency_key)` | 人工解除任务标签关联；不存在时返回 `removed=false` |

`UpsertTaggingPolicy` 的关键字段：

- `enabled`、`classify_on_create`、`classify_on_update`：映射到 `is_enabled` 与 `trigger_events`（`task.created` / `task.updated`）；两个事件都为 false 时自动钩子不再入队，但手动 `force` 重跑仍可用；
- `allow_new_tag_suggestions`、`auto_apply`、`min_confidence`、`max_tags`：与完成结算使用的阈值一致；
- `classifier_kind` / `strategy` / `model_id` / `model_provider_id`：不传时沿用当前值（新建默认 `llm_structured` + `json_multi_label`）；`model_provider_id` 必须与解析出的模型供应商一致；
- `custom_instructions`：操作者提示词，存入策略并参与 v1 `input_hash`；修改它会让在途 run 变成 `stale_input`，不会静默复用旧快照；
- `idempotency_key`：同一 key + 同一请求体重放不会再次递增 `version`。

语义与安全约束：

- **一工作空间一策略**：`tag_classification_policies.workspace_id` 唯一，RLS/复合外键/workspace 不可变触发器与 00008 保持一致；
- **版本**：每次成功 upsert 显式 `version = version + 1`（运行态熔断/限流列不递增版本）；worker 通过 `PolicyCache` 读取策略，缓存条目记录版本并在同进程 upsert 时立即失效，跨进程最迟 5 秒（`DefaultPolicyCacheTTL`）刷新——不是进程内静态配置；
- **手动重跑**：`force=true` 只绕过事件类型门（`classify_on_create/update`），任务归档、策略禁用仍会拒绝入队；由于 v1 唯一键是 `(task_id, input_hash)`，终态 run 会原地重置为 `queued`（`attempt_count=0`）而不是创建重复行；`queued/running` 行不动，避免干扰并发 worker；
- **内置工具钩子**：`task_create` / `task_update` 内置工具走 Board tx 路径，不会触发 RPC 层的 post-commit 回调；`builtin.Executor` 通过 `TaskChangeHook` 接口在事务提交后通知 Hub，`cmd/agent-hub` 把该接口接到与 RPC 相同的 tagging enqueue。同一 builtin 幂等键重放不会重复触发钩子；最终去重仍由 `(task_id, input_hash)` 保证。

> 00011 迁移会把升级前仍在 `queued/running` 的 run 标记为 `skipped`（`error_code = 'policy_schema_revision_requires_reentry'`），因为策略快照 hash 加入了 `version` 与 `custom_instructions`。升级后用 `ReclassifyTask(force=true)` 显式重跑即可。

#### 手动打标签（不经分类器）

`AddTaskTag` / `RemoveTaskTag` 是 Web/Desktop 的人工打标签入口，与分类器完全解耦：

- 工作空间与租户隔离：任务和标签都必须属于请求的工作空间（RLS + workspace 过滤），跨空间 id 返回 `NotFound`；调用者必须具备写权限（`owner`/`admin`/`member` 或 `execute` 设备），只读成员返回 `PermissionDenied`；请求体 workspace 超出认证 scope 时按既有认证约定拒绝（`X-Workspace-Id` 与请求体不一致返回 `InvalidArgument`，非工作空间成员返回 `PermissionDenied`）；
- 写入语义：新增链接固定 `source=user`；已存在的 `classifier`/`agent` 链接被提升为 `user` 并清空分类器置信度/run 溯源；再次添加同一 `(task_id, tag_id)` 是幂等空操作（`created=false`）；
- 归档标签：`AddTaskTag` 返回 `FailedPrecondition`；`RemoveTaskTag` 仍允许清理归档标签遗留的链接；
- 审计与幂等：真实变更会更新任务 `updated_at`，并写入 `task_events` 的 `tag_added` / `tag_removed`（actor 为当前用户）；`idempotency_key` 重放返回首次响应且不重复写事件；并发 add/remove 由 `(task_id, tag_id)` 主键与单行锁串行化，不会产生重复链接。

## 4. 请求映射

### 4.1 多标签：每标签一个 `noul`

`state` 只放任务标题 + 描述 + 当前看板列；`questions` 的 key 使用稳定的 `tag_<tag_id>`：

```bash
curl https://opencode.ai/inference/systemone/v1/systemone \
  -H "Authorization: Bearer $OPENCODE_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "jev-1.13-free",
    "state": "标题：实现 OAuth 登录\n描述：为 Web 端增加 Google OAuth 回调，涉及数据库迁移与会话表。",
    "questions": {
      "tag_backend": {
        "type": "noul",
        "instructions": "该任务是否属于「backend」标签？服务端 API 与数据库相关。"
      },
      "tag_frontend": {
        "type": "noul",
        "instructions": "该任务是否属于「frontend」标签？前端 UI 与交互相关。"
      },
      "tag_security": {
        "type": "noul",
        "instructions": "该任务是否属于「security」标签？认证、授权与安全相关。"
      }
    }
  }'
```

响应映射：

```json
{
  "model": "jev-1.13",
  "answers": {
    "tag_backend":  { "type": "noul", "noul": 0.91 },
    "tag_frontend": { "type": "noul", "noul": 0.35 },
    "tag_security": { "type": "noul", "noul": 0.78 }
  },
  "usage": { "input_tokens": 120, "output_tokens": 12 }
}
```

规则：

- `noul >= min_confidence` 的标签进入候选，按概率降序取前 `max_tags`；
- 问题描述必须包含标签名与 `task_tags.description`，否则分类质量不可控；
- 标签较多时按 `max_questions_per_request` 分批请求（默认 64，基于 TypeSafe 对多问题低开销的特性）。

### 4.2 单标签：一个 `choice`

```json
{
  "model": "jev-1.13-free",
  "state": "任务标题 + 描述",
  "questions": {
    "primary_tag": {
      "type": "choice",
      "instructions": "选择最匹配的一个标签。",
      "criteria": {
        "backend": "服务端 API 与数据库相关",
        "frontend": "前端 UI 与交互相关",
        "security": "认证、授权与安全相关"
      }
    }
  }
}
```

响应中的 `choice` 为标签名（工作空间内唯一），`confidence` 与 `probabilities` 用于阈值与 UI 展示；`task_tag_links` 记录 `reason`。

### 4.3 LLM 结构化：`json_multi_label`

要求严格 JSON Schema（一种描述 JSON 结构的规范，Gemini 用 `responseSchema` / OpenCode Chat 用 `response_format`），不符合就拒绝：

```json
{
  "type": "array",
  "items": {
    "type": "object",
    "properties": {
      "tag_name": { "type": "string" },
      "confidence": { "type": "number", "minimum": 0, "maximum": 1 },
      "reason": { "type": "string", "maxLength": 200 }
    },
    "required": ["tag_name", "confidence"]
  }
}
```

落库前必须做 schema 校验并解析 `tag_name → task_tags.id`；未知标签按 `allow_new_tag_suggestions` 处理（只生成草稿）。

## 5. 执行管线

1. **事件入队**：`task.created` / `task.updated` 调用 `enqueue_tag_classification_run(task_id, trigger_event)`；逻辑键为 `(task_id, input_hash)`，`input_hash` 覆盖任务实际内容列、策略配置摘要与词表摘要（见 §9.1）；
2. **领取**：worker 调用 `claim_tag_classification_runs(worker_id, batch_size, lease_seconds)`，内部用 `FOR UPDATE SKIP LOCKED`（跳过已被别人锁定的行，避免多个 worker 抢同一条）原子领取，每次领取生成新的 `claim_token`（领取凭证）并递增 `attempt_count`；
3. **组装 state**：标题 + 描述 + 看板列，以及当前词表的判定标准；已有任务标签不作为分类输入（不参与 v1 hash）。**先做敏感信息脱敏**（API Key、Token、私钥正则）；
4. **调用分类器**：超时（默认 8s）+ 单次领取内的有界重试（最多 3 次，指数退避 + 抖动）+ 熔断；
5. **校验**：类型化 `TagSuggestion` 校验；失败重试后标记 `failed`，绝不写入未校验结果；
6. **阈值与落库**：`min_confidence` / `max_tags` / `auto_apply`（00008 起 DDL 默认 **`false`**）；调用 `complete_tag_classification_run` 做 CAS（Compare-And-Swap，比较并交换：只有领取凭证和输入都没变才允许写入）结算，自动跳过 `task_tag_dismissals` 中人工已拒绝的标签，同一事务写入 `task_tag_links` 与 `task_events(classification_applied)`；长批次请求可调用 `heartbeat_tag_classification_run` 续租；
7. **审计**：`suggestions`、`applied_tag_ids`、`input_snapshot`、`model_id`、`token_usage`、`cost_usd`（`NUMERIC(18,6)`）、`latency_ms`、`attempt_count` / `error_code` 全量落 `tag_classification_runs`。

## 6. Fallback、限流与成本

- **Fallback**：`metadata.fallback_model_ids` 顺序尝试；仅在同一 `classifier_kind` 内回退；
- **限流**：按工作空间配置 `requests_per_minute` 与月度预算；429 按 `Retry-After` 退避；
- **熔断**：连续失败（如 5 次）暂停该策略 5 分钟，避免雪崩与费用失控（熔断 = 发现对方一直失败就先停手，过一会再试）；
- **成本**：Jev 1.13 输入约 $0.042/1M tokens、输出免费；`gemini-decision-1` 约 $0.10/1M；分类调用计入 `token_usage` 与工作空间预算；
- **免费模型**：`jev-1.13-free` 仅用于开发/低量验证，生产默认付费模型并配置回退。

## 7. 安全与隐私

- 发送给第三方分类器的内容仅限任务标题/描述、看板列语义与标签词表，**不发送**代码、凭证、附件、会话全文，也不把策略的 `custom_instructions` / `output_schema` / `metadata` 原样传给供应商（`custom_instructions` 仅进入策略 hash）；
- 调用前做密钥模式脱敏；工作空间可关闭外部分类（`is_enabled=false`），改用本地规则或纯人工标签；
- 优先选择零留存供应商；免费模型的隐私条款可能不同（如部分免费模型会收集反馈数据），需在 UI 明示；
- 分类结果与原始输入保留审计，但按工作空间的数据保留策略定期清理 `tag_classification_runs.suggestions` 与 `input_snapshot`（二者都可能含任务文本）。

## 8. 评测与调优

- 用人工标注样本评估各后端的一致率；**置信度是校准信号，不是正确率保证**；
- 阈值按标签分别调优（不同标签的语义边界差异很大）；
- 桌面端保留"待确认建议"入口，低置信度结果必须人工复核；
- 标签 `description` 是分类质量的核心资产；词表变更自动递增 `workspaces.tag_vocab_version` 并改变 `input_hash`，但**禁止自动全量重跑所有历史任务**（防 API 雪崩），仅对新事件生效，历史未归档/非 Done 任务提供带限流的手动批量重分类入口；
- 人工拒绝记录（`task_tag_dismissals`）既阻止重复打回，也可直接作为评测负样本标注集；00008 新增的配额与熔断运行态列（`requests_per_minute`/`monthly_budget_usd`/`consecutive_failures`/`circuit_open_until`）已从 `policy.hash` 剥离，不影响 v1 幂等键。

## 9. 队列幂等、领取与故障恢复（00007）

实现见 `sql/migrations/00007_classification_queue.sql`，表/函数/不变量见[分类队列](../database/classification-queue.md)。

### 9.1 逻辑键与 hash v1

- **永久逻辑键**：`(task_id, input_hash)`，唯一索引
  `uq_tag_classification_runs_v1_input` 的条件是 `input_hash_version = 1`，不按状态过滤。
  同一任务、同一内容/策略/词表快照无论成功、失败还是跳过，都只能存在一条 v1 run；
  同一输入最终失败后，重复事件只会返回该失败行，不能借新 run 突破 `max_attempts`。
- **旧历史**：`input_hash_version IS NULL`，不参与 v1 唯一键，不重新计算，也不会被伪装成 v1。
  新列默认值为 `1`；约束同时要求 `queued/running` 行必须有非空版本，禁止直接 SQL 插入空版本 active 行绕过唯一键。
- **hash 覆盖**：`input_hash` 是输入快照的 SHA-256 摘要（`lower(hex(sha256(convert_to(input_snapshot::text, 'UTF8'))))`），使用 PostgreSQL 内置 `sha256`，不依赖 `pgcrypto`。`input_snapshot` 由
  `tag_classification_input_snapshot(task_id, policy_id)` 生成：
  - `task`：`title`、`description`、`priority`、看板列 `id/name/category`、`archived` 以及 `task_id/workspace_id`；
  - `policy`：策略整行的 **hash**（去掉 `created_at/updated_at` 与运行态配额/熔断列；00011 起
    `version` 与 `custom_instructions` 也参与 hash）加完成写库所需的标量
    `classifier_kind/strategy/model_id/min_confidence/max_tags/auto_apply/allow_new_tag_suggestions`；
  - `vocabulary_hash`：工作空间内未归档 `task_tags` 的 `id/name/description/parent_tag_id` 摘要；
  - `schema = "tag-classification-input.v1"`。
- **不存原始策略 metadata**：`custom_instructions`、`output_schema`、`metadata` 只进入 `policy` hash，
  不复制到 `input_snapshot`，也不由队列层原样发送给外部供应商。任务 title/description 是
  分类输入，会保存在快照中；按数据保留策略清理。
- **不参与 hash**：`updated_at`、`position`、`active_session_id`、当前 `task_tag_links`、模型 token/延迟。
  这样避免无关改动与“分类写标签 → 再分类”反馈环；若未来改变语义，必须发布 `input_hash_version = 2`。

> **为什么这样设计**：用“任务 + 输入摘要”做永久唯一键，同一份输入无论成功、失败还是跳过都只留一条记录。这样重复事件不会偷偷重试、也不会靠新建 run 绕过次数上限，排查时只需看一行。

### 9.2 入队

`enqueue_tag_classification_run(task_id, trigger_event, max_attempts, force)`（00011 起；兼容重载 `(task_id, trigger_event, max_attempts)` 固定传 `force=false`）：

1. 一次查询校验任务未归档、策略启用，且 `force` 或事件在 `trigger_events` 中；
2. 基于冻结快照计算 `input_hash`；
3. 单条 `INSERT ... ON CONFLICT (task_id, input_hash) WHERE input_hash_version = 1
   DO UPDATE SET input_hash_version = EXCLUDED.input_hash_version RETURNING id`；
4. 冲突时 `DO UPDATE` 只用于返回已有 id，不重置 status / attempt_count / claim 字段。

因此不需要 advisory lock，也不需要先查 active 再查 succeeded。返回值的 status 由调用方读取：

| 已有 v1 行状态 | 重复事件结果 |
|---|---|
| `queued` / `running` | 返回同一 run，不重复领取 |
| `succeeded` | 返回同一 run，不重复调用模型 |
| `failed` / `skipped` | 返回同一 run；同一输入不得重新入队 |

任务归档、策略禁用、事件未订阅时不插入并返回 `NULL`。

### 9.3 领取、租约与最终失败

```sql
SELECT * FROM claim_tag_classification_runs('hub-worker-1', 10, 300);
```

- 单条 `UPDATE ... WHERE id IN (SELECT ... FOR UPDATE SKIP LOCKED)` 原子领取；
  每次领取 `attempt_count + 1`、生成新 `claim_token`、写 `claimed_by/claimed_at/claim_expires_at`。
- 默认租约 300 秒；00007 基线不实现独立 heartbeat/renew，00008 起可调用
  `heartbeat_tag_classification_run(run_id, claim_token, lease_seconds)` 为长批次续租
  （仅 `running`、token 匹配且未过期时生效）。未续租的超时或崩溃 run 由过期回收处理，而非原地无限续命。
- `reap_tag_classification_claims(limit)`（`claim` 每次先调用）：
  - 租约过期且 `attempt_count < max_attempts` → `queued`，`error_code = 'claim_expired_requeued'`；
  - 租约过期且 `attempt_count >= max_attempts` → `failed`，`error_code = 'max_attempts_exhausted'`，
    清空 claim 并写 `finished_at`；行保留，不删除。
- `attempt_count` 是领取次数；`max_attempts` 默认 3、硬上限 20。终态失败不会再被自动领取。

### 9.4 CAS 结算与 stale 输入

`complete_tag_classification_run(run_id, claim_token, suggestions, applied_tag_ids, model_id, latency_ms, token_usage)`：

1. **stale（输入已过期）检查**：先对 `tasks` 与 `tag_classification_policies` 取 `FOR SHARE`（共享锁，防止读到一半被改），重新计算
   `tag_classification_input_hash(task_id, policy_id)`；与 run 快照 hash 不一致时把 run CAS 为
   `skipped`（`error_code = 'stale_input'`），不写任何链接或事件。
   任务在运行中被修改/归档、策略被禁用/修改、词表变化都属于 stale；不会按旧 `auto_apply` 盲写。
2. **阈值校验**：使用 `input_snapshot` 冻结的 `auto_apply / min_confidence / max_tags`；
   `auto_apply = false` 时 `applied_tag_ids` 必须为空，建议仍保存 `suggestions` 供人工确认。
3. **标签来源校验**：每个 applied id 必须在 `suggestions` 中有相同 `tag_id` 的实际 suggestion，
   且该 suggestion 的 confidence 在阈值内；标签必须存在、未归档且同 workspace。
    **调用方不能自带/覆盖 confidence**，链接从 suggestion 取 confidence；事件记录实际新增的标签 ID 集合。
4. **CAS 写结果**：`status='running' AND claim_token=:token AND claim_expires_at >
   clock_timestamp()`，并在 WHERE 中再次校验当前 hash 未变化；失败返回 `out_completed = false`。
5. **链接**：从 `suggestions` 中选出 applied ids，插入 `task_tag_links(source='classifier')`，
   `ON CONFLICT (task_id, tag_id) DO NOTHING` 保留人工/Agent/旧 run 链接；
   run 的 `applied_tag_ids` 只记录本次新插入的 links。
6. **事件**：仅当有新链接时写 `task_events(classification_applied)`，payload 的
   `run_id/applied_tag_ids/applied_count` 与 run 完全一致；任一步失败整体回滚。

失败路径 `fail_tag_classification_run(run_id, token, error_code, error, retry)`：
`retry=true` 且 `attempt_count < max_attempts` 时回 `queued`；否则 `failed`。参数/token/租约不匹配时不写状态。

### 9.5 状态机

```mermaid
stateDiagram-v2
    [*] --> queued: enqueue
    queued --> running: claim (attempt+1)
    running --> queued: lease expired / retryable fail
    running --> failed: max attempts / non-retryable fail
    running --> succeeded: CAS complete (fresh input)
    running --> skipped: stale input
    queued --> skipped: pre-00007 legacy migration
    succeeded --> succeeded: enqueue same v1 hash
    failed --> failed: enqueue same v1 hash (no new run)
    succeeded --> queued: ReclassifyTask(force=true) resets same row
    failed --> queued: ReclassifyTask(force=true) resets same row
    skipped --> queued: ReclassifyTask(force=true) resets same row
```

> 自动事件不会重跑同一 v1 输入；只有显式 `ReclassifyTask(force=true)` 会把终态行原地重置为 `queued`。

### 9.6 历史数据升级（00007 Up）

升级前按[数据库升级说明](../database/migrations.md)暂停分类 worker；旧 worker 没有 claim token，不能与新版协议混用。

- **旧 `queued` / `running`**：全部保留并置为 `skipped`，`error_code = 'legacy_queue_requires_reentry'`；
  旧行没有 v1 快照，不回填、不伪装 v1，也不自动重领。
- **重新入队**：下一次业务事件按当前内容/策略/词表生成 v1 hash；由于旧行 `input_hash_version IS NULL`，
  新 v1 行不会与旧历史冲突。旧 skipped 行继续保留审计。
- **旧终态缺少 `finished_at`**：用 `created_at` 回填，保持原始顺序。
- **版本约束**：迁移先保留旧终态 `input_hash_version IS NULL`，随后给新行设默认值 `1`，
  并禁止 `queued/running` 使用 NULL 版本；直接 SQL 插入 active 行无法绕过 v1 唯一键。
- **重复历史**：00003 已有的重复成功/失败行不删除；v1 唯一约束只覆盖新契约。
- 升级不清空 `suggestions`；旧活跃记录的错误字段会写入需重新入队的迁移原因，旧终态错误保持不变。

### 9.7 运行与观测

- `batch_size` 1–20（上限 100）；`lease_seconds` 300，必须大于“模型调用 + 本地处理”的最坏时间。
- 定时任务每 30–60 秒调用 `reap_tag_classification_claims`；`claim` 内已调用一次。
- 监控 `queued` 积压、`running` 且 `claim_expires_at < clock_timestamp()`、
  `stale_input` / `max_attempts_exhausted` 增速、`applied_tag_ids` 与链接/事件不一致。
- 同一 v1 输入失败后只能靠修改任务/策略/词表产生新 hash 后重新分类；旧历史需显式重新入队。永久键也意味着 stale 后恢复原内容/策略不会自动重跑，需要修改输入或显式处理历史行。
- `input_snapshot` 含任务文本，`suggestions` 含模型结果，二者都应按保留策略清理。
