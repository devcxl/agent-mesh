# agent-mesh

[![文档站点](https://img.shields.io/badge/%E6%96%87%E6%A1%A3-GitHub%20Pages-0f766e?logo=readthedocs&logoColor=white)](https://devcxl.github.io/agent-mesh/)
[![新手入门](https://img.shields.io/badge/%E6%96%B0%E6%89%8B%E5%85%A5%E9%97%A8-5%20%E5%88%86%E9%92%9F%E7%9C%8B%E6%87%82-0ea5e9)](https://devcxl.github.io/agent-mesh/guide/what-is-agent-mesh)

多端协同 AI Coding Agent 工作台：**公网 Hub 星型 WireGuard 中继 + 端侧零出站沙箱执行节点 + Web/PWA 与 MyGo 原生桌面端**，同时支持**个人零配置**与**小团队 RBAC 隔离**的多设备并行编码、跨机多 AI 委派、远程审批、任务看板与工作空间标签管理。

> **当前版本**：`v0.0.1-beta.17`（PostgreSQL 16 + pgvector schema **v27**；`agent-hub` 已内置数据库迁移与 Web/PWA 控制台）。完整分期进度与测试基线见[实施路线图](docs/architecture/roadmap.md)与[验收矩阵](docs/dev/architecture/acceptance-matrix.md)。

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

## 能力概览

- **Hub 控制面**：账号/RBAC/RLS、工作空间、设备与入网、任务看板、会话、审批状态机、内置控制面工具、模型目录与 LLM Gateway、标签自动分类、长期记忆、A2A 委派、通知渠道与投递历史、审计与用量；
- **Node 运行时**：零出站沙箱与 Shell AST 策略、Worktree 租约与检查点、双向 GitOps、MCP 宿主、`agent-node setup` 一键入网、`--follow` 多轮与 `--daemon` 常驻执行；
- **客户端**：Web/PWA 与 MyGo 桌面端共享“飞行控制台”（看板、会话、审批、文件、检查点、设置、管理控制台），桌面端额外提供本机节点监督、任务编辑与标签策略；
- **网络**：Hub 星型 WireGuard 中继 + 443/TCP WSS 弱网降级；
- **已知限制与跟踪项**：破坏性工作树恢复默认停用（仅 `agentmesh_restore_dev` 开发构建），legacy/pre-cutover 审批需人工核对，详见[实施路线图](docs/architecture/roadmap.md)与[验收矩阵](docs/dev/architecture/acceptance-matrix.md)。

版本变更历史见 GitHub Releases 与[验收矩阵](docs/dev/architecture/acceptance-matrix.md)；当前 schema 为 v27（45 张表 / 41 张 FORCE RLS）。

## Web / Desktop 飞行控制台

Web/PWA 与 MyGo 桌面端共享同一套“飞行控制台”视觉与信息架构：左侧视图导航、顶部上下文栏、实时 mesh rail、右侧检查器抽屉，以及 `⌘K` / `Ctrl+K` 命令面板。日常使用不需要打开终端：

- **看板**：新建/编辑/拖拽/归档任务，WIP 限制与覆盖确认、标签与分类建议、依赖 DAG、直接发起运行；
- **会话**：`ListSessions` 列表、状态筛选、历史分页、实时 SSE transcript、检查点创建与**仅对话历史恢复**（默认不修改本地文件与 Git 工作树；破坏性工作树恢复仅在 `agentmesh_restore_dev` 开发构建中可用）；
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
| [docs/guide/reading-map.md](docs/guide/reading-map.md) | 按角色的阅读路线（初学者 / 后端 / 运维） |
| [docs/guide/glossary.md](docs/guide/glossary.md) | 术语表 |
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
| [docs/dev/architecture/admin-console.md](docs/dev/architecture/admin-console.md) | 管理控制台：权限矩阵、用量/记忆/A2A/审计语义 |
| [docs/architecture/tech-stack.md](docs/architecture/tech-stack.md) | Go 技术栈选型、`go.work` 多模块解耦与 Monorepo 结构 |
| [docs/database/schema.md](docs/database/schema.md) | 45 张表（schema v27）数据库设计、复合外键、RLS 行级安全与写入契约 |
| [CONTEXT.md](CONTEXT.md) | 产品术语表（Hub、Device、Enrollment Token、Node Runtime、Setup、CLI 边界等） |
| [docs/adr/](docs/adr/) | 关键架构决策记录（ADR-0001 ~ 0016） |
| [sql/migrations/](sql/migrations/) · [数据库升级说明](docs/database/migrations.md) | goose 迁移（`00001`~`00027`，schema v27；`00017` 为空号）、带数据升级注意事项与故障恢复 |

## 技术基线

- **数据库**：PostgreSQL 16+（composite FK、`ON DELETE SET NULL (col)`、`FORCE ROW LEVEL SECURITY`、`NUMERIC(18,6)`）、pgvector 0.8+（HNSW `iterative_scan`）、pg_trgm
- **网络**：WireGuard 星型中继（Hub 固定 `10.66.0.1/16`，监听 443/UDP）+ 已交付的 443/TCP WSS 弱网降级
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
├── sql/migrations/    # goose 迁移脚本（00001 ~ 00027，schema v27；00017 为空号）
├── tests/db/          # PostgreSQL 迁移升级与契约测试（check_scope/execution/queue/auth_rls）
├── internal/          # db / hub / node / llm / obs / protocol
├── cmd/agent-desktop/internal/desktop/  # MyGo 桌面端（app/views/kanban/tags 等视图与客户端）
├── docs/              # 架构、路线图、ADR 与数据库设计文档
└── deploy/            # systemd / launchd / 安装脚本
```
