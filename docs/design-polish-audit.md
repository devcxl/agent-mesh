# Agent-Mesh 设计与实现细节打磨清单（Codebase Polish Audit）

> **生成时间**：2026-12-11（基于当前工作区代码静态审计，覆盖 `cmd/`、`internal/`、`web/`、`proto/`、`sql/`、`deploy/`、`scripts/`、`.github/`、`tests/` 与 `docs/`）
>
> **说明**：本文档聚焦**已核验到具体文件与代码行**的设计缺口、跨组件接线断层、安全隐患、并发/状态机边界、交互端短板、运维/可观测性偏差以及文档漂移问题，按严重度（`P0` ~ `P3`）与子系统归类，便于直接拆分为 Issue 与迭代批次。

---

## 0. 总体诊断：四个系统性共性问题

当前仓库的单个模块设计质量很高（数据库复合外键 + Fail-Closed RLS、租约/Fencing 契约、Shell AST + `os.Root`、双平面网关、SQLite 离线缓存等骨架均已落地），但从**端到端可用性与生产可靠性**视角看，集中在四个系统性断层：

1. **「最后一公里接线断层」**：大量核心子模块已写完且有单测，但在 `cmd/` 入口未接通或接线错位——例如 `storage.GarbageCollector`、`builtin.SyncGlobalCatalog`、`BoardService.FinishTaskSessionTx`、`BuiltinToolService`（Node 侧 0 调用）、出站 `a2a.Client`（Node 侧 0 调用）、`vault.RotateKEK`、Embedding 管线、`web.Handler()` 安全头等。
2. **「长连接与流式传输的系统性误配」**：Desktop `hubclient`（30s）、Node `httpClient`（60s）均把带 `http.Client.Timeout` 的客户端复用于 SSE/流式 RPC；Node `Engine.consume` 未调用 `DrainDirty()` 导致无实时增量流；WSS Fallback 隧道既过不了 `ConnectInterceptor`，又无法承载 `StreamChat` / `SubscribeSessionStream`。
3. **「零信任/沙箱边界的关键裂缝」**：Linux `bwrap` 漏 `--unshare-pid` 导致 `/proc/<pid>/environ` 泄露宿主机密钥；Shell AST 存在 `$'...'` / 反斜杠逃逸；A2A 委派复用 Hub 主 `JWTSigningKey` 且远端命令未进沙箱；MCP `DisableSandbox` 可被 JSON 注入；`ManageDeviceWorkspace` 缺少设备归属校验；通知渠道存在 SSRF。
4. **「交互闭环与可运维性短板」**：`agent-node` 仍是一会话一进程且单轮退出；所有客户端（Desktop/Web/CLI）对 Vault 密钥、模型供应商/模型目录、通知渠道、任务编辑、附件上传、多轮会话追问与终止均缺少完整操作入口；可观测性存在 OTLP Temporality 反转与 3600× 成本告警偏差。

### 优先级统计概览

| 级别 | 含义 | 主要涉及领域 |
|---|---|---|
| **P0（阻断级）** | 安全高危漏洞、核心主链路开箱即不可用、致命监控失真 | 沙箱/AST/MCP/A2A 安全、Desktop 登录与 SSE、Node 流式超时与无增量推送、WSS 隧道、OTLP 反转与告警 3600× |
| **P1（高优先）** | 重要功能残缺、状态机/并发/内存泄漏、跨端功能闭环缺失 | Hub 接线断层、审批/租约/压缩/回滚状态机、Web Push & Desktop 状态同步、Windows/Linux 部署与备份 |
| **P2（中优先）** | 边缘场景 Bug、性能退化、安全加固、CI/测试盲区 | LLM 适配器边界、SSE 重连与游标、UI 状态与内存泄漏、nftables/GitOps/Proxy 细节、CI 覆盖 |
| **P3（低优先）** | 文案、工程卫生、易用性微调 | 硬编码占位文案、分页、协议可选字段、死代码清理 |

---

## 一、宏观产品与架构闭环缺口（跨组件）

以下 5 项属于**架构级/产品级设计完善项**，影响日常真实使用闭环：

1. **Node 运行模型：单会话单轮退出 → 常驻多会话编排器**
   - **现状**：`cmd/agent-node/main.go:262-282` 每次启动仅按 CLI 参数执行单次 `engine.RunTurn` 后调用 `engine.Finish` 并退出；缺少常驻 daemon 模式来拉取/承接 Hub 分发的 `queued` 会话、支持同一会话多轮追问（Follow-up Turn）或并发管理多个 Worktree。
   - **影响**：内存态的 `mcp.RugPullGuard`、会话压缩上下文、`approvalAdapter.batches` 在每轮退出后全部丢失；用户无法在桌面端/Web 端点击「运行任务」后自动在目标机器拉起会话。
   - **打磨方向**：设计 `agent-node daemon`（长驻设备进程，维护单一 WG/WSS 隧道、单一 UDS/Named Pipe、自动认领 Hub 队列会话并为每个 Worktree/Session 派生隔离 worker 或独立子进程）。

2. **Hub 内置控制面工具与出站 A2A 委派未接入 `agent-node`**
   - **现状**：
     - `cmd/agent-hub/main.go:531` 挂载了 `BuiltinToolService`（`task_*`、`session_*`、`agent_*`、`memory_*`），但全局搜索 `cmd/agent-node/` 与 `internal/node/` 对 `BuiltinToolService` / `ExecuteBuiltinTool` **调用数为 0**；`cmd/agent-node/main.go:285-324` 的 `buildTools` 只注册本地编码工具和 MCP 工具。
     - `internal/node/a2a/client.go` 实现了出站 A2A 客户端，但 `cmd/agent-node/` 仅启动入站 `startA2AListener`，没有任何工具或运行时路径调用 `a2a.Client`。
   - **打磨方向**：在 `agent-node` 中通过 `BuiltinToolServiceClient` 拉取当前 Agent 被授权的控制面工具定义并路由执行（透传 `session_id`、`message_block_id`、`idempotency_key`）；提供受控的委派工具将 `IssueTicket → PackOutbound → SubmitTask → Heartbeat → FetchReturnArtifact → ApplyInbound` 串成完整闭环。

3. **三大客户端（Desktop / Web / CLI）的功能覆写盲区**
   对照 `proto/` 12 个 ConnectRPC 服务，目前**所有客户端均缺失**：
   - **Vault 密钥 & 模型目录（0% 覆盖）**：无法从任何客户端配置 API Key（`CreateSecret`）、模型供应商（`UpsertModelProvider`）与模型（`UpsertModel`），且 `VaultService.CreateSecret` 本身禁止创建 `model_providers` 必需的全局密钥（见 P1-#6）。
   - **通知渠道管理**：Desktop/CLI 为 0%；Web 仅尝试 Web Push 且端到端不可用（见 P1-#19）。
   - **任务编辑与标签操作**：Desktop 无法调用 `UpdateTask` 编辑标题/描述/优先级/负责人/Worktree/目标设备，无法手工增删任务标签，无法查看/恢复已归档任务。
   - **多轮交互式会话控制**：Desktop/Web 均无法列出历史会话、向进行中的会话追加新消息、或手动中止/暂停运行中的会话。
   - **附件直传与预览**：`StorageService`（预签名上传/确认/下载）在客户端完全未接线；`platform/clipboard.go` 的截图读取与文件选择为死代码；会话视图仅将附件渲染为纯文本 ID；LLM 适配器把附件降级为 `"[attachment:<uuid>]"`。
   - **管理面板**：Workspace CRUD、成员 RBAC 管理、设备入网/吊销、Agent 配置、长期记忆查看/验证、A2A 委派监控、应用设置/深浅主题切换均未在 Desktop/Web 落地。

4. **长期记忆缺少 Embedding 生成管线（pgvector 实质空转）**
   - **现状**：`internal/hub/memory/` 没有任何文本向量化调用，`memories.embedding` 在生产环境恒为 `NULL`，混合检索（HNSW + RRF）退化为纯 `pg_trgm` 字面检索。

5. **跨平台体验与安全一致性（Windows / macOS）**
   - Windows 端存在服务安装无法启动（缺少 SCM）、AppContainer 多处 Win32 API 缺陷、Named Pipe 缺少 DACL/重叠 IO、Worktree 锁崩溃后 24 小时死锁、`bash` 硬编码 `sh -c` 等一揽子问题；macOS/Windows 的 MyGo Spike（#4）仍待实机人工验证。

---

## 二、P0 阻断级缺陷（安全高危 & 核心主链路不可用）

### 安全高危

#### P0-1. Linux `bwrap` 沙箱挂载 `--proc /proc` 却未启用 `--unshare-pid`，可直接窃取宿主机密钥
- **位置**：`internal/node/sandbox/bwrap_linux.go:67-75, 163`、`internal/node/sandbox/procgroup_unix.go:29`
- **现状与风险**：
  1. `BuildBwrapArgs` 传入了 `--proc /proc` 和 `--clearenv`，但**遗漏 `--unshare-pid`**（以及 `--unshare-ipc`、`--unshare-uts`）。沙箱进程与宿主机 `agent-node` 同处一个 PID 命名空间且同 UID，沙箱内执行 `cat /proc/$PPID/environ` 即可直接读取 `AGENT_MESH_TOKEN`、`AGENT_MESH_WG_PRIVATE_KEY`、`AGENT_MESH_A2A_TICKET_KEY`。
  2. 同时传入 `--new-session` 使子进程脱离 `cmd.Process.Pid` 进程组，超时后 `KillTree` 向 `-pid` 发 `SIGKILL` 无法杀掉孙进程（无独立 PID 命名空间 init 兜底清理）。
