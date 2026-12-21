# 阅读地图

> **一句话总结**：不用从第一页读到最后一页。按你的角色选一条路线，每篇只读你需要的部分。

> **读完你会知道**：
>
> - 初学者、后端开发、运维各自该读什么；
> - 每条路线大约要花多久；
> - 哪些文档可以暂时跳过。

## 路线一：初学者 / 产品与项目同学

**目标**：搞懂它是什么、能做什么、现在能不能用。**总时长约 25 分钟。**

| 顺序 | 文档 | 时间 | 为什么读 |
|---|---|---|---|
| 1 | [Agent-Mesh 是什么](what-is-agent-mesh.md) | 5 分钟 | 用类比建立整体印象 |
| 2 | [核心概念速查](core-concepts.md) | 8 分钟 | 把看板、会话、工作树等词对上号 |
| 3 | [第一次运行](first-run.md) | 6 分钟 | 知道要准备什么，以及哪些限制是真实的 |
| 4 | [系统架构总览](../architecture/overview.md) 的前 3 节 | 5 分钟 | 看清 Hub、节点、客户端三者的关系 |
| 5 | [实施路线图](../architecture/roadmap.md) | 3 分钟 | 判断哪些能力已经交付、哪些还在路上 |

**可以跳过**：数据库表结构、ADR 细节、WireGuard 配置。遇到术语回[术语表](glossary.md)查。

## 路线二：后端开发 / 想贡献代码

**目标**：能本地跑起来，理解运行时闭环，知道改哪里。**总时长约 2.5 小时**（不含动手调试）。

| 顺序 | 文档 | 时间 | 为什么读 |
|---|---|---|---|
| 1 | [Agent-Mesh 是什么](what-is-agent-mesh.md) | 5 分钟 | 先有全局图 |
| 2 | [核心概念速查](core-concepts.md) | 8 分钟 | 统一语言 |
| 3 | [系统架构总览](../architecture/overview.md) | 15 分钟 | 拓扑、三平面、设计原则 |
| 4 | [中心控制面 agent-hub](../architecture/hub.md) | 25 分钟 | 内部服务包与写入边界 |
| 5 | [设备执行节点 agent-node](../architecture/node.md) | 20 分钟 | 沙箱、租约、GitOps、A2A |
| 6 | [核心运行时闭环](../architecture/runtime-flows.md) | 30 分钟 | 入网、审批、委派、看板、续传的端到端流程 |
| 7 | [Go 技术栈与 Monorepo](../architecture/tech-stack.md) | 10 分钟 | 模块划分与构建方式 |
| 8 | [数据库设计](../database/schema.md) | 20 分钟 | 45 张表（schema v27）、复合外键、RLS |
| 9 | [执行生命周期契约](../database/execution-lifecycle.md) 与[同域完整性](../database/scope-integrity.md) | 20 分钟 | 改数据前必须知道的约束 |
| 9b | [数据访问约定](../dev/architecture/data-access.md) | 5 分钟 | sqlc 与 `store_pgx.go` 的分工、RLS 事务边界 |
| 10 | [内置工具目录](../architecture/builtin-tools.md) | 15 分钟 | 21 个 `builtin_key` 与授权/幂等 |
| 11 | [ADR 目录](../adr/0001-wireguard-star-relay.md) | 按需 | 遇到“为什么这样设计”时查 |

**建议动手顺序**：先按[第一次运行](first-run.md)把 Hub 跑起来，再读运行时闭环，最后看数据库契约。只读代码不跑，很容易被 RLS 和租约绕晕。

## 路线三：运维 / SRE / 自部署负责人

**目标**：安全上线、能备份、出事能恢复。**总时长约 1.5 小时**（不含实际部署）。

| 顺序 | 文档 | 时间 | 为什么读 |
|---|---|---|---|
| 1 | [自托管部署指南](../ops/self-hosting.md) | 40 分钟 | 端口、TLS、WireGuard、systemd、验收 |
| 2 | [离线密钥托管](../ops/backup-secrets.md) | 15 分钟 | Vault KEK 与 WireGuard 私钥丢了就全没了 |
| 3 | [灾难恢复运行手册](../ops/dr-runbook.md) | 20 分钟 | 备份、恢复、换机演练 |
| 4 | [数据库升级与恢复](../database/migrations.md) | 10 分钟 | 迁移只能前进，升级前要备份 |
| 5 | [生产可观测性](../ops/observability.md) | 10 分钟 | 指标、Trace、日志与告警骨架 |
| 6 | [A2A 委派端点](../ops/a2a-delegation.md) | 5 分钟 | 默认关闭；需要跨机委派时再开 |
| 7 | [设备执行节点](../architecture/node.md) 的“节点本地安全基线” | 10 分钟 | 理解沙箱与权限边界 |

**上线前检查清单**：

- [ ] 数据库已备份，且做过一次恢复演练；
- [ ] Vault KEK 与 Hub WireGuard 私钥离线保存，不跟服务器放在一起；
- [ ] 公网只开放 443/TCP 与 443/UDP，PostgreSQL 不暴露；
- [ ] TLS 证书或 ACME 配置有效，未把 Cloudflare 代理开到 WireGuard 端口；
- [ ] 知道当前版本节点默认单会话/`--follow` 单会话、`--daemon` 才多会话，以及破坏性工作树恢复默认停用（默认仅对话恢复，#84 仍开放）；
- [ ] 已读[已知限制](first-run.md#当前版本的已知限制)。

## 一条“只想排错”的捷径

| 你遇到的现象 | 直接跳转 |
|---|---|
| 不知道某个词是什么意思 | [术语表](glossary.md) |
| Hub 起不来 | [自托管指南](../ops/self-hosting.md) |
| 数据库迁移失败 | [数据库升级说明](../database/migrations.md) |
| 节点连不上、隧道不通 | [agent-node](../architecture/node.md) |
| 审批卡住 / 通知没发出去 | [核心运行时闭环](../architecture/runtime-flows.md) 的审批小节 |
| 想确认某个能力是否已实现 | [实施路线图](../architecture/roadmap.md) |

## 下一步

- 术语不确定 → [术语表](glossary.md)
- 准备动手 → [第一次运行](first-run.md)
