# agent-mesh

多端协同 AI Coding Agent 工作台：**公网 Hub 星型 WireGuard 中继 + 端侧沙箱执行节点 + MyGo 原生桌面端**，面向个人与小团队的多设备并行编码、跨机多 AI 委派、远程审批、任务看板与工作空间标签管理场景。

当前仓库处于**设计阶段**，代码尚未落地。设计文档已完整覆盖数据库 Schema（27 张表）、控制面/执行面/桌面端架构、标签自动分类与内置工具层。

## 文档导航

| 文档 | 内容 |
|---|---|
| [docs/architecture/overview.md](docs/architecture/overview.md) | 系统总览、拓扑分层与三条流量平面 |
| [docs/architecture/hub.md](docs/architecture/hub.md) | 中心控制面 `agent-hub` 设计 |
| [docs/architecture/node.md](docs/architecture/node.md) | 设备执行节点 `agent-node` 设计 |
| [docs/architecture/desktop.md](docs/architecture/desktop.md) | 桌面端 `agent-desktop`（MyGo）与看板 UI |
| [docs/architecture/builtin-tools.md](docs/architecture/builtin-tools.md) | 内置工具目录、默认授权与执行模型 |
| [docs/architecture/tag-classification.md](docs/architecture/tag-classification.md) | 标签自动分类：TypeSafe / OpenCode Console / Gemini 接入与映射 |
| [docs/architecture/runtime-flows.md](docs/architecture/runtime-flows.md) | 核心运行时闭环（含看板任务与标签分类） |
| [docs/architecture/tech-stack.md](docs/architecture/tech-stack.md) | Go 技术栈选型与 Monorepo 结构 |
| [docs/database/schema.md](docs/database/schema.md) | 27 张表数据库设计说明 |
| [docs/adr/](docs/adr/) | 关键架构决策记录（ADR-0001 ~ 0011） |
| [sql/migrations/](sql/migrations/) · [数据库升级说明](docs/database/migrations.md) | goose 迁移、带数据升级注意事项与故障恢复 |

## 技术基线

- **数据库**：PostgreSQL 16+，pgvector（HNSW 向量索引），pg_trgm
- **网络**：WireGuard 星型中继（Hub 固定 `10.66.0.1/16`，监听 443/UDP）
- **语言/框架**：Go 1.27.3+、pgx/v5、sqlc、goose、ConnectRPC、wgctrl-go
- **桌面端**：MyGo（`github.com/egoist/mygo`，原生 UI `ui` 包，纯 Go 无 cgo）
- **标签分类**：TypeSafe System One、Gemini API、OpenCode Go（统一 `TagClassifier` 适配层）
- **存储**：对象存储（S3 / Cloudflare R2 / MinIO），预签名直传

## 规划中的仓库结构

```text
agent-mesh/
├── cmd/               # agent-hub / agent-node / agent-desktop / agent-cli
├── proto/             # ConnectRPC 协议定义
├── sql/migrations/    # goose 迁移脚本
├── internal/          # db / hub / node / desktop / llm / protocol
├── docs/              # 架构与数据库设计文档
└── deploy/            # systemd / launchd / 安装脚本
```
