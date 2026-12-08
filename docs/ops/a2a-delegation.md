# A2A 委派端点（agent-node，默认关闭）

> 代码入口：`cmd/agent-node/a2a.go`（启停）、`internal/node/a2a/`（票证校验、worktree 冷启动、执行）。
> Hub 侧：`internal/hub/orchestrator/delegation*.go`，RPC 定义见 `proto/a2a/v1/delegation.proto`。

## 1. 这是什么

跨设备 A2A 委派允许主 Agent 把子任务以 **Delegation Ticket**（HS256 JWT，短 TTL）
的形式签发到目标节点；目标节点校验票证后，在隔离 worktree 中执行 `spec.Command`，
并把返回 commit / git bundle 取回。

**该端点默认完全关闭**：`AGENT_MESH_A2A_LISTEN` 为空时不会监听端口、不会启动任何
goroutine，也不处理任何票证。

## 2. 启用

```bash
agent-node \
  --hub-url https://10.66.0.1:7443 \
  --a2a-listen 10.66.0.2:7444 \        # 必须是 WireGuard 内网地址
  --a2a-root /var/lib/agent-node/a2a \ # 默认 <state-dir>/a2a
  --a2a-ticket-key "$AGENT_MESH_A2A_TICKET_KEY"
```

| 环境变量 | 说明 |
| --- | --- |
| `AGENT_MESH_A2A_LISTEN` | 监听地址 `host:port`；为空 = 关闭（默认） |
| `AGENT_MESH_A2A_ROOT` | 裸仓库 / worktree 根目录，默认 `<state-dir>/a2a` |
| `AGENT_MESH_A2A_TICKET_KEY` | 与 Hub 共享的 HS256 签名密钥，至少 16 字节；启用时必填 |

凭据强度校验在 `Config.validateA2A` 中执行：监听地址必须可解析，且密钥长度不足
直接启动失败，而不是静默降级。

## 3. 安全边界（重要）

- 该端点会执行票证授权 payload 中的 `spec.Command`。它是**远程命令执行入口**，
  默认关闭，且应只监听在 WireGuard 内网侧。
- 票证签发方为 Hub（issuer `agent-mesh-hub`，audience `agent-mesh-a2a-node`），
  节点用共享密钥校验签名、issuer/audience 与过期时间；票证 TTL 由 Hub 控制，
  请保持短 TTL。
- 本次集成**未改变执行模型**：命令执行仍须由 `internal/node/policy` 与
  `internal/node/sandbox` 进行策略/沙箱门控。上线前请确认这两处的策略覆盖了
  A2A 执行路径，否则不应开启该端点。
- 心跳复用控制面传输（WireGuard 或 443/TCP WSS 回退）并携带设备 token，Hub 会
  同时校验票证与调用方 scope。

## 4. 运行期行为

- 挂载路径来自 `a2a.Server.Handler()`（`/a2a.v1.DelegationService/`）。
- 每 `1h` 执行一次 `GarbageCollect`，清理超过 TTL 的已完成 worktree。
- 进程退出时 `http.Server.Shutdown`（10s 超时），并停止 GC 循环。
- 启动时输出 `WARN` 日志 `SECURITY: inbound A2A delegation endpoint enabled`，
  内含监听地址与工单提示，便于审计确认该端点是否被意外开启。
