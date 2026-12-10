# 内置工具目录与执行模型

> **一句话总结**：内置工具是 AI 的“标准工具箱”，让它能直接建任务、开会话、查记忆，而不是只会敲命令。
>
> **读完你会知道**：
> 1. 已实现的 21 个工具分别在哪执行、风险多高；
> 2. 工具调用怎么校验权限、怎么做幂等；
> 3. 哪些工具还只是规划，为什么现在调用会失败。
>
> **适合谁**：要给 Agent 配权限、排查工具调用失败的同学。先看[核心概念](../guide/core-concepts.md)，查词用[术语表](../guide/glossary.md)。

## 0. 先打个比方

这就像给新员工发一套门禁卡和办公软件账号：

- 有的卡只能看（`safe`），有的能改东西（`moderate`），有的能执行危险操作（`high`）；
- 危险操作还要主管批（审批）；
- 工具箱里已经有的 21 件工具会实际工作；规划中的工具只是画在图纸上，现在调用会失败。

## 1. 定位

默认向 Agent 提供一组**控制面内置工具**，让 Agent 能原生操作任务、Agent、会话与长期记忆，而不是只能执行本地 Shell。标签、Worktree 与 Checkpoint 工具仍在规划中（见 [§3.4](#34-规划中尚未实现)）。

工具统一登记在 `tools` 表（`tool_type = 'builtin'`），通过 `builtin_key`（工具的稳定唯一名字）唯一标识；实际处理器由代码注册表实现，随二进制版本发布。

## 2. 执行目标

新增 `tools.execution_target` 字段，区分三类执行位置：

| execution_target | 执行位置 | 示例 |
|---|---|---|
| `hub` | 中心控制面域服务（唯一写入口） | `task_create`、`task_start_session`、`agent_create`、`memory_search` |
| `node` | 本地执行节点（沙箱内） | `read_file`、`bash`、`glob` |
| `endpoint` | 内网/外部服务端点（MCP（Model Context Protocol，模型调用工具的标准协议）、HTTP API） | `mcp__github__create_pr` 等 |

**为什么这样设计**：把“改元数据”（`hub`）和“动本机文件”（`node`）分开，Hub 才能只管授权与记账，node 只管在沙箱里执行；出问题时边界清楚，也避免节点绕过 Hub 直接改状态。

## 3. 已实现工具目录（21 个 `builtin_key`）

> 权威来源：[`internal/hub/builtin/catalog.go`](../../internal/hub/builtin/catalog.go)。Hub 启动时以 `builtin_key` 幂等 upsert 到全局 `tools`；处理器注册见 `task_handlers.go` / `agent_handlers.go` / `session_handlers.go` 与 `internal/hub/memory/builtin.go`。目录对齐跟踪 [#51](https://github.com/devcxl/agent-mesh/issues/51)。

当前实现 **21 个**：14 个 `hub`（任务 6 + Agent 3 + 会话 3 + 记忆 2）+ 7 个 `node`。

### 3.0 核心本地编码工具（`execution_target = 'node'`，沙箱内，7 个）

| builtin_key | 作用 | target | risk |
|---|---|---|---|
| `read_file` | 按行分页读取工作树内文件（受 `os.Root` 约束） | node | safe |
| `glob` | 按通配符列出工作树文件 | node | safe |
| `grep` | 在工作树内检索文本/正则 | node | safe |
| `edit_file` | 精确片段替换（防整文件误覆盖） | node | moderate |
| `write_file` | 创建/覆写工作树文件 | node | moderate |
| `bash` | 零出站 OS 沙箱内执行命令（Shell AST 规则判定） | node | high |
| `fetch_attachment` | 按 `attachment_id` 分段读取溢出的大输出（>32KB） | node | safe |

### 3.1 任务（`hub`，6 个）

| builtin_key | 作用 | target | risk |
|---|---|---|---|
| `task_list` | 列出当前看板任务（支持列、标签、是否含归档与分页） | hub | safe |
| `task_create` | 创建任务卡片（可带指派、Worktree、标签与父任务） | hub | moderate |
| `task_update` | 更新标题/描述/优先级/指派/`review_note` 等字段 | hub | moderate |
| `task_move` | 移动卡片到目标列或位置（可确认 WIP 超限） | hub | moderate |
| `task_archive` | 归档或取消归档卡片 | hub | moderate |
| `task_start_session` | 为任务认领并拉起执行会话（可指定 Agent/设备/预算） | hub | moderate |

### 3.2 Agent 与会话（`hub`，6 个）

| builtin_key | 作用 | target | risk |
|---|---|---|---|
| `agent_list` | 列出可见的工作空间与全局 Agent | hub | safe |
| `agent_create` | 创建仅授予调用者可用工具子集的 Agent（禁建全局 Agent） | hub | high |
| `agent_update` | 修改 Agent（禁提权：禁增调用者无权工具、禁放宽审批） | hub | high |
| `session_list` | 列出当前会话树 / 可访问会话（此前未在文档登记） | hub | safe |
| `session_create` | 由任务或子任务拉起会话（纳入 `session_depth ≤ 5`、`call_chain` 防环与父预算） | hub | moderate |
| `session_cancel` | 取消会话（**仅限自身 `call_chain` 后代会话**） | hub | moderate |

### 3.3 长期记忆（`hub`，2 个）

| builtin_key | 作用 | target | risk |
|---|---|---|---|
| `memory_search` | 混合检索长期记忆 | hub | safe |
| `memory_write` | 写入/修正记忆 | hub | moderate |

### 3.4 规划中，尚未实现

以下 key 仅存在于早期设计与目标策略，代码注册表中**没有**对应处理器，调用会失败；实现后再移入上表：

| builtin_key | 目标作用 | 计划 target |
|---|---|---|
| `task_get` | 读取任务详情 | hub |
| `task_complete` | 标记完成并流转到 done/review | hub |
| `task_assign` | 指派 Agent / 设置 Worktree | hub |
| `task_tags_list` | 列出工作空间标签词表 | hub |
| `task_tag_add` | 给任务添加标签 | hub |
| `task_tag_remove` | 移除任务标签 | hub |
| `task_tag_suggest` | 调用分类器返回建议（不落库） | hub |
| `tag_create` | 新建工作空间标签 | hub |
| `tag_update` | 修改标签名称/描述/颜色 | hub |
| `tag_archive` | 归档标签 | hub |
| `worktree_list` | 列出工作空间工作树 | node |
| `worktree_create` | 创建新的 Git Worktree | node |
| `worktree_prune` | 清理已合并工作树（高危） | node |
| `session_get` | 查询会话状态与消息摘要 | hub |
| `checkpoint_create` | 生成对话-代码联合快照 | node |
| `checkpoint_restore` | 回滚到历史快照（高危） | node |
| `delegate_to_agent` | 跨设备/跨角色委派子任务 | hub |

## 4. 默认授权矩阵（目标策略，尚未在代码中落地）

以下矩阵是产品目标，当前代码只提供工具目录与授权/审批校验的运行时能力，**并未自动向所有 Agent 写入这些默认授权**；落地进度见 [#51](https://github.com/devcxl/agent-mesh/issues/51)。

- **目标默认获得（含尚未实现的工具）**：`task_list`、`task_get`、`task_create`、`task_update`、`task_move`、`task_complete`、`task_assign`、`task_tags_list`、`task_tag_add`、`task_tag_remove`、`task_tag_suggest`、`session_get`、`session_create`、`session_cancel`、`checkpoint_create`、`worktree_list`、`memory_search`。
- **目标默认需要审批**：`worktree_create`、`worktree_prune`、`agent_create`、`agent_update`、`tag_create`、`tag_update`、`tag_archive`、`checkpoint_restore`。
- **子 Agent 限制**：`role_type = subagent` 只能获得父 Agent 已授权工具的子集；`agent_create` 不得授予调用者不具备的工具，也不得创建全局 Agent。
- 目标矩阵由应用层在创建 Agent 时写入 `agent_tools`；每个工作空间可覆盖，但只能收紧、不能突破上述安全上限。当前代码未内置该初始化逻辑，`agent_tools` 需显式写入。

## 5. 执行流程

```mermaid
sequenceDiagram
    participant RT as Agent runtime (node)
    participant TH as toolhost (node)
    participant Hub as agent-hub BuiltinToolService
    participant DB as PostgreSQL

    RT->>TH: tool_use(task_create, args)
    TH->>TH: input_schema 校验 + 本地策略判定
    alt execution_target = hub
        TH->>Hub: ConnectRPC /tool.v1.BuiltinToolService/ExecuteBuiltin（session token + args）
        Hub->>Hub: 校验 agent_tools 授权 / 审批状态 / workspace 作用域
        Hub->>DB: 执行域服务（事务）
        Hub-->>TH: 结构化结果
    else execution_target = node
        TH->>TH: 沙箱内执行本地处理器
    else execution_target = endpoint
        TH->>TH: 转发 MCP / HTTP 端点
    end
    TH-->>RT: tool_result 块
```

原则：

- **零信任参数**：Hub 不信任 `workspace_id` 等参数，一律以会话上下文推导，并通过 RLS（Row-Level Security，行级安全）强制隔离；
- **幂等与 Fencing**：`/tool.v1.BuiltinToolService/ExecuteBuiltin` 必须携带 `idempotency_key`（幂等键，落 `hub_idempotency_keys`，默认 `builtin:<session_id>:<message_block_id>`）与 `fencing_token`（栅栏令牌，防止过期会话继续写入）；
- **版本漂移防护**：节点启动上报 `devices.supported_builtin_keys`，Hub 向模型下发 `execution_target = 'node'` 工具时取交集；
- **双重策略**：节点侧做 Shell AST / `os.Root` / 零出站沙箱，Hub 侧做授权与审批（防止伪造会话）；
- **审批复用** `tool_approvals`：高危工具挂起会话，并冻结 `expected_git_tree_sha` 防 TOCTOU（检查之后、执行之前代码被改掉）；
- **审计**：每次调用产生 `message_blocks`（`tool_use` / `tool_result`）；任务与标签操作额外写 `task_events`。

## 6. 工具注册与种子

- 目录定义在 `internal/hub/builtin/catalog.go`，包含 `builtin_key`、`input_schema`、`execution_config`、默认 `risk_level`；
- 处理器在各自的 `RegisterHandlers` 中注册：任务/Agent/会话见 `internal/hub/builtin/{task,agent,session}_handlers.go`，记忆见 `internal/hub/memory/builtin.go`；
- Hub 启动时以 `builtin_key` 幂等 upsert（存在就更新、不存在就插入）到 `tools`（全局工具，`workspace_id = NULL`）；
- `agent_tools` 保存每个 Agent 的授权与 `policy_rules`；审批策略可按工作空间覆盖；
- 工具版本随二进制发布，不需要数据库迁移。

## 7. 与自动分类的关系

> 本节描述目标设计；`task_tag_suggest` / `task_tag_add` 等标签工具尚未实现（见 [§3.4](#34-规划中尚未实现)）。

- `task_tag_suggest` 同步调用分类器返回建议，不写库；使用**短超时（如 3s、不重试）**且失败降级返回空建议，避免阻塞 Agent 主循环或拖过租约心跳；
- 自动分类由事件驱动（任务创建/更新触发 `tag_classification_runs`），结果经阈值与 `auto_apply` 策略落为 `task_tag_links`；
- 人工与 Agent 打标（`task_tag_add`）与分类器结果并存，来源与置信度可区分。
