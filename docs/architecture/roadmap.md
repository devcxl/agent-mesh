# 实施路线图与 MVP 分期

> **一句话总结**：这一章说明项目分几步走、现在走到哪一步、还差哪些人工验证。
>
> **读完你会知道**：
> 1. 已经交付了哪些能力；
> 2. 三期计划各自负责什么；
> 3. 为什么 Spike 验证 #4 还开着。
>
> **适合谁**：想了解进度、安排验收或准备接手的同学。先看[核心概念](../guide/core-concepts.md)，查词用[术语表](../guide/glossary.md)。

## 0. 先打个比方

像装修进度表：水电、泥瓦、木工分别做到哪一步，哪些已经验收，哪些还要业主到场确认。下面的“当前状态”就是这张表的最新一栏。

### 0.1 当前状态（2026-12）

**已交付（代码已落地）**

- **服务端**：Hub 控制面与双平面 Gateway、WireGuard 星型中继与零配置入网、LLM Gateway、审批状态机、任务看板与内置控制面工具、标签自动分类（`00007` / `00008`）、跨设备 A2A 委派与双向 Git 同步、长期记忆队列与混合检索。
- **端侧**：零出站沙箱、Shell AST 策略、Worktree 租约与 Checkpoint 捕获/锚定；默认构建只提供**仅对话历史恢复**（不修改本地文件与 Git 工作树），破坏性工作树恢复是 `agentmesh_restore_dev` 开发/CI 能力，[#84](https://github.com/devcxl/agent-mesh/issues/84) 仍开放待后续独立 PR 启用。
- **客户端**：MyGo 桌面端 Phase 1 核心视图（看板 / 会话 / Diff / 审批 / 标签）、Web/PWA 轻客户端（[#18](https://github.com/devcxl/agent-mesh/issues/18)、[#19](https://github.com/devcxl/agent-mesh/issues/19)）、443/TCP WSS 弱网降级（[#24](https://github.com/devcxl/agent-mesh/issues/24)）。

**仍需人工处理**

- **#4 MyGo 前置 Spike（当前最明确的人工验证项）**：Linux 已 **PASS（5/5，2026-12-08）**；macOS、Windows 仍为 **PENDING / NOT RUN**，需要在真实桌面验证中文 IME、看板拖拽、大 Diff、流式 Markdown 与剪贴板截图粘贴（详见 [§2.1](#21-spike-验证工程4)）。
- **其它跟踪项**：Windows AppContainer 代码路径已实现、仍需真实环境收尾验证 [#42](https://github.com/devcxl/agent-mesh/issues/42)、端到端 Trace 覆盖 [#88](https://github.com/devcxl/agent-mesh/issues/88)，以及 [#43–#52](https://github.com/devcxl/agent-mesh/issues/43) 中的后续增强。

**容易搞错的边界**

- 桌面端**默认只观察**本地 node；自动拉起是显式 opt-in（需 `AGENT_MESH_NODE_AUTOSTART=1` + 二进制绝对路径）。
- node 的入站 A2A **默认关闭**，必须显式 `--a2a-listen` 才开门。
- OTel 的 SDK 与导出器**已经接线**，但“端到端全链路 Trace 都覆盖”仍待 #88，不能把两者混为一谈。
- 当前 Node 默认“一会话一进程”，但已提供 `agent-node --daemon` 常驻多会话领取（`WaitForWork` → claim/lease → 一轮 → `waiting_input`）；桌面端 supervisor 已交付 queued/reused 状态与本地节点设置持久化/热应用（beta.10），同机单会话自动交接（`queued → claimed → node_started → running`、按 session id 幂等、失败可重试）已落地（[#85](https://github.com/devcxl/agent-mesh/issues/85)）；单会话 auto-follow 仍待后续；[#154](https://github.com/devcxl/agent-mesh/issues/154) 剩余 Windows live daemon E2E 与 A2A daemon 模式。

当前数据库迁移（`00001`~`00027`，schema v27；`00017` 为空号）已将 45 张表、41 张 FORCE RLS 表、复合外键、Fail-Closed PostgreSQL RLS、执行生命周期/队列契约、租约对账、历史/观测与审批执行声明收敛齐备，避免后续大规模重构表结构；但在**代码落地阶段严格分三期推进**，先交付可用的最小闭环，防止首版范围失控。可复制粘贴的部署步骤见[自托管部署指南](../ops/self-hosting.md)。

## 1. Go Workspace 模块解耦

`agent-desktop` 强依赖 MyGo（v0.11.x，要求 Go 1.27.3+），而服务端 `agent-hub` / `agent-node` / `agent-cli` 部署在各类 Linux 服务器与容器环境。桌面端是**独立 `go.mod`**，而根 `go.work` **刻意只串联服务端模块、不包含桌面端**；桌面端用 `GOWORK=off` 单独构建/测试，避免 MyGo 依赖污染服务端与容器镜像：

```text
agent-mesh/
├── go.work                 # 仅串联根模块（不含 cmd/agent-desktop）
├── go.mod                  # 根模块：proto / db / hub / node / cli（不引入 mygo）
└── cmd/agent-desktop/
    ├── go.mod              # 桌面端独立模块：Go 1.27.3+、github.com/egoist/mygo
    └── internal/desktop/   # 桌面端实现（不在根 internal/ 下）
```

## 2. 前置 Spike 验证（写业务前 1~2 天）

在全面开发桌面端 UI 前，必须完成以下 5 项 MyGo 原生 UI 验证并记录结论：

| 验证项 | 通过标准 | 降级方案 |
|---|---|---|
| **中文 IME 输入** | macOS / Linux（GTK3 + Wayland/X11）/ Windows 在多行输入框与 Code Editor 中拼音候选框位置正常、无吞字 | 关键编辑区回退 MyGo WebView 窗口 |
| **看板拖拽** | 5 列 × 50 张卡片跨列/列内拖拽流畅，虚拟化滚动不跳帧 | 卡片菜单移动 + 列内上/下移 |
| **大 Diff 审阅** | 5,000 行 Diff 折叠、滚动与语法高亮无明显卡顿 | 按文件懒加载 + 分块折叠 |
| **流式 Markdown** | 50 token/s 连续追加代码块与表格时不闪烁、不抢焦点 | 节流渲染（100ms 批量重绘） |
| **剪贴板图片粘贴** | 支持直接粘贴截图生成 `user_upload` 附件 | 仅支持文件选择器/拖拽上传 |

### 2.1 Spike 验证工程（#4）

[`spike/mygo/`](../../spike/mygo/) 是一次性验证工程，**不在 `go.work`、根模块与根 CI 中**，由独立 `desktop-spike` workflow 跑自动化检查，覆盖上表 5 项检查：

- 运行方式与逐项判据：[`spike/mygo/SPIKE.md`](../../spike/mygo/SPIKE.md)
- 结论记录：[`spike/mygo/RESULTS.md`](../../spike/mygo/RESULTS.md)
- 纯逻辑单测：`spike/mygo/internal/spike`（卡片移动、diff 解析/生成、流式分块）
- Automated GHA matrix (ubuntu/macos/windows build + headless UI tests; Linux Xvfb launch smoke) covers build/runtime smoke; visual IME/drag/diff/stream/clipboard checks remain manual on macOS/Windows.

| 平台 | 结论 | 日期 / 备注 |
|---|---|---|
| Linux | **PASS（5/5）** | 2026-12-08，用户在本机可视化验证（Wayland/X11/IME/GPU 细节按需补充） |
| macOS | PENDING / NOT RUN | 待在真实桌面人工验证 |
| Windows | PENDING / NOT RUN | 待在真实桌面人工验证 |

已确认的 v0.11.1 API 事实：原生 UI 用 `ui.View` 赋给 `mygo.WindowOptions.Content`；**不存在 `ui.NewSignal`**，状态就是普通 Go 字段，跨协程用 `Window.Update` 触发重绘；虚拟化列表为 `ui.List`，窗口内拖拽为 `Element.Drag` + `ui.Drop`；代码编辑器与 Diff 在子包 `ui/editor`（`View`/`DiffView`），流式 Markdown 在 `ui/markdown.Stream`；剪贴板图片仅 PNG（`Clipboard.ReadImage/WriteImage`），无图片时回退文件选择器。纯 Go、无 cgo，已在本机验证 linux/amd64 原生构建及 windows/amd64、darwin/arm64、darwin/amd64、linux/arm64 交叉构建。

#4 **保持 OPEN**：Linux 已通过，macOS/Windows 仍待人工验证。降级边界（IME → WebView 编辑区、Diff 分块懒加载、看板按钮移动、流式 100ms 节流、剪贴板上传回退文件选择器）仍按 [`SPIKE.md`](../../spike/mygo/SPIKE.md) 记录，待其余平台结论出来后再决定是否采用。

## 3. 分期交付计划

### Phase 1｜MVP 核心闭环（先跑通日常编码）

- **目标**：个人零配置 bootstrap + 小团队基础 RBAC、单/多机 WireGuard 接入、看板驱动单机 Agent 会话、Hub LLM 代理、零出站 OS 沙箱、远程审批与非破坏性 Checkpoint 回滚。
- **启用表（核心 28 张）**：
  - 身份与权限：`users`、`workspace_members`、`auth_refresh_tokens`、`device_workspaces`
  - 网络与安全：`secrets`、`devices`、`enrollment_tokens`、`device_endpoints`、`notification_channels`
  - 模型与项目：`model_providers`、`models`、`workspaces`、`worktrees`、`tools`、`agents`、`agent_tools`、`hub_idempotency_keys`
  - 看板基础：`task_boards`、`task_columns`、`tasks`、`task_events`
  - 会话与快照：`sessions`、`messages`、`message_blocks`、`storage_objects`、`attachments`、`tool_approvals`、`checkpoints`
- **关键验收**：
  - `agent-hub bootstrap` 1 条命令完成个人 owner 与默认空间初始化；
  - `tests/db/check_*.sql` 全通过（含 `NOBYPASSRLS` 角色 Fail-Closed 校验）；
  - `kill -9 agent-node` 后由 `hub_startup_reconcile` / `execution_lifecycle_converge` 自动回收租约、会话与 `tasks.active_session_id`；
  - `agent-hub` 滚动重启（30s 租约宽限期）不误杀存活节点会话；
  - 沙箱内 `bash` 默认 `--unshare-net` / `(deny network*)`，无法直连 `10.66.0.1:7443`；
  - 部署验收按[自托管部署指南](../ops/self-hosting.md)完成 Hub/Node/Desktop 冒烟（单会话与 `--daemon` 常驻多会话均可运行；桌面端自动拉起仍是缺口）。

### Phase 2｜协作与自动化（看板标签 + 跨机委派）

- **目标**：工作空间标签词表与自动分类队列（00007 + 00008）、任务依赖 DAG、跨设备多 AI 委派（Delegation Ticket + `git bundle` + 双向回传合并）。
- **新增启用表（7 张）**：`task_dependencies`、`task_tags`、`task_tag_links`、`task_tag_dismissals`、`tag_classification_policies`、`tag_classification_runs`、`agent_delegations`。
- **关键验收**：
  - 分类 worker 崩溃后租约过期有界重试，超限终态失败；人工移除标签写入 `task_tag_dismissals`，不重复打回；
  - 源节点含未 push 本地 commit 时，`git bundle` 成功在目标节点还原，回传冲突进入 `merge_status = 'conflict'`。

### Phase 3｜长期记忆、高级检索与平台补齐

- **目标**：异步记忆提炼队列（`memory_extraction_runs`）、向量+全文混合检索（`hnsw.iterative_scan`）、Windows AppContainer 沙箱与 Job Objects、控制面 443/TCP WSS fallback。
- **新增启用表（2 张）**：`memories`、`memory_extraction_runs`。
- **说明**：`web/` 轻客户端（审批收件箱 + 看板/会话只读 + Web Push PWA）在 Phase 1 末期以极简静态站点交付，支持 `go:embed` 由 `agent-hub` 托管。
