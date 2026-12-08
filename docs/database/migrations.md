# 数据库升级与恢复

**适用范围：** PostgreSQL 16+，已安装可用的 `vector` 和 `pg_trgm` 扩展。迁移账号要能创建扩展及修改 Schema；不要把迁移账号交给 Hub、Node 或桌面端。以下命令使用本地配置的连接信息，不要把带口令的 URL 写进脚本或日志。

**当前迁移版本：10**（对应 `00010_tag_dismissals_proposed_name.sql`）。

## 选择升级路径

| 起点 | 操作 |
|---|---|
| 空库 | 使用 CI 同版本的 goose，按顺序 `up`。不要用 `psql` 拼接迁移文件代替 goose 版本管理。 |
| goose 已记录的旧版本 | 先在备份副本演练，再停写升级。每个版本独立提交；后一个迁移失败并不撤销已成功的前一个。 |
| 用 `psql` 手工创建、没有可信迁移历史 | **不要直接 `goose up`，也不要猜测或手填版本号。** 先比对 schema dump、约束和数据，确认实际版本；无法确认时，在新库执行正式迁移并单独验证数据导入，再切换。 |

1. 备份数据库并在隔离实例恢复一次。保留独立备份的 KEK 和与快照匹配的对象存储数据；只有 SQL dump 不能恢复加密凭证或附件本体。
2. 暂停 Hub 写入、任务派发、分类 worker 和节点续租。新旧客户端的租约、结算和队列协议不能混用；数据库迁移成功并不表示旧客户端仍然安全。先让在途工作完成或可核对地取消，保存待处理任务与预算余额。
3. 在副本执行 `goose -dir sql/migrations postgres "$DATABASE_URL" status`，检查起点，再执行 `goose -dir sql/migrations postgres "$DATABASE_URL" up`。确认最终版本与此次发布一致。
4. 比对迁移前后各工作空间的任务、标签关联、分类记录、会话和金额。不在生产库执行 `tests/db` 的造数脚本。确认旧认领能够恢复、消息重放不会重复计费后，再启用新版 Hub 和 worker。

## 带数据升级的特殊情况

- **00002 → 00003：** 回填以任务所在看板的工作空间区分同名标签，重复的同一标签只需一条关联。超过 `task_tags.name` 长度等不可无损映射的数据，应在升级前由业务决定如何处理，而不是静默截断。如果旧版 `00003` 已经删掉 `tasks.labels`，更新迁移文件不会找回这些值；只能从旧备份核对并恢复。
- **端点退役：** 先列出引用端点的 `model_providers`，迁移供应商到其他端点，或确认备用 `base_url` 后解除绑定，再删除端点。删除宿主设备也会尝试级联删除其端点；同一前置条件适用。
- **数据归属：** 分别合法的两个 ID 不代表组合合法。旧数据若存在跨看板的卡片、跨工作空间的标签、引用其他会话的审批或摘要，不要自动改归属。先保留原记录并查明业务来源，在维护窗口修复，再重试迁移。
- **金额与在途执行：** 增加金额精度不会自动找回历史四位小数累计时舍掉的金额。以原始消息账目核对余额，不能将旧的完成回报当作新费用重放；重启核对依据是持久化领取期限和当前持有者，不是「进程曾离线」。
- **旧分类任务：** 旧 `queued/running` 行没有可复核的输入快照或领取 token。00007 保留这些行，标为 `skipped`、原因 `legacy_queue_requires_reentry`；升级完成后，按任务当前内容和策略显式重新入队。若需要把未完成任务全部补齐，不要只等待下一次任务更新。
- **00007 → 00008（RBAC / RLS / 残余复合外键）：** 新增 10 张表（总计 37 表）并回填 `task_columns`/`task_events`/`messages`/`message_blocks`/`tool_approvals`/`checkpoints` 的 `workspace_id`；若历史数据存在跨空间 `checkpoints`/`attachments`/`agent_delegations`/`memories` 引用，迁移会 fail-closed 回滚。升级后 Hub 业务连接池须切换为非 superuser、`NOBYPASSRLS` 角色（如 `agent_mesh_app`）并在每事务开头通过 `SET LOCAL` 注入 RLS 上下文；首次启用账号体系需运行 `agent-hub bootstrap` 创建初始 `owner` 并关联既有工作空间。
- **00008 → 00009（RLS 助手函数递归修复）：** 将 `app_can_read_workspace` / `app_can_write_workspace` / `app_is_workspace_admin` 改为 `SECURITY DEFINER`，消除策略与助手互相回调导致的 54001 递归；不建表、不改业务字段。**必须使用拥有超级用户或 `BYPASSRLS` 的迁移角色执行**（本项目为 `agent_mesh`），否则 `FORCE ROW LEVEL SECURITY` 仍作用于函数体，递归会复现。应用角色（`agent_mesh_app`）权限不变。详见 [schema.md §11](schema.md#11-00009-rls-助手函数递归修复表结构不变)。
- **00009 → 00010（拟新增标签 dismiss）：** `task_tag_dismissals.tag_id` 改为可空并新增 `proposed_name`，二者恰好一个有效；旧 `(task_id, tag_id)` 唯一性改为部分唯一索引，新增 `(task_id, lower(proposed_name))` 部分唯一索引。对现有 `tag_id` 拒绝记录无数据迁移，RLS/复合外键不变。**Down 会删除 `tag_id IS NULL` 的提案名拒绝记录**后再恢复非空主键；若这些记录仍需保留，回滚前先导出。

若演练失败，保留失败版本、约束名和受影响的记录数，不记录消息内容、凭证或分类输入。发布失败且新版尚未对外写入时，可切回升级前的完整备份和配套旧版服务；已有新业务写入时须先对账迁移，不能直接回退快照或用 `goose down` 当作数据恢复。
