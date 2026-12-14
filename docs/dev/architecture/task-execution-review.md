# agent-mesh 架构评估

`0498b6a` · 2026-12-12 · 按个人和小团队自托管场景评估

**保留 Hub 单写、PostgreSQL 事务和独立 Node，优先重构从点击运行到拿到结果的流程。** 当前最影响使用的是任务能否正确启动、执行和恢复。建议先做下面三项，按顺序独立交付。

## 1. 统一在线启动和离线派发

**Strong · P1 · 实测复现**

`internal/hub/orchestrator/board_service.go:1404,1575` 在在线启动时锁工作空间并检查容量。`deps_queue.go:219–295` 先认领排队任务，之后才为无任务的子会话检查一次容量。已有排队记录的复用只在离线路径执行，见 `deps_queue.go:95–98,438–444`。

- 工作空间上限为 1，两个任务离线排队，设备上线后一次派发产生了 2 个 `active`。
- 同一任务离线排队，设备上线后、派发前用新幂等键再次启动，留下 1 个 `queued` 和 1 个 `active`。尚未验证两次实际执行。

**改法**　把容量、已有会话复用、锁顺序和认领放进同一个会话启动模块。先锁工作空间，按剩余名额处理批次。相同意图复用，参数冲突明确返回，保留现有事务、租约和幂等记录。

**现状**

```mermaid
flowchart LR
  A[看板运行] --> C[容量检查] --> D[认领]
  B[队列派发] --> D
  classDef leak stroke:#dc2626,stroke-width:2px
  class B leak
```

**目标**

```mermaid
flowchart LR
  A[看板运行] --> S[会话启动]
  B[队列派发] --> S
  S --> C[容量检查] --> D[认领]
  classDef deep fill:#18324b,color:#fff
  class S deep
```

**验收**　让直接启动、批量派发、子会话竞争最后一个名额。数据库内始终最多 1 个占用名额的会话，释放后下一项能继续，同一任务重复点击不留下第二个待执行会话。

## 2. 让看板任务真正到达 Node

**Strong · P1 · 实测与源码核对**

`tests/e2e/real/real_e2e_test.go:34–38` 创建任务后额外调用 `pushUserPrompt` 并启动 Node。仅去掉代发消息的步骤，真实二进制发给本地模型替身的用户消息数为 0，替身返回 400。`cmd/agent-node/main.go:286` 以空输入继续历史。`docs/guide/first-run.md:136–139` 也已说明自动接单尚未实现。

**改法**　新任务启动时由 Hub 将用户确认的任务指令保存成首条消息。用轻量调度进程拉取已分配的会话，复用现有单会话 Node。客户端区分排队、等待接单和已执行。桌面端 `app/board_actions.go:219–241` 当前对排队结果也提示已启动。

**现状**

```mermaid
flowchart LR
  A[看板] --> H[Hub]
  T[测试代码] -->|补首条消息| H
  T -->|启动| N[Node]
  classDef leak stroke:#dc2626,stroke-width:2px
  class T leak
```

**目标**

```mermaid
flowchart LR
  T[测试代码] --> A[看板] --> H[Hub]
  H -->|会话及首条消息| S[执行调度] --> N[Node]
  classDef deep fill:#18324b,color:#fff
  class S deep
```

**验收**　从页面创建带唯一指令的任务并点击运行，测试不补消息、不按会话拉起进程。模型替身收到正确指令一次，回复可见，任务和租约正常释放。设备断线后再接入也要通过。

## 3. 让会话游标和消息一起恢复

**Strong · P1 · 实测复现**

`cmd/agent-desktop/internal/desktop/app/session_actions.go:31–85` 清空消息后恢复缓存游标。`internal/hub/gateway/sse.go:191–250` 命中游标时只回放后续事件。接入 SQLite 和真实 Hub 后，A→B→A 切换使 A 从 1 条消息变成 0 条，即使收到下一条状态事件也没有恢复。数据库消息仍在。

**改法**　先规定空视图必须取快照，只有仍持有对应消息时才续传。再把快照、游标、分页和切换会话后的过期响应处理集中到各端的会话模块。两端共用同一组事件样例。

**现状**

```mermaid
flowchart LR
  A[打开会话] --> B[空视图]
  C[缓存游标] --> D[仅取增量] --> B
  classDef leak stroke:#dc2626,stroke-width:2px
  class B leak
```

**目标**

```mermaid
flowchart LR
  A[打开会话] --> S[会话状态]
  C[缓存游标] --> S
  S -->|空视图| B[取快照]
  S -->|有对应消息| D[仅取增量]
  classDef deep fill:#18324b,color:#fff
  class S deep
```

**验收**　覆盖重新打开、重启、断线续传、旧分页请求迟到，以及双端同时查看时一端恢复检查点。另一端只应保留新分支的消息和摘要。

## 后续改进

| 优先级 | 源码观察，尚未压测或双端实测 | 建议 |
|---|---|---|
| P1 | `gateway/server.go:1828` 发布 `checkpoint_restored`，`web/session.js:550` 和桌面 `sessions/session.go:479` 更新分支头但保留旧消息 | 收到恢复事件后废弃旧分页和消息，重取快照。把对话恢复和 Git 工作树恢复分开验收 |
| P2 | `cmd/agent-hub/main.go:901–978` 的标签和记忆回调在并发饱和时丢弃。两个 worker 启动时只补查近 7 天、最多 200 条 | 先做有游标的周期补偿和丢弃计数。需要可靠交付时，在业务事务中记录待办，复用现有队列 |
| P2 | `gateway/sse.go:620–741` 读取未压缩分支及消息块，`gateway/messages.go:87–136` 每页重新遍历分支，Web 打开时还并发请求首屏历史 | 测量长会话首屏时间、字节数和数据库读取量。拆开 UI 首屏与 Node 上下文需求，避免分页截断模型历史 |
| P2 | `cmd/agent-hub/main.go:758` 注册控制面工具，`cmd/agent-node/main.go:309–347` 和 `tools_adapter.go:19–48` 默认只发现和执行本地及 MCP 工具 | 先让一个控制面工具从模型调用到看板回写通过真实二进制测试，再扩大能力声明 |

## 验证范围

临时 PostgreSQL 16 + pgvector，13 个迁移、4 组 SQL 契约、根模块和桌面端 `go vet` 均通过。带竞态检测的默认测试分别通过 624 和 290 个顶层用例。另跑真实二进制 7 个子场景、Chromium 29 个用例和桌面 UI 4 个用例，均通过。以上复现来自额外临时测试。未验证真实模型供应商、跨机网络、Windows/macOS 原生运行或生产负载。

## 首选改动

**先修会话启动。** 先把两个排队复现固化成数据库回归测试，再统一在线和离线路径。自动接单会放大现有重复派发风险，适合在这两项测试通过后接入。
