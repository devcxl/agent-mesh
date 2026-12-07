# ADR-0003: Worktree 租约锁 + Fencing Token 取代静态互斥索引

- 状态：已采纳
- 日期：2026-12-03
- 关联：[Node 设计](../architecture/node.md)、[数据库设计](../database/schema.md)

## 背景

早期方案用部分唯一索引约束「同一 Worktree 同时只有一个活跃会话」：

```sql
CREATE UNIQUE INDEX ... ON sessions (worktree_id)
WHERE status IN ('active', 'waiting_approval') AND worktree_id IS NOT NULL;
```

评审发现该方案存在致命死锁：`agent-node` 断电、OOM 被 `kill -9`、笔记本合盖后，数据库中的会话永远停留在 `active`，该 Worktree 被永久锁死，没有任何自动恢复机制。

## 决策

在 `worktrees` 上引入**租约锁（Lease）+ Fencing Token**：

- 会话接管目录前原子抢占 60 秒租约（`lease_session_id` / `lease_device_id` / `lease_expires_at`）；
- 后台每 20 秒续期一次；
- 每次易主时 `fencing_token` 自增；节点在每次文件写入、Shell 执行、Git 提交前校验本地 token 与最新续期结果一致；
- 续期失败（网络中断或被抢占）立即 `context.CancelFunc` 自我熔断，禁止继续写入；
- 节点崩溃后租约 60 秒自动过期，其他会话可重新抢占。

核心 SQL（原子条件更新）：

```sql
UPDATE worktrees
SET lease_session_id = $1,
    lease_device_id  = $2,
    lease_expires_at = now() + interval '60 seconds',
    fencing_token    = CASE WHEN lease_session_id = $1 THEN fencing_token ELSE fencing_token + 1 END
WHERE id = $3
  AND status = 'active'
  AND (lease_session_id IS NULL OR lease_expires_at < now() OR lease_session_id = $1)
RETURNING fencing_token, lease_expires_at;
```

## 后果

**正向**

- 进程崩溃/断网不再永久死锁目录，最坏 60 秒后自愈；
- Fencing Token 防止「旧持有者恢复后继续写入」的脑裂；
- 锁状态可观测（可直接查询 `lease_expires_at`）。

**代价**

- 抢占存在最长 60 秒等待窗口（可通过调小 TTL/续期间隔权衡）；
- 节点必须实现租约续期与写前 token 校验，增加少量复杂度；
- 依赖数据库时钟（`now()`）而不是节点本地时钟，避免时钟漂移问题。

## 备选方案

| 方案 | 否决原因 |
|---|---|
| 部分唯一索引（静态互斥） | 崩溃即永久死锁，无超时恢复 |
| 节点本地文件锁（flock） | 跨设备不可见，Hub 侧无法裁决 |
| 分布式锁服务（Redis/etcd） | 引入额外基础设施，PostgreSQL 条件更新已足够 |

## 状态变更（2026-12-03）：权威 SQL 迁移至 00006 数据库函数

ADR-0003 的决策继续有效（Lease + Fencing Token + 60s TTL / 20s 续期），但正文「核心 SQL」示例仅保留为设计背景，**不再是权威实现**，且示例中的 `CASE WHEN lease_session_id = $1 THEN fencing_token ELSE fencing_token + 1 END` 无法区分「有效续期」与「过期后同会话重获」，会漏掉过期重获的 token 递增。自 `sql/migrations/00006_execution_lifecycle.sql` 起，运行时权威 SQL 为：

- `worktree_lease_acquire`：只接受空闲或已过期租约；任何新 epoch（含过期后同会话重获）递增 `fencing_token`；有效租约内必须走续期；
- `worktree_lease_renew`：只接受仍持有未过期租约的 session + 宿主设备 + 匹配 CAS token；过期必须重获换 epoch；
- `session_execution_finish`：终态成功时原子释放匹配的租约（token 匹配才释放，释放不清零 token）。

补充约束：租约只能由 Worktree 宿主设备、且与该 Worktree 绑定的会话持有；`sessions.execution_fencing_token` 持久化当前 epoch。数据库只裁决状态与 token，不物理阻止磁盘写入；节点必须在写入前校验本地 token，续期/校验失败即自我熔断。完整契约见 [执行生命周期](../database/execution-lifecycle.md)。

## 状态变更（2026-12-08）：00008 补齐进程实例标识、审批释放与全执行体对账

由 [ADR-0013](0013-unified-lease-heartbeat-and-reconciliation.md) 与 `sql/migrations/00008_auth_rls_delegation_hardening.sql` 扩展：

- `worktrees` / `sessions` 增补 `lease_owner_id`（节点进程实例 UUID）与 `last_heartbeat_at`；本地配合 PID/`flock` 与 PGID/cgroup v2（Windows Job Objects）进程树强杀；
- 审批挂起期间释放 Worktree 写租约，唤醒前通过 `tool_approvals.expected_git_tree_sha` 防 TOCTOU；
- 租约/心跳/收敛机制推广至 `agent_delegations` 与 `memory_extraction_runs`，统一经 `hub_startup_reconcile` 对账。
