# 核心运行时闭环

> **一句话总结**：这一章把系统最关键的几条“剧情”从头到尾走一遍——新设备怎么入网、危险命令怎么审批、任务怎么跨设备派活、输出断了怎么续上。
>
> **读完你会知道**：
> 1. 每条链路里谁先动、谁负责校验；
> 2. 审批、租约、回滚这些安全动作靠什么保证；
> 3. 某一步失败时，系统怎么把状态收回来。
>
> **适合谁**：想理解端到端行为、排查时序问题的同学。先看[核心概念](../guide/core-concepts.md)，查词用[术语表](../guide/glossary.md)。

## 0. 先打个比方

这些流程像日常办手续：

- **入网 = 新员工落户**：前台发工牌、分配座位、开通门禁；
- **审批 = 危险操作找主管签字**：签完还要核对“你动手时东西没被换过”；
- **委派 = 把作业交给同学**：连没写完的草稿一起打包，做完再带回来合并；
- **Checkpoint = 游戏存档**：回滚前先存一档，保证随时能退回来。

## 1. 首次引导、新设备零配置入网与 Hub 自愈

首次部署运行 `agent-hub bootstrap` 自动创建首个 `owner` 用户、默认 `personal` 工作空间与一次性入网令牌；小团队可继续添加 `users` / `workspace_members`，并在 `agent-cli node token --role worker_node --workspaces <uuid,...>` 时通过 `--workspaces` 预授权 `device_workspaces`。

```mermaid
sequenceDiagram
    participant U as 用户（已有设备）
    participant Hub as agent-hub
    participant N as 新设备 agent-node
    participant WG as WireGuard wg0

    U->>Hub: agent-cli node token --role worker_node
    Hub->>Hub: 写入 enrollment_tokens（SHA-256 哈希，10 分钟有效）
    Hub-->>U: 返回一次性 join 命令
    N->>N: 本地生成 Curve25519 密钥对（私钥永不上传）
    N->>Hub: agent-cli node join 提交 public_key + device 信息 + token
    Hub->>Hub: 校验 token → advisory lock 分配 IP → 写 devices + device_workspaces
    Hub->>WG: 宿主 `wg` CLI/UAPI 热添加 Peer + 刷新 `nft` ACL
    Hub-->>N: 返回 hub_public_key / hub_endpoint / assigned_ip / mesh_cidr
    N->>WG: 拉起隧道并完成握手
    N->>Hub: 经 10.66.0.1:7443 建立 ConnectRPC 长连接
```

Hub 自愈流程：

1. 数据库连续 WAL 归档（`pgBackRest` / `WAL-G`）到异地对象存储；
2. Hub 私钥与 Vault KEK 离线加密备份；
3. VPS 故障后新机恢复数据库、拉起二进制、切域名 A 记录；
4. `wgrelay` 重放 Peer 与 `table inet agent_mesh` 规则；`reaper` 调用 `hub_startup_reconcile(200, 30)` 幂等对账（保留 30s 租约宽限避免误杀健康重连会话）。

## 2. 安全编码：审批挂起与代码时光机

```mermaid
sequenceDiagram
    participant M as 模型
    participant N as agent-node
    participant Hub as agent-hub
    participant P as 手机端

    N->>Hub: worktree_lease_acquire（60s，CAS token，比较并交换的版本号）
    N->>N: git write-tree + update-ref 安全快照（排除 .env/大文件）
    M-->>N: tool_use: bash("rm -rf dist")（经 Hub llmgw 流式返回）
    N->>N: Shell AST + os.Root 判定命中高危规则
    N->>Hub: 创建 tool_approvals（冻结 expected_git_tree_sha）+ 释放 Worktree 写租约
    Hub->>Hub: 会话置为 waiting_approval
    Hub->>P: 经 notification_channels 推送脱敏摘要 + 深链接
    P->>Hub: 点击「修改参数后批准」
    Hub->>Hub: 条件更新（幂等）+ 重检 schema/硬策略 + 确认同批次无剩余 pending
    Hub-->>N: 经内网长连接唤醒
    N->>Hub: 重新抢占租约 + 比对 git_tree_sha == expected_git_tree_sha（防 TOCTOU）
    N->>N: 零出站沙箱内执行修改后的命令（PGID/cgroup/JobObject 管控）
    N->>Hub: 写 tool_result 块（带 fencing_token），继续推理
```

