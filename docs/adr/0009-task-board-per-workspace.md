# ADR-0009: 每个工作空间一个任务看板，任务与会话联动

- 状态：已采纳
- 日期：2026-12-03
- 关联：[数据库设计](../database/schema.md)、[桌面端设计](../architecture/desktop.md)、[运行时链路](../architecture/runtime-flows.md)

## 背景

原 V1 砍掉了定时任务相关表，也没有任务管理实体。实际使用中，「每个工作空间关联一个任务管理看板」是桌面端的主入口：

- 用户需要先规划任务（Backlog / Ready），再让 Agent 执行；
- 卡片必须能关联到具体 Worktree 与执行会话，并保留执行历史；
- 看板需要可配置列、WIP 上限、优先级、标签与活动时间线；
- 拖拽排序要稳定，不能因并发移动产生重复位置。

## 决策

新增 4 张表，并扩展 `sessions`：

1. **`task_boards`**：`workspace_id UNIQUE`，V1 每个工作空间恰好一个看板；`automation JSONB` 存自动流转策略；
2. **`task_columns`**：列名、`category`（backlog/ready/active/review/done）、`position`、`wip_limit`、`is_default`（部分唯一索引保证每板一个默认列）；
3. **`tasks`**：卡片主体，字段含 `priority`、`position`（NUMERIC 中点插入）、`labels TEXT[]`、`assignee_agent_id`、`worktree_id`、`active_session_id`、`due_at`、`metadata`、`archived_at`；
4. **`task_events`**：Append-only 活动时间线（创建、移动、指派、会话开始/等待审批/完成/失败、归档），用于审计与 UI 回放；
5. **`sessions.task_id`**：保留任务执行历史（一个任务可多次执行）；`tasks.active_session_id` 指向当前执行会话。

任务执行采用**原子认领**，不使用基于 `sessions.status` 的部分唯一索引（避免重蹈 ADR-0003 的崩溃死锁）：

```sql
UPDATE tasks
SET active_session_id = $1
WHERE id = $2 AND active_session_id IS NULL AND archived_at IS NULL
RETURNING id;
```

会话进入终态（completed / failed / aborted）时，Hub 清空 `active_session_id`，写入 `task_events`，并按 `task_boards.automation` 自动流转列（如完成 → `review`，失败 → `ready`）。WIP 上限由 Hub 在移动事务中硬校验。

## 后果

**正向**

- 看板成为工作空间的默认入口，任务、会话、Worktree、Checkpoint 形成闭环；
- 任务执行历史与活动时间线完整可审计；
- 列与 WIP 可配置，适配不同团队流程；
- 后续扩展多看板只需放宽 `task_boards.workspace_id` 唯一约束。

**代价**

- 数据库从 19 张表增至 23 张；
- 新增看板实时事件频道与桌面端状态机；
- 自动流转策略需要产品规则细化（哪些列允许自动进入、失败是否回退）；
- 拖拽位置使用 `NUMERIC` 中点插入，长时间高频拖拽需定期重排（后台作业）。

## 备选方案

| 方案 | 否决原因 |
|---|---|
| 复用 `scheduled_jobs` 表 | 语义不符，任务不是定时调度 |
| 看板状态仅存 JSONB | 无法索引、无法做 WIP 校验与活动审计 |
| 每工作空间多看板 | V1 复杂度不必要，唯一约束可后续放宽 |
| 任务直接内嵌在会话标题 | 无法支持规划阶段（尚无会话的卡片） |
