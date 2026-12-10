# 分类队列：幂等、领取与故障恢复

> **一句话总结**：00007 把“给任务自动打标签”做成一条可靠的流水线：同一个输入不会重复排队，多个 worker 不会抢同一单，worker 崩溃后还能安全重试。
>
> **读完你会知道**：
> 1. 入队为什么按 `(task_id, input_hash)` 永久去重；
> 2. worker 怎样原子领取、续租、回收过期任务；
> 3. 任务内容/策略/词表在运行中变化时，为什么结果会被丢弃。
>
> **适合谁**：写分类 worker、排查队列积压/重复打标/死信的工程师。新手先读[核心概念](../guide/core-concepts.md)与[术语表](../guide/glossary.md)。

**生活类比**：这像餐厅取号。取号机按“这一桌 + 这一版菜单”只发一张号（幂等）；多个取餐窗口用 `SKIP LOCKED` 各叫各的号，不会同时抢同一单；小票上的 `claim_token` 就是“当前这一单归你”的凭证，过期或换人后旧小票作废（stale）。顾客中途改了菜单，厨房发现输入变了，就把旧菜倒掉重做，而不是照着旧菜单硬上。

> 迁移：[00007_classification_queue.sql](../../sql/migrations/00007_classification_queue.sql)；长批次心跳与拒绝反馈由 [00008](../../sql/migrations/00008_auth_rls_delegation_hardening.sql) 增补
> 前置：00003（标签/分类表）、00005（`workspace_id` 与同域复合外键）
> 测试：[tests/db/check_queue.sql](../../tests/db/check_queue.sql)
> 架构说明：[标签自动分类 §9](../architecture/tag-classification.md#9-队列幂等领取与故障恢复00007)

## 1. 范围

00007 只增强 `tag_classification_runs` 与配套函数，不建新表、不改标签/策略业务字段。`workspace_id` 由 00005 添加，00007 不重复。

目标：

- **永久幂等**：同一 `(task_id, input_hash)` 的 v1 run 永不重复创建，状态不是逻辑键；
- **原子领取**：`SKIP LOCKED`（跳过已被其他 worker 锁住的行）单语句领取，多 worker 不重复；无永久 `running`；
- **有界恢复**：租约过期后有限次重领，达到 `max_attempts` 终态失败；
- **一致结算**：仅当前 token + 未过期租约可写，结果/链接/事件同事务；
- **stale 安全**：任务/策略/词表在运行中变化时丢弃结果，不按旧 `auto_apply` 写标签；
- **历史安全**：旧 active 行保留并置 `skipped`，旧 hash 不伪装 v1，不删除历史。

## 2. 字段与约束

| 字段 | 类型 | 说明 |
|---|---|---|
| `input_snapshot` | `JSONB NOT NULL DEFAULT '{}'`（JSONB = 二进制 JSON，可存结构不固定的快照） | 冻结的 `tag-classification-input.v1` 快照 |
| `input_hash_version` | `SMALLINT NULL DEFAULT 1` | `1` = 00007 契约；`NULL` 仅允许旧终态；`queued/running` 必须有非空版本 |
| `attempt_count` | `INTEGER NOT NULL DEFAULT 0` | 已领取次数 |
| `max_attempts` | `SMALLINT NOT NULL DEFAULT 3` | 1–20，硬上限 |
| `claim_token` | `UUID NULL` | 每次领取生成，CAS 必须匹配 |
| `claimed_by` | `VARCHAR(128) NULL` | worker 标识 |
| `claimed_at` | `TIMESTAMPTZ NULL` | 本代次领取时间 |
| `claim_expires_at` | `TIMESTAMPTZ NULL` | 租约到期，使用 `clock_timestamp()` |
| `error_code` | `VARCHAR(64) NULL` | 机器错误码；成功结算清空 |

约束：

- `0 <= attempt_count <= max_attempts` 且 `1 <= max_attempts <= 20`；
- `input_hash_version IS NULL OR = 1`，且 `queued/running` 必须有非空版本（阻止直接 SQL 插入空版本 active 行绕过永久键）；
- `running` 必须同时具备 `claim_token/claimed_by/claimed_at/claim_expires_at`；
- `claim_expires_at > claimed_at`；
- `succeeded/failed/skipped` 必须有 `finished_at`。

索引：

| 索引 | 用途 |
|---|---|
| `uq_tag_classification_runs_v1_input (task_id, input_hash) WHERE input_hash_version = 1` | **永久逻辑键**；不分状态，失败后不能新建同输入 run |
| `idx_tag_classification_runs_claim_expiry (claim_expires_at) WHERE status = 'running'` | 过期租约扫描 |

## 3. hash v1

### 3.1 快照

`tag_classification_input_snapshot(task_id, policy_id)` 返回：

```json
{
  "schema": "tag-classification-input.v1",
  "task": {
    "id": "…",
    "workspace_id": "…",
    "title": "实现 OAuth 登录",
    "description": "为 Web 端增加 Google OAuth 回调…",
    "column": { "id": "…", "name": "Ready", "category": "ready" },
    "priority": "P2",
    "archived": false
  },
  "policy": {
    "id": "…",
    "hash": "sha256(策略整行去掉 created_at/updated_at)…",
    "classifier_kind": "typesafe_systemone",
    "strategy": "per_tag_noul",
    "model_id": "…",
    "min_confidence": 0.600,
    "max_tags": 5,
    "auto_apply": false,
    "allow_new_tag_suggestions": false
  },
  "vocabulary_hash": "sha256(未归档 task_tags 的 id/name/description/parent_tag_id)…"
}
```

`input_hash` 是把整份输入做 SHA-256 得到的“指纹”：输入哪怕只改一个字，指纹也会变。计算式为 `lower(hex(sha256(convert_to(input_snapshot::text, 'UTF8'))))`，64 字符小写十六进制。使用 PostgreSQL 内置 `sha256`，不安装 `pgcrypto`。

- **策略**：只存 digest 与完成所需标量；`prompt_template`、`output_schema`、`metadata` 不复制到快照，也不由队列层原样发给外部供应商。
- **任务**：title/description 是分类输入，会存快照；`archived` 参与 hash，运行中归档会 stale。
- **词表**：只存 hash；worker 读取当前词表，完成前重算 hash。
- **不参与**：`updated_at`、`position`、`active_session_id`、当前 `task_tag_links`、模型 token/延迟。
  避免无关重跑和“分类写标签 → 再分类”反馈环。若改变语义必须发布 `input_hash_version = 2`。
- **旧 hash**：`version IS NULL`，不重算，不参与 v1 唯一键。

### 3.2 变更语义

| 变更 | hash 变化 | 结果 |
|---|---|---|
| 标题/描述/优先级/看板列/归档 | 是 | 新 v1 输入，可新建 run |
| 策略任一字段（含启用/禁用、模型、阈值、metadata） | 是 | 新 v1 输入 |
| 词表新增/归档/描述/parent | 是 | 新 v1 输入 |
| `updated_at`、位置、当前标签关联 | 否 | 不重复消耗模型 |

## 4. 函数

### 4.1 入队

```sql
enqueue_tag_classification_run(
    p_task_id UUID,
    p_trigger_event TEXT DEFAULT 'task.updated',
    p_max_attempts INTEGER DEFAULT 3
) RETURNS UUID
```

- 一次查询校验任务未归档、策略启用、事件在 `trigger_events`；
- 单条 `INSERT ... ON CONFLICT (task_id, input_hash) WHERE input_hash_version = 1
  DO UPDATE SET input_hash_version = EXCLUDED.input_hash_version RETURNING id`；
- `DO UPDATE` 只为返回已有 id，不重置 status/attempt/claim；
- 不需要 advisory lock（数据库咨询锁：应用自己约定的互斥标记），也不需要先查 active/succeeded；
- 已有 v1 行无论 `queued/running/succeeded/failed/skipped` 都返回同一 id；
  同一输入失败后重复事件不能新建 run。

### 4.2 领取

```sql
claim_tag_classification_runs(
    p_worker_id TEXT,
    p_batch_size INTEGER DEFAULT 1,
    p_lease_seconds INTEGER DEFAULT 300
) RETURNS SETOF tag_classification_runs
```

单条 `UPDATE ... WHERE id IN (SELECT ... FOR UPDATE SKIP LOCKED)`：

- 取 `queued`，或租约已过期且 `attempt_count < max_attempts` 的 `running`；
- `attempt_count + 1`，生成新 `claim_token/claimed_by/claimed_at/claim_expires_at`；
- 先调用一次 `reap_tag_classification_claims(batch_size)`。

无独立 heartbeat/renew 调用是 **00007 基线**的行为；00008 已新增 `heartbeat_tag_classification_run(run_id, claim_token, lease_seconds)` 供长批次续租（`running` + 匹配 token + 未过期才 `renewed=true`）。当前 worker 仍按「分类调用远短于默认 300 秒租约」设计，超时/崩溃由过期回收处理。

### 4.3 过期回收

```sql
reap_tag_classification_claims(p_limit INTEGER DEFAULT 100) RETURNS VOID
```

| 条件 | 处理 | error_code |
|---|---|---|
| `running` 过期，`attempt_count < max_attempts` | → `queued`，清 claim | `claim_expired_requeued` |
| `running` 过期，`attempt_count >= max_attempts` | → `failed`，写 `finished_at` | `max_attempts_exhausted` |

终态失败行保留；同一 v1 输入不能再入队。定时任务每 30–60 秒调用；`claim` 内置一次。

### 4.4 结算

```sql
complete_tag_classification_run(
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
```

1. **stale 检查**：对 task 和 policy 取 `FOR SHARE`，重算当前 `tag_classification_input_hash`；
   与 run 的 `input_hash` 不一致时 `skipped(stale_input)`，不写链接/事件。
2. **阈值**：使用快照中的 `auto_apply/min_confidence/max_tags`；`auto_apply=false` 时 `applied_tag_ids` 必须为空。
3. **标签来源**：每个 applied id 必须在 `suggestions` 中有相同 `tag_id` 的实际 suggestion，
   且其 confidence 在阈值内；标签必须存在、未归档、同 workspace。
   **调用方不能自带/覆盖 confidence**，链接使用 suggestion 的 confidence。
4. **CAS**（compare-and-swap：先核对状态与 token 再更新）：`status='running'`、token 匹配、租约未过期，并在 WHERE 中再次校验 hash；
   失败返回 `out_completed=false`，不写结果。
5. **链接**：从 `suggestions` 中选出 applied ids，`INSERT task_tag_links(source='classifier')
   ON CONFLICT (task_id, tag_id) DO NOTHING`；`applied_tag_ids` 只包含本次新插入的链接。
6. **事件**：仅当有新链接时写 `task_events(classification_applied)`，payload 的
   `run_id/applied_tag_ids/applied_count` 与 run 完全一致；任一步失败整体回滚。

`applied_tag_ids` 是 UUID 数组；confidence/reason 全部取自 `suggestions` 中匹配的 suggestion，避免调用方伪造置信度或造出未被建议的标签。

### 4.5 失败

```sql
fail_tag_classification_run(
    p_run_id UUID,
    p_claim_token UUID,
    p_error_code TEXT,
    p_error TEXT,
    p_retry BOOLEAN DEFAULT false
) RETURNS TEXT
```

CAS 条件同领取：`retry=true` 且 `attempt_count < max_attempts` → `queued`；否则 `failed`。
返回 `NULL` 表示 token/租约已失效，worker 必须停止写入。

## 5. 状态机

```mermaid
stateDiagram-v2
    [*] --> queued: enqueue
    queued --> running: claim
    running --> queued: lease expired / retryable fail
    running --> failed: max attempts / non-retryable fail
    running --> succeeded: CAS complete (fresh input)
    running --> skipped: stale input
    queued --> skipped: pre-00007 legacy
    succeeded --> succeeded: enqueue same v1 hash
    failed --> failed: enqueue same v1 hash
```

不变量：

- 每个 `(task_id, input_hash)` 的 v1 行唯一，状态不限；
- `running` 必有 claim 字段；
- `succeeded/failed/skipped` 必有 `finished_at`；
- `attempt_count <= max_attempts`；
- 只有当前 token + 未过期租约的 worker 可写结果；
- 链接、run 的 `applied_tag_ids`、事件 payload 的新增标签集合一致。

## 6. 历史升级

升级前按[数据库升级说明](migrations.md)暂停分类 worker；旧 worker 无 claim token，不能与新版混用。

1. 旧 `queued/running`：原行置 `skipped(legacy_queue_requires_reentry)`，不自动重领、不伪装 v1。
2. 下一次业务事件生成当前内容/策略/词表的 v1 hash 并新建 run；旧 `input_hash_version IS NULL` 不冲突。
3. 旧终态缺 `finished_at`：用 `created_at` 回填。
4. 旧数据收口后给 `input_hash_version` 设默认值 `1`；约束禁止 active 行使用 NULL 版本，
   直接 SQL 插入 `queued/running` 不能再绕过 v1 唯一键。
5. 00003 已有的重复成功/失败历史不删除；v1 唯一约束只覆盖新契约。
6. `Down` 仅用于一次性/开发库；不能重建旧 active 状态或旧 hash 语义。生产回退用备份/对账。

## 7. 运行与观测

| 参数 | 建议 |
|---|---|
| `batch_size` | 1–20（硬上限 100） |
| `lease_seconds` | 300，大于最坏模型调用时间 |
| `max_attempts` | 3（硬上限 20） |
| reaper | 30–60 秒；`claim` 内置一次 |
| worker_id | 主机名 + 进程号/容器名 |

监控：

- `queued` 积压与最老 `created_at`；
- `running` 且 `claim_expires_at < clock_timestamp()`；
- `stale_input`、`max_attempts_exhausted` 增速；
- `task_tag_links` 的 `classifier_run_id` 数量 / `applied_tag_ids` / 事件集合不一致；
- `input_snapshot` 与 `suggestions` 的保留期限（可能含任务文本）。

排查：先看 run 的 `status/attempt_count/error_code/claim_expires_at`，再比对 `task_tag_links` 与 `task_events.payload.applied_tag_ids`。

## 8. 验证与限制

`tests/db/check_queue.sql` 覆盖：

- 9 个字段、2 个索引、5 个约束、7 个函数存在；
- hash 确定性、内容/列/策略/词表变化、时间戳/位置/标签关联不变化；
- 快照不含原始 `prompt_template/metadata`；v1 键在 active/succeeded/failed 上永久幂等；
- 领取、错误 token、过期重领、达到上限终态失败、失败后不能新建 run；
- stale 任务/策略/归档跳过且无链接/事件；成功结算的链接/run/事件一致；
- applied 必须来自 suggestion，链接 confidence 取自 suggestion；无建议 applied 被拒绝；
- 可重试/不可重试失败；旧 NULL-version 历史保留，v1 重复被拒绝，active NULL-version 直接插入被约束拒绝。

限制：

- 单连接无法证明两个 worker 的 `SKIP LOCKED` 竞争，需 Hub worker 双会话集成测试。
- 时钟回拨/漂移未模拟；租约依赖 `clock_timestamp()`。
- 旧历史升级需在应用 00007 前造数；`check_queue.sql` 本身只覆盖 00007 之后。
- **00007 基线**不做 heartbeat/renew；00008 已提供 `heartbeat_tag_classification_run`，超长模型调用可显式续租，否则必须在 `lease_seconds` 内完成，否则会被回收后 stale/重领。
- 永久 v1 键意味着：同一 hash 已 `failed` 或 `skipped(stale_input)` 后不会自动重跑；恢复原任务内容/策略后也不会产生新 hash，需要修改任一输入或由运维显式处理历史行。

## 9. 常见错误

- **以为 `SKIP LOCKED` 等于幂等**：它只防止两个 worker 同时抢一行；重复入队仍要靠 `(task_id, input_hash)` 唯一键。
- **用状态当逻辑键**：不要因为旧 run 已 `failed` 就新建一条同输入 run；v1 唯一键不允许，也没必要。
- **调用方自带 confidence**：结算只认 `suggestions` 里匹配的建议，手工传高置信度或传未被建议的标签会被拒绝。
- **把 `claim` 当 `renew`**：长模型调用应在租约内完成，或使用 00008 的 `heartbeat_tag_classification_run` 续租；否则会被回收后重领。
- **升级时新旧 worker 混跑**：旧 worker 没有 claim token，必须停掉旧 worker 再启用新版。

## 10. 怎么确认成功

```sql
-- 不应有超时未回收的 running
SELECT count(*) FROM tag_classification_runs
WHERE status = 'running' AND claim_expires_at < clock_timestamp();

-- 同一 (task_id, input_hash) 的 v1 行应唯一
SELECT task_id, input_hash, count(*)
FROM tag_classification_runs
WHERE input_hash_version = 1
GROUP BY 1, 2 HAVING count(*) > 1;
```

两个查询都应返回 0 行；再抽查一条成功的 run，`task_tag_links`、`applied_tag_ids` 与 `task_events.payload.applied_tag_ids` 应完全一致。
