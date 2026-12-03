# 设备执行节点：agent-node

## 1. 定位

`agent-node` 是编译为**跨平台单二进制**（macOS / Linux / Windows）的本地执行守护进程，同时具备双重身份：

- **执行器**：运行 Agent 状态机、调用模型、执行工具；
- **内网服务端**：在 WireGuard 内网 IP 上暴露 A2A 委托服务与 MCP 宿主，接受其他设备 AI 的调用。

节点不直接写数据库：所有状态变更经 Hub 的 ConnectRPC 完成；节点本地只保留可重建的只读缓存。

## 2. 模块划分

```
internal/node/
├── wgclient/   # WireGuard 双模接入 + Hub DNS 重解析
├── lease/      # Worktree 租约续期与 Fencing 守卫
├── gitops/     # 无污染快照、回滚、跨机脏代码同步
├── policy/     # 参数级审批规则引擎
├── sandbox/    # OS 级执行隔离
├── runtime/    # Agent 状态机、上下文压缩、预算检查
├── toolhost/   # 内置工具 + MCP 子进程宿主
└── a2a/        # 内网委托服务端与能力上报
```

### 2.1 `wgclient` — 双模 WireGuard 接入

| 模式 | 适用场景 | 行为 |
|---|---|---|
| 系统 TUN 网卡（默认） | 主力电脑、服务器 | 调用内核 WireGuard 或 `wireguard-go` 创建系统虚拟网卡；宿主机浏览器、SSH、`curl` 可直接访问 `10.66.0.x`（如打开远程 GPU 节点上的前端预览服务） |
| 纯用户态 netstack | 容器、无管理员权限环境 | `wireguard-go` + `gvisor/pkg/tcpip`，进程内存内虚拟栈，免 Root、不改宿主机路由；仅承载进程内 ConnectRPC / MCP 流量，宿主机其他程序不可见该网段 |

- 节点 WireGuard 配置永远只有 **1 个 Peer**（Hub），`AllowedIPs = 10.66.0.0/16`，不劫持默认公网流量；
- `PersistentKeepalive = 25` 秒；
- 内置定时 DNS 刷新器（30 秒周期）：Hub 换机改 A 记录后自动重连；
- 启动时把最近一次拉取的 Peer 表与 `agents`/`tools` 配置缓存到本地（SQLite 或 JSON），保证 Hub 临时重启期间已建立的直连与本地离线模型可用；缓存只读，不允许离线写状态。

### 2.2 `lease` — Worktree 租约与 Fencing 守卫

- 会话接管目录前调用 `worktree_lease_acquire` 原子抢占 60 秒 Lease；只允许空闲/过期租约，首次获取与过期重获都带 CAS token，重获必定递增 `fencing_token`；
- 有效租约内只能调用 `worktree_lease_renew` 续期，必须同时携带 holder、Worktree 宿主设备、token 与未过期期限；续期同时推进会话的 `execution_deadline_at`；
- 节点在每次文件写入、Shell、Git 提交前用本地缓存的最近 token 校验；数据库层只裁决租约状态与 token，不物理阻止磁盘写入，节点必须自我保护；
- 续期失败（网络中断、期限已过、被其他会话抢占）立即触发当前任务的 `context.CancelFunc` 自我熔断，杜绝脑裂写坏代码；
- 节点正常结束或回报取消时调用 `session_execution_finish`，已持租约的会话必须携带当前执行 epoch；数据库在同一事务内写终态、释放匹配租约和任务、追加 `task_events`；
- 节点崩溃后租约在 60 秒内过期，其他会话可重获（新 epoch）；Hub 重启后由 `execution_lifecycle_converge` 收敛过期执行；
- 权威 SQL 见 [执行生命周期](../database/execution-lifecycle.md)。

### 2.3 `gitops` — 快照、回滚与脏代码同步

**无污染快照（Checkpoint）**：

1. 使用临时 `GIT_INDEX_FILE` 执行 `git write-tree`，得到包含未提交变更的树对象；
2. 立即 `git update-ref refs/agent-checkpoints/<checkpoint_id> <tree_sha>` 锚定对象，免疫 `git gc` 回收；
3. 按需生成完整 Patch 上传附件（`attachments.kind = 'checkpoint_diff'`），跨设备查看或本地对象丢失时仍可还原。

**一键回滚**：`git read-tree --reset -u <tree_sha>` + 截断消息分支到对应 `message_id`，实现对话与代码同步时光机。

**跨机脏代码同步**（委派前置）：若当前 Worktree 存在未提交变更：

