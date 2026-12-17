# 桌面端：agent-desktop（MyGo）

> **一句话总结**：桌面端是你每天打开的那个“操作台”：拖任务卡片、看 AI 干活、点批准。
>
> **读完你会知道**：
> 1. 桌面端为什么选 MyGo 原生 UI；
> 2. 它怎么和同机的 `agent-node` 说话；
> 3. 看板、会话、审批、标签这些界面各自怎么运作。
>
> **适合谁**：桌面端开发者，以及想理解本地通信、离线策略与自动启动边界的同学。先看[核心概念](../guide/core-concepts.md)，查词用[术语表](../guide/glossary.md)。

## 0. 先打个比方

桌面端像汽车驾驶舱：你在这里看仪表盘（看板）、看行车记录（会话流）、按确认键（审批）。发动机（`agent-node`）在机舱里，驾驶舱不会直接把手伸进发动机，只通过一根专用线（UDS）读取状态。

默认情况下，驾驶舱只“看”发动机，不会替你点火：自动拉起 node 需要你明确配置开关和二进制路径。

## 1. 定位

`agent-desktop` 是基于 **MyGo**（`github.com/egoist/mygo`，v0.11.x，一个用 Go 写原生桌面 UI 的框架）构建的原生桌面工作台，承担四类高频操作：

- **任务看板**：每个工作空间一个看板，新建/编辑/拖拽/归档任务，标签、依赖与运行入口；
- **会话工作区**：会话浏览、历史分页、流式消息、思考链、工具调用、检查点与代码 Diff 审阅；
- **文件与历史**：附件上传/下载/删除、预览，以及会话历史分页；
- **审批收件箱**：桌面通知 + 托盘角标，手机不在身边时也可处理高危操作；
- **本地执行监督**：通过 loopback `/v1/status` 观察同机 `agent-node` 的健康、版本、协议、WireGuard 握手、租约与运行时长；只有在用户显式配置后才会拉起并守护该进程（默认仅观察，不隐藏启动）。

桌面端与 Web/Mobile 共用同一套 ConnectRPC 协议，Hub 仍是唯一写入口。

## 2. 选型：为什么是 MyGo + 原生 UI

| 需求 | MyGo 对应能力 |
|---|---|
| 看板列/卡片拖拽排序 | `ui` 包原生拖放（drag and drop、rows reordered by dragging） |
| 大量卡片与会话列表 | 虚拟化 List / Table / Tree（只构建可见项） |
| 代码与 Diff 审阅 | 内置 Code editor 与 Diff viewer（大文件、多光标、折叠） |
| 流式 Markdown 回复 | 内置 Markdown 控件（支持流式渲染） |
| 系统集成 | 托盘、通知、全局快捷键、深链接、文件关联、系统机密存储 |
| 启动与内存 | 原生 UI 无 webview，窗口即开；演示应用约 7MB 二进制 / 44MB 内存 |
| 跨平台 | 纯 Go 无 cgo，任意机器交叉编译 macOS / Windows / Linux |
| 可测试性 | View 可在无窗口环境下按单元测试运行 |

结论：**主窗口采用 MyGo 原生 UI**（`ui` 包），不引入 Web 前端栈；如未来需要嵌入复杂第三方网页，可单独开 WebView 窗口，两种窗口可在同一 App 内混用。

## 3. 进程模型

```mermaid
flowchart LR
    subgraph Desktop["agent-desktop（MyGo App）"]
        UI["ui.View 页面状态机"]
        SVC["应用服务层<br/>kanban / sessions / approvals"]
        CACHE[("本地只读缓存<br/>SQLite")]
    end

    subgraph LocalNode["agent-node（同机守护进程）"]
        RT["runtime / toolhost / gitops"]
        WG["wgclient"]
    end

    Hub["agent-hub<br/>HTTPS + SSE"]

    UI <--> SVC
    SVC <--> CACHE
    SVC <-->|"UDS / Named Pipe + Token<br/>健康 / 租约 / 本地预览"| RT
    SVC <-->|"HTTPS ConnectRPC + SSE<br/>看板 / 会话流 / 审批 / 历史"| Hub
    RT <-->|"WireGuard 内网"| Hub
    WG --- Hub
```

