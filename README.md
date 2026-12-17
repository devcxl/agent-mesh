# agent-mesh

[![文档站点](https://img.shields.io/badge/%E6%96%87%E6%A1%A3-GitHub%20Pages-0f766e?logo=readthedocs&logoColor=white)](https://devcxl.github.io/agent-mesh/)
[![新手入门](https://img.shields.io/badge/%E6%96%B0%E6%89%8B%E5%85%A5%E9%97%A8-5%20%E5%88%86%E9%92%9F%E7%9C%8B%E6%87%82-0ea5e9)](https://devcxl.github.io/agent-mesh/guide/what-is-agent-mesh)

多端协同 AI Coding Agent 工作台：**公网 Hub 星型 WireGuard 中继 + 端侧零出站沙箱执行节点 + Web/PWA 与 MyGo 原生桌面端**，同时支持**个人零配置**与**小团队 RBAC 隔离**的多设备并行编码、跨机多 AI 委派、远程审批、任务看板与工作空间标签管理。

> **当前版本**：`v0.0.1-beta.12`（PostgreSQL 16 + pgvector schema **v24**；`agent-hub` 已内置数据库迁移与 Web/PWA 控制台）。完整分期进度与测试基线见[实施路线图](docs/architecture/roadmap.md)与[验收矩阵](docs/dev/architecture/acceptance-matrix.md)。

## 5 分钟本地快速体验

只需 Docker 与 Go 1.27+，一条命令即可在本机启动 PostgreSQL + pgvector、自动执行数据库迁移、初始化账号并打开 Web 控制台：

```bash
./scripts/dev-quickstart.sh
```

或使用 Docker Compose：

```bash
docker compose up -d --build
docker compose exec hub agent-hub bootstrap \
  --owner-email admin@local.dev --owner-password 'ChangeMe123!'
```

启动后访问 `http://127.0.0.1:8443` 登录 Web 控制台；在另一终端进入任意 Git 仓库执行 `go run ./cmd/agent-node setup --hub http://127.0.0.1:8443` 即可接入本机执行节点。详细图文路径与生产自部署请先看 **[第一次运行指南](docs/guide/first-run.md)** 与 **[自托管部署指南](docs/ops/self-hosting.md)**。

## 实现状态

- 已交付：Hub 控制面与双平面 Gateway、WireGuard 星型中继与零配置入网、LLM Gateway、审批状态机、任务看板与内置控制面工具、标签自动分类（00007/00008）、跨设备 A2A 委派与双向 Git 同步、长期记忆队列与混合检索（MVP Phase 2/3 核心后端能力，[#20](https://github.com/devcxl/agent-mesh/issues/20)–[#23](https://github.com/devcxl/agent-mesh/issues/23)）；
- 已交付：Web 与 MyGo 桌面端的**飞行控制台**外壳（左栏导航 + 状态栏 + 命令面板 + 深浅主题 + 中英文）、可编辑看板、会话浏览/历史/实时 transcript、审批、文件、检查点、Passkey/Web Push 设置、自助字体（[#115](https://github.com/devcxl/agent-mesh/pull/115)–[#121](https://github.com/devcxl/agent-mesh/pull/121)）；
- 已交付：**多轮会话**（`waiting_input` / `AppendUserMessage` / `WaitForTurn` / `CloseSession`；`agent-node --follow` 连续 3 轮 + 附件）与 Web/Desktop 输入框（[#122](https://github.com/devcxl/agent-mesh/issues/122)）；
- 已交付：**管理控制台**（工作区/成员/设备/入网、智能体管理、模型目录/密钥/通知渠道、用量/记忆/A2A、审计流）Web + Desktop（[#123](https://github.com/devcxl/agent-mesh/issues/123)）；
- 已交付：**智能体管理**：`AdminService` `GetAgent`/`CreateAgent`/`UpdateAgent`/`DeleteAgent`（工作区 Owner/Admin，全局智能体保持只读）、工具授权/审批策略编辑、默认智能体唯一性、被会话或委派引用时拒绝删除；Web/Desktop 管理台表单与 `agent-cli agent list|get|create|update|delete`，与内置工具 `agent_create`/`agent_update` 共享 `internal/hub/agentcfg` 校验（[#174](https://github.com/devcxl/agent-mesh/pull/174)）；
- 已交付：**常驻节点 daemon**（`agent-node --daemon` / `--max-sessions`、`WaitForWork`、统一容量启动与首条指令）、桌面 supervisor + queued/reused UI、Web queued/reused 反馈与会话恢复（[#140](https://github.com/devcxl/agent-mesh/issues/140)、[#142](https://github.com/devcxl/agent-mesh/issues/142)、[#146](https://github.com/devcxl/agent-mesh/issues/146)）；
- 已交付：**历史与可观测**（通知投递历史、持久审计事件/回填/变更钩子、用量周期快照、记忆查询嵌入/状态/重嵌入），Web + Desktop 管理界面（[#141](https://github.com/devcxl/agent-mesh/issues/141)）；
- 已交付：**Hub 内置控制面工具接入 `agent-node`**：按 session/agent 发现启用授权与 `approval_policy`、`execution_target=hub` 合并与 `ExecuteBuiltin` 路由、审批/栅栏/确定性幂等键、daemon 每 worker 隔离（[#159](https://github.com/devcxl/agent-mesh/issues/159)）；
- 已交付：**桌面本地节点 daemon 设置与监督加固**：`node-settings.json` 持久化（CLI > env > 文件 > 默认）、自有子进程热应用重启、外部节点不停止并显示 Restart required 横幅、稳定健康窗口后才重置退避、按设备隔离状态目录与 daemon 锁/socket/token 恢复（[#161](https://github.com/devcxl/agent-mesh/pull/161)；[#154](https://github.com/devcxl/agent-mesh/issues/154) 剩余项仍开放）；
- 已交付：**`agent-node setup` 一键节点入网与自运维**：独立节点二进制保持不并入 `agent-cli`；交互登录/入网令牌、workspace 自动选择、自动检测/重复 `--worktree` 注册、WG 密钥生成、0600 非密钥配置 + 独立 token/key 文件（CLI > env > config > 默认，相对路径按配置目录解析）、loopback 直连内网/远程用户态 WireGuard + 公网 WSS 回退自动选择、Linux `--system` hardened systemd（sudo 用 `$SUDO_USER`，纯 root 回退专用账号，自动 `ReadWritePaths`、安装/备份/启用/启动校验）、幂等重跑复用设备令牌、`agent-node status`/`doctor`（不输出秘密，可操作失败非零）；见 [ADR-0016](docs/adr/0016-node-setup-ownership.md)、[CONTEXT.md](CONTEXT.md)；`agent-cli node token/join/worktree` 保持为 Hub/自动化路径；
- 已交付：**审批连续性与 Hub 权威执行声明协议 v1**：跨节点重启恢复审批、`ListSessionApprovals`、`Get/Claim/CompleteApprovalExecution`、`authorized`/`claimed`/`completed` 状态、legacy/pre-cutover 审批 fail-closed 与手动核对、waiter 心跳/清理与 discovery 排除/对账、当前 head/活租约校验、普通等待后 abort + `expected_head_message_id` CAS、modified approval claim 指纹重绑、结果上限/脱敏（[#162](https://github.com/devcxl/agent-mesh/pull/162)、[#164](https://github.com/devcxl/agent-mesh/pull/164)、[#166](https://github.com/devcxl/agent-mesh/pull/166)、[#167](https://github.com/devcxl/agent-mesh/pull/167)）；
- 已交付：**检查点恢复收敛（beta.10 起默认仅对话恢复）**：默认/发布构建**不暴露破坏性工作树恢复**（仅 `-tags agentmesh_restore_dev` 开发/CI 能力），Desktop 先调用只读 Hub `PreflightRestoreCheckpoint`（鉴权/fencing/active-epoch 预检）再调用 Hub `RestoreCheckpoint` 切换对话分支（不调用 Node restore/complete/status/reconcile），并在 UI/状态/横幅明确说明本地文件与 Git 工作树未改变；未解决/损坏的 `restore-state` 触发 fail-closed 隔离（single/follow 拒绝执行，daemon 跳过受影响工作树，保留 artifact 并在 `/v1/status` 暴露），Hub preflight/restore 强制写权限（[#165](https://github.com/devcxl/agent-mesh/pull/165)、[#167](https://github.com/devcxl/agent-mesh/pull/167)；[#84](https://github.com/devcxl/agent-mesh/issues/84) 仍开放，后续独立 PR 启用）；
- 已交付：443/TCP WSS 弱网降级（[#24](https://github.com/devcxl/agent-mesh/issues/24)）；
- 仍开放：破坏性工作树恢复启用（[#84](https://github.com/devcxl/agent-mesh/issues/84)，后续独立 PR）、daemon 运维边界剩余项（[#154](https://github.com/devcxl/agent-mesh/issues/154)：Windows live daemon E2E、A2A daemon 模式）、投递重试/审计与用量扩展/真实嵌入（[#155](https://github.com/devcxl/agent-mesh/issues/155)）、MyGo 前置 Spike 收尾（[#4](https://github.com/devcxl/agent-mesh/issues/4)）、Windows AppContainer（[#42](https://github.com/devcxl/agent-mesh/issues/42)）及 [#43–#52](https://github.com/devcxl/agent-mesh/issues/43) 中的后续增强；
- **beta.12 验证基线**：根 `go test -race -count=1 ./...` **39 packages ok**（新增 `internal/hub/agentcfg`）；默认真实二进制 E2E **39/39**（159.4s，含智能体/管理台既有场景）、桌面真实 UI 套件与新增智能体 headless 视图测试通过、dev-capability restore UI **3/3** + 真实二进制 **3/3**、Web 真实浏览器 E2E 通过（含智能体只读列表回归）、schema **v24**（无迁移，44 张表 / 38 张 FORCE RLS；up/down/up、`tests/db/migrations/run.sh` 与全部 `tests/db/check_*.sql` 通过）、docs build 与 i18n 8/8、`buf lint`/`buf breaking` vs `v0.0.1-beta.11`、`sqlc generate` 干净；PR #174 CI `49931825345`、desktop-ui-e2e `49931825279`、web-real-e2e `49931825414`、web-push-e2e `49931825270`、docs `49931825281`；合并后 main CI `49933903349`、desktop-ui-e2e `49933903497`、docs `49933903318`（本特性新增实跑结果见 `docs/dev/architecture/acceptance-matrix.md` 的 beta.12 交付记录）。

## Web / Desktop 飞行控制台

Web/PWA 与 MyGo 桌面端共享同一套“飞行控制台”视觉与信息架构：左侧视图导航、顶部上下文栏、实时 mesh rail、右侧检查器抽屉，以及 `⌘K` / `Ctrl+K` 命令面板。日常使用不需要打开终端：

- **看板**：新建/编辑/拖拽/归档任务，WIP 限制与覆盖确认、标签与分类建议、依赖 DAG、直接发起运行；
- **会话**：`ListSessions` 列表、状态筛选、历史分页、实时 SSE transcript、检查点创建与**仅对话历史恢复**（默认不修改本地文件与 Git 工作树；破坏性工作树恢复在 beta.10 起默认构建停用，跟踪 [#84](https://github.com/devcxl/agent-mesh/issues/84)）；
- **多轮追问**：`waiting_input` 会话可直接追加文本或图片（`AppendUserMessage`），节点以 `agent-node --follow` 连续执行并在结束后回到等待输入；客户端可关闭会话；
- **文件**：上传（SHA-256 + 预签名 PUT）、预览、下载、删除与配额；
- **审批**：聚合待办、批准/修改后批准/拒绝，修改参数前做 JSON 校验；
- **设置**：主题、语言、账户、Passkey、Web Push、Hub/工作区信息；
- **管理控制台**：工作区/成员/设备与入网、智能体创建/编辑/删除与工具授权、模型目录/供应商/密钥/通知渠道、用量与预算、记忆检索/验证、A2A 委派监控、任务/审批审计流（Owner/Admin 可见，RLS 与服务端角色双重校验）；
- **桌面端额外能力**：同机 node 健康、任务编辑、标签策略与手动重分类、会话历史与文件视图、命令面板。

![Web 飞行控制台（浅色，1440×900）](docs/dev/design/screenshots/desktop.png)

更多截图：[深色](docs/dev/design/screenshots/dark.png) · [390px 移动端](docs/dev/design/screenshots/mobile.png)。设计契约见 [`docs/dev/design/frontend-overhaul.md`](docs/dev/design/frontend-overhaul.md)。

## 部署与自托管

v0.0.1-beta 支持在单台 Linux VPS 上自托管 Hub（PostgreSQL 16 + pgvector + WireGuard 星型中继），Node 与 Desktop 按平台发布。完整、可复制粘贴的步骤（发布校验、systemd/密钥/迁移、443/TCP+UDP、Node 入网、Desktop 安装、升级与故障排查）见 **[docs/ops/self-hosting.md](docs/ops/self-hosting.md)**。

> 节点入网主路径是 `agent-node setup --hub <URL>`（交互登录、生成配置并默认以 daemon 模式 `--max-sessions 4` 启动；`sudo agent-node setup --hub <URL> --system` 安装 Linux systemd 服务；`--enroll-token --no-run` 用于 CI；`agent-node status`/`doctor` 用于验证）。既有单轮/`--follow`/`--daemon --max-sessions N` 用法保持兼容，手工与平台安装脚本见指南 §4。桌面端可在设置页持久化 autostart/mode/max-sessions（`<data-dir>/node-settings.json`，0600；自有子进程热应用，外部节点显示 Restart required）；审批跨节点重启连续性已支持，但 legacy 预 cutover 审批 fail-closed、需人工核对；破坏性工作树恢复默认停用，仅 `agentmesh_restore_dev` 开发/CI 构建保留，详见[自托管升级说明](docs/ops/self-hosting.md#61-升级)。

## 文档导航

| 文档 | 内容 |
|---|---|
| [docs/guide/what-is-agent-mesh.md](docs/guide/what-is-agent-mesh.md) | **新手必读**：5 分钟看懂定位、术语与核心场景 |
| [docs/guide/first-run.md](docs/guide/first-run.md) | **第一次运行**：本地 5 分钟试跑、Web/Desktop 接入与第一轮 AI 任务 |
| [docs/guide/core-concepts.md](docs/guide/core-concepts.md) | 核心概念速查（Hub / Node / Worktree / 审批 / 检查点） |
| [docs/ops/self-hosting.md](docs/ops/self-hosting.md) | **自托管部署指南**：Linux VPS 部署、WireGuard、TLS、升级与故障排查 |
| [docs/architecture/overview.md](docs/architecture/overview.md) | 系统总览、拓扑分层与三条流量平面 |
| [docs/architecture/roadmap.md](docs/architecture/roadmap.md) | MVP 三期实施路线图、`go.work` 解耦与 MyGo 前置 Spike |
| [docs/architecture/hub.md](docs/architecture/hub.md) | 中心控制面 `agent-hub`（Auth/RBAC、LLM Gateway、Reaper 与对账） |
| [docs/architecture/node.md](docs/architecture/node.md) | 设备执行节点 `agent-node`（零出站沙箱、AST 策略、双向 GitOps、MCP 宿主） |
| [docs/architecture/desktop.md](docs/architecture/desktop.md) | 桌面端 `agent-desktop`（MyGo）、UDS 本地通信与看板 UI |
| [docs/architecture/builtin-tools.md](docs/architecture/builtin-tools.md) | 本地编码工具与控制面内置工具目录、授权收紧与幂等执行 |
| [docs/architecture/tag-classification.md](docs/architecture/tag-classification.md) | 标签自动分类：TypeSafe / OpenCode Console / Gemini 接入、队列契约与拒绝反馈 |
| [docs/architecture/memory.md](docs/architecture/memory.md) | 长期记忆提炼：确定性/LLM 提取器、Vault+模型目录接线、费用与隐私边界 |
| [docs/architecture/runtime-flows.md](docs/architecture/runtime-flows.md) | 核心运行时闭环（入网、审批 TOCTOU、双向委派、对账、看板、分类、流式续传） |
| [docs/dev/architecture/multi-turn-sessions.md](docs/dev/architecture/multi-turn-sessions.md) | 多轮会话契约：`waiting_input`、append/turn-end/wait/close、`agent-node --follow` |
| [docs/dev/architecture/task-execution.md](docs/dev/architecture/task-execution.md) | 统一启动/容量、首条指令、`WaitForWork` 与常驻 `--daemon` 执行契约 |
| [docs/dev/architecture/admin-console.md](docs/dev/architecture/admin-console.md) | 管理控制台：Phase A/B、权限矩阵、用量/记忆/A2A/审计语义 |
| [docs/ops/self-hosting.md](docs/ops/self-hosting.md) | **自托管部署指南**：Hub/PostgreSQL/WireGuard/TLS、Node 入网（含 `agent-node setup` 与 beta.11→beta.12 无迁移升级）、Desktop 安装与运维 |
| [docs/architecture/tech-stack.md](docs/architecture/tech-stack.md) | Go 技术栈选型、`go.work` 多模块解耦与 Monorepo 结构 |
| [docs/database/schema.md](docs/database/schema.md) | 44 张表（schema v24）数据库设计、复合外键、RLS 行级安全与写入契约 |
| [CONTEXT.md](CONTEXT.md) | 产品术语表（Hub、Device、Enrollment Token、Node Runtime、Setup、CLI 边界等） |
| [docs/adr/](docs/adr/) | 关键架构决策记录（ADR-0001 ~ 0016） |
| [sql/migrations/](sql/migrations/) · [数据库升级说明](docs/database/migrations.md) | goose 迁移（`00001`~`00024`，schema v24；`00017` 为空号）、带数据升级注意事项与故障恢复 |

## 技术基线

- **数据库**：PostgreSQL 16+（composite FK、`ON DELETE SET NULL (col)`、`FORCE ROW LEVEL SECURITY`、`NUMERIC(18,6)`）、pgvector 0.8+（HNSW `iterative_scan`）、pg_trgm
- **网络**：WireGuard 星型中继（Hub 固定 `10.66.0.1/16`，监听 443/UDP）+ 已交付的 443/TCP WSS 弱网降级（[#24](https://github.com/devcxl/agent-mesh/issues/24)）
- **语言/框架**：Go（`go.work` 仅串联服务端根模块；`cmd/agent-desktop` 为独立 `go.mod`，刻意不列入 `go.work`，以 `GOWORK=off` 单独构建/测试，桌面端 Go 1.27.3+）、pgx/v5、sqlc、goose、ConnectRPC；WireGuard/防火墙通过系统 `wg`、`nft` CLI 管理（未引入 `wgctrl-go`/`google/nftables`）
- **桌面端**：MyGo（`github.com/egoist/mygo`，原生 UI `ui` 包，纯 Go 无 cgo）
- **标签分类**：TypeSafe System One / OpenCode Console System One / Gemini API / 本地 Ollama（统一 `TagClassifier` 适配层）
- **存储**：对象存储（S3 / Cloudflare R2 / MinIO），按工作空间隔离预签名直传 + `storage_objects` 引用计数

## 仓库结构

```text
agent-mesh/
├── go.work            # 仅串联服务端根模块（桌面端独立模块不列入）
├── cmd/               # agent-hub / agent-node / agent-desktop（独立 go.mod）/ agent-cli
├── web/               # Web / PWA 飞行控制台（看板/会话/审批/文件/设置，go:embed 托管）
├── proto/             # ConnectRPC 协议定义
├── sql/migrations/    # goose 迁移脚本（00001 ~ 00024，schema v24）
├── tests/db/          # PostgreSQL 迁移升级与契约测试（check_scope/execution/queue/auth_rls）
├── internal/          # db / hub / node / llm / protocol
├── cmd/agent-desktop/internal/desktop/  # MyGo 桌面端（app/views/kanban/tags 等视图与客户端）
├── docs/              # 架构、路线图、ADR 与数据库设计文档
└── deploy/            # systemd / launchd / 安装脚本
```
