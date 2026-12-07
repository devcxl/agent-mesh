# ADR-0013: 统一租约、心跳与启动对账（基于 00006/00007 扩展至全执行体）

- 状态：已采纳
- 日期：2026-12-08
- 关联：[ADR-0003](0003-worktree-lease-fencing.md)、[ADR-0009](0009-task-board-per-workspace.md)、[ADR-0010](0010-workspace-tags-and-classification.md)、[执行生命周期](../database/execution-lifecycle.md)、[分类队列](../database/classification-queue.md)
- 迁移：`sql/migrations/00006_execution_lifecycle.sql`、`00007_classification_queue.sql`、`00008_auth_rls_delegation_hardening.sql`

## 背景

`00006` 已建立 `worktrees`/`sessions`/`tasks` 的租约 CAS、终态不可逆、`NUMERIC(18,6)` 逐消息结算与 `execution_lifecycle_converge`；`00007` 已建立 `tag_classification_runs` 的永久 v1 幂等键、`claim_token` 与 `reap_tag_classification_claims`。但在全系统闭环中仍缺少以下关键拼图：

1. **`agent_delegations`** 无租约/心跳/超时收敛与并行预算预扣（Budget Reservation）；
2. **异步记忆提炼**缺少持久化队列表与死信机制；
3. **`tag_classification_runs`** 缺少长批次心跳函数、`next_retry_at` 退避、`cost_usd`、`auto_apply` 默认 `false` 及人工拒绝反馈表（`task_tag_dismissals`）；
4. **同机进程区分与审批 TOCTOU**：缺少 `lease_owner_id` 区分同机重启前后的新旧进程，审批挂起（10min）与 Worktree 租约（60s）冲突且缺 `expected_git_tree_sha` 校验；
5. **统一启动对账入口**：缺少将 session / 分类队列 / delegation / 记忆队列 / 超时审批 / 幂等键一次性幂等收敛的入口；
6. **看板防死循环与 Soft WIP**：`auto_start_on_ready` + `failure_column: ready` 易造成无限失败重试。

## 决策

在**完整保留 00006 与 00007 契约与函数**的前提下，由 `00008` 统一补齐：

1. **全执行体租约/心跳/收敛矩阵**（统一使用 `clock_timestamp()`）：

   | 实体 | 租约/心跳函数 | 默认 TTL | 过期/失败处置 |
   |---|---|---|---|
   | `worktrees` | `worktree_lease_acquire` / `renew`（00006）+ `lease_owner_id`/`last_heartbeat_at` | 60s | 过期重获递增 `fencing_token`；本地 PID/`flock` + PGID/cgroup v2/Job Objects 强杀 |
   | `sessions` | `session_execution_claim` / `heartbeat` / `finish`（00006）+ `queued` 状态 | 300s 期限 | `execution_lifecycle_converge` 置 `failed`、释放租约与 `active_session_id` |
   | `tag_classification_runs` | `00007` 队列函数 + `heartbeat_tag_classification_run`（00008） | 300s | `reap_tag_classification_claims` 有限次重领，超限置 `failed(max_attempts_exhausted)` |
   | `agent_delegations` | `delegation_lease_heartbeat` / `delegation_lifecycle_converge`（00008） | 60s + `deadline_at` | 可重试退避回 `pending`，否则置 `timed_out` 并自动退还 `reserved_budget_usd` |
   | `memory_extraction_runs` | `claim_memory_extraction_runs` / `reap_memory_extraction_claims`（00008） | 90s | 指数退避回 `queued`，超限入 `dead_letter` |

2. **统一启动与周期对账入口 `hub_startup_reconcile(p_limit, p_lease_grace_seconds)`**
   - 一次调用幂等收敛：`execution_lifecycle_converge`（默认保留 30s 租约宽限避免滚动重启误杀健康会话）、`reap_tag_classification_claims`、`delegation_lifecycle_converge`、`reap_memory_extraction_claims`、超时 `tool_approvals`（→ `expired`）、归属终态会话的 `pending` 审批（→ `cancelled`）、过期 `hub_idempotency_keys`。

3. **审批挂起策略与 TOCTOU 防护**
   - 进入 `waiting_approval` 时释放 `worktrees` 写租约，在 `tool_approvals` 冻结 `checkpoint_id`、`expected_git_tree_sha` 与 `expected_fencing_token`；
   - 并行 `tool_use` 归组至 `approval_batch_id`，全部决断后才唤醒；唤醒后重新抢占租约并比对树 SHA，变更则作废重审；`modified_arguments` 必须重过 schema 与硬策略校验。

4. **预算预扣、幂等键与看板防死循环**
   - `session_budget_reserve` / `session_budget_release` 以 `NUMERIC(18,6)` 原子预扣与退还 `sessions.reserved_budget_usd`；
   - `hub_idempotency_keys` 保障 `builtin/execute` 等控制面写 RPC 重试幂等；
   - `tasks.active_session_id` 增部分唯一索引 `idx_tasks_active_session_unique`；跨列移动按 `column_id` 升序 `SELECT ... FOR UPDATE` 锁列；系统自动流转采用 **Soft WIP**（写 `task_events(wip_override)`）；`auto_start_on_ready` 仅响应人工移入，系统失败回退递增 `auto_retry_count` 并受上限/冷却限制。

5. **分类反馈防回打与运行态字段剥离**
   - `tag_classification_policies.auto_apply` 默认值修正为 `false`，新增 `requests_per_minute`、`monthly_budget_usd`、`consecutive_failures`、`circuit_open_until`；更新 `tag_classification_input_snapshot` 将这 4 个运行态/配额字段从 `policy.hash` 中剥离，避免熔断更新破坏 v1 幂等键；
   - 新增 `task_tag_dismissals`，`complete_tag_classification_run` 自动跳过人工已拒绝的标签；`workspaces.tag_vocab_version` 由触发器自动递增。

## 后果

**正向**
- 与 `00006`/`00007` 完全向后兼容，无重复列或双轨状态机；
- 全部五类长时执行体均具备可观测租约、心跳与有界崩溃自愈。

**代价**
- 节点与 Hub 写 RPC 需透传 `lease_owner_id`/`fencing_token`/`idempotency_key`；
- 审批期间释放 Worktree 租约后若代码被并发修改，模型需重新确认。
