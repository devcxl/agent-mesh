# Go 技术栈与 Monorepo

## 1. 选型总表

| 职责领域 | 组件 | 选型理由 |
|---|---|---|
| 数据库访问 | `pgx/v5` + `sqlc` + `goose` + `pgvector-go` | 零反射强类型代码生成；原生映射 `INET/CIDR`（`netip.Addr`）、`JSONB`、`NUMERIC` 与 `pgvector.Vector` |
| 主键生成 | `google/uuid`（UUIDv7） | 时间单调递增，避免 B-Tree 索引页分裂，天然支持按 ID 粗排序；DB 侧 `gen_random_uuid()` 仅兜底 |
| RPC 与流式通信 | `connectrpc.com/connect`（Protobuf） | 一套 `.proto` 同时支撑节点间 gRPC（WireGuard 内网双向流）与浏览器/移动端 HTTPS/JSON/SSE |
| 桌面 UI | `github.com/egoist/mygo`（native UI `ui` 包） | 纯 Go 无 cgo、GPU 原生渲染；内置虚拟化列表、拖拽、代码编辑器/Diff、Markdown、托盘/通知/深链接；单二进制打包三平台 |
| WireGuard（Hub） | `wgctrl-go` + 内核 `wg0` | Hub 数据面交给 Linux 内核：零拷贝、不吃 Go GC，`CAP_NET_ADMIN` 即可热增删 Peer |
| WireGuard（Node） | `wireguard-go` + `gvisor/pkg/tcpip`（netstack） | 纯 Go 免 Root 嵌入式虚拟网卡；主力机可切换系统 TUN 模式 |
| 防火墙 ACL | `google/nftables` | Hub 默认拒绝 + 按 `acl_role` 动态下发 FORWARD 规则 |
| 对象存储 | `aws-sdk-go-v2/service/s3` | 统一对接 S3 / Cloudflare R2 / MinIO，签发 Presigned URL |
| Git 操作 | **系统 `git`**（`os/exec.CommandContext`） | 显式调用宿主机 git，规避 Go 库对 worktree / sparse-checkout / `write-tree` 支持不完整的问题 |
| 执行隔离 | macOS `sandbox-exec`（Seatbelt）/ Linux `bubblewrap` / Docker | 与语言无关的 OS 级沙箱，覆盖第三方 MCP 与任意命令 |
| 并发与生命周期 | `errgroup` + `context.Context` | 管理 Sub-Agent 扇出、超时取消、信号停机与跨节点取消传播 |
| 可观测性 | `log/slog` + OpenTelemetry | 结构化日志 + 全链路 Trace（用户提问 → 主 Agent → 内网 RPC → 子 Agent → 工具） |

## 2. 关键依赖说明

- **为什么不用 `go-git`**：`go-git` 对 `git worktree`、`sparse-checkout`、临时索引 `GIT_INDEX_FILE` 与 `write-tree` 的组合支持不完整，大仓库性能也明显落后。Checkpoint 与跨机 Patch 的实现强依赖这些原语，因此统一封装系统 `git`。
- **为什么 Hub 用内核态 WireGuard**：Hub 承担全部跨设备转发，用户态转发会带来可观的内存拷贝与 GC 抖动；内核 `wg0` 原生三层转发几乎不占 CPU。
- **为什么 Node 保留两种模式**：主力机需要宿主机网络栈可见 `10.66.0.0/16`（浏览器预览、SSH）；容器/受限环境无法改路由，只能用 netstack 进程内方案。
- **分类器适配**：`internal/llm/classify/systemone` 同时对接 TypeSafe 官方 API 与 OpenCode Console 的 System One 端点（wire-compatible）；`jev-1.13-free` 作为开发默认，付费 Jev / Gemini Decision 作为生产 fallback；OpenCode Chat 与 Gemini 走 `llm_structured` 适配器。
- **为什么桌面端选 MyGo**：原生 UI 无 webview，启动与内存开销低；看板拖拽、虚拟化列表、Code editor / Diff viewer、Markdown 流式渲染都是内置控件；纯 Go 无 cgo，单仓库共享类型与协议。取舍详见 [ADR-0008](../adr/0008-mygo-desktop-framework.md)。
- **Go 工具链**：MyGo 要求 Go 1.27.3+，Monorepo 的 `go.mod` 统一到该版本（`agent-hub` / `agent-node` 同样受益于新版运行时）。
- **为什么用 ConnectRPC**：节点间需要双向流式 gRPC；Web/移动端/桌面端希望直接 HTTPS + JSON/SSE 而不额外搭 gRPC-Gateway。

## 3. Monorepo 目录结构