非破坏性回滚的设计目标：先自动创建 `is_safety_snapshot = true` 的安全快照 → 恢复 `git_branch_name`/`HEAD` + `git read-tree --reset -u <tree_sha>` + 仅清理新增的非 ignored 未跟踪文件 → Hub 切换 `sessions.head_message_id`（不物理删除 `messages`，保留账单与 redo）；早于压缩水位线时同步恢复 `session_summary_snapshot`。

> **当前实现状态（beta.10 生产收敛 / issue #84 重新打开）**：默认与发布构建**不暴露破坏性工作树恢复**。Desktop 默认流程只做显式**仅对话历史恢复**：二次确认后先调用只读 Hub `PreflightRestoreCheckpoint` 做鉴权/fencing/active-epoch 预检，再调用 Hub `RestoreCheckpoint` 切换 `sessions.head_message_id`（必要时恢复 summary/压缩水位线），不调用 Node restore/complete/status/reconcile，不修改本地文件或 Git 工作树；确认文案、进度、结果横幅和持久状态卡片明确标注本地文件与 Git 工作树未改变（带或不带 Git 元数据的检查点一致）。active epoch 且无匹配 fencing token 时返回可操作 EN/ZH 错误且不显示成功横幅。`PreflightRestoreCheckpoint` 在 scoped 只读事务内强制 `app_can_write_workspace`，viewer/只读设备在读取会话/检查点前返回 `PermissionDenied`。
>
> 破坏性工作树恢复是**构建期能力**（`agentmesh_restore_dev`）：默认构建不编译恢复服务/端点、不执行启动期破坏性对账、Desktop 不接线 Node 恢复流程；dev 构建配合独立 CI lane 保留以下顺序与互斥/快照/故障注入测试。默认构建启动时若 `<state-dir>/restore-state` 存在中断/未完成恢复记录或残留 artifact，或记录损坏/不可读，node fail closed：single/follow 拒绝执行/认领并给出可操作错误；daemon 跳过受影响工作树（损坏/不可读为全局阻断）不 claim/lease/执行并在 `/v1/status` 暴露错误；所有状态与 artifact 原样保留，不自动删除或破坏性对账。
>
> **dev 能力实现细节（`-tags agentmesh_restore_dev`）**：Desktop 二次确认恢复的顺序为：本地终态检查 → Hub `PreflightRestoreCheckpoint`（只读鉴权/会话状态/checkpoint 归属/fencing）→ 同机 `agent-node` 本地服务（UDS/Named Pipe，Bearer 0600 token）`POST /v1/worktree/restore` → Hub `RestoreCheckpoint` → 节点 `POST /v1/worktree/restore/complete`。
>
> - **顺序与互斥**：Hub 预检通过前不触盘；Node 执行/恢复互斥（daemon 复用本地 worktree flock，单会话/follow 使用进程内闸门）覆盖整个校验与 Git 操作，活跃 turn（含审批暂停期间）拒绝恢复并返回 `worktree_busy`，恢复期间 turn/worker 不会抢到租约。同一 session/worktree 在 Desktop 侧只允许一个未完成恢复。
> - **预检/安全快照**：Node 在任何变更前持久化安全快照、原始 HEAD/refs、原始 index 字节与受保护路径清单；目标树会覆盖或删除被排除的 tracked 文件/ignored 本地内容时在任何写盘前返回 `protected_path_collision`。
> - **阶段与崩溃恢复**：阶段 `pending → safety_snapshot → restoring_git → switching_branch → awaiting_hub → done|failed` 每步前持久化，落盘失败即中止；Node 启动/重试时对中断记录执行可校验回滚（refs、HEAD、index、工作树与受保护文件），回滚失败 fail-closed。
> - **部分失败与重试**：Node 已恢复磁盘但 Hub 失败时保留 `awaiting_hub` 持久记录，Desktop 显示「磁盘已恢复，对话分支待恢复」并用同一 key 重试；重试前节点重新校验租约与 checkout 目标，偏离返回 `state_diverged`。节点 `/complete` 确认失败显示「等待节点完成确认」并可重试/查询节点状态对账。
> - **fencing**：单会话/`--follow` 使用 `lease.Guard` 同步生命周期快照（session、held、epoch、expiry，审批暂停释放/重获与续期实时更新）；daemon 只信任成功 claim+lease 后的规范化路径/git-dir/目录标识并按守卫回调更新活跃 token，重启/恢复前校验替换与符号链接，拒绝旧 token、未持有/过期租约及错误 session。目标 Node 离线时 Desktop 明确报错，不声称工作树已恢复；仅无工作树快照的检查点按对话分支单独恢复并在 UI 明示。以上行为仅在 `agentmesh_restore_dev` 构建中启用，生产默认行为以上述收敛说明为准。