- 桌面端**不直接读写用户文件、不执行任意命令**；与本地 `agent-node` 通过 **Unix Domain Socket（UDS，本机进程间通信套接字，`0600` 权限 + `SO_PEERCRED` 校验对端身份）/ Windows Named Pipe + 启动随机 Token** 通信，防同机其他进程与浏览器 CSRF（跨站请求伪造）越权。唯一例外是用户在显式配置后授权桌面端启动的 `agent-node` 子进程（见下）；
- **单一事实流（避免双流竞态）**：会话消息流与状态变更统一以 **Hub SSE（Server-Sent Events，服务器单向推送事件流，带 `Last-Event-ID` 断线续传）** 为准；默认构建的本地 UDS 只有 `/healthz` 与 `/v1/status`，提供节点健康、版本/协议、WireGuard 握手时间、租约与运行时长（dev 能力构建 `agentmesh_restore_dev` 额外编译恢复端点，见下方检查点恢复说明）；目录选择/Diff 预览的本地端点尚未实现；
- **本地 node 监督**：
  - **默认仅观察**：每 5s 调用 `/healthz` 与 `/v1/status`，把状态映射到节点面板；不启动任何进程。**常见误解**：以为桌面端会顺便把 node 拉起来——默认不会；
  - **可选自动启动**：仅当显式设置 `AGENT_MESH_NODE_AUTOSTART=1`（或 `--node-autostart`）**且** `AGENT_MESH_NODE_BIN`/`--node-bin` 给出绝对路径时才启用；额外参数用 `AGENT_MESH_NODE_ARGS` 或重复的 `--node-arg`。子进程继承桌面端环境，不经 shell；
  - **持久化设置与热应用（beta.10，`#161`）**：autostart、mode（single/daemon）与 max-sessions 保存于 `<data-dir>/node-settings.json`（0600，原子写入，无密钥），启动优先级 **CLI > env > 文件 > 默认**。自有子进程修改 mode/max-sessions 会按健康/退避规则热重启应用并切换 mode-scoped socket/token 端点；外部启动的节点绝不被停止或遮蔽，保存的意图与运行态不一致时显示 **Restart required** 横幅；显式 device id 使用 `<data-dir>/devices/<scope>/` 独立状态目录；
  - **单实例**：启动前必须先观察到 `/healthz` 失败；已有健康节点时绝不启动第二个，`agent-node` 自身的 worktree 本地锁作为第二道防线；
  - **重启策略**：异常退出按指数退避（1s→2s→…→30s 封顶）重试，默认最多 5 次，达上限后停止并在面板显示原因；受管子进程需连续健康达到 `StableHealth`（默认 30s）才重置退避计数（短时健康崩溃循环仍会升级到上限）；正常退出（exit 0）与本地令牌失败（缺失/0600 不满足/401）**永不重启**；
  - **退出清理**：窗口关闭时对自有子进程发送 SIGINT（中断信号，相当于礼貌地说“请退出”；Windows 回退为 Kill），不触碰外部启动的 node；
  - 所有启动/重启/失败事件写入结构化 slog，面板显示当前阶段（启动中 / 退避重试 / 已放弃 / 已退出 / 令牌失败）；
- 单实例运行（MyGo 单实例 API），通过 `agentmesh://workspace/<id>/task/<id>` 深链接聚焦对应看板卡片；
- 托盘常驻 + 系统通知：审批待办、会话完成、node 掉线。

## 4. 内部结构

```text
cmd/agent-desktop/            # 独立 go.mod（刻意不列入 go.work，Go 1.27.3+）：MyGo 入口
cmd/agent-desktop/internal/desktop/
├── app/                      # 窗口管理、单实例、托盘、通知、快捷键
├── platform/                 # MyGo API 隔离适配层（降低 v0.11.x 变更影响）
├── views/                    # MyGo ui.View 页面（状态驱动，每帧重建）
├── kanban/                   # 看板本地状态机：拖拽、乐观更新、事件对账
├── tags/                     # 标签词表管理、筛选、分类建议确认与拒绝反馈
├── sessions/                 # 会话列表、流式 Block 渲染与分支切换
├── approvals/                # 审批收件箱与决策幂等调用
├── cache/                    # 只读 SQLite（MyGo SQLite 插件 / modernc.org/sqlite）
├── nodeclient/               # 本地 node UDS / Named Pipe RPC 客户端
└── hubclient/                # Hub HTTPS / SSE（Last-Event-ID）客户端
```