- **建议修复**：增加 `--unshare-pid`、`--unshare-ipc`、`--unshare-uts`，彻底隔离 `/proc` 并确保 PID 1 退出时内核自动清理整棵进程树。

#### P0-2. Shell AST 策略与路径禁令可被多方式绕过
- **位置**：`internal/node/policy/ast.go:140-144, 171-190`、`internal/node/policy/engine.go:233-275, 370-381, 397-418`
- **现状与风险**：
  1. `extractStaticWordPart` 对 `*syntax.SglQuoted` 未拒绝 `p.Dollar == true`（ANSI-C 引号 `$'\x72\x6d'`），对 `*syntax.Lit` 保留未解码反斜杠（`r\m`）。两者都会被判定为 `Simple: true`（在 `PolicyAuto` 下自动放行）并完全绕过 `DenyPatterns` 与路径逃逸检查（如 `cat $'\x2f\x65\x74\x63\x2f\x70\x61\x73\x73\x77\x64'`）。
  2. `looksLikeExternalOrEscapePath` 对所有 `-` 开头参数直接返回 `false`，漏判 `--file=/etc/passwd`、`-C/etc`、`--git-dir=/etc`；仅检查 `~/` 与 `~`，漏判 `~root/.ssh/id_rsa`；未校验指向 Worktree 外部的相对路径符号链接。
  3. `NormalizedCommand = strings.Join(words, " ")` 抹平了参数边界，`"go test" evil` 可命中 `allow_cmd_prefixes: ["go test"]`。
- **建议修复**：拒绝 `p.Dollar == true`、未转义反斜杠及简单模式下的 `~`/通配符；解析 `--flag=value` 尾部并对相对路径执行 `root.CheckReadPath`；`AllowCmdPrefixes` 改为按 `ast.Args` 逐 token 匹配。

#### P0-3. MCP 宿主存在配置注入关沙箱、非 Linux 裸奔、HTTP SSRF 与 SSE 协议 Bug
- **位置**：`internal/node/toolhost/mcp/host.go:30-43, 82, 209-215`、`sandbox_linux.go:17`、`sandbox_other.go:15-20`、`http.go:33-43, 131-179`、`stdio.go:55-57, 185-189, 226-227`、`rugpull.go:18-53`
- **现状与风险**：
  1. `ServerConfig.DisableSandbox` 缺少 `json:"-"` 标签且未校验 `allowUnsandboxed`，MCP JSON 配置可直接关闭 Linux `bwrap`。
  2. `sandbox_other.go` 在 macOS/Windows 上完全不套沙箱直接运行 stdio MCP 进程；`stdio.go` 在 Windows 未调用 `pc.Attach(cmd)` 且 `Close()` 新建空 `ProcController` 导致子进程树泄漏。
  3. `httpConn` 未校验 URL Scheme/目标 IP（可 SSRF 访问内网、`169.254.169.254` 或 `10.66.0.1`），默认跟随重定向；且 `readSSEResponse`（`http.go:146`）因 `len(resp.ID) == 0` 将服务端通知（如 `notifications/progress`）误判为 JSON-RPC 响应。
  4. `RugPullGuard` 仅存内存（进程退出即丢失）且未把 MCP 2025-06-18 的 `title`/`outputSchema`/`annotations` 纳入哈希；stdio 超时 kill 进程后未重置 `server.started`/`server.conn`，导致该 MCP 服务后续永久报错。
- **建议修复**：`DisableSandbox` 标 `json:"-"`；为 macOS/Windows stdio MCP 接入 Seatbelt/AppContainer；为 `httpConn` 加拨号期 IP 校验并禁重定向、忽略无 `id` 的 SSE notification；持久化 `RugPullGuard` 指纹并在子进程异常退出时重置连接态。

#### P0-4. A2A 委派链三重高危漏洞（复用主 JWT 密钥 + 空 HMAC 密钥伪造 + 远端无沙箱执行）
- **位置**：`cmd/agent-hub/main.go:256, 410-417`、`internal/node/a2a/ticket.go:137-155`、`internal/node/a2a/server.go:182-194, 244, 258-269, 547-554`、`cmd/agent-node/a2a.go:48-75, 123-128`
- **现状与风险**：
  1. **共享主密钥**：Hub 直接将 `AGENT_MESH_JWT_SIGNING_KEY` 传给 `NewHMACTicketIssuer`，迫使所有开启 A2A 的 worker 节点持有 Hub 主签名密钥——任意节点沦陷即可伪造任意 `admin` User JWT。
  2. **空密钥伪造 + 无目标校验**：`HMACVerifier.Verify`（`ticket.go:141-148`）在 JWT 无 `kid` 时返回 `v.keys["default"]`；若仅配置了命名轮换密钥而无 `"default"`，`v.keys["default"]` 为 `nil`（空字节），`golang-jwt/v5` 接受空密钥签名！同时允许任意 `HS*` 算法，且 `a2a.Server` 从未核验 `claims.TargetDeviceID == localDeviceID` 或 `claims.WorkspaceID`，导致票据可跨节点重放。
  3. **无沙箱 + 全环境变量泄露 + 孤儿进程**：`SubmitTask` 直接在宿主机裸跑 `exec.CommandContext` 且拷贝完整 `os.Environ()`（泄露 Node Token/WG 私钥/A2A 密钥），忽略 `DeadlineAt`/`ExpiresAt`，且 `Server` 无 `Close()` 清理运行中子进程，`A2AListen` 未限制仅绑定 WG/Loopback 地址。
- **建议修复**：Delegation Ticket 改为独立密钥或非对称 Ed25519（Node 仅持公钥）；强制校验非空密钥 + 锁定 `HS256`/`EdDSA` + 校验 `TargetDeviceID`/`WorkspaceID`/`jti`；A2A 命令必须经由 `sandbox.DefaultRunner()` + `BuildSanitizedEnv` 执行，绑定超时并在退出时杀树。

#### P0-5. 内置控制面工具授权 Fail-Open（`SyncGlobalCatalog` 未接线）
- **位置**：`internal/hub/builtin/executor.go:502-512`、`internal/hub/builtin/catalog.go:263`、`cmd/agent-hub/main.go:358`
- **现状与风险**：`builtin.SyncGlobalCatalog` 在生产代码里**无任何调用方**；而 `authorizeBuiltinToolTx` 在 `tools` 表查不到 `builtin_key`（`pgx.ErrNoRows`）时直接返回 `nil`（Fail-Open）。全新部署下，所有 Agent 完全绕过 `agent_tools` 授权与 `require_approval` 策略，可任意调用 `agent_create`/`session_create`/`session_cancel` 等高敏工具。
- **建议修复**：在 `agent-hub serve` 与 `bootstrap` 启动时调用 `builtin.SyncGlobalCatalog`；将 `authorizeBuiltinToolTx` 查无记录改为 Fail-Closed（返回 `CodePermissionDenied`/`CodeFailedPrecondition`）。

---

### 核心主链路阻断

#### P0-6. Desktop 登录与 Token 刷新开箱即失败（非 UUID `DeviceId`）
- **位置**：`cmd/agent-desktop/main.go:404-410, 421-440`、`cmd/agent-desktop/internal/desktop/hubclient/auth.go:16-22`、`client.go:308-311`；对照 `internal/hub/auth/service.go:349-363, 1123-1127`
- **现状与风险**：`agent-desktop` 默认生成非 UUID 格式的 `"desktop-<32hex>"` 并同时填入 `DeviceId` 与 `DeviceFingerprint`。Hub 侧 `resolveOrCreateClientDeviceTx` 会用 `uuid.Parse` 校验非空 `device_id` 并直接报 `invalid device_id`；`RefreshToken` 更会在 `device_id` 解析失败或不匹配时**吊销整个 Refresh Token Family**。
- **建议修复**：未完成设备入网时，`LoginLocal`/`RefreshToken` 仅传 `DeviceFingerprint`、`DeviceId` 置空（与 `web/api.js`、`agent-cli` 保持一致）。

#### P0-7. Desktop SSE 30 秒必断且永久停止重连；Node 长流 60 秒必断
- **位置**：
  - Desktop：`cmd/agent-desktop/internal/desktop/hubclient/client.go:113-116`、`sse.go:214-217, 258`
  - Node：`cmd/agent-node/adapters.go:61, 89`、`cmd/agent-node/fallback.go:87`、`internal/node/wgclient/netstack.go:81-97`
- **现状与风险**：Go `http.Client.Timeout` 覆盖整个 Response Body 读取周期。Desktop 用 `Timeout: 30s` 发起 SSE，30 秒后报 `context.DeadlineExceeded`，`stream()` 将其误判为调用方取消并永久退出重连循环；Node 用 `Timeout: 60s` 发起 `StreamChat` / `SubscribeSessionStream`，超过 60 秒的长推理或大上下文流全部被强制掐断。
- **建议修复**：流式客户端使用独立 `http.Client{Timeout: 0}`（仅配 Transport 级拨号/TLS/响应头超时），单次一元 RPC 用 `context.WithTimeout` 控制；Desktop 重连循环仅在父 `ctx.Err() != nil` 时退出。

#### P0-8. Node 运行时从未增量推流，`PushMessageBlocks` 失败被吞，`ReplayUnacked` 是死代码
- **位置**：`internal/node/runtime/stream.go:68-165`、`internal/node/runtime/fsm.go:100-112`
- **现状与风险**：
  1. `Engine.consume` 全程累积在 `BlockAssembler` 中，直到 `EventCompleted`/`EOF` 才 `FlushAll()`，从未调用 `DrainDirty()`，导致桌面端与 Web 端在模型思考/输出期间完全看不到实时流。
  2. `stream.go:158-163` 吞掉 `e.push` 错误指望 `ReplayUnacked` 重试，但整个仓库没有任何生产代码调用 `ReplayUnacked`——遇到瞬时网络抖动，最终消息静默丢失却返回 `StateDone`。
