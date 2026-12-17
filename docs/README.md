# agent-mesh 文档

> **一句话总结**：这里既有给第一次接触项目的人看的“人话版”入门，也有架构、数据库、运维和 ADR 的完整技术契约。

**在线文档站点**：<https://devcxl.github.io/agent-mesh/>

## 先选一条阅读路线

| 你是…… | 推荐路线 | 大约时间 |
|---|---|---|
| **第一次听说这个项目** | [Agent-Mesh 是什么](guide/what-is-agent-mesh.md) → [核心概念速查](guide/core-concepts.md) → [阅读地图](guide/reading-map.md) | 15 分钟 |
| **想本地跑起来 / 参与开发** | [第一次运行](guide/first-run.md) → [系统架构总览](architecture/overview.md) → [核心运行时闭环](architecture/runtime-flows.md) → [数据库设计](database/schema.md) | 2~3 小时 |
| **负责部署和值班** | [自托管部署指南](ops/self-hosting.md) → [离线密钥托管](ops/backup-secrets.md) → [灾难恢复运行手册](ops/dr-runbook.md) → [生产可观测性](ops/observability.md) | 1.5 小时 |

遇到不懂的词，先查[术语表](guide/glossary.md)；想按角色安排顺序，看[阅读地图](guide/reading-map.md)。

## 项目简介

本目录描述多端协同 AI Coding Agent 工作台的架构与数据库契约。数据库契约以 [`sql/migrations/`](../sql/migrations/)（`00001`~`00024`，schema **v24**；`00017` 为空号；44 张表 / 38 张 FORCE RLS）按版本顺序执行后的结果为准；部署前阅读[自托管部署指南](ops/self-hosting.md)与[数据库升级说明](database/migrations.md)。

## 技术阅读顺序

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
| 10 | [database/schema.md](database/schema.md) | 44 张表总览（schema v24）、复合外键、RLS 行级安全与演进记录 |
| 11 | [database/scope-integrity.md](database/scope-integrity.md) · [execution-lifecycle.md](database/execution-lifecycle.md) · [classification-queue.md](database/classification-queue.md) | 00005 / 00006 / 00007 数据库写入契约 |
| 12 | [database/migrations.md](database/migrations.md) | 数据库升级演练、带数据升级与故障恢复 |
| 13 | [ops/self-hosting.md](ops/self-hosting.md) | **自托管部署指南**：Hub/PostgreSQL/WireGuard/TLS、Node 入网（`agent-node setup`）、Desktop 安装、beta.9→beta.10 升级、beta.10→beta.11 恢复收敛与 beta.11→beta.12 无迁移升级（智能体管理） |
| 14 | [architecture/tech-stack.md](architecture/tech-stack.md) | Go 技术栈选型与 Monorepo 目录 |
| 15 | [adr/](adr/) | 关键架构决策记录（ADR-0001 ~ 0015） |

## 运维与部署

| 文档 | 内容 |
|---|---|
| [ops/self-hosting.md](ops/self-hosting.md) | 单机公网 Hub 部署、TLS、WireGuard、Node 入网与升级 |
| [ops/backup-secrets.md](ops/backup-secrets.md) | Hub WireGuard 私钥与 Vault KEK 的离线托管 |
| [ops/dr-runbook.md](ops/dr-runbook.md) | 备份、恢复与换机演练 |
| [ops/observability.md](ops/observability.md) | 指标、Trace、日志与告警骨架 |
| [ops/a2a-delegation.md](ops/a2a-delegation.md) | A2A 委派端点（默认关闭） |

## 文档约定

- 正文使用中文；表名、字段名、协议名等标识符保持英文，与 DDL 一致。
- 架构图使用 Mermaid，GitHub 原生渲染，文档站点同样支持。
- ADR 一经采纳只允许追加「状态变更」，不允许重写历史结论；推翻旧决策时新增 ADR 并回链。
- 数据库设计的唯一事实来源是 `sql/migrations/` 下的迁移脚本，文档与 DDL 冲突时以 DDL 为准并修正文档。
- 入门文档用引用块写「一句话总结」，保证 GitHub 和文档站点都能正常渲染。
