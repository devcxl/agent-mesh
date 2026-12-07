# 内置工具目录与执行模型

## 1. 定位

默认向 Agent 提供一组**控制面内置工具**，让 Agent 能原生操作任务、标签、看板、Worktree、Agent、会话与 Checkpoint，而不是只能执行本地 Shell。

工具统一登记在 `tools` 表（`tool_type = 'builtin'`），通过 `builtin_key` 唯一标识；实际处理器由代码注册表实现，随二进制版本发布。

## 2. 执行目标

新增 `tools.execution_target` 字段，区分三类执行位置：

| execution_target | 执行位置 | 示例 |
|---|---|---|
| `hub` | 中心控制面域服务（唯一写入口） | `task_create`、`task_complete`、`agent_create`、`tag_create` |
| `node` | 本地执行节点（沙箱内） | `worktree_create`、`worktree_prune`、`checkpoint_create`、`checkpoint_restore` |
| `endpoint` | 内网/外部服务端点（MCP、HTTP API） | `mcp__github__create_pr` 等 |

## 3. 工具目录（V1 默认）

### 3.0 核心本地编码工具（`execution_target = 'node'`，沙箱内）

| builtin_key | 作用 | target | risk | 默认审批 |
|---|---|---|---|---|
| `read_file` | 按行分页读取工作树内文件（受 `os.Root` 约束） | node | safe | `auto` |
| `glob` | 按通配符列出工作树文件 | node | safe | `auto` |
| `grep` | 在工作树内检索文本/正则 | node | safe | `auto` |
| `edit_file` | 精确片段替换（防整文件误覆盖） | node | moderate | `rule_based` |
| `write_file` | 创建/覆写工作树文件 | node | moderate | `rule_based` |
| `bash` | 零出站 OS 沙箱内执行命令（Shell AST 规则判定） | node | high | `rule_based` |
| `fetch_attachment` | 按 `attachment_id` 分段读取溢出的大输出（>32KB） | node | safe | `auto` |

### 3.1 任务

| builtin_key | 作用 | target | risk | 默认审批 |
|---|---|---|---|---|
| `task_list` | 列出当前看板任务 | hub | safe | `auto` |
| `task_get` | 读取任务详情 | hub | safe | `auto` |
| `task_create` | 创建任务卡片 | hub | safe | `auto` |
| `task_update` | 修改标题/描述/优先级/截止时间 | hub | moderate | `rule_based` |
| `task_move` | 移动卡片到目标列 | hub | moderate | `rule_based` |
| `task_complete` | 标记完成并流转到 done/review | hub | safe | `auto` |
| `task_archive` | 归档卡片 | hub | moderate | `rule_based` |
| `task_assign` | 指派 Agent / 设置 Worktree | hub | moderate | `rule_based` |

### 3.2 标签与自动分类

| builtin_key | 作用 | target | risk | 默认审批 |
|---|---|---|---|---|
| `task_tags_list` | 列出工作空间标签词表 | hub | safe | `auto` |
| `task_tag_add` | 给任务添加标签（可多个） | hub | safe | `auto` |
| `task_tag_remove` | 移除任务标签 | hub | safe | `auto` |
| `task_tag_suggest` | 调用分类器返回建议（不落库） | hub | safe | `auto` |
| `tag_create` | 新建工作空间标签 | hub | moderate | `require_approval` |
| `tag_update` | 修改标签名称/描述/颜色 | hub | moderate | `require_approval` |
| `tag_archive` | 归档标签 | hub | moderate | `require_approval` |

### 3.3 Worktree

| builtin_key | 作用 | target | risk | 默认审批 |
|---|---|---|---|---|
| `worktree_list` | 列出工作空间工作树 | node | safe | `auto` |
| `worktree_create` | 创建新的 Git Worktree（分支/基准/目录） | node | moderate | `require_approval` |
| `worktree_prune` | 清理已合并工作树（高危） | node | high | `require_approval` |

### 3.4 Agent 与会话

