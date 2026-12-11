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

跨设备 A2A 委派允许主 Agent 把子任务以 **Delegation Ticket** 的形式签发到目标节点。票证是一个 **JWT**（JSON Web Token，带签名的通行证），默认使用 **EdDSA（Ed25519）非对称签名**：Hub 持私钥签发，节点只用公钥校验，因此节点不再需要持有可伪造票证的共享密钥。票证设置很短的 **TTL**（time-to-live，有效期）。目标节点校验票证后，在隔离 worktree（Git 工作树）中执行 `spec.Command`，并把返回 commit / `git bundle`（把 Git 历史打包成单文件的传输格式）取回。

旧的 **HS256**（基于共享密钥的 HMAC-SHA256）仍然可用，但已标记为**弃用**，仅用于兼容尚未迁移的部署。

**该端点默认完全关闭**：`AGENT_MESH_A2A_LISTEN` 为空时不会监听端口、不会启动任何
goroutine，也不处理任何票证。

## 2. 生成 Ed25519 密钥

Hub 只需要私钥，节点只需要公钥。下面两种方式任选其一。

**OpenSSL（PKCS#8 DER 尾部即密钥字节）**：

```bash
openssl genpkey -algorithm Ed25519 -out a2a-ed25519.pem
# 32 字节 seed（推荐作为 Hub 私钥）
SEED=$(openssl pkey -in a2a-ed25519.pem -outform DER | tail -c 32 | base64 -w0)
# 32 字节公钥
PUB=$(openssl pkey -in a2a-ed25519.pem -pubout -outform DER | tail -c 32 | base64 -w0)
```

**Go**：

```go
pub, priv, _ := ed25519.GenerateKey(rand.Reader)
fmt.Println("PRIVATE=" + base64.StdEncoding.EncodeToString(priv))       // 64 字节私钥
fmt.Println("PRIVATE=" + base64.StdEncoding.EncodeToString(priv.Seed())) // 或 32 字节 seed
fmt.Println("PUBLIC=" + base64.StdEncoding.EncodeToString(pub))          // 32 字节公钥
```

密钥格式契约：

- Hub 私钥：标准 base64（可带或不带 `=` padding），内容为 **32 字节 seed** 或 **64 字节私钥**（seed ‖ public）。64 字节形式会校验内嵌公钥与 seed 是否一致，不一致直接启动失败。
- 节点公钥：标准 base64 的 **32 字节公钥**。多密钥用逗号分隔的 `kid=base64` 形式。
- 所有密钥材料只通过环境变量/密钥管理器注入，不要写入命令行、日志或仓库。

## 3. 启用

Hub 侧（`agent-hub serve`）：

```bash
export AGENT_MESH_A2A_TICKET_ED25519_PRIVATE_KEY="$SEED"
export AGENT_MESH_A2A_TICKET_ED25519_KEY_ID="a2a-ticket-2026-12"  # 可选
agent-hub serve
```

节点侧：

```bash
agent-node \
  --hub-url http://10.66.0.1:7443 \
  --a2a-listen 10.66.0.2:7444 \        # 必须是 WireGuard 内网地址
  --a2a-root /var/lib/agent-node/a2a \ # 默认 <state-dir>/a2a
  # 单密钥形式（可选 --a2a-ticket-ed25519-key-id，默认 a2a-ticket-ed25519-v1）
  --a2a-ticket-ed25519-public-key "$PUB"
```

多密钥轮换形式（推荐生产使用）：

```bash
export AGENT_MESH_A2A_TICKET_ED25519_PUBLIC_KEYS="a2a-ticket-2026-12=$PUB,a2a-ticket-2027-01=$NEW_PUB"
agent-node --a2a-listen 10.66.0.2:7444 --a2a-root /var/lib/agent-node/a2a
```

| 环境变量 | 侧 | 说明 |
| --- | --- | --- |
| `AGENT_MESH_A2A_LISTEN` | 节点 | 监听地址 `host:port`；为空 = 关闭（默认） |
| `AGENT_MESH_A2A_ROOT` | 节点 | 裸仓库 / worktree 根目录，默认 `<state-dir>/a2a` |
| `AGENT_MESH_A2A_TICKET_ED25519_PRIVATE_KEY` | Hub | base64 的 32 字节 seed 或 64 字节私钥；设置后优先于 HS256 |
| `AGENT_MESH_A2A_TICKET_ED25519_KEY_ID` | Hub | 可选 `kid`，默认 `a2a-ticket-ed25519-v1` |
| `AGENT_MESH_A2A_TICKET_ED25519_PUBLIC_KEYS` | 节点 | 逗号分隔 `kid=base64`，支持轮换；优先于单密钥与 HS256 |
| `AGENT_MESH_A2A_TICKET_ED25519_PUBLIC_KEY` | 节点 | 单个 base64 公钥；与上一项互斥 |
| `AGENT_MESH_A2A_TICKET_ED25519_KEY_ID` | 节点 | 单密钥形式的可选 `kid`，默认 `a2a-ticket-ed25519-v1` |
| `AGENT_MESH_A2A_TICKET_KEY` | Hub/节点 | **已弃用**的 HS256 共享密钥，至少 16 字节；仅用于兼容旧部署 |

