# ADR-0011: 面向 Agent 的内置控制面工具

- 状态：已采纳
- 日期：2026-12-03
- 关联：[内置工具目录](../architecture/builtin-tools.md)、[Node 设计](../architecture/node.md)、[数据库设计](../database/schema.md)

## 背景

此前 Agent 只能调用本地 Shell / 文件工具与 MCP 工具，无法原生操作平台实体：

- 不能创建、移动、完成任务；
- 不能给任务打标签或触发自动分类；
- 不能创建 Worktree、创建子 Agent、创建会话或回滚 Checkpoint；
- 用户必须手工在 UI 上完成这些操作，Agent 无法形成"规划 → 执行 → 回写看板"的闭环。

但这些操作权限很高（尤其是创建 Agent 与 Worktree），如果直接暴露给模型而不加约束，会造成提权与横向越权。

## 决策

1. **工具元数据扩展**：`tools` 新增 `execution_target`（`hub` / `node` / `endpoint`）与 `builtin_key`（全局唯一，部分唯一索引）；内置工具使用 `tool_type = 'builtin'`。
2. **默认工具目录**：按任务、标签、Worktree、Agent/会话、Checkpoint/记忆五个领域注册 V1 内置工具（完整清单见 [内置工具目录](../architecture/builtin-tools.md)）。
3. **Hub 执行器**：`execution_target = 'hub'` 的工具经 `builtin/execute` RPC 在 Hub 侧执行域服务（任务/标签/Agent/会话），参数以会话上下文为准，不信任模型传入的 `workspace_id`。
4. **授权模型**：每个 Agent 的工具权限仍由 `agent_tools` 控制；创建 Agent 时按默认矩阵写入，工作空间可收紧不可突破；子 Agent 只能获得父 Agent 工具的子集。
5. **审批分级**：
   - 读操作与低风险写操作（任务创建/完成/打标、Checkpoint 创建）默认 `auto` / `rule_based`；
   - 创建 Worktree、创建/修改 Agent、创建标签、回滚 Checkpoint 默认 `require_approval`，复用 `tool_approvals` 状态机；
   - 高危工具（`worktree_prune`）强制审批。
6. **审计**：每次调用记录 `message_blocks` 的 `tool_use` / `tool_result`；任务与标签操作额外写 `task_events`。

## 后果

**正向**

- Agent 可以自主完成"建任务 → 派工 → 执行 → 回写状态 → 打标签"的完整闭环；
- 所有能力收敛到统一工具注册表与授权表，可审计、可收紧；
- Hub 作为策略执行点，节点侧即使被攻破也无法绕过工作空间边界。

**代价**

- 工具目录与默认授权矩阵需要随产品演进维护；
- `agent_create` 等工具的权限模型较复杂，必须做严格的工具子集校验；
- 内置工具调用增加 Hub RPC 往返（相对本地工具略慢，但低频）；
- 模型可能误用工具（例如频繁创建任务），需要 `max_steps` 与工作空间级调用配额约束。

## 备选方案

| 方案 | 否决原因 |
|---|---|
| 只提供本地 Shell 工具 | 无法操作平台实体，看板闭环断裂 |
| 让 Agent 直接调用 Hub HTTP API | 无统一授权/审批/审计层，等同裸奔 |
| 所有工具都 require_approval | 交互不可用，用户会关闭审批 |
| 仅由 UI 手工操作 | Agent 无法自主执行任务，失去产品核心价值 |

## 状态变更 / 补充（2026-12-08）

由 [ADR-0012](0012-identity-rbac-and-hub-llm-proxy.md) 与 [ADR-0013](0013-unified-lease-heartbeat-and-reconciliation.md)（`00008`）收紧：

- `session_create` 纳入 `sessions.session_depth`/`call_chain` 与父会话预算约束；
- `session_cancel` 仅允许取消自身 `call_chain` 后代会话；
- `agent_update` 同样执行工具子集与审批策略防提权校验；
- `builtin/execute` 强制携带 `idempotency_key`（`hub_idempotency_keys`）；
- `devices.supported_builtin_keys` 记录节点支持的 `node` 侧内置工具，Hub 下发工具目录时取交集防版本漂移。
