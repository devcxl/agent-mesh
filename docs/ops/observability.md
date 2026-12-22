# 生产可观测性：指标、Trace 与日志

> **一句话总结**：这份文档说明 Agent Mesh 准备用 OpenTelemetry 把指标、调用链和日志串起来，让人能在出问题时快速定位“哪一步慢/哪一步错”。
>
> **读完你会知道**：
> 1. OTel provider 怎么初始化，环境变量怎么配；
> 2. 有哪些标准指标、告警规则和看板；
> 3. Trace 与日志怎样用 `trace_id` 关联，以及当前哪些还没接线。
>
> **适合谁**：接监控、查线上告警、做性能排查的工程师。新手先读[核心概念](../guide/core-concepts.md)与[术语表](../guide/glossary.md)。

**生活类比**：指标（metric）像体温计和血压计，隔几秒读一次，告诉你“现在正不正常”；Trace 像行车记录仪，把一次请求经过的每个路口按顺序拍下来；日志像值班笔记，记录“几点几分发生了什么”。三者用同一个 `trace_id` 串起来，才能从“体温高了”一路查到“是哪段路堵了”。OTel（OpenTelemetry）就是统一的仪表盘接口标准，OTLP 是把数据送到后端的“快递协议”。

> 代码入口：`internal/obs/`（OTel provider + slog 关联 + 标准指标；slog 是 Go 标准库的结构化日志包）。`agent-hub` / `agent-node` 都已调用 `obs.NewFromEnv` 产生指标；**Hub 的入站 ConnectRPC `traceparent` 已接线**（`gateway.NewTracingInterceptor`），**Node → Hub 的出站 ConnectRPC `traceparent` 也已接线**（`obs.NewConnectClientInterceptor`）。其余方向的出站/跨进程 Trace 传播仍跟踪 [#88](https://github.com/devcxl/agent-mesh/issues/88)。配置导出端点后进程会自动上报指标与 span。
> 采集配置：[`deploy/observability/otel-collector.yaml`](../../deploy/observability/otel-collector.yaml)。
> 告警：[`deploy/observability/prometheus-rules.yaml`](../../deploy/observability/prometheus-rules.yaml)。
> 看板：[`deploy/observability/grafana-dashboard.json`](../../deploy/observability/grafana-dashboard.json)。

目标：用 `log/slog` + OpenTelemetry 串起「用户提问 → 主 Agent → 内网 RPC → 子 Agent →
工具调用」全链路，并让四类关键信号（租约到期、队列积压、分类成本、审批延迟）可告警。当前指标、入站 Trace 与 Node → Hub 出站传播已可用，其余出站全链路仍见 [#88](https://github.com/devcxl/agent-mesh/issues/88)。

## 1. 初始化

`internal/obs` 提供 provider、instrumentation 与一个零第三方依赖的 OTLP/HTTP JSON
exporter（traces + metrics；OTLP = OpenTelemetry Protocol，遥测数据导出协议），保证 `GOOS=windows` 可编译。`cmd/agent-hub` 与
`cmd/agent-node` 启动时调用 `obs.NewFromEnv`：

```go
p, warnings, err := obs.NewFromEnv(ctx, obs.Config{
    ServiceName:    "agent-hub",
    ServiceVersion: buildVersion,
    Environment:    "production",
    SampleRatio:    0.1, // OTEL_TRACES_SAMPLER_ARG 可覆盖
}, obs.WithGlobalRegistration())
if err != nil { return err }
for _, w := range warnings { logger.Warn(w) } // 坏 exporter 配置只告警
logger := p.SetGlobalLogger(slog.New(slog.NewJSONHandler(stderr, nil)))
defer func() {
    shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
    defer cancel()
    _ = p.Shutdown(shutdownCtx) // 幂等
}()
```

环境变量：

| 变量 | 作用 |
|---|---|
| `OTEL_SDK_DISABLED=true` | 完全关闭 exporter；instrument 变为安全 no-op（空操作，调用不报错也不发送） |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | OTLP/HTTP 基地址，自动拼 `/v1/traces`、`/v1/metrics` |
| `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` / `..._METRICS_ENDPOINT` | 覆盖单信号完整 URL |
| `OTEL_EXPORTER_OTLP_HEADERS` | 逗号分隔 `k=v` 导出头（如鉴权） |
| `OTEL_TRACES_SAMPLER` | 标准采样器名：`always_on` / `always_off` / `traceidratio` / `parentbased_*`；优先于 `SampleRatio` |
| `OTEL_TRACES_SAMPLER_ARG` | trace 采样比例（0~1）；显式 `0` 表示**不采样**（不是回退到全采样） |
| `OTEL_SERVICE_NAME` / `OTEL_DEPLOYMENT_ENVIRONMENT` | 覆盖 service.name / 环境 |

- 空 endpoint 或 `OTEL_SDK_DISABLED=true` 时 provider 仍创建，instrument 安全记录但无导出。
- 非法 URL / header 只追加 warning 并禁用对应信号，进程继续以 noop 启动（fail-open）。
- `Shutdown(ctx)` 先停 meter 再停 tracer，`sync.Once` 保证幂等；SIGTERM 时带 5s 超时调用。
- `SetGlobalLogger` 把 slog 的 handler 包一层 trace 关联（见 §4），并设为 `slog.Default()`。

### 1.1 健康检查：`/healthz` 与 `/readyz` 的区别

这两个端点很容易被运维配置混用，记住一句话：

- **`/healthz` = 活体检查（liveness）**：只回答“进程还活着吗”。它不碰数据库、不查下游，永远快速返回 `200 {"status":"ok"}`。如果它失败，通常说明进程真的卡死了，编排器可以重启。
- **`/readyz` = 就绪检查（readiness）**：回答“现在能接业务流量吗”。它会用**很短的超时**（默认 2s）对 PostgreSQL 做一次 `Ping`；成功返回 `200 {"status":"ok"}`，失败返回 `503` 并带组件名，例如：

```json
{"status":"unready","components":{"database":"unavailable"}}
```

为什么要分开？数据库短暂抖动时，进程本身没坏；如果让 `/healthz` 也查库，编排器会因为几秒钟的数据库抖动反复重启 Hub，反而放大故障。正确做法是：**`/healthz` 决定“要不要重启”，`/readyz` 决定“要不要把流量摘掉”**。

两个平面（公网 `:443` 与内网 `10.66.0.1:7443`）都挂载了 `/healthz` 和 `/readyz`。`/readyz` 的错误响应**只暴露组件名，不回显底层错误**，避免把数据库地址、账号等信息泄露到公网。

> 代码入口：`internal/hub/gateway/dualplane.go` 的 `newReadinessHandler`；`cmd/agent-hub/readiness.go` 提供 `dbReadinessChecker`（只有一次 `Ping`），由 `ServerDeps.Readiness` 注入，**没有全局单例**。

## 2. 标准指标（`internal/obs/instruments.go`）

OTel instrument 名用点分；经 Prometheus exporter 映射为下划线（counter 加 `_total`，
histogram 加 `_seconds_*`）。三种常见指标类型：counter = 只增不减的累计数（如“到期次数”）；gauge = 可升可降的瞬时值（如“当前积压”）；histogram = 分桶统计分布（如“延迟 P95”）：

| OTel instrument | Prometheus 名称 | 类型 | 标签 | 含义 |
|---|---|---|---|---|
| `agent_mesh.lease.expirations` | `agent_mesh_lease_expirations_total` | counter | `lease_kind`(worktree/session), `reason` | 到期被回收的租约数（Hub reaper：`session` + `reconcile`） |
| `agent_mesh.lease.active` | `agent_mesh_lease_active` | gauge | `lease_kind`(worktree) | 本进程当前持有(1)/释放(0)租约；节点 guard acquire/renew/release 时更新 |
| `agent_mesh.queue.backlog` | `agent_mesh_queue_backlog` | gauge | `queue`(session_dispatch/tag_classification/memory_extraction/delegation), `state`(queued/running/failed/dead_letter) | 队列深度：由 `cmd/agent-hub` 的采集器每 30s 从 PostgreSQL 统计；`failed` 是终态失败数，`dead_letter` 是死信数（memory extraction 与 gateway delegation） |
| `agent_mesh.hub.up` | `agent_mesh_hub_up` | gauge | 无 | 进程心跳：启动时置 1，采集器每轮刷新；`AgentMeshTelemetryAbsent` 用它判断“Hub 或采集链路是否消失” |
| `agent_mesh.classification.cost_usd` | `agent_mesh_classification_cost_usd_total` | counter(float) | `model`, `outcome`(succeeded/failed/skipped) | 分类花费（USD，6 位小数语义；由 token_usage × pricing_per_1m 固定点计算）。单位设为无量纲 `1`，因为名字里已有 `_usd`；否则 Prometheus exporter 会再追加 `_USD` |
| `agent_mesh.classification.runs` | `agent_mesh_classification_runs_total` | counter | `model`, `outcome`(succeeded/failed/skipped/deferred/lease_lost) | 分类 run 数；无 pricing 时仍可观测调用量 |
| `agent_mesh.approval.latency` | `agent_mesh_approval_latency_seconds_{bucket,sum,count}` | histogram(s) | `decision`(approved/rejected/expired/cancelled) | 审批请求→决策延迟（ResolveApproval 时按 created_at→decided_at 计算） |
| `agent_mesh.approval.pending` | `agent_mesh_approval_pending` | gauge | 无 | 请求面上观察到的待审批数：创建批次的条数、列表返回条数、决议后批次剩余数 |

记录辅助方法（nil 安全，负值忽略）：

```go
inst.RecordLeaseExpirations(ctx, "session", "reconcile", 3)
inst.RecordActiveLeases(ctx, "worktree", 1)
inst.RecordQueueBacklog(ctx, "session_dispatch", "queued", 42)
inst.RecordHubUp(ctx, 1)
inst.RecordClassificationRun(ctx, "gemini-2.5-flash", "succeeded")
inst.RecordClassificationCost(ctx, "gemini-2.5-flash", "succeeded", 0.000125)
inst.RecordApprovalLatency(ctx, "approved", 12.5)
inst.RecordApprovalPending(ctx, 7)
```

低层业务包（reaper/tagging/approval/orchestrator/lease）不直接依赖 `internal/obs`：
它们接受最小 Metrics 接口或回调，由 `cmd/*/telemetry.go` 用 `obs.Instruments` 适配。

> 命名假设：指标采用 `agent_mesh.*` 前缀与上表标签；若采集端做了单位后缀转换，
> 以 exporter 实际输出的 `_seconds` / `_total` 为准（见 `prometheus-rules.yaml` 中的
> 记录规则）。新增信号时同步更新本表、规则和看板，避免三处漂移。

provider 启动时会给上表的队列/租约/待审批序列写入 0 值（`primeZeroSeries`），并给 `agent_mesh_hub_up` 写入 1，这样
**空闲但健康**的 Hub 也有指标可查，`AgentMeshTelemetryAbsent` 不会因为“没有流量”而误报。

### 2.0 队列深度采集器（`cmd/agent-hub/queue_metrics.go`）

worker 只能上报“本轮领到了多少”，如果 worker 停摆、根本没领任务，它无法上报“还有多少没领”。所以 Hub 启动了一个后台采集器：

- 每 `AGENT_MESH_QUEUE_METRICS_INTERVAL`（默认 30s，设为 `0` 可关闭）在**一个系统事务**里统计一次；
- 有界超时 5s，查询失败只打 `Warn` 日志，下一轮继续，**绝不让采集失败拖垮 Hub**；
- 统计内容：
  - `tag_classification_runs`：`queued` / `running` / `failed`
  - `memory_extraction_runs`：`queued` / `running` / `failed` / `dead_letter`
  - `sessions`：`queued`（等待调度器领取的离线会话）
  - `agent_delegations`：`failed` / `timed_out`（gateway 跨设备委派耗尽重试后的死信）
- 同一个采集器每轮把 `agent_mesh_hub_up` 刷新为 1，作为进程心跳。

**为什么用系统事务？** 队列是跨工作空间的运维视图，不能只看到某个租户的行；系统事务 `app.rls_mode='system'` 是内部后台任务的专用通道，查询里没有任何用户输入。

**为什么 `failed` 不会触发积压告警？** 告警的 backlog 记录规则只取 `state=~"queued|running"`（还在排队的活），终态失败/死信由单独的 `AgentMeshQueueDeadLetter` 告警负责。

### 2.1 派生信号（recording rules）

`prometheus-rules.yaml` 预先计算：

- `agent_mesh:lease_expirations:rate5m`（按 `lease_kind`）
- `agent_mesh:queue_backlog:max` / `agent_mesh:queue_dead_letter:max`（按 `queue`）
- `agent_mesh:classification_cost_usd:per_hour`（`rate(...[1h]) * 3600`，单位 USD/小时）
- `agent_mesh:approval_latency:p95_15m`（按 `decision`）

### 2.2 告警

| 告警 | 条件 | 级别 | 处置 |
|---|---|---|---|
| `AgentMeshLeaseExpiryBurst` | 续租回收速率 > 0.2/s 持续 10m | warning | 查节点崩溃循环 / 续租失败 |
| `AgentMeshLeaseExpiryStorm` | > 2/s 持续 2m | critical | Hub/DB 或网络分区，立即介入 |
| `AgentMeshQueueBacklogHigh` | backlog > 500 持续 15m | warning | worker 卡住 / DB 负载 |
| `AgentMeshQueueDeadLetter` | 任一 `dead_letter` > 0 持续 5m | warning | 检查 `error_code`，按需重放/清理；memory 与 delegation 死信均计入 |
| `AgentMeshClassificationCostSpike` | > $5/h 持续 30m | warning | 重试风暴 / 触发策略过激 |
| `AgentMeshClassificationCostDailyBudget` | 24h > $50 | info | 预算复核 |
| `AgentMeshApprovalLatencySLOBreach` | P95 > 300s 持续 15m | warning | 推送通道 / 待审批扇出 |
| `AgentMeshApprovalBacklogUnresolved` | 1h 内 expired/cancelled > 20 | info | 通道与 TTL 配置 |
| `AgentMeshTelemetryAbsent` | `absent(agent_mesh_hub_up)` 持续 10m | warning | Hub 宕机或采集链路断 |

### 2.3 看板

`grafana-dashboard.json`（uid `agent-mesh-hub-overview`）含 6 个面板：租约到期速率、
队列积压（按 queue/state 堆叠）、分类成本 USD/h、审批延迟 p50/p95、死信深度、
审批决策计数。数据源通过模板变量 `DS_PROMETHEUS` 选择。

## 3. Trace 传播（Hub 入站与 Node → Hub 已接线，其余方向待 #88）

以下为 `internal/obs` 提供的能力与传播约定。**入站** ConnectRPC 已经解析/注入
`traceparent` 并创建 server span；**Node → Hub 出站** ConnectRPC（unary 与 streaming）会创建
`node.rpc.<Method>` client span 并按 W3C 注入 `traceparent`/`tracestate`，Hub 入站 server span
以它为 parent。其余出站方向（Hub → Node、A2A 委派下游、LLM 上游）的自动注入仍是缺口，
在 [#88](https://github.com/devcxl/agent-mesh/issues/88) 完成前，这些链路不存在完整可验证的端到端 Trace。

当前接线状态：

| 进程与方向 | 状态 | 说明 |
|---|---|---|
| Hub 入站 ConnectRPC | 已接线 | `gateway.NewTracingInterceptor` 创建 `hub.rpc.*` server span 并提取 `traceparent` |
| Node 入站本地 HTTP（`/v1/status` 等） | 未接线 | 本地服务只做 bearer 校验，不创建 span |
| Node → Hub ConnectRPC（unary/stream） | 已接线 | `obs.NewConnectClientInterceptor` 创建 `node.rpc.*` client span 并注入 `traceparent`/`tracestate`；覆盖单会话与 daemon 的 Hub 客户端（含 `StreamChat`、`PushMessageBlocks`、审批/检查点/内置工具）与 A2A 心跳客户端；`setup`/登录客户端仍只装配认证拦截器 |
| Hub → Node / A2A / LLM 上游 | 未接线 | 没有统一出站拦截器 |
| 日志 `trace_id` 关联 | 已具备 | `obs.NewHandler` 在存在 span 时附加 `trace_id`/`span_id`；Node → Hub 链路两侧共享同一 `trace_id`，其余方向待出站接线 |

- **入口**：ConnectRPC 请求由 `gateway.NewTracingInterceptor` 手工创建 server span
  （span = 调用链中的一段，像行车记录仪里的一段视频；`hub.rpc.<Method>`），并解析 `traceparent` 重建远端上下文；HTTP/SSE 可继续用
  `obs.SpanContextFromID(traceID, spanID)` 从 W3C 头重建。
- **拦截器顺序**：`TracingInterceptor` 必须排在认证拦截器**外层**。这样认证失败/拒绝的请求也会留下
  span，排查“为什么 401/403”时不会只看到一片空白。顺序调整只影响观测，不改变认证语义（认证仍先于业务处理器执行）。
- **W3C 校验**：`traceparent` 版本 `ff` 是保留/非法值，必须拒绝；其他未来版本按现有字段布局接受。
- **关键 span**：`hub.rpc.*`（所有 Connect 入口）、`hub.llm.stream_chat`、
  `hub.reaper.reconcile`、`hub.tagging.classify`（带 run/task/policy 低基数属性）。
- **跨设备**：Hub 的入站 ConnectRPC 在公网 443 与内网 `10.66.0.1:7443` 都会提取 W3C
  `traceparent`；Node 的出站客户端拦截器会为每次 unary/streaming 调用创建 client span 并注入
  `traceparent`/`tracestate`，无 active span 时不会伪造空头。Hub → Node / A2A 下游 / LLM 上游等
  其他出站方向仍待 [#88](https://github.com/devcxl/agent-mesh/issues/88)。SSE（Server-Sent Events，服务器推送事件流）的 trace 上下文透传同样依赖出站接线；
  `last_event_id` 仅用于断点续传，不承担 trace 关联。
- **命名约定**：span 使用低基数、动词化名称（如 `hub.session.claim`、
  `hub.llm.stream_chat`、`node.tool.exec`）；模型/工具/工作空间等维度放 span
  attribute，**不要**拼进 span name（避免基数爆炸）。
- **采样**：`OTEL_TRACES_SAMPLER` 优先于 `OTEL_TRACES_SAMPLER_ARG`；未设置 sampler 名时，`OTEL_TRACES_SAMPLER_ARG` 直接决定根 span 比例：
  - 未设置：使用 `Config.SampleRatio`（`agent-hub` 默认 0.1）；
  - `0`：**0%**，绝不静默变成 100%；
  - `0.5`：约 50%；`1`：100%；
  - 非法值：显式 `traceidratio` 时按 OTel 默认比例 100%；未设置 sampler 名时退回 `Config.SampleRatio`，进程保持可用。
  collector 端还有一层 `probabilistic_sampler`；错误与慢请求应在 SDK 侧强制保留（`ParentBased` + 业务侧 `record error`）。
- **目标验收（接线后）**：一次用户提问应能在 trace 中看到 hub 入口 → `StreamChat` →
  子 Agent → `ExecuteBuiltin` → 工具结果的父子关系。

## 4. 日志与 slog 关联

`internal/obs/slog.go` 提供 `NewHandler(inner)`：带有效 span 上下文的 `InfoContext`
等调用会自动附加 `trace_id` / `span_id` 字段。无 span 上下文时原样透传。

```go
logger := slog.New(obs.NewHandler(slog.NewJSONHandler(os.Stderr, nil)))
ctx, span := tracer.Start(ctx, "hub.session.claim")
defer span.End()
logger.InfoContext(ctx, "lease acquired", slog.String("worktree_id", id))
// 输出包含 trace_id / span_id，可与 trace 后端 join
```

手工构造日志时可用 `obs.TraceAttrs(ctx)` 取同一组属性。

日志规范：

- **结构化 JSON**，字段名稳定；错误用 `slog.Any("error", err)`。
- **禁止记录**：密文/明文密钥、JWT、`arguments_snapshot` 中的敏感参数、消息正文
  全文、classification/记忆输入原文。只记录 id、计数、耗时、错误码。
- **级别**：`Info` 用于状态迁移（租约获取、reconcile 汇总、审批决策）；`Warn` 用于可
  自愈失败（周期 reconcile 失败、通知发送失败）；`Error` 用于需人工介入的失败。
- **关联字段**：`trace_id`、`span_id`（自动）、`workspace_id`、`session_id`、
  `device_id`、`queue`、`lease_kind` 等低基数标识。
- **不重建业务状态**：日志不是事实来源；`hub_startup_reconcile` 与持久化状态才是。

## 5. 采集与运维

- Collector 默认只监听 `127.0.0.1:4317/4318`；跨机采集需 TLS 与鉴权，本文件不展开。
- **默认不导出到后端**：collector 的接收端自己就监听 `127.0.0.1:4317`，而 OTLP exporter 在
  endpoint 为空时会回退到同一个地址，形成“自己发给自己”的无限环路。因此
  `otel-collector.yaml` 默认把 `otlp/backend` **整段注释掉**，只保留 Prometheus 抓取和 debug
  输出。需要远端后端时：取消注释并在 `EnvironmentFile` 设置 `OTEL_BACKEND_ENDPOINT`，再把
  `otlp/backend` 加进各 pipeline 的 `exporters` 列表；**不要**把它指回
  `127.0.0.1:4317`。
- `memory_limiter` 防止大 flush 打爆内存；`attributes/scrub` 删除 IP/`db.statement`
  等高敏/高基数属性。
- `exporters` 均为占位符：用 `EnvironmentFile` 注入 `OTEL_BACKEND_ENDPOINT` 等，
  不把后端凭据写进 YAML。
- 告警规则改动后务必跑 `promtool check rules deploy/observability/prometheus-rules.yaml`，
  避免拼写错误导致规则永远不触发。
- 告警与 drill 联动：见 [`dr-runbook.md`](dr-runbook.md) §6。

## 6. 常见错误

- **以为部署了 `internal/obs` 就有数据**：SDK/指标/入站 Trace 与 Node → Hub 出站传播已接线，但必须先配置
  `OTEL_EXPORTER_OTLP_ENDPOINT`（或单信号端点）并让进程调用 `obs.NewFromEnv`；没有端点时
  provider 仍在，但只记录到 no-op。其余出站方向 Trace 仍待 [#88](https://github.com/devcxl/agent-mesh/issues/88)。
- **把模型/工具/工作空间拼进 span name**：会导致时间线基数爆炸；这些维度应放 span attribute。
- **忽略 `warnings`**：非法 exporter URL/header 只告警并降级为 no-op，不处理就会“以为在上报，其实没数据”。
- **在日志里记消息正文、密钥或审批参数**：只记录 id、计数、耗时和错误码。
- **指标名三处不一致**：新增信号要同步更新 `internal/obs/instruments.go`、Prometheus 规则和 Grafana 看板。

## 7. 已知缺口（按 issue 跟踪）

- **出站 Trace**：见 §3，Hub 入站与 Node → Hub（unary/stream）已形成父子 span；Hub → Node、A2A 下游与 LLM 上游等待 [#88](https://github.com/devcxl/agent-mesh/issues/88)。
- **HTTP/SSE/WSS span**：目前只有 ConnectRPC 入站自动建 span；纯 HTTP SSE 与 WSS 隧道还没有独立的 server span。
- **队列深度频率**：默认 30s 一次快照，极端短促的积压峰值可能落在两次采样之间；需要更高精度时调小
  `AGENT_MESH_QUEUE_METRICS_INTERVAL`，但要注意数据库负载。
- **死信处置**：`dead_letter` 告警会一直保持到对应行被重放/清理；这是有意的“未处理工作”信号，不是误报。

## 8. 怎么确认成功

- `GET /healthz` 始终快速返回 200；`GET /readyz` 在数据库可用时返回 200，数据库不可用时在 2s 内返回 503；
- 进程启动时调用了 `obs.NewFromEnv`，且日志没有 exporter 配置 warning；
- 配置 endpoint 后，Prometheus 能查到 `agent_mesh_*` 指标（空闲时也应看到 0 值队列序列与
  `agent_mesh_hub_up=1`），Grafana 看板有曲线；
- 一次请求的日志里带 `trace_id` / `span_id`，且能在 trace 后端按同一 ID 找到入站 span。
