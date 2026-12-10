# agent-mesh 设计文档

本目录描述多端协同 AI Coding Agent 工作台的架构与数据库契约。数据库契约以 [`sql/migrations/`](../sql/migrations/)（`00001`~`00010`）按版本顺序执行后的结果为准；部署前阅读[自托管部署指南](ops/self-hosting.md)与[数据库升级说明](database/migrations.md)。

## 阅读顺序

| # | 文档 | 说明 |
|---|---|---|
| 1 | [architecture/overview.md](architecture/overview.md) | 先读：拓扑、三平面、个人/小团队模型与设计原则 |
| 2 | [architecture/roadmap.md](architecture/roadmap.md) | MVP 三期分期、`go.work` 解耦与 MyGo 前置 Spike |
| 3 | [architecture/hub.md](architecture/hub.md) | 中心控制面 `agent-hub`（含 Auth/RBAC、LLM Gateway、Reaper 与对账） |
| 4 | [architecture/node.md](architecture/node.md) | 设备执行节点 `agent-node`（零出站沙箱、AST 策略、双向 GitOps） |
| 5 | [architecture/desktop.md](architecture/desktop.md) | 桌面端 `agent-desktop`（MyGo）、UDS 通信与看板/标签 UI |
| 6 | [architecture/builtin-tools.md](architecture/builtin-tools.md) | 本地编码工具与控制面内置工具目录、默认授权与幂等执行 |
| 7 | [architecture/tag-classification.md](architecture/tag-classification.md) | 标签自动分类：TypeSafe / OpenCode Console / Gemini 接入与队列契约 |
| 8 | [architecture/memory.md](architecture/memory.md) | 长期记忆提炼：确定性/LLM 提取器、Vault+模型目录接线、费用边界 |
| 9 | [architecture/runtime-flows.md](architecture/runtime-flows.md) | 入网、审批 TOCTOU、双向委派、对账、看板、分类、上下文压缩与流式续传 |
| 10 | [database/schema.md](database/schema.md) | 37 张表总览、复合外键、RLS 行级安全与演进记录 |
| 11 | [database/scope-integrity.md](database/scope-integrity.md) · [execution-lifecycle.md](database/execution-lifecycle.md) · [classification-queue.md](database/classification-queue.md) | 00005 / 00006 / 00007 数据库写入契约 |
| 12 | [database/migrations.md](database/migrations.md) | 数据库升级演练、带数据升级与故障恢复 |
| 13 | [ops/self-hosting.md](ops/self-hosting.md) | **自托管部署指南**：Hub/PostgreSQL/WireGuard/TLS、Node 入网、Desktop 安装与运维 |
| 14 | [architecture/tech-stack.md](architecture/tech-stack.md) | Go 技术栈选型与 Monorepo 目录 |
| 15 | [adr/](adr/) | 关键架构决策记录（ADR-0001 ~ 0015） |

## 文档约定

- 正文使用中文；表名、字段名、协议名等标识符保持英文，与 DDL 一致。
- 架构图使用 Mermaid，GitHub 原生渲染。
- ADR 一经采纳只允许追加「状态变更」，不允许重写历史结论；推翻旧决策时新增 ADR 并回链。
- 数据库设计的唯一事实来源是 `sql/migrations/` 下的迁移脚本，文档与 DDL 冲突时以 DDL 为准并修正文档。