- **建议修复**：在 `consume` 中按 500ms~1s 节流调用 `DrainDirty()` 推送 `Final: false` 增量块；在进入审批、提交及结束前显式调用 `ReplayUnacked` 重试，持久化失败则按错误终止。

#### P0-9. 443/TCP WSS 降级隧道在 Hub 与 Node 两侧均无法实际工作
- **位置**：
  - Hub：`internal/hub/gateway/dualplane.go:233-245`、`wss_tunnel.go:182-253, 302-338`、`wss_tunnel_auth.go:172-196`、`internal/hub/auth/interceptor.go:151-168, 312-322`
  - Node：`internal/node/wgclient/fallback_wss.go:193-244`
- **现状与风险**：
  1. **Hub 认证死锁**：`dispatchFrame` 把已认证设备 `Principal` 注入 ctx 后转发到 `internalMux`，但 `ConnectInterceptor.WrapUnary` 忽略已有 `Principal` 并重走认证——带设备 Token 会因 `RemoteAddr` 不是 `10.66.0.0/16` 被拒，不带 Token 报 `missing bearer token`，带 User JWT 甚至会覆盖隧道设备身份。此外 `wss_tunnel.go` 存在缺失 `defer ws.conn.Close()`（TCP 句柄泄漏）、`sessionCtx` 不随 `Shutdown` 取消、`sem` 阻塞读循环饿死 ping/pong、`SetWriteDeadline` 与写锁竞态、以及 `read_only` 设备因 ConnectRPC 使用 `POST` 被全盘拦截等问题。
  2. **流式 RPC 不可用**：Node `TunnelTransport.RoundTrip` 对 `req.Body` 做 `io.ReadAll`，调用双向流 `StreamChat` 直接死锁；Hub `wss_tunnel.go:302` 明确对服务端流（`SubscribeSessionStream`）返回 `501`，导致弱网降级后既拉不到历史也调不了模型。
- **建议修复**：为隧道转发请求附加不可伪造的内部 context 标记（剥离内部 `Authorization` 头）并放行已验设备 Principal；修复 socket 关闭/锁/关闭联动/只读白名单；为 WSS 隧道扩展多路复用流帧（`stream_open/data/close`）或提供非流式降级路径。

#### P0-10. Web PWA 安全头被绕过 + 会话 SSE 丢事件且重连重复文本
- **位置**：`web/embed.go:38-74`、`cmd/agent-hub/main.go:535`、`internal/hub/gateway/web_embed.go:20-57`、`web/session.js:169-191, 334-372`、`web/sse.js:141-158`
- **现状与风险**：
  1. `agent-hub` 将 `web.Assets` 传给 `gateway.NewWebHandler`，完全绕过了 `web.Handler()` 设置的 `CSP`、`X-Frame-Options: DENY`、`nosniff`、`Referrer-Policy` 及 `sw.js`/`index.html` 的 `no-cache` 头，叠加 Token 存 `localStorage` 显著放大 XSS 风险并阻碍 PWA 更新。
  2. Hub 通过 `kind: "delta"` + `payload.type` 发送 `status_changed` 与 `approval_required`，而 `web/session.js:171` 按 `event.kind` 分发，导致两类事件全部掉入 `applyDelta` 渲染出空白消息块；同时 `web/sse.js:141` 在判断 `heartbeat` 前就把 `lastEventId` 覆盖为 `0:hb`，断线重连后触发全量回放并因无去重把正文拼接两遍。
- **建议修复**：生产直接挂载 `web.Handler()`（或把安全与缓存头迁入 `NewWebHandler`）；`web/sse.js` 忽略心跳事件的 `id`；`web/session.js` 按 `payload.type` 分发并基于单调游标去重。

---

### 生产可观测性致命失真

#### P0-11. OTLP JSON 指标导出器将 `aggregationTemporality` 编反（Cumulative 标成 Delta）
- **位置**：`internal/obs/otlp.go:367-383`
- **现状与风险**：Go OTel SDK 中 `CumulativeTemporality = 1`、`DeltaTemporality = 2`，而 OTLP 协议规范中 `DELTA = 1`、`CUMULATIVE = 2`（**正好相反**）。代码直接强转 `int(data.Temporality)`，导致 Prometheus Exporter 丢弃指标，Mimir/Datadog 等后端按 Delta 对累计值反复累加造成二次方级失真。
- **建议修复**：增加显式映射函数（`Cumulative -> 2`、`Delta -> 1`）并补充单测断言。

#### P0-12. Prometheus 分类成本告警与 Grafana 成本面板偏小 3600 倍
- **位置**：`deploy/observability/prometheus-rules.yaml:36-37, 100-109`、`deploy/observability/grafana-dashboard.json:78-84`
- **现状与风险**：`sum(rate(agent_mesh_classification_cost_usd_total[1h]))` 返回的是**每秒美元**，阈值 `> 5` 实际要达到 **$5/秒（$18,000/小时）** 才会触发「超 $5/小时」告警，仪表盘数值同样缩小 3600 倍。
- **建议修复**：改为 `sum(rate(...[1h])) * 3600` 或 `sum(increase(...[1h]))`。

---

## 三、P1 高优先级打磨项

### 3.1 Hub 控制面、数据库、LLM Gateway 与工作流

