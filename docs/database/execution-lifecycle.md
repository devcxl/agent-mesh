# 执行生命周期契约（00006）

> 权威实现：`sql/migrations/00006_execution_lifecycle.sql`。本文说明该迁移建立的契约、调用方式与运维动作；与 DDL 冲突时以 DDL 为准。
>
> 覆盖范围：Worktree 租约 CAS、会话终态、看板任务崩溃恢复、逐消息幂等结算。执行队列/投递由 00007 负责；00006 不建队列表，也不新增业务表（核心表仍为 27 张）。

## 1. 不变量

| # | 不变量 | 落地 |
|---|---|---|
| 1 | 同一 Worktree 同一时刻至多一个有效租约 | `worktrees.lease_*` + 行锁函数 |
| 2 | 任何新租约 epoch 都递增 `fencing_token`；有效续期不递增 | `worktree_lease_acquire` / `renew` |
| 3 | 有效租约只能续期；过期或易主只能重获并换 epoch | 同上 |
| 4 | 只有 Worktree 宿主设备、且与该 Worktree 绑定的会话能持租约 | 同上 |
| 5 | 会话终态不可复活；新 run 必须用新 session | 触发器 + `failed`/`aborted` 状态 |
| 6 | 任务释放只在 `active_session_id` 仍等于回报会话时生效 | `session_execution_finish` |
| 7 | 终态 + 匹配租约释放 + 匹配任务释放 + 任务事件原子完成 | `session_execution_finish` |
| 8 | 每条消息只结算一次，金额固定 6 位小数；结算后 cost/session/settled_at 不可改 | `messages.settled_at` CAS + 触发器 |
| 9 | 重启按持久化执行期限收敛，不依赖 Hub 内存 | `execution_lifecycle_converge` |

数据库时钟 `clock_timestamp()` 是唯一裁判。数据库只裁决状态和 token，**不物理阻止节点磁盘写入**；节点必须自己在每次写前校验本地 token，续期失败立即自我熔断。

## 2. 数据模型

### 2.1 `sessions`

| 列 | 语义 |
|---|---|
| `execution_started_at` | 本 session 首次开始执行 |
| `execution_deadline_at` | 持久化执行期限；心跳/续租向后推，过期由收敛函数处理 |
| `execution_fencing_token` | 本 session 当前持有的 Worktree epoch |
| `terminal_at` / `terminal_reason` | 终态审计 |

`status` 扩展为 `active` / `waiting_approval` / `paused` / `completed` / `failed` / `aborted` / `archived`；后四者为终态，触发器禁止回到非终态。没有 `execution_timeout_seconds` / `last_heartbeat_at` 列：期限由参数推进，审计足以观测。

### 2.2 `worktrees` 与 `messages`

- 有效租约由 holder、宿主设备、期限及 token 共同判定。正常释放清空 holder、设备与期限，不清零 token；物理删除的例外见 §7。
- `messages.settled_at TIMESTAMPTZ`：非空即已结算。结算用 CAS，不再建账本表。
- 金额跨边界统一 `NUMERIC(18,6)`：`messages.cost_usd`、`sessions.spent_usd/max_budget_usd`、`agents.default_budget_usd`、`agent_delegations.budget_limit_usd/spent_usd`。

### 2.3 迁移时的安全回填（升级前必须停写并排空）

升级前停止新派发，让在途 run 通过**旧版服务**正常完成或取消并核对费用，然后停掉旧 worker 与节点续租。不要在 00005 库上调用 00006 才创建的函数。对升级时仍存在的旧状态：

- 未过期租约：把 `sessions.execution_fencing_token`/期限接管为当前 Worktree 租约，旧 run 可续期；
- 过期或没有期限的租约清空，关联的非终态会话标记到期；无效的宿主/会话绑定也清空，但不能据此推断该会话确实执行过，需与任务认领一起核对；
- `tasks.active_session_id` 与 `sessions.task_id` 不一致：**直接报错阻止升级**，先人工修复归属；
- 有任务历史但无期限的活跃会话：写入过期期限，升级后立即收敛；
- 已终态消息（`status <> 'streaming'`）：标记 `settled_at`，**不重建历史余额**，防止升级后重放翻倍；
- `streaming` 消息保持未结算并输出 `NOTICE` 计数；升级前应由业务将其落为 completed/failed/aborted（或明确作废），再结算/忽略。升级后不得把旧完成回报当新费用。

