# 同域完整性（00005）

> **一句话总结**：00005 让数据库自己拒绝“A 空间的任务挂到 B 空间的看板”这类跨域引用，而不是等应用层记得检查。
>
> **读完你会知道**：
> 1. 为什么“两个 ID 各自都存在”还不够，必须“属于同一个工作空间”；
> 2. 复合外键、派生列和触发器如何分工；
> 3. 历史脏数据导致迁移失败时，怎么定位和修复。
>
> **适合谁**：改数据库约束、排查跨空间串数据、准备升级到 00005 的开发者。新手先读[核心概念](../guide/core-concepts.md)与[术语表](../guide/glossary.md)。

**生活类比**：坐飞机时，登机牌上只有“座位号”不够，必须同时有“航班号 + 座位号”才允许登机；单独看两个编号都合法，组合起来可能是别的航班。复合外键（composite FK）就是这种“必须成对出现”的编号：它把 `(board_id, workspace_id)` 一起拿去比对，防止任务和看板来自不同空间。普通外键（FK）只查“这个 ID 存不存在”，复合外键还查“这两个 ID 是不是一家人”。

> 对应迁移：`sql/migrations/00005_scope_integrity.sql`。测试：`tests/db/check_scope.sql`。
> 本文只描述 00005 的约束与升级语义；不改变既有 `schema.md` 的表结构说明。

## 1. 目标

工作空间是数据隔离边界，但原 DDL 只有单列外键，无法阻止以下跨域引用：

- 任务卡片挂在 A 看板，却指向 B 看板的列；
- 任务/会话引用另一个工作空间的 worktree、任务、当前会话或租约；
- 任务标签、分类 run 的 policy/task、分类 run 与标签关联的任务互相跨域；
- 审批与消息块不属于同一会话；
- 上下文压缩水位线指向别的会话的消息。

00005 用**派生 scope 键 + 复合外键**把这些关系收敛为数据库可验证的不变量。派生列（derived column）不是手工填的，而是从父行自动带出的 `workspace_id` 这类“归属编号”。历史业务列（board/column/task/tag/policy/session id）一律不改写、不删除。

## 2. 不变量与约束

| 子表 | 约束 | 规则 |
|---|---|---|
| `tasks` | `fk_tasks_board_scope` | `(board_id, workspace_id)` 指向 `task_boards(id, workspace_id)` |
| `tasks` | `fk_tasks_board_column` | `(board_id, column_id)` 指向 `task_columns(board_id, id)` |
| `tasks` | `fk_tasks_worktree_scope` | worktree 与任务同 workspace |
| `tasks` | `fk_tasks_active_session_scope` | 当前会话与任务同 workspace |
| `tasks` | `fk_tasks_active_session_task` | `active_session_id` 对应会话的 `task_id` 必须是该任务 |
| `sessions` | `fk_sessions_worktree_scope` | worktree 与会话同 workspace |
| `sessions` | `fk_sessions_task_scope` | `task_id` 与 `workspace_id` 组合必须存在 |
| `sessions` | `fk_sessions_compacted_message_scope` | `(compacted_up_to_message_id, id)` 指向 `messages(id, session_id)`，即水位线消息属于本会话 |
| `worktrees` | `fk_worktrees_lease_session_scope` | 租约会话与 worktree 同 workspace |
| `message_blocks` | `fk_message_blocks_message_scope` | `(message_id, session_id)` 指向 `messages(id, session_id)` |
| `tool_approvals` | `fk_tool_approvals_block_scope` | 审批与块同 `session_id` |
| `task_tags` | `fk_task_tags_parent_scope` | 父标签与子标签同 workspace |
| `task_tag_links` | `fk_task_tag_links_task_scope` | `(task_id, workspace_id)` 指向任务 |
| `task_tag_links` | `fk_task_tag_links_tag_scope` | 标签与任务同 workspace |
| `task_tag_links` | `fk_task_tag_links_classifier_run_task` | 分类 run 必须属于同一任务 |
| `tag_classification_runs` | `fk_tag_classification_runs_policy_scope` | policy 与 run 同 workspace |
| `tag_classification_runs` | `fk_tag_classification_runs_task_scope` | task 与 run 同 workspace |

派生列：

