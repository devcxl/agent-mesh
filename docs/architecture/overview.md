# 系统架构总览

> **一句话总结**：agent-mesh 像一家“总店 + 分店”的 AI 编程工作台——公网上的总店统一记账和派活，每台电脑上的分店负责真正写代码。
>
> **读完你会知道**：
> 1. 系统里有哪些角色，各自负责什么；
> 2. 三条流量平面（内网控制、公网接入、大文件）分别怎么走；
> 3. 为什么要把执行关进断网沙箱、把状态集中到 Hub。
>
> **适合谁**：第一次接触本项目的开发者，以及想先看懂整体设计的运维、产品同学。陌生术语可查[术语表](../guide/glossary.md)，整体概念见[核心概念](../guide/core-concepts.md)。

## 0. 先打个比方

把 agent-mesh 想成一家连锁餐厅：

- **Hub 是总店前台兼调度中心**：所有分店先来登记，订单、账本、门禁和监控都放在总店；
- **node 是分店里的员工工位**：真正切菜、炒菜、打包（跑模型、改代码、执行命令）都在这里；
- **worktree 是员工自己的独立工作台**：同一份菜谱可以被多人同时改，但每个人在各自台面上改，不会互相踩手；
- **lease 是“借用工作台的期限”**：到期不续，别人就能接管，防止有人占着台面不动；
- **checkpoint 是游戏存档**：动手前先存一档，搞砸了可以回到干净状态。

## 1. 定位与目标

agent-mesh 是一套**多端协同 AI Coding Agent 工作台**：