## 3. Worktree 租约

| 函数 | 用途 | 约束 |
|---|---|---|
| `worktree_lease_acquire(worktree, session, device, expected_token, lease_seconds, timeout_seconds)` | 获取或过期重获 | 只接受空闲/过期；session 未终态、绑定该 Worktree、宿主设备匹配；CAS token |
| `worktree_lease_renew(worktree, session, device, token, lease_seconds, timeout_seconds)` | 续期 | 必须仍是未过期 holder，设备/token/期限全部匹配；过期返回 `lease_expired` |

- 首次获取：`expected_token = NULL`，新 session 获得 `fencing_token + 1`；
- 过期后同会话重获：必须携带旧 token，成功后 `fencing_token + 1`；旧 epoch 的迟到回报会被 `stale_fencing_token` 拒绝；
- 有效租约内同 holder 必须用 `renew`，`acquire` 返回 `lease_held`；
- `p_lease_seconds` / `p_execution_timeout_seconds` 等必填参数显式 NULL 会被拒绝（不会因 SQL NULL 比较产生无期限租约）；
- 释放由 `session_execution_finish` 完成（terminal/aborted）；释放条件为 holder、设备、epoch 全部匹配，token 保留；
- 常见拒绝：`lease_held`、`session_worktree_mismatch`、`not_worktree_host`、`stale_fencing_token`、`lease_expired`、`execution_expired`。

节点侧：20 秒续期；每次文件写入 / Shell / Git 提交前校验本地 token；续期或校验失败立即取消当前 run。

## 4. 会话执行与任务

```sql
-- 任务认领（00005 复合 FK：先写 sessions.task_id，再写 tasks.active_session_id）
SELECT * FROM session_execution_claim(:task, :session, :device, 300);

-- 心跳：无期限时开始执行，有期限时后推；期限已过拒绝
SELECT * FROM session_execution_heartbeat(:session, :device, 300);

-- 终态：epoch 可选；携带后旧代回报被拒绝
SELECT * FROM session_execution_finish(:session, 'completed', :reason, :device, :epoch);
```

- 认领校验同工作空间、未归档、`active_session_id IS NULL`；同 session 重复认领返回 `already_claimed`，不同 session 返回 `task_busy`。WIP 仍由 Hub 校验。
- 终态若 session 已终态，返回 `already_terminal`，不释放、不写事件；若 epoch 不匹配，返回 `stale_fencing_token`，不终止当前代。
- **节点调用**（`p_actor_device_id` 非空）且 session 有 epoch 时，必须同时携带匹配 epoch；缺省返回 `epoch_required`，不能传 NULL 绕过。系统收敛（actor 为空）可省略 epoch。
- 任务释放条件：`tasks.active_session_id = 回报 session`。旧 run 迟到/重复回报不会清空新 run 的认领，也不会生成第二条任务事件。
- 任务事件使用现有 `task_events(session_completed/session_failed/session_aborted)`；不新增会话事件表。

## 5. 崩溃恢复与重启收敛

`execution_lifecycle_converge(p_limit DEFAULT 100, p_lease_grace_seconds DEFAULT 30)` 幂等、`SKIP LOCKED`，Hub 启动与周期巡检调用：

| 阶段 | 条件 | 动作 |
|---|---|---|
| 1 | 非终态、已开始、`execution_deadline_at <= now()`，或租约过期超过宽限 | `failed` + 匹配租约/任务释放 + task event |
| 2 | `tasks.active_session_id` 指向已终态 session | 条件清空认领并写 task event |
| 3 | 终态 session 仍悬挂租约（旧版本未释放） | epoch 匹配时清空租约元组 |

返回逐行动作，便于日志与指标。重复执行不会重复写事件。

## 6. 逐消息幂等结算

```sql
SELECT * FROM message_cost_settle(:message_id, :expected_cost);
```

