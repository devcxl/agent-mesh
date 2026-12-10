# A2A 委派端点（agent-node，默认关闭）

> **一句话总结**：A2A（Agent-to-Agent，智能体之间的任务转交）委派让主 Agent 把子任务“转交”给另一台设备上的节点执行，但这条远程执行通道默认关闭，必须显式开启并只监听内网。
>
> **读完你会知道**：
> 1. 委派票证是什么、目标节点如何校验；
> 2. 怎样安全地启用这个端点，以及为什么它默认关闭；
> 3. 运行期会做什么（GC、关闭、审计日志）。
>
> **适合谁**：要跨设备分发任务、做节点安全加固的工程师和运维。新手先读[核心概念](../guide/core-concepts.md)与[术语表](../guide/glossary.md)。

**生活类比**：A2A 委派像把作业转交给同学做——你不能口头说一句“帮我写”，而要给一张写清“做什么、多久有效、给谁”的便条（Delegation Ticket）。同学核对便条上的签名和有效期后才动手；过期或签名不对就拒绝。`spec.Command` 是便条上真正要执行的命令，所以这张便条本质上是一张“远程执行通行证”，必须锁在内网里。

> 代码入口：`cmd/agent-node/a2a.go`（启停）、`internal/node/a2a/`（票证校验、worktree 冷启动、执行）。
> Hub 侧：`internal/hub/orchestrator/delegation*.go`，RPC 定义见 `proto/a2a/v1/delegation.proto`。

## 1. 这是什么

跨设备 A2A 委派允许主 Agent 把子任务以 **Delegation Ticket** 的形式签发到目标节点。票证是一个 **JWT**（JSON Web Token，带签名的通行证），用 **HS256**（基于共享密钥的 HMAC-SHA256 签名）防伪造，并设置很短的 **TTL**（time-to-live，有效期）。目标节点校验票证后，在隔离 worktree（Git 工作树）中执行 `spec.Command`，并把返回 commit / `git bundle`（把 Git 历史打包成单文件的传输格式）取回。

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
  默认关闭，且应只监听在 WireGuard（本项目使用的加密点对点 VPN）内网侧。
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

## 5. 常见错误

- **监听 `0.0.0.0` 或公网地址**：这个端点会执行命令，必须只绑 WireGuard 内网地址。
- **票证密钥太短或写进命令行历史**：启用时密钥必填且至少 16 字节；用环境变量注入，不要放进 shell history。
- **以为开了端点就绕过了沙箱**：执行仍受 `internal/node/policy` 与 `sandbox` 门控；上线前确认策略覆盖 A2A 路径。
- **忘了短 TTL**：票证有效期由 Hub 控制，保持短 TTL，降低泄露后的可用窗口。

## 6. 怎么确认成功

- 未设置 `AGENT_MESH_A2A_LISTEN` 时，节点不应监听 A2A 端口；
- 显式启用后，启动日志出现上述 `WARN`，且监听地址是 `10.66.0.0/16` 内的内网地址；
- 用一张过期票证或错误签名票证请求，应被拒绝；
- `ps`/`ss` 确认 A2A 监听端口没有暴露到公网接口。
