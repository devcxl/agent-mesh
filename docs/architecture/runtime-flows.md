# 四条核心运行时闭环

本文描述系统最关键的四条端到端链路，覆盖入网、安全编码、跨机协作与长上下文成本控制。

## 1. 新设备零配置入网与 Hub 自愈

```mermaid
sequenceDiagram
    participant U as 用户（已有设备）
    participant Hub as agent-hub
    participant N as 新设备 agent-node
    participant WG as WireGuard wg0

    U->>Hub: agent-cli node invite --role worker_node
    Hub->>Hub: 写入 enrollment_tokens（SHA-256 哈希，10 分钟有效）
    Hub-->>U: 返回一次性 join 命令
    N->>N: 本地生成 Curve25519 密钥对（私钥永不上传）
    N->>Hub: HTTPS 提交 public_key + device 信息 + token
    Hub->>Hub: 校验 token → 事务分配 10.66.x.y → 写入 devices
    Hub->>WG: wgctrl-go 热添加 Peer + 刷新 nftables
    Hub-->>N: 返回 hub_public_key / hub_endpoint / assigned_ip / mesh_cidr
    N->>WG: 拉起隧道并完成握手
    N->>Hub: 经 10.66.0.1:7443 建立 ConnectRPC 长连接
```

Hub 自愈流程：

1. 数据库定时 WAL 归档 / 每小时快照到异地对象存储；
2. Hub 私钥与 Vault KEK 离线加密备份；
3. VPS 故障后新机恢复数据库、拉起二进制、切域名 A 记录；
4. `wgrelay` 启动时重放全量 Peer 与 ACL，节点 DNS 重解析器 30 秒内自动重连。

## 2. 安全编码：审批挂起与代码时光机

```mermaid
sequenceDiagram
    participant M as 模型
    participant N as agent-node
    participant Hub as agent-hub
    participant P as 手机端

    N->>N: 抢占 Worktree Lease（60s，fencing_token+1）
    N->>N: git write-tree + update-ref 生成 Checkpoint
    M-->>N: tool_use: bash("rm -rf dist")
    N->>N: policy 判定命中高危规则
    N->>Hub: 创建 tool_approvals（pending，expires_at=+10min）
    Hub->>Hub: 会话置为 waiting_approval
    Hub->>P: APNs/FCM 推送审批卡片
    P->>Hub: 点击「修改参数后批准」
    Hub->>Hub: 条件更新（status='pending' 才生效，幂等）
    Hub-->>N: 经内网长连接唤醒
    N->>N: 沙箱内执行修改后的命令
    N->>N: 写 tool_result 块，继续推理
```

回滚：用户选定历史 Checkpoint → 截断消息分支到对应 `message_id` → `git read-tree --reset -u <tree_sha>` 精准还原本地代码。

关键点：

- 审批是**独立状态机**（`tool_approvals`），不是塞在消息 JSONB 里，手机端可一屏聚合所有设备的待审批项；
- 决策更新带幂等条件，重复点击/多端并发只有一次生效；
- Checkpoint 的树对象有自定义 ref 锚定，不会被 `git gc` 静默回收（ADR-0004）。

Worktree 租约的权威实现是数据库函数（00006，见 [执行生命周期](../database/execution-lifecycle.md)）：

- 节点带 CAS token 调用 `worktree_lease_acquire`（仅空闲/过期）与 `worktree_lease_renew`（仅未过期 holder）；有效续期不递增 token，**租约过期或易主后重获必定递增**；
- 续期必须同时匹配 holder、Worktree 宿主设备、token 与期限；过期租约只能重获换 epoch，不能原地续期；
- 节点在每次文件写入 / Shell / Git 提交前用本地 token 校验；数据库只裁决租约状态，不物理阻止磁盘写入，续期失败即 `context.CancelFunc` 自我熔断；
- 终态回报由 `session_execution_finish`（可携带 epoch）原子完成「终态 + 匹配租约释放 + 匹配任务释放 + `task_events`」，重复/旧代回报不产生副作用。