- 先锁 session 再锁 message；`streaming` 拒绝（`message_not_final`）；
- `expected_cost` 必须等于 `messages.cost_usd` 的 6 位值；不一致返回 `cost_mismatch`，不标记、不累加；
- `settled_at IS NULL` 时才执行 `UPDATE ... SET settled_at`；成功后 `sessions.spent_usd += cost`；
- 重复调用返回 `already_settled` / `applied = false`，不重复计费；
- 触发器在 `settled_at` 非空后禁止清空标记、修改 `cost_usd` 或 `session_id`，保证结算可验证；
- 迁移时已终态消息已被标记，升级后的重放不会翻倍；历史余额保持升级前值，需按消息账目核对，不能重算覆盖。

预算熔断读 `max_budget_usd` / `spent_usd`，不扫 JSONB。

## 7. 兼容与删除

- **00005**：`session_execution_claim` 先写 `sessions.task_id` 再写 `tasks.active_session_id`，满足即时复合 FK `fk_tasks_active_session_task`；租约写入满足 `fk_worktrees_lease_session_scope`。
- **00007 队列**：本迁移不建表/不创建 claim token；worker 必须调用本文函数，不得直接 UPDATE 这些字段。
- 没有新增表：`session_events`、`message_cost_ledger` 均不存在。任务审计在 `task_events`，执行审计在 `sessions` 终态字段与 `messages.settled_at`。
- **租约外键与物理删除**：沿用 00001 的 `worktrees.lease_session_id → sessions ON DELETE SET NULL`。删除持有会话时只会清空 `lease_session_id`，`lease_device_id`/`lease_expires_at` 可能残留为惰性元组；00006 刻意不新增 lease tuple CHECK，避免 SET NULL 只清一列导致删除会话失败。下一次 acquire 会把 holder 为空视为空闲并覆盖整租约；删除前仍建议先 `session_execution_finish` 正常释放。
- 物理删除会话/消息会丢失审计与结算标记；业务优先软删除，物理 DELETE 需显式运维。

## 8. 运维与诊断

```sql
-- Hub 启动/周期收敛
SELECT * FROM execution_lifecycle_converge(200, 30);

-- 当前租约
SELECT w.id, w.lease_session_id, w.fencing_token, w.lease_expires_at,
       s.status, s.execution_deadline_at, s.execution_fencing_token
FROM worktrees w LEFT JOIN sessions s ON s.id = w.lease_session_id
WHERE w.lease_session_id IS NOT NULL ORDER BY w.lease_expires_at;

-- 过期未收敛执行
SELECT id, status, execution_deadline_at FROM sessions
WHERE status IN ('active','waiting_approval','paused')
  AND execution_deadline_at <= clock_timestamp() ORDER BY execution_deadline_at;

-- 未结算消息（含升级遗留 streaming）
SELECT session_id, count(*) FROM messages WHERE settled_at IS NULL GROUP BY session_id;
```

## 9. 已知边界与风险

- 数据库不提供跨数据库/文件系统的物理 fencing；节点绕过 Hub 直接写盘不受保护，必须依赖节点本地校验与熔断。
- 默认租约 60s、执行期限 300s；长工具调用必须持续续期。
- 升级必须停写：回填只处理能明确归属的活跃租约，过期租约与有任务无期限的会话会被立即收敛；streaming 消息需人工/业务收口。
- Down 不静默改写失败记录或窄化金额：存在 `failed/aborted` 会话、`session_aborted` 事件或 6 位精度信息时显式失败，按备份/对账恢复。
- `sessions.spent_usd` 是消息结算的累加缓存；禁止绕过 `message_cost_settle` 直接改。
- 高并发租约竞争按 Worktree 串行化（行锁），这是正确性成本。

## 10. 测试

```bash
goose -dir sql/migrations postgres "$DATABASE_URL" up
psql -X -v ON_ERROR_STOP=1 -f tests/db/check_execution.sql
```

测试在完整迁移后的空库事务内造数并断言：CAS token、过期重获递增、holder/host 拒绝、终态/epoch 与匹配释放、重复回报不碰新 run、期限崩溃收敛、孤儿认领与悬挂租约清理、逐消息 6 位幂等结算、27 表约束；结束 `ROLLBACK`，可重复执行。