关键点：

- 审批是**独立状态机**（`tool_approvals`），不是塞在消息 JSONB（PostgreSQL 的 JSON 二进制字段）里，手机端可一屏聚合所有设备的待审批项；
- 决策更新带幂等条件，重复点击/多端并发只有一次生效；
- Checkpoint 的树对象有自定义 ref 锚定，不会被 `git gc` 静默回收（ADR-0004）。

Worktree 租约的权威实现是数据库函数（00006，见 [执行生命周期](../database/execution-lifecycle.md)）：

- 节点带 CAS token 调用 `worktree_lease_acquire`（仅空闲/过期）与 `worktree_lease_renew`（仅未过期 holder）；有效续期不递增 token，**租约过期或易主后重获必定递增**；
- 续期必须同时匹配 holder、Worktree 宿主设备、token 与期限；过期租约只能重获换 epoch，不能原地续期；
- 节点在每次文件写入 / Shell / Git 提交前用本地 Fencing Token（栅栏令牌，用来识别过期持有者）校验；数据库只裁决租约状态，不物理阻止磁盘写入，续期失败即 `context.CancelFunc` 自我熔断；
- 终态回报由 `session_execution_finish`（可携带 epoch）原子完成「终态 + 匹配租约释放 + 匹配任务释放 + `task_events`」，重复/旧代回报不产生副作用。

## 3. 跨设备多 AI 委派（含脏代码同步与熔断）

场景：MacBook 主 Agent 规划任务 → 委派 Linux GPU 主机上的子 Agent 跑编译/推理/测试。

```mermaid
sequenceDiagram
    participant A as MacBook 主 Agent
    participant Hub as agent-hub orchestrator
    participant B as Linux GPU 节点

    A->>Hub: delegate_to_agent（目标角色/设备）
    Hub->>Hub: 校验 depth≤5、无环、device_workspaces + session_budget_reserve 预扣
    Hub-->>A: 签发短时效 Delegation Ticket（JWT，JSON Web Token，带签名的短效凭证；ticket_jti）
    A->>A: 含未 push commit 用 git bundle（含提交历史的单文件包）；否则用 git diff --binary 上传对象存储
    A->>B: 经 Hub 转发 WireGuard 内网 gRPC（携带 Delegation Ticket）
    B->>B: 校验 Ticket → 还原隔离 Worktree → delegation_lease_heartbeat 续租
    B->>B: 拉起 child_session 执行，实时回传进度
    B-->>A: 回传 output_payload + return_patch_attachment_id（或 return_git_sync_ref）
    A->>A: 应用回传变更（merge_status: applied / conflict）
    Hub->>Hub: session_budget_release 结算实际 spent_usd 并退还差额
```

规则：

- **统一防环与鉴权**：`session_create` 与 `delegate_to_agent` 共享 `session_depth ≤ 5` 与 `call_chain`；目标节点拒绝无有效 Delegation Ticket 的直连请求；
- **预算预扣**：`session_budget_reserve` 原子预扣 `sessions.reserved_budget_usd`（`NUMERIC(18,6)`），防止并发委派超支；超时由 `delegation_lifecycle_converge` 自动退还；
- **双向代码一致性**：A → B 支持 `git bundle`（含未 push commit 与二进制），B → A 回传补丁并在冲突时置 `merge_status = 'conflict'`。

## 4. 上下文滚动压缩与 Prompt Cache 对齐