约定：

- `views` 只读应用状态、只调用服务层，不直接发 RPC；
- `kanban` / `sessions` / `approvals` 各自维护独立状态机，避免跨域共享可变状态；
- 所有 RPC 带超时与 `context.Context`；流式订阅断线自动退避重连（有上限）。

## 5. 界面结构

`v0.0.1-beta.7` 起桌面端与 Web 共用“飞行控制台”信息架构（设计契约见
[`docs/dev/design/frontend-overhaul.md`](../dev/design/frontend-overhaul.md)）：

```text
┌──────────────┬─────────────────────────────────────────────┬──────────────┐
│ 左栏导航     │ 顶部上下文栏（工作区 / 会话状态 / 语言 / 主题） │ 右侧检查器   │
│  看板        │                                             │ 任务详情     │
│  会话        │  主画布：看板列 / transcript / 审批 / 文件   │ 标签 / 依赖  │
│  审批        │                                             │ 检查点       │
│  文件        │                                             │              │
│  设置        │                                             │              │
│              │                                             │              │
│ Live mesh    │                                             │              │
│ rail（设备） │                                             │              │
└──────────────┴─────────────────────────────────────────────┴──────────────┘
```

- `⌘K` / `Ctrl+K` 命令面板：切换视图、打开任务/会话、切换主题与语言；
- 设置页包含语言、主题、账户、Passkey、Web Push、Hub/工作区信息，以及 beta.10 的本地节点设置（autostart、single/daemon、max-sessions；展示运行态 vs 保存值、应用状态与 Restart required 横幅，EN/ZH 可访问标签）；
- 看板右侧检查器负责任务编辑、手动标签、分类策略/重分类、依赖、检查点与文件；
- 会话视图支持 `ListSessions` 列表、状态筛选、历史分页与检查点恢复；
- 管理控制台（Owner/Admin）包含工作区/成员/设备/入网、智能体创建/编辑/删除与工具授权（beta.12 起，全局智能体只读）、模型目录/密钥/通知渠道、用量/记忆/A2A 与审计流。

看板交互：

- 列头展示 `WIP（Work In Progress，在制品）上限` 与当前计数，超限时拖拽落点标红并阻止；
- 卡片拖拽跨列/列内排序 → 计算目标 `position`（相邻卡片中点）→ 乐观更新 → Hub 确认或回滚；
- 卡片右键/命令面板：`Run with Agent`、`Assign`、`Open Session`、`Archive`；
- 卡片详情抽屉：描述、优先级、多标签、指派 Agent、Worktree、关联会话历史、Checkpoint、活动时间线（`task_events`）；
- `Run` 后卡片自动进入 `active` 列（受看板 automation 配置控制），会话终态后自动流转到 `review` / `done` 或回退 `ready`。

标签与自动分类：

- 看板顶部提供标签筛选栏与「未打标」视图；卡片显示标签 chips（颜色来自 `task_tags.color`）；
- 卡片详情展示标签来源与置信度（user / agent / classifier），分类器建议以「待确认」样式呈现，可一键接受或忽略；
- 工作空间设置内管理标签词表（名称、描述、颜色、父标签、归档）；`description` 直接作为自动分类的判定标准；
- 分类策略配置：分类后端（TypeSafe System One / Gemini / OpenCode）、模型、策略（per-tag noul / single choice / JSON multi-label）、置信度阈值、最大标签数与自动应用开关。

会话视图：