| # | 问题 | 关键位置 | 现状与影响 | 建议方案 |
|---|---|---|---|---|
| **P1-1** | `ManageDeviceWorkspace` 跨租户劫持设备 | `internal/hub/auth/service.go:955-992`、`00008`（`devices` 未启 RLS） | 校验了工作空间权限，但未校验 `devices.owner_user_id == caller`（或 `admin`），任意普通用户可将他人设备 UUID 绑定到自己空间并下发执行 | 绑定/解绑设备前强制校验设备归属权或 `system_role == 'admin'` |
| **P1-2** | 通知渠道无防护 SSRF + 响应体回显 + SMTP 无超时 | `internal/hub/approval/notifier.go:330-374`、`service.go:949-1025`、`im_adapters.go:285-287` | `validateHTTPURL` 允许访问 `127.0.0.1`、内网、元数据服务与 `10.66.0.1:7443`，默认跟随重定向；`TestNotificationChannel` 回显 64KiB 上游响应；`smtp.SendMail` 忽略 `ctx` 可永久卡死 | 自定义 `DialContext` 阻断私有/回环/元数据/`10.66.0.0/16` IP、禁重定向、脱敏测试错误、改用带 `ctx` 的 `net.Dialer` + `smtp.NewClient` |
| **P1-3** | 无生产入口创建 `model_providers` 所需的全局 Secret，且 `vault.RotateKEK` 未接线 | `internal/hub/vault/service.go:444-446`、`rotation.go:33`、`catalog/service.go:44`、`cmd/agent-hub/main.go` | 数据库要求模型供应商引用 `workspace_id IS NULL` 的全局 Secret，但 `VaultService.CreateSecret` 拒绝空 `workspace_id`，`EncryptAndStoreSystem` 无供应商调用入口，`RotateKEK` 无 CLI/RPC 入口 | 允许 `system_role == 'admin'` 管理全局 Secret，并补齐 `agent-hub vault rotate-kek` 子命令 |
| **P1-4** | `HubControlService.ListMessages` 在公网平面被拦截 | `internal/hub/gateway/dualplane.go:206-211, 414-416` | 公网白名单仅放行 `SubscribeSessionStream`，导致 Web/Desktop 无法分页拉取历史消息 | 将 `HubControlServiceListMessagesProcedure` 加入公网放行白名单 |
| **P1-5** | `Flusher` 无限内存泄漏 + `PushMessageBlocks` 丢广播/内容翻倍风险 | `internal/hub/gateway/flusher.go:178-194`、`server.go:1247-1365` | `FlushAndEvictMessage` 生产 0 调用，流式块常驻内存至 OOM；DB 事务提交并写完幂等键后才调 `Flusher.Push` 与 `Broker.Publish`，失败重试会命中去重并永久丢失 SSE 广播；final 块同时 DB upsert 与追加拼装 | 在消息/会话完成时驱逐并加闲置 TTL 清理；将 final 块视为权威覆盖，避免提交后失败导致重试跳过广播 |
| **P1-6** | `BoardService.FinishTaskSessionTx` 未接入 `SessionFinish` + Fencing 重放顺序错误 | `internal/hub/orchestrator/board_service.go:1676-1825`、`gateway/server.go:714-719` | `SessionFinish` 未调用 `FinishTaskSessionTx`，看板自动流转（完结入 Review/Done、失败退回与重试冷却）在真实会话中从不触发；且在检查终态幂等前先校验 fencing，破坏终态重放 | 在 `SessionFinish` 与 `Reaper` 同事务内接入 `FinishTaskSessionTx`；先判终态幂等再判 fencing |
| **P1-7** | `StartTaskSessionTx` 丢弃路由出的 worker 设备 ID + `max_concurrent_sessions` 未生效 | `internal/hub/orchestrator/board_service.go:1464-1567`、`builtin/session_handlers.go:328-373` | 非排队路径丢弃 `route.DeviceID` 改用调用者的 `actor.DeviceID`（可能是 Web 只读端），导致 worker 执行报 `session_device_mismatch`；空间并发上限字段从未在任何路径校验 | 始终落库 `route.DeviceID`（无可用执行设备则拒绝/排队）；创建会话事务内锁定空间并校验 `max_concurrent_sessions` |
| **P1-8** | LLM 熔断器半开探测永久死锁 | `internal/hub/llmgw/circuit.go:86-98`、`service.go:384-417, 533-577` | `Allow` 置 `probeInFlight = true` 后，若配置构造失败、ctx 取消或遇到非熔断类 4xx 退出，未重置 `probeInFlight`，该供应商被永久拉黑直至重启 Hub | `Allow` 返回 `defer` 释放守卫（未调用成功/失败即自动释放探测位） |
| **P1-9** | `StreamChat` 断连后继续烧 Token、超预算拒幂等重放、并发重复上游调用 | `internal/hub/llmgw/service.go:330-368, 461-525, 848-1048` | `stream.Send` 失败时不取消 `turnCtx` 仍读完上游流；先查终态/预算再查 `AlreadySettled` 导致幂等重试失败；忽略 `idempotency_key` 且允许同 `message_id` 并发双调上游；未校验 `scope.DeviceID`；未 `clear(dec.Plaintext)` | `stream.Send` 出错立即 cancel；优先判断 `AlreadySettled`；按 `message_id`/`idempotency_key` 加并发锁；校验设备归属并清零明文密钥 |
| **P1-10** | Builtin `require_approval` 校验可跨工具/跨参数重放 | `internal/hub/builtin/executor.go:527-545` | 仅检查 `tool_approvals` 存在该 `session_id` + `message_block_id` 的批准记录，未比对 `tool_name`、`arguments_snapshot`/`modified_arguments`，且未标记已消费 | 严格比对工具名与规范化参数（含修改后参数），并在同事务内做单次消费标记 |
| **P1-11** | `session_create` 子会话永久滞留队列且泄漏父会话预算 | `internal/hub/builtin/session_handlers.go:328-373`、`orchestrator/deps_queue.go:129-131`、`gateway/server.go:631-806` | `session_create` 创建无 `task_id` 的 `queued` 子会话，但 `ClaimQueuedTaskTx` 显式过滤 `task_id IS NULL` 永不派发；子会话正常结束或被 Reap 时从未调用 `session_budget_release` 归还父预算 | 支持无任务子会话派发或直派在线设备；在 `session_execution_finish` 与 `execution_lifecycle_converge` 释放父预算 |
| **P1-12** | A2A Hub 端幂等/锁/结算缺口 | `internal/hub/orchestrator/delegation_service.go:121-392, 524-592, 693-760` | `IssueTicket` 忽略 `IdempotencyKey` 重试会双扣预算；`Heartbeat`/`Cancel` 未校验 `TicketJti` 与设备归属；`Cancel` 未 `FOR UPDATE` 锁行存在并发双退预算竞态；`RegisterReturnArtifact` 未暴露在 proto 且不释放预算 | 接入 `idempotency`、`FOR UPDATE` 锁、JTI/设备校验，并在 proto 暴露 `RegisterReturnArtifact` 补齐预算结算 |
| **P1-13** | 审批生命周期与通知渠道多项断裂 | `internal/hub/approval/service.go:316-507, 724-728, 1552-1674`、`00008:1560-1582`、`cmd/agent-hub/main.go:462-465` | `CreateApprovalBatch` 不推送 `ApprovalRequired`/`WAITING_APPROVAL` SSE；`CreateNotificationChannel` 两事务间写 Vault 失败会导致幂等键卡死 24h 且泄漏孤儿密钥，删除渠道也不删密钥；`ResolveApproval` 提交后唤醒失败重试会被去重跳过；`hub_startup_reconcile` 过期审批但不推进会话状态；`Notifier.OnError` 为空吞掉全部发送失败 | 补齐 SSE 推送；同事务写入 Vault/渠道/幂等；唤醒改为异步可靠投递；对账同步推进过期审批会话；接入 `Notifier.OnError` 日志与指标 |
| **P1-14** | 标签自动分类 Worker & API 多处严重缺陷 | `internal/hub/tagging/api.go:280, 424`、`service.go:224-228`、`worker.go:130`、`policy.go:224-233`、`sql/queries/tagging.sql:215-220` | 采纳/拒绝建议误用 `if idemKey == ""` 导致所有带幂等键的请求都不推 SSE；上游 8s 超时误判为 `OutcomeLeaseLost`（既不触发熔断又不置失败，且 `Reap()` 仅启动跑一次，行永久卡死在 `running`）；自动打标无 SSE 广播；不支持 `anthropic`；Worker 忽略 `00010` 新增的 `proposed_name` 拒绝记录；缺少策略 CRUD 与手动重跑 RPC | 改判 `!replayed`；用父 `ctx.Err()` 区分租约丢失与单次调用超时；周期执行 `Reap()`；补齐 SSE 广播、`proposed_name` 过滤、Anthropic 适配及策略 CRUD RPC |
| **P1-15** | 存储 GC 未接线 + 未确认大文件泄漏 + 事务内阻塞 IO/哈希 | `internal/hub/storage/gc.go:91-142`、`service.go:486-498`、`local.go:221-225`、`cmd/agent-hub/main.go` | `GarbageCollector` 从未在 `agent-hub` 启动（且单次错误即退出循环）；客户端上传 512MiB 后不调 `ConfirmUpload` 永不删物理对象；`ConfirmUpload` 持 Postgres `FOR UPDATE` 行锁做 30s S3 HEAD 或本地 512MiB 同步 SHA-256；S3 未返回校验和头时跳过 SHA-256 校验；缺附件列表/删除/配额 | 在 `agent-hub` 启动容错 GC 循环；清理超期未确认物理对象；将 `HeadObject`/哈希移出 DB 事务；补齐附件管理与空间配额 |
| **P1-16** | 长期记忆提取/检索在生产存在多处硬伤 | `internal/hub/memory/{llm_catalog.go,extractor.go,worker.go,retriever.go,builtin.go}` | 启动时一次性加载并永久缓存解密后的 API Key（首次空库启动失败、轮换不生效）；Prompt 未提供 `message_id` 却要求 LLM 输出 UUID 导致 FK 报错整批失败；`Worker.Run` 仅启动 `Reap()` 一次；`Retriever.Search` 在 SQL `LIMIT` 之后做 Go 侧过滤导致假空结果；无用户侧记忆 CRUD/验证 RPC | 改为按批次懒加载/短缓存解密密钥；Prompt 传入真实 `message_id` 并入库前校验白名单；周期 `Reap()`；过滤条件下推 SQL；补齐 Embedding 管线与记忆 CRUD RPC |
| **P1-17** | OIDC/Passkey 未落地 + `CreateWorkspace` 可盗绑全局 Secret + 最后 Owner 并发归零 | `internal/hub/auth/service.go:206-245, 427-500, 632-660, 824-861`、`oidc.go`、`passkey.go` | `LoginOIDC` 无生产验证器且忽略 `EmailVerified`；`passkey.go` 全量死代码且 Challenge Map 无界增长；`CreateWorkspace` 未校验 `git_secret_id` 权限，普通用户可把全局 LLM Secret 绑进私有空间；`ManageWorkspaceMember` 未锁空间行可并发移除最后两个 Owner；全族 `Logout` 不递增 `token_version` | 严格校验 `git_secret_id` 归属（禁非 admin 引用全局密钥）；移除/降级 Owner 时 `FOR UPDATE` 锁空间行；拒绝未验证邮箱；全族登出递增 `token_version`；补齐用户/空间生命周期管理 RPC |

---

### 3.2 Node 运行时、沙箱、策略、GitOps、租约、A2A 与网络

