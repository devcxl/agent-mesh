# 数据库升级与恢复

> **一句话总结**：这份手册教你在版本升级时按顺序“打补丁”，并在升级失败时安全地退回备份，而不是把生产库当成试验田。
>
> **读完你会知道**：
> 1. 空库、旧版本库、手工建的库分别该怎么升级；
> 2. 升级前要停哪些写入、备份什么、怎么核对数据；
> 3. 哪些迁移带数据转换、失败时如何回滚。
>
> **适合谁**：负责发布和数据库运维的工程师。新手先读[核心概念](../guide/core-concepts.md)与[术语表](../guide/glossary.md)。

**生活类比**：迁移（migration）像游戏版本更新包，`00001`、`00002`……必须按顺序安装，不能跳包，也不能把两个包的内容混在一起手写。`goose` 是负责记录“已经装到第几包”的安装器。回滚（rollback）像读档，但正式环境更可靠的是“回到升级前的完整备份 + 对账”，不要用 `goose down` 当数据恢复工具。

**适用范围：** PostgreSQL 16+，已安装可用的 `vector`（pgvector，向量检索）和 `pg_trgm`（三元组模糊匹配）扩展。迁移账号要能创建扩展及修改 Schema（表结构）；不要把迁移账号交给 Hub、Node 或桌面端。以下命令使用本地配置的连接信息，不要把带口令的 URL 写进脚本或日志。

**当前迁移版本：27（schema v27）**，覆盖 `00001`~`00027`；`00017` 是刻意保留的空号。共 45 张核心表 / 41 张 FORCE RLS 表（`00026`/`00027` 仅替换数据库函数，不新增表）。

## 选择升级路径

| 起点 | 操作 |
|---|---|
| 空库 | 使用 CI 同版本的 goose，按顺序 `up`。不要用 `psql` 拼接迁移文件代替 goose 版本管理。 |
| goose 已记录的旧版本 | 先在备份副本演练，再停写升级。每个版本独立提交；后一个迁移失败并不撤销已成功的前一个。 |
| 用 `psql` 手工创建、没有可信迁移历史 | **不要直接 `goose up`，也不要猜测或手填版本号。** 先比对 schema dump、约束和数据，确认实际版本；无法确认时，在新库执行正式迁移并单独验证数据导入，再切换。 |

1. 备份数据库并在隔离实例恢复一次。保留独立备份的 KEK（Key Encryption Key，用来解开 `secrets` 密文的主密钥）和与快照匹配的对象存储数据；只有 SQL dump 不能恢复加密凭证或附件本体。
2. 暂停 Hub 写入、任务派发、分类 worker 和节点续租。新旧客户端的租约、结算和队列协议不能混用；数据库迁移成功并不表示旧客户端仍然安全。先让在途工作完成或可核对地取消，保存待处理任务与预算余额。
3. 在副本执行 `goose -dir sql/migrations postgres "$DATABASE_URL" status`，检查起点，再执行 `goose -dir sql/migrations postgres "$DATABASE_URL" up`。确认最终版本与此次发布一致。
4. 比对迁移前后各工作空间的任务、标签关联、分类记录、会话和金额。不在生产库执行 `tests/db` 的造数脚本。确认旧认领能够恢复、消息重放不会重复计费后，再启用新版 Hub 和 worker。

## 常见错误

- **把 `goose down` 当恢复**：它只撤销迁移脚本，不会找回迁移期间写入或删掉的数据；生产回退用完整备份 + 对账。
- **手工改版本号**：没有可信迁移历史时猜版本，会让后续迁移在错误结构上执行；先比对 schema dump、约束和数据。
- **迁移账号复用业务账号**：迁移账号能改 Schema，业务账号应受 RLS 限制，二者权限必须分开。
- **只看“命令成功”就放量**：还要核对工作空间、任务、标签关联、会话和金额，确认旧客户端协议已排空。

## 带数据升级的特殊情况

