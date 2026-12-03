# 中心控制面：agent-hub

## 1. 定位

`agent-hub` 是部署在公网 VPS 上的**无状态 Go 单体服务**，同时承担两个角色：

1. **控制中心**：数据库、凭证、审批、调度编排、记忆检索的唯一写入口；
2. **WireGuard 星型中继**：所有设备的加密隧道都终结在 Hub，节点间流量经 Hub 内核三层转发。

进程不持有任何不可重建的本地状态：重启后从 PostgreSQL 重放 WireGuard Peer 列表与 nftables 规则即可自愈。

## 2. 监听端口与入口

| 入口 | 地址 | 协议 | 用途 |
|---|---|---|---|
| WireGuard | `0.0.0.0:443/UDP`（`wg0`） | WireGuard | 全设备星型隧道；选 443/UDP 以穿透企业网/酒店网络对 51820 的封锁 |
| 内网 RPC | `10.66.0.1:7443` | ConnectRPC（gRPC） | 节点心跳、任务下发、流式 BlockDelta、A2A 转发 |
| 公网接入 | `0.0.0.0:443/TCP` | HTTPS / WSS | 一次性入网注册、移动端/Web JWT 网关、SSE、审批回执 |
| 管理面 | 仅本机回环或 SSH 隧道 | — | 运维 CLI，不暴露公网 |

业务 API 默认只监听 WireGuard 内网地址，公网仅两个受限入口。

## 3. 内部模块（9 个包）

### 3.1 `wgrelay` — WireGuard 与防火墙控制器

- 启动时 `SELECT` 所有 `devices` 中 `wg_ip`/`wg_public_key` 非空且未 `revoked` 的节点，通过 `wgctrl-go` 一次性初始化内核 `wg0`；
- 新设备入网：校验 `enrollment_tokens`（SHA-256 哈希、10 分钟过期、单次使用），事务内完成 IPAM 分配（`10.66.0.2` 起，`CHECK` 约束保证落在 `10.66.0.0/16` 内且不等于 Hub 的 `.1`），写入 `devices` 后**热添加** Peer；
- ACL：用 `google/nftables` 按 `devices.acl_role` 下发 `FORWARD` 链规则，默认拒绝，只放行：所有角色 → Hub 业务端口；节点间仅放行注册过的 `device_endpoints` 端口（如 A2A `7443`），禁止 `worker_node` 主动访问 `owner_device` 的 SSH/文件共享端口；
- 后台协程每 30 秒读取 `wg0` 各 Peer 的 `last_handshake_time`，批量刷新 `devices.wg_last_handshake_at` 与在线状态；
- 吊销设备：`devices.status = 'revoked'` + `wg set` 移除 Peer + 删除对应 nftables 规则，秒级生效。

### 3.2 `vault` — 凭证加解密

- 启动时仅从环境变量或 KMS 读取 KEK（主密钥），不落库、不进日志；
- 对 `secrets` 表的 `encrypted_value` 使用 AES-256-GCM 加解密，`iv_nonce` 独立存储，`key_version` 支持无缝轮换；
- 解密仅发生在两种场景：Hub 代调用云端模型时、向受信任节点下发端点鉴权 Token 时；任何 API 响应不得返回明文；
- `wg_preshared_key`、`endpoint_token`、`api_key`、`git_token` 等统一走此模块。

### 3.3 `gateway` — 统一 API 与实时流扇出

- 基于 ConnectRPC 一套 `.proto` 同时服务节点（gRPC over WireGuard）与 Web/移动端（HTTPS/JSON/SSE）；
- 按 `session_id` 维护进程内 Pub/Sub 频道，将节点上报的流式 BlockDelta 实时扇出给所有在线客户端；
- 提供任务看板 API（`task_boards` / `task_columns` / `tasks` / `task_events`）并按 `workspace_id` 扇出看板增量事件；
- **写入节流**：流式期间在内存聚合 Block 内容，每 500ms~1s 批量落盘一次，仅在 Block 结束、状态切换（streaming → completed/failed/aborted）或异常中断时强制刷盘（见 ADR-0007）；
- 按消息 ID 一次性结算；消息费用与会话累计使用六位小数美元，结算与累计在同一事务，避免每条小额费用先舍入为零。金额在 RPC 和 Go 中也不得先转为二进制浮点。

### 3.4 `approval` — 审批状态机与推送引擎

- 管理 `tool_approvals` 全生命周期：`pending → approved | modified_approved | rejected | expired | cancelled`；
- 多端点击幂等：条件更新 `WHERE id = ? AND status = 'pending' AND expires_at > now()`，返回空行即视为已被其他端处理；
- 审批挂起时把会话置为 `waiting_approval`，通过 Webhook / APNs / FCM 推送审批卡片到手机；
- 决策落库后，经内网长连接唤醒对应 `agent-node` 恢复执行；
- 定时清扫超时未决记录（`expires_at` 到期 → `expired`），并在节点侧释放对应等待。

