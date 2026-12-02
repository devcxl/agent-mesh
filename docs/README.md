# agent-mesh 设计文档

本目录描述多端协同 AI Coding Agent 工作台的设计。数据库契约以 [`sql/migrations/`](../sql/migrations/) 按版本顺序执行后的结果为准；部署前阅读[数据库升级说明](database/migrations.md)。

## 阅读顺序

| # | 文档 | 说明 |
|---|---|---|
| 1 | [architecture/overview.md](architecture/overview.md) | 先读：拓扑、三平面、角色与设计原则 |
| 2 | [architecture/hub.md](architecture/hub.md) | 中心控制面 `agent-hub` 的模块与部署基线 |
| 3 | [architecture/node.md](architecture/node.md) | 设备执行节点 `agent-node` 的模块与安全隔离 |
| 4 | [architecture/desktop.md](architecture/desktop.md) | 桌面端 `agent-desktop`（MyGo）与看板/标签 UI |
| 5 | [architecture/builtin-tools.md](architecture/builtin-tools.md) | 内置工具目录、默认授权与执行模型 |
| 6 | [architecture/tag-classification.md](architecture/tag-classification.md) | 标签自动分类：TypeSafe / OpenCode Console / Gemini 接入与映射 |
| 7 | [architecture/runtime-flows.md](architecture/runtime-flows.md) | 入网、审批回滚、跨机委派、看板任务、标签分类、上下文压缩 |
| 8 | [database/schema.md](database/schema.md) | 27 张表设计、索引、关键 SQL 与演进记录 |
| 9 | [architecture/tech-stack.md](architecture/tech-stack.md) | Go 技术栈选型与 Monorepo 目录 |
| 10 | [adr/](adr/) | 关键架构决策记录（ADR-0001 ~ 0011） |

## 文档约定

- 正文使用中文；表名、字段名、协议名等标识符保持英文，与 DDL 一致。
- 架构图使用 Mermaid，GitHub 原生渲染。
- ADR 一经采纳只允许追加「状态变更」，不允许重写历史结论；推翻旧决策时新增 ADR 并回链。
- 数据库设计的唯一事实来源是 `sql/migrations/` 下的迁移脚本，文档与 DDL 冲突时以 DDL 为准并修正文档。

## 设计阶段

当前处于设计阶段（V1 范围），已明确砍掉自研 P2P 组网、离线多主同步、定时任务调度与离线信箱等重成本特性，取舍理由见各 ADR。任务看板、MyGo 桌面端、工作空间标签与自动分类、内置控制面工具为 V1 新增核心特性。