- **00002 → 00003：** 回填以任务所在看板的工作空间区分同名标签，重复的同一标签只需一条关联。超过 `task_tags.name` 长度等不可无损映射的数据，应在升级前由业务决定如何处理，而不是静默截断。如果旧版 `00003` 已经删掉 `tasks.labels`，更新迁移文件不会找回这些值；只能从旧备份核对并恢复。
- **端点退役：** 先列出引用端点的 `model_providers`，迁移供应商到其他端点，或确认备用 `base_url` 后解除绑定，再删除端点。删除宿主设备也会尝试级联删除其端点；同一前置条件适用。
- **数据归属：** 分别合法的两个 ID 不代表组合合法。旧数据若存在跨看板的卡片、跨工作空间的标签、引用其他会话的审批或摘要，不要自动改归属。先保留原记录并查明业务来源，在维护窗口修复，再重试迁移。
- **金额与在途执行：** 增加金额精度不会自动找回历史四位小数累计时舍掉的金额。以原始消息账目核对余额，不能将旧的完成回报当作新费用重放；重启核对依据是持久化领取期限和当前持有者，不是「进程曾离线」。
- **旧分类任务：** 旧 `queued/running` 行没有可复核的输入快照或领取 token。00007 保留这些行，标为 `skipped`、原因 `legacy_queue_requires_reentry`；升级完成后，按任务当前内容和策略显式重新入队。若需要把未完成任务全部补齐，不要只等待下一次任务更新。
- **00007 → 00008（RBAC / RLS / 残余复合外键）：** 新增 10 张表（总计 37 表）并回填 `task_columns`/`task_events`/`messages`/`message_blocks`/`tool_approvals`/`checkpoints` 的 `workspace_id`；若历史数据存在跨空间 `checkpoints`/`attachments`/`agent_delegations`/`memories` 引用，迁移会 fail-closed 回滚（RLS = 行级安全，数据库按当前用户/空间自动过滤行；fail-closed = 宁可拒绝也不放过脏数据）。升级后 Hub 业务连接池须切换为非 superuser、`NOBYPASSRLS` 角色（如 `agent_mesh_app`）并在每事务开头通过 `SET LOCAL` 注入 RLS 上下文；首次启用账号体系需运行 `agent-hub bootstrap` 创建初始 `owner` 并关联既有工作空间。
- **00008 → 00009（RLS 助手函数递归修复）：** 将 `app_can_read_workspace` / `app_can_write_workspace` / `app_is_workspace_admin` 改为 `SECURITY DEFINER`，消除策略与助手互相回调导致的 54001 递归；不建表、不改业务字段。**必须使用拥有超级用户或 `BYPASSRLS` 的迁移角色执行**（本项目为 `agent_mesh`），否则 `FORCE ROW LEVEL SECURITY` 仍作用于函数体，递归会复现。应用角色（`agent_mesh_app`）权限不变。详见 [schema.md §11](schema.md#11-00009-rls-助手函数递归修复表结构不变)。
- **00009 → 00010（拟新增标签 dismiss）：** `task_tag_dismissals.tag_id` 改为可空并新增 `proposed_name`，二者恰好一个有效；旧 `(task_id, tag_id)` 唯一性改为部分唯一索引，新增 `(task_id, lower(proposed_name))` 部分唯一索引。对现有 `tag_id` 拒绝记录无数据迁移，RLS/复合外键不变。**Down 会删除 `tag_id IS NULL` 的提案名拒绝记录**后再恢复非空主键；若这些记录仍需保留，回滚前先导出。
- **00013 Passkey：** 新增 `passkey_credentials` / `passkey_challenges`；无数据回填。
- **00014 多轮会话：** 新增 `waiting_input` 状态与 `sessions.pending_turn_at`、租约提升/对账函数变更；有 `waiting_input` 会话时 `00014 down` 会拒绝。
- **00016 统一启动：** 新增 `uq_sessions_open_task` 部分唯一索引；同一 task 若已存在多个未关闭会话，迁移会 fail loudly 中止。先人工确认并关闭/迁移重复会话，不要直接删数据。
- **00018–00020 历史与观测：** 新增 `notification_deliveries`、`audit_events`（含 `task_events`/`tool_approvals` 回填与脱敏、去重）与 `usage_period_snapshots`。`00019` 回填会读取历史审批/任务事件并在日志中避免原文泄露；升级前确认真实历史数据可被脱敏记录。
- **00021 嵌入状态：** 为 `memories` 增加 `embedding_status`/脱敏 error/attempted-at 与活动行回填/模型索引。
- **00022–00024 审批连续性与执行声明（schema v24）：** 新增 `approval_waiters`（`00022`）、`approval_execution_claims`（`00023`）；`00024` 增加 `authorized` 状态、完成一致性 CHECK、同域复合外键、唯一目标与 `(session_id, status)` 索引，不新增表/策略。`00022`/`00023` 在迁移时若 `agent_mesh_app` 已存在会条件授予 DML；否则按自托管指南重新 GRANT 并验证 `SELECT/INSERT/UPDATE/DELETE`。
  - **部署顺序：** 先迁移到 v24 并升级/排空旧节点，再升级 Hub/新节点（Hub-first；不要在同一 approval-paused/claim 会话混跑旧新节点）。legacy/pre-cutover 审批不回填，新节点 fail closed，需人工核对外部副作用后创建新审批。
  - **Down 守卫：** `00024 down` 在存在任何 `status='authorized'` 行时显式 `RAISE EXCEPTION` 并保持 schema/行不变；只有 `claimed`/`completed` 行时可降级到 23 再 `up` 到 24。`00022`/`00023` 的 down 会 `DROP TABLE` 丢失 waiter/claim 行；生产回滚优先完整备份 + 配套旧二进制，不要把 `goose down` 当恢复手段。

- **00025 工作区级模型目录与全局幂等表（schema v25）：** 为 `model_providers` 与 `models` 添加可空 `workspace_id`（`NULL` 为全局目录，非空为工作区私有）、唯一约束改用 `UNIQUE NULLS NOT DISTINCT (workspace_id, name)`、同步/不变式触发器与跨工作区外键守卫，对 `model_providers` 与 `models` 启用并强制 RLS，并新增 `global_idempotency_keys`（含 FORCE RLS 及对既有 `agent_mesh_app` 角色的条件 `GRANT`）。`00025 down` 会删除仅属于工作区的目录数据，生产回滚应优先使用升级前完整 `pg_dump`。
- **00026 会话心跳 fencing（schema v26）：** 仅替换 `session_execution_heartbeat` 函数，新增可选 `p_expected_fencing_token` 参数（保持旧 3 参数调用兼容）并拒绝无 pending turn 的 `waiting_input` 心跳；不新增表/策略。Down 恢复旧函数签名。
- **00027 用量快照 token 字段修正（schema v27）：** 仅替换 `usage_period_snapshot_capture` 函数，优先读取 `input_tokens`/`output_tokens` 并兼容旧 `input`/`output`；不新增表/策略。Down 恢复 00020 实现。

若演练失败，保留失败版本、约束名和受影响的记录数，不记录消息内容、凭证或分类输入。发布失败且新版尚未对外写入时，可切回升级前的完整备份和配套旧版服务；已有新业务写入时须先对账迁移，不能直接回退快照或用 `goose down` 当作数据恢复。

## 怎么确认成功

```bash
goose -dir sql/migrations postgres "$DATABASE_URL" status   # 最终版本应为 27（schema v27）
goose -dir sql/migrations postgres "$DATABASE_URL" version
```

- 迁移版本与本次发布一致（beta.15 = v27，45 张表 / 41 张 FORCE RLS）；
- Hub、分类 worker、节点续租都运行同一协议版本，没有旧客户端混跑（审批 claim-protocol 尤其要先升级并排空旧节点，不能混跑同一审批暂停会话）；
- 抽查的任务数、标签关联数、分类记录数、会话数与金额在迁移前后能对上；
- 应用账号仍是 `NOBYPASSRLS`，每个事务都注入 RLS 上下文；`agent_mesh_app` 对 `approval_waiters`/`approval_execution_claims`/`global_idempotency_keys` 有 SELECT/INSERT/UPDATE/DELETE 权限。
