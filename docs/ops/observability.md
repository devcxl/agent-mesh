# 生产可观测性：指标、Trace 与日志

> 代码入口：`internal/obs/`（OTel provider + slog 关联 + 标准指标）。当前该包只是**库**，尚未接入 `agent-hub` / `agent-node` 运行时（接线跟踪 [#48](https://github.com/devcxl/agent-mesh/issues/48)）；下文的 provider、指标与日志骨架可直接复用，但生产进程目前不会自动产生这些信号。
> 采集配置：[`deploy/observability/otel-collector.yaml`](../../deploy/observability/otel-collector.yaml)。
> 告警：[`deploy/observability/prometheus-rules.yaml`](../../deploy/observability/prometheus-rules.yaml)。
> 看板：[`deploy/observability/grafana-dashboard.json`](../../deploy/observability/grafana-dashboard.json)。

目标（待接线落地）：用 `log/slog` + OpenTelemetry 串起「用户提问 → 主 Agent → 内网 RPC → 子 Agent →
工具调用」全链路，并让四类关键信号（租约到期、队列积压、分类成本、审批延迟）可告警。当前仅库与采集配置就绪，运行时接线见 [#48](https://github.com/devcxl/agent-mesh/issues/48)。

## 1. 初始化

`internal/obs` 只创建 provider 与 instrumentation，**不内置网络 exporter**（避免把 OTLP
传输依赖带进 `cmd/agent-hub` / `cmd/agent-node`，并保证 `GOOS=windows` 可编译）。
部署侧通过 `WithSpanExporter` / `WithMetricReader` 注入 OTLP 实现：

```go
p, err := obs.New(ctx, obs.Config{
    ServiceName:    "agent-hub",
    ServiceVersion: buildVersion,
    Environment:    "production",
    SampleRatio:    0.1, // 单租户 VPS 可 0.1~1.0
}, obs.WithSpanExporter(otlpExporter), obs.WithMetricReader(otlpReader))
if err != nil { return err }
defer p.Shutdown(ctx) // 幂等：重复调用返回首个结果

inst := p.Instruments()
logger := p.SetGlobalLogger(slog.New(slog.NewJSONHandler(stderr, nil)))
```

- `Shutdown(ctx)` 先停 meter 再停 tracer，`sync.Once` 保证幂等；进程退出前务必调用。
- `SetGlobalLogger` 把 slog 的 handler 包一层 trace 关联（见 §4），并设为 `slog.Default()`。

## 2. 标准指标（`internal/obs/instruments.go`）

OTel instrument 名用点分；经 Prometheus exporter 映射为下划线（counter 加 `_total`，
histogram 加 `_seconds_*`）：

| OTel instrument | Prometheus 名称 | 类型 | 标签 | 含义 |
|---|---|---|---|---|
| `agent_mesh.lease.expirations` | `agent_mesh_lease_expirations_total` | counter | `lease_kind`(worktree/session), `reason` | 到期被回收的租约数 |
| `agent_mesh.queue.backlog` | `agent_mesh_queue_backlog` | gauge | `queue`(tag_classification/memory_extraction), `state`(queued/running/dead_letter) | 队列积压行数 |
| `agent_mesh.classification.cost_usd` | `agent_mesh_classification_cost_usd_total` | counter(float) | `model`, `outcome`(succeeded/failed/skipped) | 分类花费（USD，6 位小数语义） |
| `agent_mesh.approval.latency` | `agent_mesh_approval_latency_seconds_{bucket,sum,count}` | histogram(s) | `decision`(approved/rejected/expired/cancelled) | 审批请求→决策延迟 |

记录辅助方法（nil 安全，负值忽略）：

```go
inst.RecordLeaseExpiration(ctx, "worktree", "lease_expired")
inst.RecordQueueBacklog(ctx, "tag_classification", "queued", 42)
inst.RecordClassificationCost(ctx, "gemini-2.5-flash", "succeeded", 0.000125)
inst.RecordApprovalLatency(ctx, "approved", 12.5)
```

> 命名假设：指标采用 `agent_mesh.*` 前缀与上表标签；若采集端做了单位后缀转换，
> 以 exporter 实际输出的 `_seconds` / `_total` 为准（见 `prometheus-rules.yaml` 中的
> 记录规则）。新增信号时同步更新本表、规则和看板，避免三处漂移。

### 2.1 派生信号（recording rules）

`prometheus-rules.yaml` 预先计算：

- `agent_mesh:lease_expirations:rate5m`（按 `lease_kind`）
- `agent_mesh:queue_backlog:max` / `agent_mesh:queue_dead_letter:max`（按 `queue`）
- `agent_mesh:classification_cost_usd:rate1h`
- `agent_mesh:approval_latency:p95_15m`（按 `decision`）

### 2.2 告警

| 告警 | 条件 | 级别 | 处置 |
|---|---|---|---|
| `AgentMeshLeaseExpiryBurst` | 续租回收速率 > 0.2/s 持续 10m | warning | 查节点崩溃循环 / 续租失败 |
| `AgentMeshLeaseExpiryStorm` | > 2/s 持续 2m | critical | Hub/DB 或网络分区，立即介入 |
| `AgentMeshQueueBacklogHigh` | backlog > 500 持续 15m | warning | worker 卡住 / DB 负载 |
| `AgentMeshQueueDeadLetter` | dead_letter > 0 持续 5m | warning | 检查 `error_code`，按需重放 |
| `AgentMeshClassificationCostSpike` | > $5/h 持续 30m | warning | 重试风暴 / 触发策略过激 |
| `AgentMeshClassificationCostDailyBudget` | 24h > $50 | info | 预算复核 |
| `AgentMeshApprovalLatencySLOBreach` | P95 > 300s 持续 15m | warning | 推送通道 / 待审批扇出 |
| `AgentMeshApprovalBacklogUnresolved` | 1h 内 expired/cancelled > 20 | info | 通道与 TTL 配置 |
| `AgentMeshTelemetryAbsent` | 指标消失 10m | warning | Hub 宕机或采集链路断 |

### 2.3 看板

`grafana-dashboard.json`（uid `agent-mesh-hub-overview`）含 6 个面板：租约到期速率、
队列积压（按 queue/state 堆叠）、分类成本 USD/h、审批延迟 p50/p95、死信深度、
审批决策计数。数据源通过模板变量 `DS_PROMETHEUS` 选择。

## 3. Trace 传播（目标设计，尚未接线）

以下为 `internal/obs` 提供的能力与目标传播约定；在 [#48](https://github.com/devcxl/agent-mesh/issues/48) 完成前，服务进程不会自动注入/提取 `traceparent`，也不存在可验证的端到端 Trace。

- **入口**：ConnectRPC/HTTP 请求由 OTel HTTP/gRPC 中间件提取 `traceparent`，或由
  `obs.SpanContextFromID(traceID, spanID)` 从 W3C 头重建远端上下文。
- **跨设备**：公网 443 与内网 `10.66.0.1:7443` 的 RPC 都注入/提取 W3C
  `traceparent`；SSE 流在事件里透传 trace 上下文，`last_event_id` 仅用于断点续传，
  不承担 trace 关联。
- **命名约定**：span 使用低基数、动词化名称（如 `hub.session.claim`、
  `hub.llm.stream_chat`、`node.tool.exec`）；模型/工具/工作空间等维度放 span
  attribute，**不要**拼进 span name（避免基数爆炸）。
- **采样**：collector 端 `probabilistic_sampler` 对根流量采样；错误与慢请求应在 SDK 侧
  强制保留（`ParentBased` + 业务侧 `record error`）。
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
- `memory_limiter` 防止大 flush 打爆内存；`attributes/scrub` 删除 IP/`db.statement`
  等高敏/高基数属性。
- `exporters` 均为占位符：用 `EnvironmentFile` 注入 `OTEL_BACKEND_ENDPOINT` 等，
  不把后端凭据写进 YAML。
- 告警与 drill 联动：见 [`dr-runbook.md`](dr-runbook.md) §6。