## 3. 跨设备多 AI 委派（含脏代码同步与熔断）

场景：MacBook 主 Agent 规划任务 → 委派 Linux GPU 主机上的子 Agent 跑编译/推理/测试。

```mermaid
sequenceDiagram
    participant A as MacBook 主 Agent
    participant Hub as agent-hub orchestrator
    participant B as Linux GPU 节点

    A->>Hub: delegate_to_agent（目标角色/设备）
    Hub->>Hub: 校验 depth≤5、call_chain 无环、预算充足
    A->>A: 本地有未提交改动 → 打包 Patch 上传对象存储
    A->>B: 经 Hub 转发 WireGuard 内网 gRPC（10.66.0.3:7443）
    B->>B: 拉取 Patch → 隔离 Worktree 还原现场
    B->>B: 拉起 child_session 执行，实时回传进度
    B-->>A: 完成后写回 output_payload + 产出附件
```

规则：

- **防死循环**：`agent_delegations.delegation_depth` 上限 5；`call_chain` 记录祖先会话链并检测环；
- **预算熔断**：父会话 `spent_usd` + 子任务 `budget_limit_usd` 双重校验，超限直接拒绝派发；
- **取消传播**：任一端点击停止 → Hub 沿 `call_chain` 级联下发 `cancel_signal` → 目标节点按进程组终止子进程；
- **代码一致性**：委派前必须同步未提交变更（Patch 附件或 `refs/agent-sync/<delegation_id>` 临时引用），禁止只传 `branch_name`/`base_commit_sha`。

## 4. 上下文滚动压缩与 Prompt Cache 对齐

1. 会话历史 Token 接近模型 `context_window`（阈值如 75%）时触发压缩；
2. 把 `compacted_up_to_message_id` 之后、最近 N 轮之前的消息压缩为新 `summary`，并前移水位线 ID（精确记录摘要覆盖到哪条消息，避免重放时重复或遗漏）；
3. 组装 Prompt 时严格保持静态前缀不变：`workspace.system_prompt → agent.system_prompt → tools 定义 → summary`，动态消息追加在末尾；
4. 该顺序使 Anthropic / OpenAI / Gemini 的 Prompt Cache 命中率最大化，显著降低长程编码成本。

## 5. 看板任务驱动会话（Task → Session）

```mermaid
sequenceDiagram
    participant U as 用户（桌面看板）
    participant Hub as agent-hub
    participant N as agent-node

    U->>Hub: 拖拽卡片 / 点击 Run with Agent
    Hub->>Hub: 校验 WIP、任务未归档、active_session_id 为空
    Hub->>Hub: 事务创建 session(task_id) + 认领 active_session_id
    Hub-->>N: 派发执行（内网 RPC）
    N->>Hub: 流式 BlockDelta / 状态回报
    Hub-->>U: board 事件（SSE）: session_started / 列变更
    N->>Hub: 会话终态（completed / failed / aborted）
    Hub->>Hub: 清空 active_session_id + 写 task_events + 按 automation 流转
    Hub-->>U: board 事件: moved / session_completed
```

规则：