| # | 问题 | 关键位置 | 现状与影响 | 建议方案 |
|---|---|---|---|---|
| **P1-18** | `--wg-enabled` 接的是测试桩且立刻取消 DNS 刷新 | `cmd/agent-node/adapters.go:59-95`、`internal/node/wgclient/{client.go:566,netstack.go:42-51}` | 写死了 `MemoryTransportApplier` 与回退宿主机 `net.Dialer` 的 `UserspaceNetstack`，实际并未建立 WireGuard 隧道；同时把 30s 启动超时 `ctx` 传给 `resolver.Start`，函数返回即 `defer cancel()` 杀掉后台 DNS 刷新 | 接入真实 `wireguard-go`/gVisor netstack 或 OS TUN + UAPI；传进程级长生命周期 `ctx` 给 `resolver.Start` |
| **P1-19** | 审批暂停后租约心跳永久死亡、提前释放租约及批次状态缺陷 | `internal/node/runtime/tools.go:90-239`、`internal/node/lease/guard.go:319-320`、`cmd/agent-node/main.go:209` | 暂停审批调用 `Release` 停掉心跳，唤醒 `reacquire` 调 `Acquire` 却**从不重启心跳**，后续执行超 60s 静默丢租约；在 `CreateBatch` 前就提前释放租约制造抢占窗口；部分工具缺失 `BlockID` 时漏补其余工具 `tool_result` 破坏配对；未判断 `!res.Approved`；预审批 Checkpoint 挂在过期的 `e.head` 上 | `CreateBatch` 完成后再释放租约；`Acquire`/`reacquire` 自动重启心跳；批次中止时为所有待批工具生成 `errorResult`；强制检查 `res.Approved`；每轮及时推进 `e.head` |
| **P1-20** | 崩溃恢复合成的 `tool_result` 在下一轮被孤立分叉 | `internal/node/runtime/fsm.go:128-136, 305-314`、`context.go:219-259` | `prepare` 推送合成 `tool_result` 后未更新 `e.head`，随后新消息仍以旧 `e.head` 为父节点，将恢复记录永久甩出主分支 | 链式挂载合成消息到当前头并同步推进 `e.head` |
| **P1-21** | 上下文压缩仅存内存、无摘要器、多轮工具循环中不触发 | `internal/node/runtime/fsm.go:366-400`、`compaction.go:61-85`、`cmd/agent-node/main.go:237-256` | 压缩结果不回写 Hub（进程退出即丢）；未接 `Summarizer` 恒替换为占位文本；16 轮工具循环中间不触发压缩；`PlanCompaction` 前向不满足 `MinTurns` 时未向后回退寻找合法切点 | 持久化 `(summary, compacted_up_to_message_id)` 到 Hub；接通 LLM 摘要器；工具循环每轮前评估压缩；修正 `PlanCompaction` 回退查找逻辑 |
| **P1-22** | 交错块合并错位 & `blockSinkAdapter` 幂等键碰撞 | `internal/node/runtime/stream.go:55-118`、`cmd/agent-node/adapters_hub.go:102-109`、`internal/protocol/blocks.go:228-233` | 交错输出 `[thinking, text_1, tool_use, text_2]` 会把 `text_2` 合并进 `text_1`；幂等键哈希不含 `Payload`/`InputJSON`/`ToolCallID`/`Final`/`Status`，导致 `tool_use` 与增量/终态块互相碰撞 | 块类型切换时分配新 `SeqIndex`；将完整负载哈希与 `ToolCallID`/`Final`/`Status` 纳入幂等键 |
| **P1-23** | 多 Worktree 并发运行 `agent-node` 互相覆盖 UDS 与 Token；退出泄漏协程与 HTTP/2 流 | `cmd/agent-node/main.go:96, 108, 227, 354`、`adapters.go:401-408`、`fallback.go:122` | 锁文件按 Worktree 隔离，但默认 `SocketPath`/`TokenPath` 全局唯一，第二个节点直接删掉第一个节点的 socket；心跳/握手协程无 `WaitGroup` 等待；`chatStream.Close()` 漏调 `CloseResponse()` 泄漏 HTTP/2 流 | 默认 socket/token 路径按 `WorktreeID` 隔离（或升级为常驻多会话 daemon）；退出前 join 协程并调用 `CloseResponse()` |
| **P1-24** | Windows 沙箱与本地管道多处严重缺陷 | `internal/node/sandbox/{windows_wintun.go:22,windows_launch.go:236-606,windows_appcontainer.go:32,procgroup_windows.go:171}`、`toolhost/local/{bash.go:47,registry.go:206}`、`cmd/agent-node/{pipe_windows.go,adapters_hub.go:429}` | `IsUserAnAdmin` 从 `kernel32.dll` 加载（应为 `shell32.dll`）；用 `FreeSid` 释放 `ConvertStringSidToSidW` 分配的内存（应为 `LocalFree`，堆破坏）；启动未带 `CREATE_SUSPENDED` 存在 JobObject 逃逸竞态；所有 Worktree 共用同一 AppContainer SID 永久累积 NTFS 写权限；`bash` 硬编码 `sh -c` 且无默认/上限超时；`procgroup_windows` 使用 Unix PATH；`LaunchBlocked` 诱导人工审批后又必拒；Named Pipe 无 DACL/`PIPE_REJECT_REMOTE_CLIENTS`/重叠 IO | 逐项修正 DLL、释放 API、`CREATE_SUSPENDED`、每 Worktree 独立 Profile/清理 ACL、Windows Shell 与环境、前置拒绝 `LaunchBlocked`、为 Named Pipe 加用户 SID DACL 与异步 IO（如 `go-winio`） |
| **P1-25** | 策略规则未加载、MCP 绕过规则、路径未规范化、脱敏器漏多类凭据 | `cmd/agent-node/main.go:161`、`internal/node/policy/engine.go:102-200`、`internal/protocol/redact.go:48-111` | `policy.NewEngine` 传 `nil` 规则无法从 Hub/配置加载；MCP 工具绕过 `PolicyAuto`/`DenyPatterns`；`evaluatePathTool` 对原始路径而非规范 `relPath` 跑 `DenyPatterns`；`Redactor` 漏掉非 JWT Bearer（含 `local-service.token`）、`mesh_enroll_*`、PGP 私钥块、常见密钥赋值 | 从配置/Hub 下发策略规则；对规范路径与 MCP/`fetch_attachment` 统一跑 `DenyPatterns`；补全 `Redactor` 正则集 |
| **P1-26** | A2A 并发竞态、Git 注入、越权取消与破坏性 GC | `internal/node/a2a/server.go:205-273, 444-510`、`worktree.go:60-128` | `SubmitTask` 解锁建仓启动导致重复提交双起进程；`EnsureWorktree` 无 bare 仓锁、允许 `file://` 克隆本地敏感仓库、git 参数未加 `--`；`cancelTargets` 误杀父/兄弟委派；`GarbageCollect` 按 `ModTime` 删除**仍在运行**任务的目录且不跑 `git worktree prune` | 先占位防并发；加 bare 仓互斥锁、限制 `https`/`ssh` 并加 `--`；仅向下取消同空间子孙；GC 跳过活跃任务并执行 `worktree prune` |
| **P1-27** | `gitops` 打包失败/丢文件/毁二进制补丁，`RestoreSnapshot` 误删用户密钥与大文件 | `internal/node/gitops/{sync_bundle.go:78-133,restore.go:123-145,snapshot.go:144-151,sync_patch.go:151-199}`、`cmd/agent-node/adapters_hub.go:393` | `PackOutbound` 在 `base==""` 时生成非法 `..HEAD`；有未 push commit 时静默丢未提交/未跟踪改动；对 `--binary` diff 做 LF 规范化破坏补丁；`RestoreSnapshot` 删除除 `.env*` 外全部未跟踪文件，误删快照主动排除的 `*.pem`/`id_rsa`/`>10MB` 文件；`CurrentTree` 每次校验都泄漏永久 `refs/agent-checkpoints/<uuid>` | 解析 `@{upstream}` 基准；打包纳入未跟踪改动并跳过二进制补丁 LF 转换；`RestoreSnapshot` 保留全部排除路径与大文件；`CurrentTree` 改用无 ref 的 `write-tree` 或清理临时 ref |
| **P1-28** | 租约丢失不终止执行、`RenewInterval` 大于短租期、Windows 崩溃锁死 24h | `internal/node/lease/{guard.go:170-302,flock_windows.go:14-40}` | 续期返回 `Renewed=false`/过期 Fencing 时不取消执行且保持 `held=true`；默认续期间隔 20s 可能大于配置的 `LeaseSeconds`；`Acquire` 未传 `IdempotencyKey`；Windows 用 24h TTL PID 文件而非 `LockFileEx`，崩溃后锁死一天 | 终态续期失败置 `held=false` 并回调取消 turn ctx；默认续期间隔取 `min(20s, LeaseSeconds/3)`；Windows 改用 `LockFileEx` |
| **P1-29** | WSS 客户端断连扩散、分片控制帧损坏、无 Outbox 接线 | `internal/node/wgclient/{fallback_wss.go:194-223,fallback_ws_frame.go:216-259,fallback_outbox.go}` | 单次调用 `ctx` 超时会 `drop(conn)` 拖死共享 WS 上所有并发 RPC；分片消息中途收到 Ping 会丢弃已读分片（违反 RFC 6455）；`RoundTrip` 未关闭 `req.Body`；Header 未防 CRLF；`MemoryOutbox` 未接入 | 仅协议/底层连接错误触发重连；在分片循环内原地处理控制帧；`defer req.Body.Close()`；接入 `FallbackController.Send/Flush` |
| **P1-30** | `wgrelay` 事务内执行内核副作用 + IPAM 永不回收已吊销 IP + `conntrack` 静默吞错 | `internal/hub/wgrelay/{controller.go:451,565-705,835-839,1225-1238,conntrack.go:51}` | 在 Postgres 事务内执行 `wg`/`nft`/`conntrack`，回滚导致 DB 与内核状态撕裂；`RevokeDevice`/`RefreshACL` 无串行锁可乱序覆盖防火墙；吊销设备不清 `wg_ip` 致 IPAM 泄漏；`conntrack` 忽略 `"No such file or directory"` 掩盖内核缺失导致被吊销节点长连接不断；`SyncPeers` 吞掉 `ListHandshakes` 错误不删陈旧 Peer | DB 先提交再通过串行化的幂等调和器同步内核；吊销清流后回收 `wg_ip`；仅忽略 `"0 flow entries"`；`SyncPeers` 向上返回错误 |

---

### 3.3 桌面端（MyGo）、Web PWA 与 CLI