优先级与失败策略：Hub 同时配置 Ed25519 与 HS256 时选 Ed25519；节点配置了任一
Ed25519 公钥时只用 Ed25519 校验。启用 A2A 但没有任何校验材料、密钥无法解析、
`PUBLIC_KEYS` 与 `PUBLIC_KEY` 同时设置、或 `kid` 重复，都会在启动阶段直接失败
（fail closed），不会静默降级。

## 4. 密钥轮换

JWT header 带 `kid`，节点按 `kid` 选公钥，因此可以无损轮换：

1. 生成新密钥对，得到新 `kid` 与新公钥。
2. 先更新所有节点的 `AGENT_MESH_A2A_TICKET_ED25519_PUBLIC_KEYS`，同时保留旧
   `kid` 和新 `kid`（旧票证仍可验证）。
3. 再切换 Hub 的 `AGENT_MESH_A2A_TICKET_ED25519_PRIVATE_KEY` 与
   `AGENT_MESH_A2A_TICKET_ED25519_KEY_ID`。
4. 等待至少一个票证 TTL 后，从节点配置中移除旧 `kid`。

节点必须拒绝缺失 `kid`、未知 `kid`、以及非 `EdDSA` 的票证（包括 HS256、`none`
和其他算法）。

## 5. 从 HS256 迁移

旧部署可以继续只配置 `AGENT_MESH_A2A_TICKET_KEY` 运行，Hub 与节点都会打印
弃用告警。迁移步骤：

1. 生成 Ed25519 密钥对。
2. 在维护窗口内（或暂停新委派后）把 Hub 切到
   `AGENT_MESH_A2A_TICKET_ED25519_PRIVATE_KEY`，并同步给所有节点配置
   `AGENT_MESH_A2A_TICKET_ED25519_PUBLIC_KEYS`。
3. 确认新票证可正常签发/校验后，从 Hub 与节点移除 `AGENT_MESH_A2A_TICKET_KEY`。

注意：一旦节点配置了 Ed25519 公钥，就不再接受 HS256 票证；Hub 配置 Ed25519 后
也不再签发 HS256。因此切换应在**一个票证 TTL 窗口内协调完成**，避免 Hub 与节点
处于不同算法阶段导致委派失败。切换完成后可保留 `AGENT_MESH_A2A_TICKET_KEY` 作为
回滚手段，但它的存在不会改变 Ed25519 优先的事实。

## 6. 安全边界（重要）

- 该端点会执行票证授权 payload 中的 `spec.Command`。它是**远程命令执行入口**，
  默认关闭，且应只监听在 WireGuard（本项目使用的加密点对点 VPN）内网侧。
- 票证签发方为 Hub（issuer `agent-mesh-hub`，audience `agent-mesh-a2a-node`），
  节点校验 `EdDSA` 签名、`kid`、issuer/audience/subject 与过期时间；票证 TTL 由
  Hub 控制，请保持短 TTL。
- 私钥只存在于 Hub；节点只持公钥，泄露公钥无法伪造票证。请用密钥管理器/只读
  挂载注入私钥，并限制 Hub 进程与配置文件的访问权限。
- 本次集成**未改变执行模型**：命令执行仍须由 `internal/node/policy` 与
  `internal/node/sandbox` 进行策略/沙箱门控。上线前请确认这两处的策略覆盖了
  A2A 执行路径，否则不应开启该端点。
- 心跳复用控制面传输（WireGuard 或 443/TCP WSS 回退）并携带设备 token，Hub 会
  同时校验票证与调用方 scope。

## 7. 运行期行为

- 挂载路径来自 `a2a.Server.Handler()`（`/a2a.v1.DelegationService/`）。
- 每 `1h` 执行一次 `GarbageCollect`，清理超过 TTL 的已完成 worktree。
- 进程退出时 `http.Server.Shutdown`（10s 超时），并停止 GC 循环。
- 启动时输出 `WARN` 日志 `SECURITY: inbound A2A delegation endpoint enabled`，
  内含监听地址、`ticket_verification`（`ed25519` 或 `hmac-hs256`）与工单提示，
  便于审计确认该端点是否被意外开启。

## 8. 常见错误

- **监听 `0.0.0.0` 或公网地址**：这个端点会执行命令，必须只绑 WireGuard 内网地址。
- **Hub 与节点算法不一致**：节点配置了 Ed25519 公钥就不再接受 HS256，Hub 配置了 Ed25519 就不再签发 HS256；切换必须协调完成。
- **`kid` 不匹配**：Hub 的 `AGENT_MESH_A2A_TICKET_ED25519_KEY_ID` 必须出现在节点的 `PUBLIC_KEYS`/`PUBLIC_KEY` 配置中，否则票证会被当作未知 `kid` 拒绝。
- **密钥写进命令行历史或日志**：只用环境变量/密钥管理器注入；私钥不要出现在节点上。
- **以为开了端点就绕过了沙箱**：执行仍受 `internal/node/policy` 与 `sandbox` 门控；上线前确认策略覆盖 A2A 路径。
- **忘了短 TTL**：票证有效期由 Hub 控制，保持短 TTL，降低泄露后的可用窗口。

## 9. 怎么确认成功

- 未设置 `AGENT_MESH_A2A_LISTEN` 时，节点不应监听 A2A 端口；
- 显式启用后，启动日志出现上述 `WARN`，且监听地址是 `10.66.0.0/16` 内的内网地址；
- 用一张过期票证或错误签名票证请求，应被拒绝；
- `ps`/`ss` 确认 A2A 监听端口没有暴露到公网接口。