- 按 `seq_index` 顺序渲染文本 / thinking / tool_use / tool_result / attachment 块；
- 工具块展示审批状态（pending / approved / modified_approved / rejected），可直接跳转审批；
- **beta.10 默认/发布构建只提供显式仅对话历史恢复**：对带或不带 Git 元数据的 Checkpoint 都以相同方式先调用只读 Hub `PreflightRestoreCheckpoint`（鉴权/fencing/active-epoch 预检），再调用 Hub `RestoreCheckpoint` 切换对话分支（含 `session_recovery`/epoch/`checkpoint_restored` 事件重载行为）；不调用同机 Node 的 restore/complete/status/reconcile 端点，不修改本地文件或 Git 工作树。active epoch 且无匹配 fencing token 时显示可操作 EN/ZH 错误，不修改 head/branch/工作树、不显示成功横幅。
- 默认构建的二次确认、进度、结果横幅与持久状态卡片都明确说明“对话历史已恢复，本地文件与 Git 工作树未修改（NOT changed）”，避免任何工作树恢复成功声明；中英文文案与可访问标签保持一致。同一 session/worktree 仍只允许一个未完成恢复，过期操作回调按 workspace/session/view epoch 与操作 key 校验，不会替换当前聚焦会话或取消其流；后台结果按会话保留。
- 任一 Hub 恢复失败在会话面板明确展示并支持同一幂等键重试，不显示成功横幅或伪造的磁盘恢复状态。
- **默认构建的恢复状态隔离（quarantine）**：Node 若在 `<state-dir>/restore-state` 发现未解决/中断记录或损坏/残留 artifact，single/follow 在 lease/turn 前 fail closed，daemon 跳过受影响工作树（健康工作树继续）并在 `/v1/status` 暴露诊断；记录/artifact 原样保留，不能删除状态绕过隔离。
- **dev 能力构建（`agentmesh_restore_dev`，不在默认构建对用户开放）** 保留原破坏性工作树恢复流程与完整测试：本地拒绝已知终态/归档会话 → Hub `PreflightRestoreCheckpoint`（只读鉴权/会话状态/checkpoint 归属/fencing；默认/所有构建均强制写权限）→ 同机 Node `/v1/worktree/restore`（fencing、互斥、安全快照/受保护路径、幂等键与阶段状态）→ Hub `RestoreCheckpoint` → Node `/complete`。部分失败显示「磁盘已恢复，对话分支待恢复」/「等待节点完成确认」并可重试；节点 checkout 偏离返回 `state_diverged`。

## 6. 数据流与离线策略

- **Hub-first**：看板与任务的写操作全部经 Hub；SSE 订阅 `workspace/{id}/board` 与 `session/{id}` 频道；
- **乐观更新**：拖拽先本地生效，Hub 事件到达后对账，失败则回滚并提示；
- **冲突处理**：任务移动带版本号（`updated_at` + 服务端条件更新），并发拖拽以服务端最终状态为准；
- **离线只读**：缓存最近看板、会话与审批快照，断网时可浏览但不能写入（与 ADR-0002 一致）；
- **本地 node 状态**：`/healthz`（免鉴权、最小响应）判定可达性；`/v1/status`（Bearer token，即请求头里带 `Authorization: Bearer <token>`，令牌来自 0600 权限的令牌文件）提供 `node_id`、`version`、`protocol`（兼容旧键 `protocol_version`）、`state`、`started_at`、`uptime_seconds`、`wg_handshake_at`、`session_id`、`lease_session_id`、`fencing_token`、`lease_owner_id` 与 `last_error`。
  - `wg_handshake_at` 仅在节点确能观察到 WireGuard 握手（内核/用户态 `wg show latest-handshakes`）时上报；无法观察时字段留空，桌面端显示「未建立」，**不使用合成时间戳伪装健康**；
  - `uptime_seconds` 由节点在响应时按进程启动时间计算，不由客户端推算；
  - 面板在字段存在时直接展示，不再出现「未上报」占位；离线时只显示可达性、监督阶段与错误。

## 7. MyGo 能力映射

| 界面/功能 | MyGo 能力 |
|---|---|
| 看板拖拽排序 | `ui` 原生 drag & drop、行重排 |
| 看板卡片虚拟化 | 虚拟化 List / Grid |
| 会话消息列表 | 虚拟化 List + Markdown 流式渲染 |
| 代码与 Diff | Code editor、Diff viewer |
| 审批通知 | `mygo.Dialog` / 系统通知 / 托盘角标 |
| 深链接 | Deep links（`agentmesh://`） |
| 凭证存储 | 系统 secrets（Keychain / Credential Manager / libsecret） |
| 命令面板 | `ui/command` 命令面板 |
| 主题与无障碍 | 跟随系统主题、屏幕阅读器支持 |
| UI 测试 | View 无窗口单测（`go test`） |

