# ADR-0014: 全量复合外键 + 不变量触发器 + PostgreSQL RLS 双层防串数据

- 状态：已采纳
- 日期：2026-12-08
- 关联：[ADR-0006](0006-object-storage-direct-transfer.md)、[ADR-0012](0012-identity-rbac-and-hub-llm-proxy.md)、[同域完整性](../database/scope-integrity.md)、[数据库设计](../database/schema.md)
- 迁移：`sql/migrations/00005_scope_integrity.sql`、`00008_auth_rls_delegation_hardening.sql`

## 背景

`00005` 已为看板、标签、审批与压缩水位线建立了 17 条核心复合外键，但在 [scope-integrity.md §6](../database/scope-integrity.md#6-残余边界未由-00005-强制) 中仍有四类残余风险：

1. `attachments`、`checkpoints`、`agent_delegations`、`memories`、`task_columns`、`task_events`、`messages` 尚未补齐跨实体复合外键；
2. `agents`、`tools`、`secrets`、`memories` 允许全局行（`workspace_id IS NULL`），单条复合外键无法表达「同空间 OR 全局」；
3. `ON DELETE RESTRICT`（`tasks.column_id`、`fk_tasks_board_column`、`sessions.agent_id`、`agent_delegations.*_agent_id`）会阻断 `DELETE FROM workspaces` 整域级联；
4. 缺少数据库引擎级 **Row-Level Security（RLS）** 防护，且 `attachments` 全局按 `sha256` 去重存在跨空间侧信道与 GC 误删共享对象风险。

## 决策

在**完整保留 00005 全部 17 条复合外键、11 个复合唯一键与自动填充触发器**的前提下，由 `00008` 构建三层防串数据体系：

1. **第一层：补齐全部残余复合外键**
   - 为 `task_columns`、`task_events`、`messages`、`message_blocks`、`tool_approvals`、`checkpoints` 补齐派生 `workspace_id` 列及沿用 `00005` 风格的 `BEFORE INSERT WHEN (NEW.workspace_id IS NULL)` 自动填充触发器；
   - 补齐 `task_columns`、`tasks.parent_task_id`、`task_events`、`task_dependencies`、`task_tag_dismissals`、`sessions.parent_session_id/head_message_id`、`messages`、`message_blocks`、`attachments`、`tool_approvals`、`checkpoints`、`agent_delegations`、`memories.source_message_id`、`memory_extraction_runs` 全部复合外键（可空列统一 `ON DELETE SET NULL (<col>)`）；
   - 将阻断 `DELETE FROM workspaces` 的 `RESTRICT` 改为 `ON DELETE NO ACTION`（语句结束校验：单删被引用的列/Agent 仍报错，整空间级联删除正常通过）。

2. **第二层：不变量触发器（不可变性 + 可全局作用域 + 防环）**
   - `forbid_workspace_id_change()`（`AFTER UPDATE`、`z_trg_*` 命名以确保 `00005` 的 `RI_ConstraintTrigger_*` 优先返回精确外键名）阻止任何行创建后修改 `workspace_id`；
   - `trg_validate_nullable_ws_refs()` 校验指向 `agents`/`tools`/`secrets` 的引用满足 `target.workspace_id IS NULL OR target.workspace_id = row.workspace_id`，并禁止全局表（`devices`/`device_endpoints`/`model_providers`）引用私有工作空间 `secrets`；
   - `prevent_parent_cycle()` 与 `prevent_task_dependency_cycle()` 防止 `task_tags`、`tasks`、`memories` 与 `task_dependencies` 成环。

3. **第三层：Fail-Closed PostgreSQL RLS（31 张租户/用户表）**
   - Hub 业务连接池使用非 superuser、`NOBYPASSRLS` 角色（`agent_mesh_app`），全部 31 张表启用 `ENABLE + FORCE ROW LEVEL SECURITY`；
   - 每事务开头通过 `set_config(..., true)`（`SET LOCAL`）注入 `app.current_user_id` / `app.current_device_id` / `app.current_workspace_id`（内部后台 Reaper/Worker 走 `app.rls_mode = 'system'`，严禁透传用户输入）；
   - **默认拒绝**：遗漏设置任何 GUC 返回 0 行并拒绝写入；`viewer` 与 `read_only` 设备在 DB 层禁写；`workspace_members` 采用 `user_id = app_current_user_id()` 无自递归策略；全局 `tools`/`agents`/`memories` 行仅可读；`secrets` 仅 `system` 或工作空间 `owner`/`admin` 可访问；
   - 跨空间只读聚合（如待审批收件箱）允许仅设 `app.current_user_id`（不设 `workspace_id`），但**所有写操作必须显式指定 `workspace_id`**。

4. **按工作空间隔离的对象存储引用计数**
   - 新增 `storage_objects`（路径 `workspaces/<workspace_id>/blobs/<sha256>`），触发器 `sync_storage_object_ref_count()` 自动维护 `ref_count` 与 `gc_status`（`active`/`pending_delete`/`deleted`）；`attachments` 新增 `upload_status` 上传确认状态机。

## 后果

**正向**
- 即使应用层 SQL 漏写 `WHERE workspace_id = $1` 或传入跨空间 UUID，数据库引擎层仍直接拦截；
- 物理删工作空间不再因 `RESTRICT` 级联顺序报错；对象存储 GC 不再误删共享对象；
- CI 中 `tests/db/check_auth_rls.sql` 使用临时 `NOBYPASSRLS` 角色对真实 PostgreSQL 16 验证全部 RLS 策略。

**代价**
- 所有 `pgx/v5` 业务查询必须经统一 `WithScopeTx` 包装器在事务内注入 `SET LOCAL`（禁止裸连接查询）。