- 自动打包 `git diff HEAD`（含未跟踪文件）上传为 `git_patch` 附件，或推送临时引用 `refs/agent-sync/<delegation_id>`；
- 目标节点拉取后在隔离 Worktree 还原现场，保证委派不会拿到旧代码。

### 2.4 `policy` + `sandbox` — 参数级审批与执行隔离

规则引擎按顺序判定（以 `agent_tools.policy_rules` 为准）：

1. `deny_patterns` 命中（如 `rm -rf`、`--force`、越界路径 `~/.ssh`）→ 直接拒绝或强制审批；
2. `allow_cmd_prefixes` 命中（如 `git status`、`go test`）→ 自动放行；
3. `allowed_paths` 越界 → 强制审批；
4. 其余按 `approval_policy`（`auto` / `rule_based` / `require_approval` / `deny`）处理。

**沙箱**：所有非只读本地命令与第三方 MCP Server 默认在沙箱中拉起：

- macOS：`sandbox-exec`（Seatbelt Profile，仅允许读写当前 `worktree.local_path` 与临时目录）；
- Linux：`bubblewrap`（`bwrap`）或 Docker 容器；
- 严禁宿主机裸奔执行 Agent 生成的命令。

### 2.5 `runtime` — Agent 状态机与模型路由

显式有限状态机（FSM）驱动单次会话：

```
PrepareContext → CallLLM → ParseBlocks → GuardPolicy
      → ExecuteTools / WaitApproval → CommitTurn → (loop)
```

- **PrepareContext**：拼装 `workspace.system_prompt → agent.system_prompt → tools 定义 → summary → 最近消息`，严格保持静态前缀顺序以最大化 Prompt Cache 命中；
- **CallLLM**：统一 `LLMProvider` 接口适配 Anthropic / OpenAI / Gemini，以及经 WireGuard 内网访问的远程 Ollama / vLLM；
- **ParseBlocks**：流式解析 `thinking` / `text` / `tool_use` 块，边推送给客户端边节流落盘；
- **GuardPolicy**：执行 `policy` 判定，需要审批时创建 `tool_approvals` 并挂起会话；
- **预算与结算**：每轮结束以 6 位小数回写 `messages.cost_usd`；消息终态后经 Hub 调用 `message_cost_settle(message_id, expected_cost)`，以 `messages.settled_at` CAS 幂等结算，重试不重复计费；触达 `max_budget_usd` 立即停机；
- **任务联动**：会话携带 `task_id` 时，经 `session_execution_claim` 原子认领；执行中通过 `session_execution_heartbeat`（或租约续期）推进持久化期限；开始 / 等待审批 / 终态回报 Hub；终态必须走 `session_execution_finish`（携带执行 epoch），由 Hub 在同一事务释放任务并写 `task_events`。旧 run 的重复/迟到回报不会释放或终止新 run；
- **防失控**：`max_steps` 限制循环步数；工具输出超过 32KB 自动截断，全文上传附件，仅将头尾摘要与 `attachment_id` 放入模型上下文。

### 2.6 `toolhost` — 工具与 MCP 宿主

- 管理内置工具与本地 MCP Server 子进程（stdio / SSE）；
- 对 `execution_target = 'hub'` 的内置工具（如 `task_create`、`agent_create`），经 `builtin/execute` RPC 转发到 Hub，节点本地不直接写控制面数据库；
- 工具调用前完成 `input_schema` 校验与本地 `agent_tools.policy_rules` 判定，Hub 侧再做授权与审批复核（双重策略）；
- 任务取消时按**进程组（PGID）**清理全部子进程，杜绝僵尸进程长期占用 Worktree；
- 大输出溢出到 `attachments`（阈值 32KB），数据库与 Token 预算双保护。

### 2.7 `a2a` — 内网委托服务端

- 在 `wg_ip:7443` 暴露 ConnectRPC A2A 服务，校验请求头中的 `endpoint_token`；
- 启动时把本机能力卡（Agent Card、并发上限、GPU 信息）注册到 `device_endpoints`；
- 收到委托请求后创建隔离的 `child_session_id`，实时回传进度，完成后写回 `agent_delegations.output_payload`。

## 3. 节点本地安全基线

- WireGuard 私钥仅在端侧生成与保存（系统 Keychain 或 `0600` 文件），永不上传数据库；
- `secrets` 中的云端凭证不在节点持久化，按需由 Hub 通过内网短时下发或代理调用；
- 沙箱 profile 默认拒绝网络出站（除模型 API 与内网 Hub），按工具白名单放行；
- 所有工具输出中的疑似密钥（正则扫描）在落库前脱敏。