```text
agent-mesh/
├── cmd/
│   ├── agent-hub/             # 公网控制面 + WireGuard 控制器
│   ├── agent-node/            # 各设备执行守护进程
│   ├── agent-desktop/         # MyGo 桌面端（看板 / 会话 / 审批）
│   └── agent-cli/             # 运维（invite/revoke）与终端交互
├── proto/
│   ├── enrollment/v1/         # 公网入网注册协议
│   ├── hub/v1/                # 会话流、审批、Lease、Checkpoint、预签名存储
│   ├── task/v1/               # 任务看板 CRUD、标签、自动分类、拖拽排位、看板事件
│   ├── tool/v1/               # 内置工具执行（builtin/execute）
│   └── a2a/v1/                # 节点间内网多 AI 委派与健康检查
├── sql/
│   ├── migrations/            # goose 版本化迁移（Schema、数据回填、数据库操作契约）
│   └── queries/               # sqlc 查询（Lease 抢占、审批幂等、混合检索、看板排序）
├── internal/
│   ├── db/                    # sqlc 自动生成的数据访问层
│   ├── hub/
│   │   ├── wgrelay/           # wgctrl-go 热管理 + nftables ACL + IPAM
│   │   ├── vault/             # AES-256-GCM 凭证库
│   │   ├── gateway/           # ConnectRPC 双平面 + 流式节流落盘 + 看板事件
│   │   ├── approval/          # 审批状态机 + 移动端推送
│   │   ├── orchestrator/      # 预算熔断 + 委派防环 + 任务会话编排
│   │   ├── storage/           # S3/R2 预签名签发
│   │   ├── memory/            # 记忆提炼、覆盖与混合检索
│   │   ├── tagging/           # 标签自动分类 worker（TypeSafe / Gemini / OpenCode）
│   │   └── builtin/           # 内置工具目录、Hub 执行器与授权校验
│   ├── node/
│   │   ├── wgclient/          # TUN / netstack 双模 + DNS 重解析
│   │   ├── lease/             # 租约续期与 Fencing 守卫
│   │   ├── gitops/            # write-tree + update-ref 快照 + 脏代码同步
│   │   ├── policy/            # agent_tools.policy_rules 参数级规则引擎
│   │   ├── sandbox/           # Seatbelt / bwrap / Docker
│   │   ├── runtime/           # Agent 状态机、压缩水位、预算
│   │   ├── toolhost/          # 内置工具 + MCP 宿主 + 进程组清理
│   │   └── a2a/               # 内网委托服务端与能力上报
│   ├── desktop/
│   │   ├── app/               # MyGo 窗口 / 托盘 / 通知 / 深链接 / 单实例
│   │   ├── views/             # ui.View 页面（状态驱动）
│   │   ├── kanban/            # 看板状态机、拖拽、乐观更新与事件对账
│   │   ├── sessions/          # 会话流渲染
│   │   ├── approvals/         # 审批收件箱
│   │   ├── cache/             # 只读 SQLite 缓存
│   │   ├── nodeclient/        # 本地 node loopback RPC
│   │   └── hubclient/         # Hub HTTPS / SSE 客户端
│   ├── llm/
│   │   ├── chat/              # Anthropic / OpenAI / Gemini / Ollama 对话适配
│   │   └── classify/          # TypeSafe System One / Gemini / OpenCode 标签分类器
│   └── protocol/              # 共享领域事件与 Block 流式状态机
└── deploy/
    ├── hub-systemd/           # Hub systemd 单元、sysctl（ip_forward/BBR/MTU）
    └── node-install/          # macOS launchd / Linux systemd 安装脚本
```

## 4. 构建与开发

```bash
# 生成数据库访问层
sqlc generate

# 应用迁移（按顺序）
goose -dir sql/migrations postgres "$DATABASE_URL" up

# 构建服务与 CLI
go build -o bin/agent-hub  ./cmd/agent-hub
go build -o bin/agent-node ./cmd/agent-node
go build -o bin/agent-cli  ./cmd/agent-cli

# 构建桌面端（MyGo 打包链，在 cmd/agent-desktop 目录执行；需要 Go 1.27.3+）
(cd cmd/agent-desktop && go tool mygo build)

# 跨平台编译（Linux / macOS，关闭 CGO）
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./cmd/agent-node
```

约定：

- 配置一律走环境变量或配置文件，密钥只经 `vault` / KMS 与系统 secrets，不进仓库与日志；
- 已有数据库先按[数据库升级说明](../database/migrations.md)核验版本并演练恢复，不对业务库直接重放历史 SQL；
- `sqlc` 查询命名统一为 `-- name: <Method> :one|:many|:exec`，与 Go 方法一一对应；
- Proto 变更遵循向后兼容（新增字段 optional，不复用 tag）；
- 所有 RPC 带 `context.Context` 超时；禁止无界重试与异常吞噬；
- 桌面端 UI 逻辑（`internal/desktop/views`）保持无窗口可测试，业务状态机与 MyGo API 解耦。