- 同一工作空间（项目）可在多台设备、多个交互端之间协同，**同时支持个人零配置与小团队 RBAC（Role-Based Access Control，基于角色的访问控制）隔离**（`users` / `workspace_members` / `device_workspaces`）；
- 每个工作空间一个**任务看板**（Backlog → Ready → Active → Review → Done），支持子任务与依赖 DAG（Directed Acyclic Graph，有向无环图，表示“谁必须先做完”），卡片可一键拉起 Agent 会话；
- 编码会话强绑定 Git Worktree，支持非破坏性分支回滚（`head_message_id`）与「对话 + 代码」联合快照；beta.10 默认/发布构建只提供**仅对话历史恢复**（不改本地文件/Git 工作树），破坏性工作树恢复由 `agentmesh_restore_dev` 开发/CI 构建保留，[#84](https://github.com/devcxl/agent-mesh/issues/84) 仍开放待后续独立 PR 启用；
- 支持跨设备多 AI 委派（`git bundle` 含未 push commit + 双向回传合并）；
- 高危工具调用可挂起，通过自托管通知通道（Web Push / Webhook / ntfy / Bark / IM）推送审批并做 TOCTOU（Time-of-Check to Time-of-Use，检查之后、真正执行之前状态可能已被改掉的风险）树校验；
- 长期记忆按工作空间隔离，支持向量 + 全文混合检索（向量检索负责“意思相近”，全文检索负责“字面命中”）；
- 工作空间拥有标签词表，每个任务支持多标签；标签可由 TypeSafe System One / OpenCode Console / Gemini 自动分类。

## 2. 架构原则

1. **Hub-first 单写中心**：中心控制面是唯一写入口；V1 不支持离线多主写入，节点侧仅做只读缓存与断网容错。
2. **网络极简**：放弃自研 P2P 打洞 / STUN / DERP，改用 WireGuard（一种加密 VPN 隧道协议）星型中继（Hub-and-Spoke，所有节点只连中心 Hub），所有节点只与 Hub 建立一条隧道。
3. **执行不裸奔**：本地命令默认在**完全断网（Zero Egress）**的 OS 沙箱内执行（禁止直连 Hub 与模型 API，包管理走宿主受控代理）；云端 LLM 统一由 Hub 代理调用，密钥永不离 Hub；审批下沉到 Shell AST（把命令解析成语法树再判断，而不是靠字符串匹配）与 `os.Root` 路径级规则。
4. **大文件旁路**：附件、超长工具日志、Checkpoint Diff / Git Bundle 由 Hub 签发预签名 URL，端侧直传/直拉对象存储（按工作空间隔离路径 + `storage_objects` 引用计数），不占用 Hub 中继带宽。
5. **状态可重建与全链路自愈**：Hub 进程完全无状态，全部状态在 PostgreSQL；`worktrees` / `sessions` / `agent_delegations` / 分类与记忆队列统一采用**租约 + 心跳 + Fencing Token（栅栏令牌，用来识别“过期的持有者”，防止旧进程继续写入） + `hub_startup_reconcile` 启动对账**自愈。
6. **任务驱动**：看板卡片是会话入口，任务、依赖、Worktree、会话、Checkpoint 形成闭环；桌面端以看板为主界面。
7. **工具化控制面与数据强隔离**：默认向 Agent 提供控制面内置工具（带 `idempotency_key`，幂等键，重复调用只生效一次）；数据库通过**声明式复合外键 + 不变量触发器 + Fail-Closed PostgreSQL RLS（Row-Level Security，行级安全：每行数据按租户/工作空间过滤，漏配就默认拒绝）**三层防串数据。

## 3. 拓扑

```mermaid
flowchart TB
    subgraph Clients["交互端（无状态轻客户端）"]
        CLI["agent-cli"]
        WEB["Web / Mobile"]
        DESK["Desktop · MyGo 原生 UI"]
    end

    subgraph Hub["公网 Hub · agent-hub（10.66.0.1）"]
        GW["gateway<br/>ConnectRPC / HTTPS / SSE"]
        WG["wg0 星型中继<br/>443/UDP · 内核 WireGuard"]
        FW["nftables ACL<br/>默认拒绝 + 角色规则"]
        MODS["wgrelay · vault · approval<br/>taskboard · delegation · storage · memory"]
    end

    DB[("PostgreSQL 16<br/>+ pgvector")]
    S3[("对象存储<br/>S3 / R2 / MinIO")]

    subgraph NodeA["MacBook · 10.66.0.2"]
        NA["agent-node<br/>runtime / toolhost / a2a"]
    end

    subgraph NodeB["Linux GPU 主机 · 10.66.0.3"]
        NB["agent-node<br/>runtime / Ollama / sandbox"]
    end

    CLI -->|"HTTPS / WSS"| GW
    WEB -->|"HTTPS + 系统推送"| GW
    DESK -->|"HTTPS / SSE"| GW
    DESK -.->|"HTTP over UDS / Named Pipe"| NA
    NA <-->|"WireGuard 隧道"| WG
    NB <-->|"WireGuard 隧道"| WG
    NA <-->|"A2A（经 Hub 内核转发）"| NB
    Hub --- DB
    Hub -->|"预签名 URL"| S3
    NodeA -->|"直传 / 直拉"| S3
    NodeB -->|"直传 / 直拉"| S3
```

## 4. 三条流量平面

| 平面 | 路径 | 承载内容 | 安全边界 |
|---|---|---|---|
| 内网控制与 A2A | 节点 ↔ Hub `10.66.0.1:7443`，节点 ↔ 节点经 Hub 转发 | 心跳/租约续期、云端 LLM 代理流、任务下发、流式 BlockDelta、跨机委派 gRPC、本地 Ollama | WireGuard 加密隧道 + 来源 `wg_ip` 强绑定 + Delegation Ticket（JWT，JSON Web Token，一种带签名的短效凭证）+ nftables（Linux 防火墙，INPUT & FORWARD 默认拒绝） |
| 外部接入 | 公网 `443/TCP` | 一次性入网注册、移动端/Web/桌面端短效 Access JWT + Refresh Rotation（刷新令牌轮换）网关、SSE（Server-Sent Events，服务器单向推送事件流，带 `Last-Event-ID` 续传）、审批回执 | 强制 TLS（ACME）+ 限流；通知走 Web Push / Webhook / ntfy / Bark / IM（脱敏摘要） |
| 大体积数据 | 端侧 ↔ 对象存储（预签名 URL） | 用户附件、工具大输出、Checkpoint Diff、`git bundle`、双向 Git Patch | 短时效 URL、按 `workspaces/<id>/blobs/<sha256>` 隔离、上传确认状态机与引用计数 GC |

移动端**不强绑 WireGuard**：审批与查看对话走公网 HTTPS + 自托管推送通道（Web Push / Webhook / ntfy / Bark / IM），规避 iOS/Android 后台冻结 UDP 隧道与原生推送证书限制。

桌面端与本地 `agent-node` 通过 **Unix Domain Socket（UDS，本机进程间通信的套接字，文件权限 `0600`）/ Windows Named Pipe** 上的**普通 HTTP** 协作：未认证的 `GET /healthz` 与 Bearer Token 认证的 `GET /v1/status` 两个端点，用于健康检查与状态快照。

UDS 目前**只有**上述 `/healthz` 与 `/v1/status` 两个端点，没有租约、目录选择或 Diff
预览接口。桌面端**可选**自动拉起 node：仅在显式设置 `AGENT_MESH_NODE_AUTOSTART=1`
并提供 `AGENT_MESH_NODE_BIN` 绝对路径时启用；默认只观察，完整监督/多会话能力仍跟踪
[#50](https://github.com/devcxl/agent-mesh/issues/50)。同机进程越权与浏览器 CSRF
（Cross-Site Request Forgery，跨站请求伪造）由 UDS 权限与随机 Token 阻断。

## 5. 角色与职责

| 角色 | 部署位置 | 职责 |
|---|---|---|
| `agent-hub` | 公网 VPS（单台 2C4G 起步） | 唯一的元数据与状态写入口；WireGuard 组网与 ACL；审批状态机；委派编排与预算熔断；任务看板 CRUD 与自动流转；记忆提炼；对象存储预签名 |
| `agent-node` | 每台电脑 / GPU 主机 / 服务器 | 本地 Agent 执行循环；Worktree 租约与 Git 快照；工具与 MCP 宿主；沙箱执行；A2A 服务端；通过宿主机 WireGuard 接口接入（进程内用户态 netstack 仍为规划项） |
| `agent-desktop` | 与本地 `agent-node` 同机的桌面设备 | MyGo 原生 UI：任务看板、会话与 Diff 审阅、审批收件箱；通过 UDS/Named Pipe 读取本地 node 状态；可选 opt-in 自动拉起 node（`AGENT_MESH_NODE_AUTOSTART=1` + 绝对二进制路径），完整监督/多会话仍规划中（[#50](https://github.com/devcxl/agent-mesh/issues/50)）；托盘与系统通知 |
| `agent-cli` | 任意终端 | 入网令牌（`node token`）、入网（`node join`）、吊销（`revoke`）、授权（`grant`）与运维调试 |
| Web / Mobile | 浏览器 / 手机 | 只读/轻交互：会话查看、流式订阅、审批决策、看板浏览 |

## 6. 关键决策索引

| ADR | 决策 |
|---|---|
| [ADR-0001](../adr/0001-wireguard-star-relay.md) | WireGuard 星型中继取代自研 P2P 组网 |
| [ADR-0002](../adr/0002-hub-first-single-writer.md) | Hub-first 单写中心，V1 不做离线多主同步 |
| [ADR-0003](../adr/0003-worktree-lease-fencing.md) | Worktree 租约锁 + Fencing Token 取代静态互斥索引 |
| [ADR-0004](../adr/0004-checkpoint-git-ref-anchor.md) | Checkpoint 用自定义 Git Ref 锚定，免疫 `git gc` |
| [ADR-0005](../adr/0005-sandboxed-tool-execution.md) | 工具默认沙箱执行 + 参数级审批策略 |
| [ADR-0006](../adr/0006-object-storage-direct-transfer.md) | 大文件走对象存储预签名直传，不经 Hub 中继 |
| [ADR-0007](../adr/0007-stream-persistence-throttling.md) | 流式输出内存聚合 + 500ms~1s 节流落盘 |
| [ADR-0008](../adr/0008-mygo-desktop-framework.md) | 桌面端采用 MyGo 原生 UI |
| [ADR-0009](../adr/0009-task-board-per-workspace.md) | 每工作空间一个任务看板，任务与会话联动 |
| [ADR-0010](../adr/0010-workspace-tags-and-classification.md) | 工作空间级标签 + 多标签自动分类（TypeSafe / Gemini / OpenCode） |
| [ADR-0011](../adr/0011-builtin-control-plane-tools.md) | 面向 Agent 的内置控制面工具与权限模型 |
| [ADR-0012](../adr/0012-identity-rbac-and-hub-llm-proxy.md) | 个人/小团队统一身份 RBAC、Hub LLM 代理与零出站沙箱 |
| [ADR-0013](../adr/0013-unified-lease-heartbeat-and-reconciliation.md) | 统一租约、心跳、Fencing 与启动对账（基于 00006/00007 扩展） |
| [ADR-0014](../adr/0014-composite-fk-and-rls-isolation.md) | 全量复合外键 + 不变量触发器 + PostgreSQL RLS 防串数据 |
| [ADR-0015](../adr/0015-bidirectional-git-sync-and-branching-checkpoints.md) | 非破坏性分支回滚、Checkpoint 完整性与双向 Git 同步 |

## 7. V1 明确不做（非目标）

- 自研 NAT 穿透 / STUN / ICE / DERP 中继池；
- 离线多主写入与 CRDT 合并（节点离线时只读缓存，写操作必须回到 Hub）；
- 定时任务调度（原方案 `scheduled_jobs` / `job_runs` 延后到 V2）；
- 离线信箱 `mesh_messages`（V1 依赖内网直连 + 系统推送，Hub 只记录连接状态）；
- 跨公网的点对点直连（所有跨设备流量经 Hub 转发）；
- 移动端原生 App（V1 以 Web + 系统推送覆盖，MyGo 的 iOS/Android 支持后续评估）。