| 表 | 列 | 来源 |
|---|---|---|
| `tasks` | `workspace_id` | `task_boards.workspace_id` |
| `message_blocks` | `session_id` | `messages.session_id` |
| `task_tag_links` | `workspace_id` | `tasks.workspace_id` |
| `tag_classification_runs` | `workspace_id` | `tasks.workspace_id`（任务侧为准） |

插入时若省略这些派生列，`BEFORE INSERT` 触发器（在插入前自动执行的小函数）会从父行填充；显式写入的值仍由复合外键校验。分类 run 的 policy 与 task 由复合外键同时校验，因此不存在只靠触发器“猜” workspace 的空窗。

以下唯一键作为复合 FK 的引用目标（ID 本身已唯一，只是补齐 scope 列）：

- `task_boards (id, workspace_id)`
- `task_columns (board_id, id)`
- `tasks (id, workspace_id)`
- `sessions (id, workspace_id)`、`sessions (id, task_id)`
- `worktrees (id, workspace_id)`
- `messages (id, session_id)`
- `message_blocks (id, session_id)`
- `task_tags (id, workspace_id)`
- `tag_classification_policies (id, workspace_id)`
- `tag_classification_runs (id, task_id)`（00007 的 `superseded_by` 同任务约束复用）

## 3. 删除与更新语义

三种删除动作先分清：`CASCADE` = 父行没了，子行跟着删；`SET NULL` = 只把引用列清空，保留子行；`RESTRICT` = 有子行就拒绝删父行，逼你先处理。

- 可空引用统一使用 **`ON DELETE SET NULL (column)`**：
  - `tasks.worktree_id` / `tasks.active_session_id`
  - `sessions.worktree_id` / `sessions.task_id`
  - `sessions.compacted_up_to_message_id`
  - `worktrees.lease_session_id`
  - `task_tags.parent_tag_id`
  - `task_tag_links.classifier_run_id`
  
  只清空可空列，不会把 `workspace_id`/`session_id` 这些 NOT NULL scope 列置空。
- 仍需随父行消失的关联使用 `CASCADE`：task↔tag links、run↔policy/task、approval↔block、block↔message。
- `tasks.column_id` 保留 `RESTRICT`：删列前必须先迁移卡片。
- 所有 scope 键的父行更新使用 `ON UPDATE RESTRICT`。跨 workspace 移动 board/column/worktree/policy/session/task 不会被静默级联；需要显式迁移子行或重建对象。允许的同域操作（例如同 workspace 内换列、换看板）在更新后的组合仍满足复合键时通过。

## 4. 升级策略：fail closed

00005 不使用 `NOT VALID` 宽容历史错配。复合 FK 以 PostgreSQL 正常校验创建；若历史数据违反任一不变量：

1. `ALTER TABLE ... ADD CONSTRAINT ...` 抛出 `23503`，错误信息包含具体约束名（例如 `fk_tasks_board_column`）；
2. goose 的迁移事务整体回滚，版本停在 00004；
3. 派生列、触发器、索引都不会残留，原业务行与旧列保持不变；
4. 运维按错误约束修复数据后重跑 `goose up`。

因此升级窗口应停写或接受 `LOCK TABLE ... ACCESS EXCLUSIVE` 的维护窗口；迁移本身不会删除、重写或“猜测修复”历史行。

排查示例（在 00004 上执行，不依赖已回滚的派生列）：

```sql
-- task 的列必须属于同一个 board
SELECT t.id, t.board_id, t.column_id, c.board_id AS column_board
FROM tasks t JOIN task_columns c ON c.id = t.column_id
WHERE c.board_id <> t.board_id;

-- 任务标签必须与任务同 workspace
SELECT l.task_id, l.tag_id, b.workspace_id AS task_ws, g.workspace_id AS tag_ws
FROM task_tag_links l
JOIN tasks t ON t.id = l.task_id
JOIN task_boards b ON b.id = t.board_id
JOIN task_tags g ON g.id = l.tag_id
WHERE g.workspace_id <> b.workspace_id;

-- 审批必须与块同会话
SELECT a.id, a.session_id, m.session_id AS block_session
FROM tool_approvals a JOIN message_blocks mb ON mb.id = a.message_block_id
JOIN messages m ON m.id = mb.message_id
WHERE a.session_id <> m.session_id;

-- 水位线必须属于本会话
SELECT s.id, s.compacted_up_to_message_id, m.session_id AS message_session
FROM sessions s JOIN messages m ON m.id = s.compacted_up_to_message_id
WHERE m.session_id <> s.id;
```