| builtin_key | 作用 | target | risk | 默认审批 |
|---|---|---|---|---|
| `agent_list` | 列出角色与模型绑定 | hub | safe | `auto` |
| `agent_create` | 创建子 Agent（仅允许授予调用者工具子集，禁建全局 Agent） | hub | high | `require_approval` |
| `agent_update` | 修改现有 Agent（禁提权：禁增调用者无权工具、禁放宽审批） | hub | high | `require_approval` |
| `session_get` | 查询会话状态与消息摘要 | hub | safe | `auto` |
| `session_create` | 由任务或子任务拉起会话（纳入 `session_depth ≤ 5`、`call_chain` 防环与父预算） | hub | moderate | `rule_based` |
| `session_cancel` | 取消会话（**仅限自身 `call_chain` 后代会话**） | hub | safe | `auto` |

### 3.5 Checkpoint 与记忆

| builtin_key | 作用 | target | risk | 默认审批 |
|---|---|---|---|---|
| `checkpoint_create` | 生成对话-代码联合快照 | node | safe | `auto` |
| `checkpoint_restore` | 回滚到历史快照（高危） | node | high | `require_approval` |
| `memory_search` | 混合检索长期记忆 | hub | safe | `auto` |
| `memory_write` | 写入/修正记忆 | hub | moderate | `rule_based` |
| `delegate_to_agent` | 跨设备/跨角色委派子任务 | hub | moderate | `rule_based` |

## 4. 默认授权矩阵

- **所有 Agent 默认获得**：`task_list`、`task_get`、`task_create`、`task_update`、`task_move`、`task_complete`、`task_assign`、`task_tags_list`、`task_tag_add`、`task_tag_remove`、`task_tag_suggest`、`session_get`、`session_create`、`session_cancel`、`checkpoint_create`、`worktree_list`、`memory_search`。
- **默认需要审批**：`worktree_create`、`worktree_prune`、`agent_create`、`agent_update`、`tag_create`、`tag_update`、`tag_archive`、`checkpoint_restore`。
- **子 Agent 限制**：`role_type = subagent` 只能获得父 Agent 已授权工具的子集；`agent_create` 不得授予调用者不具备的工具，也不得创建全局 Agent。
- 默认矩阵由应用层在创建 Agent 时写入 `agent_tools`；每个工作空间可覆盖，但只能收紧、不能突破上述安全上限。

## 5. 执行流程

```mermaid
sequenceDiagram
    participant RT as Agent runtime (node)
    participant TH as toolhost (node)
    participant Hub as agent-hub builtin/execute
    participant DB as PostgreSQL

    RT->>TH: tool_use(task_create, args)
    TH->>TH: input_schema 校验 + 本地策略判定
    alt execution_target = hub
        TH->>Hub: ConnectRPC builtin/execute（session token + args）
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

- **零信任参数**：Hub 不信任 `workspace_id` 等参数，一律以会话上下文推导并通过 RLS 强制隔离；
- **幂等与 Fencing**：`builtin/execute` 必须携带 `idempotency_key`（落 `hub_idempotency_keys`，默认 `builtin:<session_id>:<message_block_id>`）与 `fencing_token`；
- **版本漂移防护**：节点启动上报 `devices.supported_builtin_keys`，Hub 向模型下发 `execution_target = 'node'` 工具时取交集；
- **双重策略**：节点侧做 Shell AST / `os.Root` / 零出站沙箱，Hub 侧做授权与审批（防止伪造会话）；
- **审批复用** `tool_approvals`：高危工具挂起会话，并冻结 `expected_git_tree_sha` 防 TOCTOU；
- **审计**：每次调用产生 `message_blocks`（`tool_use` / `tool_result`）；任务与标签操作额外写 `task_events`。

## 6. 工具注册与种子

- 目录定义在 `internal/hub/builtin/catalog.go`，包含 `builtin_key`、`input_schema`、`execution_config`、默认 `risk_level`；
- Hub 启动时以 `builtin_key` 幂等 upsert 到 `tools`（全局工具，`workspace_id = NULL`）；
- `agent_tools` 保存每个 Agent 的授权与 `policy_rules`；审批策略可按工作空间覆盖；
- 工具版本随二进制发布，不需要数据库迁移。

## 7. 与自动分类的关系

- `task_tag_suggest` 同步调用分类器返回建议，不写库；使用**短超时（如 3s、不重试）**且失败降级返回空建议，避免阻塞 Agent 主循环或拖过租约心跳；
- 自动分类由事件驱动（任务创建/更新触发 `tag_classification_runs`），结果经阈值与 `auto_apply` 策略落为 `task_tag_links`；
- 人工与 Agent 打标（`task_tag_add`）与分类器结果并存，来源与置信度可区分。