1. 会话历史 Token 接近模型 `context_window`（阈值如 75%）时触发压缩；
2. 沿 `sessions.head_message_id` 回溯活跃分支，把 `compacted_up_to_message_id` 之后、最近 N 轮之前的消息压缩为新 `summary` 并前移水位线；**切分点强制对齐完整 turn，严禁拆散 `tool_use` / `tool_result` 配对**；
3. 组装 Prompt 严格保持静态前缀不变：`workspace.system_prompt → agent.system_prompt → tools 定义 → summary`（保留 `thinking` 加密签名）；
4. 该顺序使 Anthropic / OpenAI / Gemini 的 Prompt Cache（提示词缓存：前缀不变时复用已算过的部分）命中率最大化，显著降低长程编码成本。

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
- **WIP 校验与防死循环**：WIP 指 Work In Progress（在制品）上限。跨列移动按 `column_id` 升序 `SELECT ... FOR UPDATE` 锁列防并发幻读；人工拖拽硬校验 `wip_limit`，系统自动流转采用 Soft WIP（软上限，写 `wip_override` 事件而不硬拦）；`auto_start_on_ready` 仅对人工移入触发，系统失败回退递增 `auto_retry_count`；启动前校验 `task_dependencies`；无 `worktree_id` 时自动选择该工作空间可用工作树（优先 `preferred_device_id` 所属、在线节点、主工作树）再按宿主设备调度（离线入 `queued`）；
- **历史保留**：`sessions.task_id` 保留每次执行历史，`tasks.active_session_id` 只指向当前执行者；
- **持久化执行期限**：认领时写入 `sessions.execution_deadline_at`；节点心跳 / 租约续期向后推。期限已过的心跳被拒绝，不会复活旧 run；
- **终态原子释放**：`session_execution_finish(session, completed|failed|aborted, reason, device, epoch)` 在一次调用内完成状态 CAS、匹配租约释放、**仅当 `active_session_id` 仍等于回报会话时**清空任务认领并写 `task_events`。旧 run 的迟到/重复回报返回 `already_terminal` 或 `stale_fencing_token`，不会释放或终止新 run；
- **重启收敛**：Hub 启动及周期巡检调用 `execution_lifecycle_converge`，按持久化期限将过期执行置为 `failed`，并清理孤儿 `active_session_id` 与终态悬挂租约；
- **自动流转**：`task_boards.automation` 控制「开始 → active 列」「完成 → review 列」「失败 → ready 列」等策略；数据库函数只做状态/事件，列移动由 Hub 业务事务完成；
- **活动审计**：每次流转写入 `task_events`，桌面端按时间线回放；会话终态字段保留在 `sessions`。
- **依赖/审核增量（#44）**：`task_dependencies_changed` / `task_review_rejected` / `task_review_resubmitted` / `task_decomposed` / `task_start_override` 复用看板 SSE 主题，payload 使用既有的 `{type,data}` JSON 信封（data 含 task_id、边端点 id/title/column、graph_version、review_note、actor、created_at），不新增 proto `oneof`；orchestrator 的 `BoardEventPublisher` 由 `gateway.BoardEventPublisher` 适配到同一个 broker，因而与 `session_started` 等事件共享 replay ring 与 `Last-Event-ID` 游标。桌面客户端收到后直接 patch 缓存并按需刷新选中任务的 TaskGraph，无需手动刷新。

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

LLM 流式输出每秒可达数十个 Chunk（数据块），若逐 Token 写库会迅速打爆 PostgreSQL WAL（Write-Ahead Log，预写日志，数据库每次写入都要记的流水账）：

- `gateway`（Hub 侧）在内存按 `(message_id, seq_index)` 聚合 Block 内容；
- 每 500ms~1s 批量 UPDATE 一次；
- 仅在 Block 结束、会话状态切换或异常中断时强制刷盘；
- 客户端流式体验不受影响（推送与落盘解耦）；
- 消息终态后按 `message_id` 调用 `message_cost_settle` 结算一次：金额固定 6 位小数（`NUMERIC(18,6)`），`messages.settled_at` CAS 保证重试/重放不重复计费；
- SSE 携带单调 cursor 与 `Last-Event-ID` 断线续传；Hub 优雅停机刷盘缓冲，Node 保留短时环形缓冲幂等重传；`message_blocks` 设 `fillfactor = 70`（给页面预留 30% 空间，减少频繁更新造成的页分裂）。

详见 [ADR-0007](../adr/0007-stream-persistence-throttling.md)。

> **常见误解**：以为客户端能看到流式输出，就代表内容已经逐字落库。实际上“推送”和“落盘”是解耦的：客户端实时收到，数据库按 500ms~1s 批量写。

## 8. 横切：统一启动对账与租约回收（00006 / 00007 / 00008）

Hub 启动及周期巡检在 `app.rls_mode = 'system'` 事务内调用 `hub_startup_reconcile(200, 30)`（RLS 是 Row-Level Security，行级安全；`system` 模式表示这次巡检可以跨工作空间读数据），一次性幂等收敛 `sessions`/`worktrees`/孤儿 `tasks.active_session_id`（`execution_lifecycle_converge`）、分类队列（`reap_tag_classification_claims`）、跨机委派与预扣预算（`delegation_lifecycle_converge`）、记忆提炼队列（`reap_memory_extraction_claims`，超限 `dead_letter`）、超时/终态审批及过期幂等键。详见 [ADR-0013](../adr/0013-unified-lease-heartbeat-and-reconciliation.md)。