| # | 问题 | 关键位置 | 现状与影响 | 建议方案 |
|---|---|---|---|---|
| **P1-31** | Web Push 端到端完全不可用 | `web/config.json`、`web/pwa.js:27-116`、`internal/hub/approval/webpush.go:83, 287` | `config.json` 硬编码空 `vapidPublicKey` 无动态接口；注册渠道未传 `secretId`（VAPID 私钥），Hub 发送必然失败；“全部空间”传空 `workspaceId`；按钮无已订阅状态与取消/测试能力 | Hub 增加全局 VAPID 密钥对配置、动态 `/config.json` 与内置 VAPID 私钥签名发送，完善 PWA 订阅开关与测试 |
| **P1-32** | Desktop `ResolveApproval` 静默丢弃用户填写的拒绝原因 | `cmd/agent-desktop/internal/desktop/app/approval_actions.go:110-159`、`hubclient/session.go:317-331` | UI 强制要求填拒绝理由并算进幂等键，但 `hubclient.Client.ResolveApproval` 未接收也未发送 `DecisionNote` | 给接口补齐 `decisionNote` 参数并写入 `ResolveApprovalRequest.DecisionNote` |
| **P1-33** | Desktop 看板 WIP 上限被稀疏 SSE 快照抹零；已结束会话徽章永不消失 | `internal/hub/gateway/sse.go:310-322`、`cmd/agent-desktop/internal/desktop/{app/sync.go:69-84,kanban/state.go:87-128,321-355}` | `FetchBoard` 加载完富数据后，Board SSE 首包下发不含 `wip_limit`/标签/描述的稀疏快照并直接覆盖状态与 SQLite 缓存，废掉客户端 WIP 硬拦；`mergeCard` 在新值为空时回填旧值，使已清空的 `ActiveSessionID`/`ReviewNote` 永久残留 | 统一 Board SSE 快照结构（补全 `wip_limit` 等字段，或在快照/缺口时触发 `FetchBoard`）；`mergeCard` 对权威快照中的空 `ActiveSessionID` 不再回填旧值 |
| **P1-34** | Desktop `ArchiveTag` 列表过滤逻辑取反 & `DialogStartOverride` 弹窗空白 | `cmd/agent-desktop/internal/desktop/app/tag_actions.go:255-260`、`views/board.go:214-243` | 归档标签时判断 `!tag.Archived && !IncludeArchived` 取反（归档反而不隐藏、恢复反而移除）；`boardConfirm` 漏写 `case DialogStartOverride`，点击“忽略依赖并启动”弹出无标题无正文的空白确认框 | 改为 `tag.Archived && !IncludeArchived`；补全 `DialogStartOverride` 弹窗文案 |
| **P1-35** | Desktop 切换空间/登出生命周期泄漏（旧 SSE 滞留、`graphSync` 永停、SQLite 缓存不清理） | `cmd/agent-desktop/internal/desktop/app/{actions.go:23-32,91-117,graph_sync.go:72-84}` | `SelectWorkspace` 漏调 `cancelSessionStream()` 残留旧流协程；`Logout` 停掉 `graphSyncDebouncer` 置 `stopped=true` 且无复位，同进程重登录后图同步永久失效；`Logout` 不清空 `desktop-cache.db` 留存前用户敏感数据 | 切空间取消旧会话流；给 `graphSyncDebouncer` 加 `Reset()`；登出清空 SQLite 缓存 |
| **P1-36** | Desktop 启动缺 `--hub-url` 直接退出、退出路径绕过清理、跨线程调 UI | `cmd/agent-desktop/main.go:57-97,207-217,382-385`、`platform/tray.go:33-38`、`app/{app.go:287-303,node_process.go:89-130}` | 未配 `--hub-url` 直接 `os.Exit(2)` 无法双击启动；托盘“退出”跳过 `desktop.Stop()` 不停托管 Node；关闭窗口未关 SQLite/托盘；`Stop()` 不等待子进程退出、不升级 `SIGKILL` 且吞掉子进程 `stderr`；DeepLink/托盘在后台 goroutine 直接调 `win.Show()/Focus()` | 持久化 Hub URL 并在登录页可填；统一关闭流程（停 app + 等子进程 + 关 DB + 毁托盘）；捕获子进程尾日志展示在 `LastError`；UI 调用经 `win.Update` 投递主线程 |
| **P1-37** | `agent-cli node join` 消耗一次性入网令牌后丢弃 `session_token` 与 `hub_public_key` | `cmd/agent-cli/node.go:159-179` | 非 `--json` 模式不输出 `session_token` 和 `hub_public_key`（一次性令牌已作废无法重领），且未把 `DeviceID` 写入 `cli.json` | 默认输出关键凭据或支持 `--token-out` 安全写入 `0600` 文件并更新本地配置 |

---

### 3.4 部署、自托管、备份恢复、可观测性与 CI/发布

| # | 问题 | 关键位置 | 现状与影响 | 建议方案 |
|---|---|---|---|---|
| **P1-38** | `install-windows.ps1` 注册无 SCM 支持的 Windows 服务（Error 1053）+ `LocalSystem` + 非英文 `icacls` 失效 | `deploy/node-install/install-windows.ps1:131-135, 259-267`、`cmd/agent-node/main.go` | `agent-node.exe` 未实现 `windows/svc`，启动 30s 必报 1053 被杀；以最高权限 `LocalSystem` 跑 AI 工具；`icacls` 硬编码英文组名在中文系统失败，且不检查 `$LASTEXITCODE` 致 Token 裸露 | 为 Windows 接入 `windows/svc`（或改计划任务）；降权运行；`icacls` 改用通用 SID（`*S-1-5-...`）并严格检查 `$LASTEXITCODE` |
| **P1-39** | `agent-node.service` 安全加固与 `bwrap`/JIT 冲突，`install-linux.sh` 装完即崩溃循环 | `deploy/node-install/agent-node.service:28-41`、`install-linux.sh:72-78`、`cmd/agent-node/config.go:186` | `MemoryDenyWriteExecute=true` 破坏 Node.js/V8/JVM/Python ctypes；`NoNewPrivileges`+空能力集在限制非特权 userns 的发行版阻断 setuid `bwrap`；安装脚本写入空配置后立即 `enable --now` 触发 5s 崩溃循环；Node 读 `TokenFile` 未校验 `0600` 权限 | 移除 `MemoryDenyWriteExecute=true`、检测 `bwrap`；安装脚本仅 `enable` 提示填好配置再启动；对 `TokenFile` 强校验 `0600` |
| **P1-40** | `otel-collector.yaml` 默认自环导出 + 告警指标空序列/永久误报 + 缺 `/readyz` | `deploy/observability/{otel-collector.yaml:18,63,prometheus-rules.yaml:33-34,75-93,152-153}`、`internal/obs/instruments.go:25,143-146`、`gateway/dualplane.go:156-162` | Collector 收发默认都是 `127.0.0.1:4317` 形成无限环路；健康 Hub 从不产生 `lease_expirations > 0` 导致 `AgentMeshTelemetryAbsent` 永久误报；`dead_letter`/`memory_extraction`/排队深度指标从未上报；`cost_usd` 单位 `"USD"` 可能被转成双后缀；`/healthz` 写死 200 不查库且无 `/readyz` | 去掉后端默认回环地址；启动初始化 0 值或改用心跳 gauge；加周期性 DB 队列深度采集器；统一 Prometheus 指标名并增设带 DB `Ping` 的 `/readyz` |
| **P1-41** | 备份与容灾脚本多处不可用缺陷 | `deploy/backup/{wal-g.env.example:40,restore-drill.sh:57,82,207-219}`、`docs/ops/dr-runbook.md:148,175-178` | `WALG_DELTA_ORIGIN=WALG_S3_PREFIX` 为非法值（应为 `LATEST`）；`restore-drill.sh` 的 `goose status` 匹配逻辑与 goose v3 输出不符且降级阈值停在 `>= 9`（当前已到 `10`）；手册 systemd 模板漏配 `WorkingDirectory`/`--goose-dir` 直接退出 | 修正 `WALG_DELTA_ORIGIN=LATEST`；改用 `goose version` + 检查无 `Pending` 并升基线至 `10`；补齐手册路径参数 |
| **P1-42** | Release 工作流 `workflow_dispatch` 标错 `--target` 提交；E2E 在共享 CI 库触发全局对账 | `.github/workflows/release.yml:69-71, 135-140`、`tests/e2e/control_plane_test.go:32` | 手动触发发布时检出了 tag 却传分支 HEAD 的 `GITHUB_SHA`；`TestControlPlaneLoop` 开启 `RunStartupReconcile: true` 与其他包并发共用同一 CI 数据库，易误杀他人夹具造成随机 flake | 从检出的 `HEAD` 取 commit（或已有 tag 时省去 `--target`）；E2E 关闭全局对账或使用隔离库 |

---

## 四、P2 中优先级细节打磨

### 4.1 Hub 与 LLM 适配层
- **LLM 流式适配器缺陷**（`internal/llm/chat/{gemini.go:212-224,378-449,openai.go:462-466,provider.go:48-60}`）：
  1. Gemini `functionCall` 携带 `thoughtSignature` 时被拆到独立 `EventThinkingDelta`，下一轮回放丢签名导致 Gemini 3 报 400。
  2. OpenAI 与 Gemini 在流异常断开 EOF（无 `[DONE]`/`finishReason`）时静默伪造正常结束 `EventCompleted`，可能静默截断代码生成。
  3. Catalog 接受 `bedrock` 供应商但 `chat.NewProvider` 未实现（运行期报不支持）。
  4. 四个适配器均把 `BlockTypeAttachment` 降级为纯文本占位符，不支持图片/PDF 多模态输入。
- **公网限流 XFF 伪造绕过**（`internal/hub/gateway/dualplane.go:485-498`）：开启 `TrustedProxyHeaders` 时取 `X-Forwarded-For` 最左 IP（客户端可控），应从右向左跳过可信代理跳数。
- **Gateway Fencing / SSE / 幂等细节**（`gateway/{server.go:1466,1599,lease_release.go,sse.go:56-64,310-386,693-704}`、`cmd/agent-hub/main.go:775-847`）：
  - `CreateCheckpoint`/`RestoreCheckpoint` 在 `fencing_token == 0` 时跳过 Fencing 校验，且允许对终态会话回滚 Checkpoint。
  - SSE 路由在鉴权前就调用 `broker.Subscribe`，可被已登录用户刷随机 UUID 驱逐正常回放缓存。
  - `loadActiveBranchMessagesTx` 漏填 `IsFinal`/`Status`；`ReleaseWorktreeLease`/`ReportDeviceEndpoints` 忽略 `idempotency_key`；HTTP SSE 仅认 User JWT 不认 Device JWT。