- **原子认领**：权威 SQL 为 `session_execution_claim(task, session, device, timeout)`（00006）：锁 session 后条件认领 `tasks.active_session_id`，同一 session 重复认领幂等，不使用基于会话状态的部分唯一索引（避免崩溃死锁，见 ADR-0003 / ADR-0009）；
- **WIP 校验**：Hub 在移动/启动事务中硬校验目标列 `wip_limit`，超限拒绝并返回原因；
- **历史保留**：`sessions.task_id` 保留每次执行历史，`tasks.active_session_id` 只指向当前执行者；
- **持久化执行期限**：认领时写入 `sessions.execution_deadline_at`；节点心跳 / 租约续期向后推。期限已过的心跳被拒绝，不会复活旧 run；
- **终态原子释放**：`session_execution_finish(session, completed|failed|aborted, reason, device, epoch)` 在一次调用内完成状态 CAS、匹配租约释放、**仅当 `active_session_id` 仍等于回报会话时**清空任务认领并写 `task_events`。旧 run 的迟到/重复回报返回 `already_terminal` 或 `stale_fencing_token`，不会释放或终止新 run；
- **重启收敛**：Hub 启动及周期巡检调用 `execution_lifecycle_converge`，按持久化期限将过期执行置为 `failed`，并清理孤儿 `active_session_id` 与终态悬挂租约；
- **自动流转**：`task_boards.automation` 控制「开始 → active 列」「完成 → review 列」「失败 → ready 列」等策略；数据库函数只做状态/事件，列移动由 Hub 业务事务完成；
- **活动审计**：每次流转写入 `task_events`，桌面端按时间线回放；会话终态字段保留在 `sessions`。

## 6. 标签自动分类（异步）

```mermaid
sequenceDiagram
    participant Hub as agent-hub
    participant W as tagging worker
    participant TS as TypeSafe / OpenCode SystemOne
    participant LLM as Gemini / OpenCode
    participant DB as PostgreSQL

    Hub->>DB: 任务变更 → 按任务与分类输入幂等入队
    W->>DB: 短事务领取 run，取得本次 token 与到期时间
    W->>W: 组装 state（标题/描述/看板列）+ 标签 criteria
    alt classifier_kind = typesafe_systemone
        W->>TS: POST /v1/systemone（每标签一个 noul 或单个 choice）
        TS-->>W: 类型化 answers（noul 概率 / choice + confidence）
    else classifier_kind = llm_structured
        W->>LLM: JSON Schema 结构化输出（多标签建议）
        LLM-->>W: 校验后的 JSON
    end
    W->>W: 过滤 min_confidence / max_tags，auto_apply 判定
    W->>DB: 按 token 与期限提交；结果、实际新增的标签及事件同事务写入
```

规则：

- **多标签**：TypeSafe 用「每个标签一个 `noul` 问题」一次请求完成；`single_choice` 仅用于选主标签；
- **类型安全**：所有分类器输出先映射为 `TagSuggestion` 并做 Schema 校验，失败重试后标记 `failed`，绝不写入未校验结果；
- **幂等与恢复**：输入摘要包含任务内容、所在列、分类策略及可用词表；重复事件不应创建同一逻辑请求。领取超时后可有界重试，失去领取权的旧 worker 不得写入结果。外部模型请求可能重复，不能据此承诺供应商只计费一次；
- **阈值**：`min_confidence` 以下保留为建议；`auto_apply=false` 时全部进入桌面端待确认；
- **预算**：分类调用计入 `tag_classification_runs.token_usage`，按工作空间策略限额。

**默认后端（OpenCode Console System One）**：`POST https://opencode.ai/inference/systemone/v1/systemone`，`Authorization: Bearer <OPENCODE_API_KEY>`，`model=jev-1.13-free`；`state` 为任务标题+描述，`questions` 为每个标签一个 `noul`。完整映射、fallback 与限流见 [标签自动分类](tag-classification.md)。

## 7. 横切：流式输出与落盘节流

LLM 流式输出每秒可达数十个 Chunk，若逐 Token 写库会迅速打爆 PostgreSQL WAL：

- `gateway`（Hub 侧）在内存按 `(message_id, seq_index)` 聚合 Block 内容；
- 每 500ms~1s 批量 UPDATE 一次；
- 仅在 Block 结束、会话状态切换或异常中断时强制刷盘；
- 客户端流式体验不受影响（推送与落盘解耦）；
- 消息终态后按 `message_id` 调用 `message_cost_settle` 结算一次：金额固定 6 位小数，`messages.settled_at` CAS 保证重试/重放不重复计费。

详见 [ADR-0007](../adr/0007-stream-persistence-throttling.md)。