### 3.5 `orchestrator` — 预算熔断与委派守护

- 创建/派发 `agent_delegations` 前执行硬校验：
  - `delegation_depth ≤ 5`；
  - `call_chain`（祖先 session 链）无环，禁止 A → B → A；
  - 父会话 `spent_usd` 与子任务 `budget_limit_usd` 均未超限；
  - 目标设备存在健康（`healthy`）的 `agent_runtime` 端点；
- 通过[执行生命周期契约](../database/execution-lifecycle.md)认领任务，持久化执行期限；完成、失败、中止或超时对账均按当前会话 ID 释放任务并写事件。启动时和运行中分批处理超期认领，不用「Hub 刚重启」作为终止健康会话的依据；
- 看板自动移动仍由 Hub 执行。所有移动入口应在事务内先锁定目标列，再计算 WIP 并写卡片；涉及多列时统一锁顺序。先在事务外读数量不能保证并发下的上限；
- 负责**取消传播**：用户在任何端点击停止，沿 `call_chain` 向目标节点与全部活跃子会话下发取消信号，节点侧按进程组终止子进程。

### 3.6 `storage` — 对象存储代理

- 维护 `attachments` 元数据；按 `sha256` 内容寻址去重；
- 只签发短时效 Presigned PUT/GET URL，大文件不经过 Hub 内存中转；
- 按 `expires_at` 定期回收临时产物（`tool_output`、`checkpoint_diff` 等）。

### 3.7 `memory` — 异步记忆提炼与混合检索

- 消费「会话完成/空闲」事件，异步调用轻量模型提炼事实/偏好，生成 embedding 写入 `memories`；
- 写入前先做 HNSW 相似检索：若与旧记忆结论冲突，插入新记录并把旧记录 `superseded_by_id` 指向新记录，保留审计链；
- 检索时融合向量余弦距离与 `pg_trgm` 关键词匹配，过滤条件必须包含 `superseded_by_id IS NULL` 与作用域（`workspace_id` / `agent_id`）。

### 3.8 `tagging` — 标签自动分类器

- 消费任务创建/更新事件，按 `tag_classification_policies` 选择分类后端（TypeSafe System One / Gemini / OpenCode）；
- TypeSafe 策略：每个标签一个 `noul` 问题（多标签概率），或单个 `choice` 问题选主标签；
- LLM 策略：JSON Schema 结构化输出，落库前做类型校验；
- 同一逻辑输入只入队一次。worker 短事务领取并提交，再调用外部模型；过期领取可有界重试。外部模型请求不保证恰好一次；
- 应用建议时必须验证仍持有本轮领取权，并在同一事务内处理终态、标签关联和事件。旧 worker 的迟到结果不能覆盖新结果。见[分类执行管线](tag-classification.md#5-执行管线)。

### 3.9 `builtin` — 内置工具目录与 Hub 执行器

- 代码维护内置工具目录（`builtin_key`、`input_schema`、`execution_config`），启动时幂等 upsert 到 `tools`；
- 执行 `execution_target = 'hub'` 的控制面工具（任务/标签/Agent/会话/Checkpoint 元数据）；
- 强制校验 `agent_tools` 授权、审批状态与会话作用域；拒绝任何跨工作空间参数；
- `agent_create` 只允许授予调用者已有工具的子集，禁止创建全局 Agent 或提权。

## 4. 状态与自愈

Hub 的所有状态都在 PostgreSQL 与对象存储中，进程本身无状态：

1. Hub 宕机重建：新机挂载数据库备份 + 离线保管的 Hub WireGuard 私钥与 Vault KEK；
2. 启动 `agent-hub`：`wgrelay` 自动重放全量 Peer 与 nftables 规则；
3. 域名切换 A 记录指向新公网 IP，节点内置 DNS 重解析器在 30 秒内自动重连；
4. 目标 RTO < 5 分钟。

## 5. 部署基线

| 项 | 基线 |
|---|---|
| 机器 | 单台 2C4G Linux VPS 可承载数十台个人/团队设备 |
| 内核参数 | `net.ipv4.ip_forward=1`；TCP BBR；`wg0` MTU 固定 1280（防跨运营商分片丢包） |
| 权限 | 进程不以完整 root 常驻，systemd 仅授予 `CAP_NET_ADMIN` |
| 数据库 | PostgreSQL 16+ + pgvector；WAL 归档或每小时快照至异地对象存储 |
| 密钥 | Hub WireGuard 私钥 + Vault KEK 离线加密备份，与数据库备份分开保管 |
| 可观测 | `log/slog` + OpenTelemetry，串联「用户提问 → 主 Agent → 内网 RPC → 子 Agent → 工具调用」全链路 Trace |