## 8. 打包与发布

```bash
# 开发
go tool mygo dev

# 构建（单平台）
go tool mygo build

# 多平台
go tool mygo build -platform darwin/universal,windows/amd64,linux/amd64
```

- macOS：`.app` + `.dmg`（签名/公证需 macOS 构建机）；
- Windows：`.exe` + 安装器；原生 UI 无需 WebView2；
- Linux：可执行文件 + `install.sh` + `.deb` / `.rpm`；原生 UI 仅依赖 GTK 3（Linux 上常用的图形界面库）；
- 自动更新：MyGo 签名增量更新（GitHub Releases / S3 / 自建更新服务）；
- CI：macOS / Windows / Linux 矩阵构建；发布 tag 后生成 draft release 并上传产物。

## 9. 约束与风险

- **工具链版本与解耦**：MyGo 要求 Go 1.27.3+；桌面端用独立 `cmd/agent-desktop/go.mod`（**不列入**根 `go.work`，以 `GOWORK=off` 构建）与服务端解耦，不强制提升 `agent-hub` / `agent-node` 的工具链版本；
- **前置 Spike 验证**：写业务 UI 前完成中文 IME（Input Method Editor，输入法）、看板拖拽、大 Diff、流式 Markdown 与剪贴板截图粘贴验证（见 [实施路线图](roadmap.md#2-前置-spike-验证写业务前-12-天)）；
- **框架成熟度**：MyGo v0.11.x 仍在快速演进，锁定版本并在 `internal/desktop/platform` 封装适配层，降低 API 变更影响；
- **Linux 依赖**：GTK 3 为原生 UI 必需；WebKitGTK 仅在使用 WebView 窗口时需要；
- **平台限制**：不支持 32 位 Windows/Linux；移动端不在 V1 范围（MyGo 的 iOS/Android 支持留作后续）；
- **内存基线**：原生 UI 应用约 44MB 起步（macOS 实测），看板大列建议启用虚拟化与分页加载。

## 10. 端到端测试（E2E）

控制面 E2E（End-to-End，端到端测试：从入口一路跑到真实数据库）直接驱动真实 Hub（PostgreSQL + ConnectRPC/SSE 双平面），不依赖 mock：
根包 `tests/e2e` 覆盖 auth/vault/catalog/board/approval/gateway/flusher/reaper 的完整装配，
`cmd/agent-desktop/internal/desktop/hubclient` 的 E2E 则用同一套 `internal/testhub` 夹具验证桌面客户端的
登录刷新、看板拉取、会话流（快照/增量/断线续传）、审批列表与决策、Checkpoint 列表/恢复。

```bash
# 前置：可写 PostgreSQL（已应用 sql/migrations），并已授予 agent_mesh_app 角色
export DATABASE_URL='postgres://agent_mesh:agent_mesh@127.0.0.1:5432/agent_mesh_ci?sslmode=disable'

# 控制面全链路（约 1s，-count=1 关闭缓存）
go test -race -count=1 ./tests/e2e -v

# 桌面 hubclient（独立模块，需 GOWORK=off）
cd cmd/agent-desktop
GOWORK=off CGO_ENABLED=0 go test -count=1 ./internal/desktop/hubclient -run TestHubClientAgainstInProcessHub -v
```

- 未设置 `DATABASE_URL` 时两个 E2E 都会 `t.Skip`，本地无数据库也可跑其余单测；
- 每个用例通过 `auth.Bootstrap` 创建独立 owner/workspace/board，并在 `t.Cleanup` 中删除，可与其他包并行；
- 局限：E2E 使用 `httptest`（Go 内置的测试 HTTP 服务）承载双平面 handler，不覆盖 TLS/ACME、WireGuard 内核与桌面原生 UI；
  节点控制 RPC（PushMessageBlocks/SessionFinish）走内网平面，桌面生产环境由 WSS 隧道承载。
- 审批写 RPC（`CreateApprovalBatch` / `ResolveApproval`）与桌面决策路径均携带 `idempotency_key`；
  E2E 断言首次调用真实执行、重放返回同一条决策（相同 `decided_at`、不重复触发 wakeup），
  并发同键请求仅产生一次决策（语义见 `internal/hub/idempotency`）。