修复方式由业务决定（改引用、归档、或删除确实无效的历史关联）；00005 不做自动纠正。

## 5. 与 00006 / 00007 的关系

- 00005 按版本号先于 00006；00006 的 `session_execution_claim` 必须先写 `sessions.task_id`，再写 `tasks.active_session_id`，否则会被 `fk_tasks_active_session_task` 的即时检查拒绝。这保证不会长期留下“active session 属于别的任务”的状态。
- 00007 在 00005 的 `tag_classification_runs.workspace_id` 和 `task_tag_links.workspace_id` 归属约束内写结果。00005 不处理队列领取与重试。
- 如果测试库已先应用 00006/00007 再补 00005，属于 out-of-order；应重建或使用 goose 的 allow-missing 机制，不要在生产上这样操作。

## 6. 残余边界（未由 00005 强制）

- `sessions.agent_id`、`tasks.assignee_agent_id`、`task_events.actor_agent_id` 允许引用全局（`workspace_id IS NULL`）agent 或同 workspace agent；“全局或同域”无法用单个复合 FK 表达，仍由应用层校验。
- `task_events.from_column_id / to_column_id` 是否属于任务当前看板未在 00005 中约束；事件是 append-only（只追加、不修改）审计，跨看板历史事件可能合法。
- `tag_classification_runs.applied_tag_ids` 是 `UUID[]`（UUID 数组），`suggestions` 是 JSONB，无法用外键逐项校验；写链由 00007 的完成函数与 `task_tag_links` 复核。
- `attachments`、`memories`、`checkpoints`、`agent_delegations` 的 workspace 一致性不属于 00005 范围，需按各自链路单独审计。
- 00005 只保证 worktree / session / task 属于同一 workspace，不强制 `sessions.device_id = worktrees.device_id`，也不强制 `worktrees.lease_device_id = worktrees.device_id`；设备维度由租约函数校验。
- 已存在的合法全局对象（全局 tools/agents）不受影响；本迁移只收紧工作空间内实体之间的引用。

> **2026-12-08 补充（00008）**：上述 `attachments`、`memories`、`checkpoints`、`agent_delegations`、`task_events` 的残余复合外键，以及 `agents`/`tools`/`secrets` 的“同域或全局”触发器校验、`DELETE FROM workspaces` 级联修复与 31 张表 Fail-Closed RLS 已在 `sql/migrations/00008_auth_rls_delegation_hardening.sql` 中补齐（详见 [ADR-0014](../adr/0014-composite-fk-and-rls-isolation.md) 与 `tests/db/check_auth_rls.sql`）。

## 7. 常见错误

- **只修一个 ID**：看到 `23503` 就把外键值改成另一个存在的 ID，可能只是把“跨看板”换成“跨空间”。先确认 `workspace_id` 也一致。
- **用 `NOT VALID` 跳过历史数据**：00005 刻意 fail-closed，不会放过脏数据；跳过校验等于把问题留到线上。
- **迁移中手工改数据**：迁移本身不删除、不重写、不“猜”修复历史行；修复方案由业务确认后再执行。
- **先跑 00006/00007 再补 00005**：这是 out-of-order，测试库应重建，生产不要这样操作。

## 8. 验证

```bash
# 干净库
goose -dir sql/migrations postgres "$DATABASE_URL" up
psql -X -v ON_ERROR_STOP=1 -f tests/db/check_scope.sql

# 历史错配演练（一次性/临时库）
# 先 up-to 4，插入跨看板 task，再 up-to 5：应 23503 失败、版本仍为 4、原行保留；
# 修复该行后重新 up-to 5 通过。
```

`check_scope.sql` 覆盖：目录存在性、派生键、全部跨域插入/更新拒绝、父级 reparent RESTRICT、nullable 删除只清引用列、CASCADE 清理。历史错配的 fail-closed 由迁移升级演练验证；迁移不会静默跳过或改写历史行。

**怎么确认成功**：干净库 `goose up` 后 `check_scope.sql` 无报错；再手工尝试插入一条跨看板任务，应收到 `23503` 且错误信息里能读到具体约束名（如 `fk_tasks_board_column`）。