- **Catalog / Orchestrator / Tagging 一致性**：
  - `UpsertModelProvider`/`UpsertModel` 忽略 `idempotency_key`；`DeleteProvider`/`DeleteModel` 已实现未暴露到 proto；列表接口无分页（`internal/hub/catalog/service.go:318-477`）。
  - `task_create`/`task_update` 内置工具未触发自动分类钩子（`internal/hub/builtin/task_handlers.go:149, 214`）。
  - `RejectReviewTx` 在内存中清 `ActiveSessionID` 广播但未清 DB，造成前后端状态漂移（`internal/hub/orchestrator/deps_service.go:446`）。
  - `UpsertTag` 只拦直接自引用，不防 `A -> B -> A` 环（`internal/hub/tagging/api_vocab.go:86`）。

### 4.2 Node、沙箱、工具与网络
- **本地工具接线与 DoS 防护**（`cmd/agent-node/main.go:162-170,309-341`、`tools_adapter.go:20-35`、`toolhost/local/{grep.go:87,read_file.go:37,glob.go:52-118}`）：
  - `fetch_attachment` 未接 `AttachmentFetcher` 却向 LLM 暴露，调用必败。
  - MCP 返回文本未过 `local.FinalizeOutput`（绕过 `Redactor` 脱敏与 32KiB 截断），且静默丢弃非文本块；`sanitizeToolSegment` 截断至 40 字符未做重名消歧。
  - `grep`/`read_file` 一次性整文件读入内存（大二进制/日志可 OOM）；`glob.matchSegments` 存在连续 `**` 指数回溯且不检查 `ctx.Err()`。
  - `listenLocal`（Linux/macOS）在 `net.Listen` 与 `os.Chmod(0600)` 间存在短暂 TOCTOU 窗口（应建在 `0700` 私有目录）。
- **`AllowlistProxy` 与 macOS Seatbelt 细节**（`internal/node/sandbox/{proxy.go:26-43,227-322,seatbelt_darwin.go:44-121}`）：
  - `AllowlistProxy` 从未接入 `agent-node`（且 `--unshare-net` 下需 UDS 桥接）；缺少 NAT64 (`64:ff9b::/96`) 与 RFC2544 阻断、未限制目标端口（80/443）、`Hijack()` 丢弃缓冲读器、未剥离 hop-by-hop 头、无空闲/响应头超时。
  - macOS Seatbelt 开放了共享 `/tmp` 全读写、未校验 `spec.Dir` 在 `WorktreeDir` 内、`sandbox-exec` 缺 `--` 终止符。
- **运行时混合工具轮次状态**（`internal/node/runtime/{fsm.go:223-249,tools.go:38-66,stream.go:27-34}`）：
  - 同轮混合自动放行工具与待批工具时，放行工具先改写工作区但结果推迟到人工审批后才落盘，若审批等待期间崩溃会被记成 `"interrupted"`；中间轮 `AsHistoryMessage()` 漏设 `ParentID`。
- **`wgrelay` 防火墙扩展性与健壮性**（`internal/hub/wgrelay/{nftables.go:184-239,controller.go:804-855}`）：
  - `nftables` 按 `(src, dst, port)` 线性生成 $O(N^2 \times E)$ 规则（应改用 verdict map/set）；规则注释未转义双引号/换行；`input` 链丢弃 ICMP/ICMPv6 破坏 MTU=1280 下的 PMTUD；`RefreshHandshakes` 静默忽略错误且不将超期失联节点标回 `offline`。

### 4.3 Desktop、Web PWA 与 CLI
- **Desktop SSE 游标与重连健壮性**（`cmd/agent-desktop/internal/desktop/{hubclient/sse.go:63-74,205-273,app/sync.go:252-263,app/session_actions.go:354-377}`）：
  - `StreamBoard` 未回填 `EventID`，使看板去重与依赖事件防旧机制形同虚设；离线启动时 `ensureFresh` 失败直接退出不再重试；重连成功后未重置 `backoff`/`failures`；对 `403`/`404` 永久死循环重试；在线态断连不展示“重连中/离线”提示；Checkpoint 回滚后未清理 SQLite `session_cursors`。
- **Desktop UI / 状态 Bug 与泄漏**：
  - 任务深链 `agentmesh://workspace/<ws>/task/<id>` 切到看板但未选中任务（`app/actions.go:198-200`）；审批收件箱点击跳任务未切回看板 Tab（`views/approval_view.go:147-151`）。
  - 未选中标签筛选芯片在浅底上用标签反色字导致白底白字（`views/board.go:88-95`）；审批/标签/依赖图视图将错误提示渲染成绿色 `t.Success`；`truncate()` 按字节切片截断中文 UTF-8 乱码（`views/session_view.go:576-581`）。
  - `Shell.diffs`/`thinkingOpen`/`boardLists` 永不清理导致内存泄漏；`Shell.loginPassword` 登录后不清空；`SessionState` 丢弃了已解析的预算/开销字段；`toolUseBlock` 不展示工具名与入参；快速切换空间存在异步响应写回旧空间竞态；`platform/secrets.go` 写入系统钥匙串成功后未清理残留明文 `secrets.json`。
- **Web PWA 细节**（`web/{sw.js:63-95,157-158,sse.js:73-97,api.js:5-9,board.js}`）：
  - Service Worker 通知点击解析 `agentmesh://workspace/...` 时丢了 `/workspace` 前缀导致深链路由失败；静态缓存无上限缓存全部 SPA 路径且不随版本失效；`isApiRequest` 漏列 `/tagging.v1.`、`/a2a.v1.`、`/healthz`；SSE 对 `403`/`404` 无限重试；缺少跨标签页 `storage` 登出同步；看板未订阅 SSE 需手工刷新。
- **CLI 细节**（`cmd/agent-cli/{main.go:178-229,bootstrap.go:42,137,150,255-279}`）：
  - 无法用 `--hub http://127.0.0.1:8443` 覆盖已保存的远程 `cfg.HubURL`；密码仅支持 `--password` 暴露在进程列表与历史记录（缺 TTY 隐式输入/`--password-stdin`）；`cli.json` 明文非原子写且未对已有文件强制 `0600`；拦截器不支持自动刷新过期 Access Token；`logout` 在 Hub 不可达时拒绝清理本地凭据；`bootstrap --login --json` 忽略 `--json`。

### 4.4 运维、数据库维护、可观测性与 CI
- **Hub 部署与 TLS 运维**（`deploy/hub-systemd/{agent-hub.service:29-31,99-agent-mesh.conf:18-19}`、`internal/hub/gateway/dualplane.go:292,373-406`）：
  - `agent-hub.service` 启动命令硬编码 `--public-addr`/`--internal-addr`，静默覆盖 `hub.env` 修改；静态证书仅启动读一次无法热加载（续期必须重启 Hub 断开所有 SSE/WSS）；ACME 仅实现 TLS-ALPN-01 无 HTTP-01；`99-agent-mesh.conf` 在 `wg0` 创建前设 `wg0` sysctl 启动报错。
- **数据库维护与迁移安全**（`sql/maintenance/archive_high_freq.sql:132-172`、`sql/migrations/00009_fix_rls_helper_recursion.sql:37-49`）：
  - `archive_high_freq.sql` 的 `dry_run` 被静默截断在 5000 行；清理旧消息未保护 `checkpoints.compacted_up_to_message_id_snapshot`；未清理过期 `auth_refresh_tokens`/`enrollment_tokens`；缺定时任务模板；`00009` 改 `SECURITY DEFINER` 未断言函数属主具备 `BYPASSRLS`。
- **Tracing 覆盖与采样配置 Bug**（`cmd/agent-hub/main.go:537`、`internal/hub/gateway/tracing.go:44,98-131`、`internal/obs/obs.go:174-177`）：
  - `authInterceptor` 排在 `TracingInterceptor` 之前导致鉴权与拒绝请求无 Span；`OTEL_TRACES_SAMPLER_ARG=0` 被 `ratio <= 0` 逻辑静默升格为 **100% 采样**；无出站 `traceparent` 传播与 HTTP/SSE/WSS Span；W3C `traceparent` 解析未拒绝版本 `ff`。
- **CI / 发布 / 测试覆盖盲区**（`.github/workflows/ci.yml`、`scripts/release-build.sh:72-74`、`tests/db/migrations/run.sh`）：
  - `agent-cli` 发布包缺少 `linux/arm64` 与 `darwin/amd64`；CI 下载 `gitleaks` 未做 SHA256 校验；Desktop 模块 CI 跳过 `go vet`、`go mod tidy` 与 `-race`；CI 未校验 `sql/maintenance/*.sql` 与 `promtool check rules`；迁移升降级测试未覆盖 `00008`~`00010`；E2E 未覆盖真实 `agent-node`、跨空间 RLS、WSS 隧道、Tagging/Memory Worker、A2A、对象存储直传与 LLM 代理；仓库根目录缺失 `LICENSE` 文件（VitePress 页脚声明为 MIT）。

---

## 五、P3 低优先级体验与工程卫生打磨

- **协议小瑕疵**：
  - `StreamChatRequest.temperature` 为非 optional `double`，无法显式请求 `0.0`（`internal/hub/llmgw/service.go:1143-1147`）。
  - `OpenAIProvider` 无条件发送 `stream_options` 与 `max_tokens`，不兼容部分代理及要求 `max_completion_tokens` 的推理模型（`internal/llm/chat/openai.go:266-268`）。
  - `AnthropicProvider` 盲目给最后一块挂 `cache_control: ephemeral`，最后一块为 `thinking` 时会被拒（`internal/llm/chat/anthropic.go:294-299`）。
  - `ListMessagesRequest` 缺少 `workspace_id` 字段，与其余空间级 RPC 不一致（`internal/hub/gateway/messages.go:37`）。
