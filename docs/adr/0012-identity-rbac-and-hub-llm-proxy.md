# ADR-0012: 个人/小团队统一身份 RBAC、Hub LLM 代理与零信任执行边界

- 状态：已采纳
- 日期：2026-12-08
- 关联：[ADR-0005](0005-sandboxed-tool-execution.md)、[ADR-0011](0011-builtin-control-plane-tools.md)、[ADR-0014](0014-composite-fk-and-rls-isolation.md)、[Hub 设计](../architecture/hub.md)、[Node 设计](../architecture/node.md)
- 迁移：`sql/migrations/00008_auth_rls_delegation_hardening.sql`

## 背景

初版设计同时面向个人与小团队，但数据库仅存在全局扁平的 `devices.acl_role`，缺少用户、工作空间成员、设备-空间授权与 JWT 生命周期定义；同时架构审阅暴露了五处安全边界缺口：

1. 沙箱网络白名单误放行了内网 Hub 与云端模型 API，在默认系统 TUN 模式下，Prompt Injection 可从沙箱直连 `10.66.0.1:7443` 绕过本地审批或通过模型端点外泄源码；
2. 云端 LLM 调用路径在 `hub.md`（Hub 代理）与 `node.md`（Node 直连）间矛盾，下发长期 API Key 给 Node 会导致单节点失陷即泄露全局密钥且预算可绕过；
3. 同机桌面端与 `agent-node` 的 loopback RPC 若无强鉴权，易受同机进程或浏览器 DNS Rebinding/CSRF 攻击；
4. 跨机 A2A 直连（经 Hub L3 转发）缺少 Hub 校验凭证，共享静态 `endpoint_token` 导致吊销难轮换；
5. `secrets` 的 AES-256-GCM 缺少 AAD，`policy_rules` 纯前缀/正则易被 Shell 链式语法与 symlink 绕过。

## 决策

1. **个人与小团队统一模型（零配置个人模式）**
   - 新增 `users`、`workspace_members`（`owner` / `admin` / `member` / `viewer`）、`device_workspaces`（`execute` / `read_only`）、`auth_refresh_tokens`；
   - **个人部署**：`agent-hub bootstrap` 自动创建 1 个 `owner` 用户、默认 `personal` 工作空间并签发初始入网令牌；
   - **小团队部署**：支持 OIDC / Passkey / 本地账号多成员，按 `workspace_members` 与 `device_workspaces` 隔离审批、任务、凭证与 GPU 算力节点；审计同时记录 `user_id` 与 `device_id`。
2. **JWT 认证与即时吊销**
   - 公网接入网关签发短效 Access JWT（15min，含 `sub`/`did`/`u_ver`/`d_ver`）+ `auth_refresh_tokens` 轮换令牌（SHA-256 + `family_id` 重放检测，重放即整族吊销）；
   - 改密/禁用递增 `users.token_version`，吊销设备递增 `devices.auth_token_version` 并即时失效。
3. **云端 LLM 统一走 Hub LLM Gateway 代理**
   - 云端模型 API Key 永不离开 `agent-hub`；`agent-node` 经内网 ConnectRPC 流式调用 Hub 代理；
   - Hub 侧统一完成凭证解密、真实 token 计费（`message_cost_settle` + `NUMERIC(18,6)`）、预算熔断、429/5xx 重试与 fallback；仅内网本地 Ollama/vLLM 允许按授权内网访问。
4. **沙箱默认完全断网（Zero Egress）**
   - 修正 ADR-0005：被沙箱隔离的 `bash`/MCP 子进程**禁止直连内网 Hub 与云端模型 API**；
   - Linux `bubblewrap` 默认 `--unshare-net`，macOS Seatbelt 默认 `(deny network*)`；
   - 包管理/Git 联网（`go get`/`npm install`/`git fetch`）仅在策略允许时通过宿主机受控 HTTP 代理（按域名白名单过滤并拒绝内网 CIDR）访问。
5. **内网/本地信道与内置工具收紧**
   - **Node → Hub 内网 RPC**：校验 TCP 来源 IP == `devices.wg_ip` + `session_token` 作用域绑定；
   - **Desktop ↔ Node 本地 RPC**：Unix Domain Socket（`0600` + `SO_PEERCRED`）/ Windows Named Pipe + 启动随机 Bearer Token；
   - **跨机 A2A**：Hub 签发短时效 **Delegation Ticket（JWT，`ticket_jti`/`workspace_id`/`budget_limit_usd`/`exp`）**，目标节点拒绝无有效 Ticket 的请求；
   - **`secrets` AAD**：AES-256-GCM 强制绑定 `aad_version=1` 的 AAD（`id|workspace_id|name|secret_type`），防密文跨行替换；
   - **`policy_rules` 与内置工具**：Shell 规则改用 AST 解析（`mvdan.cc/sh/v3/syntax`）+ Go `os.Root` 防 symlink 逃逸；`session_create` 纳入 `sessions.session_depth`/`call_chain` 与预算校验；`session_cancel` 仅允许取消自身后代会话；`agent_update` 禁止提权。
6. **脱敏前移与通知通道解耦**
   - 密钥扫描同时覆盖**发往云端 LLM/分类器前、落库前、大文件上传对象存储前**；
   - 新增 `notification_channels`（Web Push VAPID / Webhook / ntfy / Bark / Telegram / Slack / 飞书 / 企微 / Email），替代对原生 APNs/FCM 的假设，推送载荷仅含脱敏摘要与深链接。

## 后果

**正向**
- 单人与小团队共享同一数据模型，平滑演进无需重构表结构；
- 沙箱或单台 `worker_node` 失陷无法窃取云端 API Key、绕过预算熔断或横向调用 Hub 控制面。

**代价**
- 云端 LLM 文本流经 Hub 多一跳（因流式文本本需回传 Hub 落盘，额外延迟极低）；
- 沙箱联网拉依赖需配置宿主机代理白名单。