- **Desktop 细节**：
  - 侧边栏硬编码 `"agent-desktop · phase 2"` 与开发文案 `"本阶段不提供任何写操作"`（`views/sidebar.go:31,114`）；托盘菜单中文但悬浮提示英文（`platform/tray.go:72`）。
  - `ListWorkspaces` 只拉首页 100 条不翻页（`hubclient/auth.go:76-96`）。
  - `supervisor` 进入 `gave-up`/`exited` 后 UI 无手动重启按钮。
  - `platform/{clipboard.go,shell.go}` 多项已封装的平台能力（截图、文件选择、主题监听、打开浏览器）目前均为未调用死代码。
- **macOS plist 易用性**：`deploy/node-install/com.agentmesh.node.plist` 路径指向 `/usr/local/...`（LaunchAgent 非 root 不可写且不适配 Apple Silicon `/opt/homebrew`），且缺少“单会话模板”警示头。

---

## 六、文档与代码实现漂移清单（Doc Drift）

| 文档与位置 | 文档当前表述 | 代码实际情况 | 建议修正 |
|---|---|---|---|
| `docs/guide/first-run.md:87-94` | 路线 B4 仅 export `AGENT_MESH_JWT_SIGNING_KEY` 即可启动 Hub | `agent-hub serve` 强制调用 `vault.LoadKeyringFromEnv()`，缺 `AGENT_MESH_VAULT_KEK` 启动即崩 | 补充 `export AGENT_MESH_VAULT_KEK="$(openssl rand -base64 32)"` |
| `docs/ops/a2a-delegation.md:28` | 示例命令写 `--hub-url https://10.66.0.1:7443` | 内网控制面为明文 h2c（`http://10.66.0.1:7443`），用 `https://` 必报 TLS 握手失败 | 改为 `http://10.66.0.1:7443` |
| `docs/ops/self-hosting.md:431` | 排查 RLS `54001` 建议执行 `ALTER FUNCTION ... SECURITY DEFINER` | Postgres 中该命令不改变函数属主，无法赋予 `BYPASSRLS` | 改为 `ALTER FUNCTION ... OWNER TO agent_mesh` |
| `docs/ops/self-hosting.md:197` | 暗示内置 ACME 支持 HTTP-01 与 TLS-ALPN-01 | `dualplane.go:389-406` 仅实现 TLS-ALPN-01，无 80 端口 HTTP-01 监听 | 明确仅支持 TLS-ALPN-01 或补齐 HTTP-01 |
| `docs/ops/observability.md:14,19,124,181` | 称 `internal/obs` 未接线、进程无信号输出、未解析 `traceparent` | `agent-hub`/`agent-node` 已接 OTel SDK、指标与入站 ConnectRPC `traceparent`（与 `roadmap.md:33` 及本文 §1-§2 自相矛盾） | 更新为“SDK/指标/入站 Trace 已接线，出站跨进程全链路待 #48” |
| `docs/architecture/hub.md:36,44` | 称公网仅 2 个受限入口；将 OIDC/Passkey 与本地账号并列 | 公网通过 `mountBoth` 暴露 11 个 ConnectRPC 服务 + `/objects`；OIDC 无生产验证器，Passkey 全未接线 | 如实列出公网/内网服务矩阵并标注 OIDC/Passkey 状态 |
| `docs/architecture/overview.md:97,105` vs `desktop.md:70-77` & `roadmap.md:31` | `overview` 称无桌面端自动拉起 Node；`desktop.md` 称 UDS 支持目录选择与 Diff 预览 | 自动拉起已通过 `AGENT_MESH_NODE_AUTOSTART=1` 实现；UDS 实际仅有 `/healthz` 与 `/v1/status` | 三篇文档统一口径 |
| `docs/architecture/roadmap.md:44` & `desktop.md:84-85` | 称 `go.work` 包含 `cmd/agent-desktop`、桌面代码在根目录 `internal/desktop/` | `go.work` 刻意排除桌面端，代码实际在 `cmd/agent-desktop/internal/desktop/` | 与 `README.md:45,54` 及实际路径对齐 |
| `docs/architecture/tech-stack.md:24-31` & `README.md:45` & `hub.md:50` & `node.md:48-49` | 列出 `wgctrl-go`、`google/nftables`、`aws-sdk-go-v2`、`wireguard-go`、`gvisor/tcpip`、`errgroup` | `go.mod` 中均未引入；实际采用 `wg`/`nft` CLI、纯 stdlib S3 SigV4、占位 `UserspaceNetstack` | 按真实实现更新并区分“已用”与“规划” |
| `docs/ops/backup-secrets.md:31` | 称 `wgrelay` 读取 Hub WG 私钥并存公钥到 `devices.wg_public_key` | Hub 进程从不读 `wg0.key`，`devices.wg_public_key` 存的是节点公钥 | 与 `self-hosting.md:156` 对齐 |
| `docs/ops/dr-runbook.md:148` | 称降级校验 `goose_db_version >= 8` | 脚本检查 `>= 9`，当前最新迁移为 `10` | 统一更新为 `10` |

---

## 七、建议修复批次（Actionable Polish Roadmap）

### Wave 1｜安全止血 & 开箱主链路打通（建议最优先，1~2 周）
1. **沙箱与鉴权堵漏**：Linux `bwrap` 补 `--unshare-pid/--unshare-ipc/--unshare-uts`（P0-1）；修补 Shell AST 逃逸与路径绕过（P0-2）；封堵 MCP `DisableSandbox` 注入与 HTTP SSRF（P0-3）；拆分 A2A 签名密钥、修补空 HMAC 密钥、强制沙箱执行与目标校验（P0-4）；接通 `builtin.SyncGlobalCatalog` 并改 Fail-Closed（P0-5）；修补 `ManageDeviceWorkspace` 归属权（P1-1）、`CreateWorkspace` 全局 Secret 越权（P1-17）、通知渠道 SSRF（P1-2）与 Builtin 审批防重放（P1-10）。
2. **主链路立即可用**：修 Desktop 非 UUID `DeviceId` 登录（P0-6）；去除 Desktop/Node 流式 `http.Client.Timeout`（P0-7）；接通 Node `DrainDirty()` 增量推流与 `ReplayUnacked`（P0-8）；修 Web 安全头与 SSE 路由/心跳去重（P0-10）；公网放行 `ListMessages`（P1-4）；修 OTLP Temporality 反转与 3600× 成本告警（P0-11, P0-12）。

### Wave 2｜运行时自愈、状态一致性与核心接线补齐（2~3 周）
1. **打通断层接线**：接入 `storage.GarbageCollector`（P1-15）、`BoardService.FinishTaskSessionTx`（P1-6）、`Flusher` 驱逐（P1-5）、`BuiltinToolService` 到 `agent-node`、以及 `tagging`/`memory` 周期 `Reap()`（P1-14, P1-16）。
2. **修稳状态机与长会话**：修审批唤醒重启租约心跳（P1-19）、崩溃恢复 `e.head` 断链（P1-20）、压缩持久化与摘要器（P1-21）、LLM 熔断器半开死锁与断连止损（P1-8, P1-9）、子会话队列与预算释放（P1-11）、`StartTaskSessionTx` 设备路由与并发上限（P1-7）、以及 WSS 隧道认证+流式多路复用（P0-9）。
3. **补齐 GitOps & WG 可靠性**：修 `RestoreSnapshot` 误删用户文件与 `PackOutbound` 边界（P1-27）；修正 `wgrelay` 事务外调和与 IPAM 回收（P1-30）；修 `--wg-enabled` 真实传输接线（P1-18）。

### Wave 3｜端到端产品体验与跨平台补齐（2~4 周）
1. **常驻 Node Daemon & 多轮交互**：将 `agent-node` 从“单轮单进程”演进为支持多会话编排与多轮追问的常驻节点（同步解决多 Worktree UDS 冲突 P1-23）。
2. **补齐客户端管理闭环**：为 Desktop/CLI/Web 补齐全局 Secret & 模型供应商/模型配置（先解 P1-3）、通知渠道配置与 Web Push（P1-31）、任务编辑与标签操作、多轮会话追问/中止、附件直传与多模态转发；修复 Desktop WIP 覆盖、拒绝理由丢失、标签筛选取反、空白弹窗与生命周期泄漏（P1-32 ~ P1-37）。
3. **Windows / macOS 达标**：一次性修完 Windows SCM 服务、AppContainer Win32 API、Named Pipe DACL、`LockFileEx` 与平台 Shell（P1-24, P1-28, P1-38），并完成 #4 macOS/Windows Spike 实机验收。

### Wave 4｜运维自动化、深度可观测与文档统一（1~2 周）
1. 补齐 `/readyz`、队列深度/死信指标、全链路 `traceparent` 传播与 `SampleRatio=0` 修复（P1-40, P2）。
2. 修复 `agent-hub.service`/`agent-node.service`/`wal-g`/`restore-drill.sh` 与数据库维护脚本（P1-39, P1-41），补全 CI 检查（`promtool`、维护 SQL、迁移 `00008`~`0010`、根目录 `LICENSE`、CLI 全架构产物、隔离 E2E 库）。
3. 一次性清理第六节全部 Doc Drift，确保新手按 `first-run.md` 与 `self-hosting.md` 复制粘贴零报错跑通。
