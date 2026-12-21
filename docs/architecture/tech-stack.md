# Go 技术栈与 Monorepo

> **一句话总结**：这一章把项目用的现成工具列清楚，并说明为什么不用别的。
>
> **读完你会知道**：
> 1. 数据库、通信、桌面 UI、沙箱、可观测性各选了什么；
> 2. 每个关键选择背后的取舍；
> 3. 仓库为什么拆成多个 Go 模块。
>
> **适合谁**：准备参与开发、做技术评审或搭本地环境的同学。先看[核心概念](../guide/core-concepts.md)，查词用[术语表](../guide/glossary.md)。

## 0. 先打个比方

选技术栈像装修选材料：不一定挑最贵最潮的，而是看合不合用、以后好不好修、出了问题能不能找到人。下面每一条都尽量说明“为什么是它、为什么不是另一个”。

## 1. 选型总表

| 职责领域 | 组件 | 选型理由 |
|---|---|---|
| 数据库访问 | `pgx/v5` + `sqlc` + `goose` + `pgvector-go` | `pgx` 是 PostgreSQL 的 Go 驱动，`sqlc` 从 SQL 生成类型安全代码，`goose` 管数据库迁移，`pgvector` 提供向量字段。零反射强类型代码生成；统一 `WithScopeTx` 注入 `SET LOCAL` RLS 上下文；原生映射 `INET/CIDR`、`JSONB`、`NUMERIC(18,6)` 与 `pgvector.Vector` |
| 主键生成 | `google/uuid`（UUIDv7） | UUIDv7 是“按时间递增”的 UUID。时间单调递增，避免 B-Tree 索引页分裂，天然支持按 ID 粗排序；DB 侧 `gen_random_uuid()` 仅兜底 |
| RPC 与流式通信 | `connectrpc.com/connect`（Protobuf） | ConnectRPC 是一套同时兼容 gRPC 与普通 HTTP/JSON 的 RPC 框架。一套 `.proto` 同时支撑节点间 gRPC（WireGuard 内网双向流）与浏览器/移动端 HTTPS/JSON/SSE |
| 桌面 UI | `github.com/egoist/mygo`（native UI `ui` 包） | 纯 Go、无 cgo（cgo 指 Go 调用 C 代码的机制）、GPU 原生渲染；内置虚拟化列表、拖拽、代码编辑器/Diff、Markdown、托盘/通知/深链接；单二进制打包三平台 |
| WireGuard（Hub） | **系统 `wg` CLI / UAPI** + 内核 `wg0`（未引入 `wgctrl-go`） | Hub 数据面交给 Linux 内核：零拷贝、不吃 Go GC（垃圾回收）；进程通过宿主机 `wg` 命令增删 Peer，不依赖 Go WireGuard 库 |
| WireGuard（Node） | **系统 `wg-quick` 网卡**（默认）+ **`wireguard-go` + gVisor `tcpip` 用户态隧道**（`--wg-enabled`） | 默认路径由系统 TUN 承载，宿主机程序可直接访问 `10.66.0.x`；容器 / 无 root / 无 TUN 环境用 `--wg-enabled`，wireguard-go 完成 Noise 握手与加解密、gVisor netstack 终止 TCP，MTU 固定 1280，首次握手失败即 fail closed，不回退宿主网络 |
| 防火墙 ACL | **系统 `nft` CLI**（未引入 `google/nftables`） | Hub 默认拒绝 + 按 `acl_role` 动态下发 FORWARD 规则；以文本命令方式调用，避免额外 Go 依赖 |
| 对象存储 | **标准库 `net/http` + 手写 SigV4**（未引入 `aws-sdk-go-v2`） | 统一对接 S3 / Cloudflare R2 / MinIO，签发 Presigned URL；只用 stdlib 控制依赖面 |
| Git 操作 | **系统 `git`**（`os/exec.CommandContext`） | 显式调用宿主机 git，规避 Go 库对 worktree / sparse-checkout / `write-tree` 支持不完整的问题 |
| Shell AST 与路径安全 | `mvdan.cc/sh/v3/syntax` + Go `os.Root` | AST 是 Abstract Syntax Tree（抽象语法树）。解析 Shell AST 拒绝链式/管道/替换/重定向自动放行；`os.Root` 把文件访问锁在指定根目录内，防 symlink 逃逸 |
| 执行隔离 | macOS `sandbox-exec`（Seatbelt）/ Linux `bubblewrap` / Docker | 默认完全断网（Zero Egress）的 OS 级沙箱，联网走宿主受控代理；覆盖第三方 MCP 与任意命令。Seatbelt 是 macOS 自带沙箱，bubblewrap 是 Linux 的轻量沙箱工具 |
| 并发与生命周期 | `context.Context` + `sync`/`WaitGroup`（未直接引入 `errgroup`） | 用标准库管理 Sub-Agent 扇出、超时取消、信号停机与跨节点取消传播；`golang.org/x/sync` 仅作为间接依赖存在 |
| 可观测性 | `log/slog` + OpenTelemetry | 结构化日志 + 全链路 Trace（用户提问 → 主 Agent → 内网 RPC → 子 Agent → 工具）。OpenTelemetry（OTel）是可观测性数据的统一标准 |

> 依赖以根 `go.mod` 为准：当前直接依赖包括 ConnectRPC、pgx、pgvector、JWT、uuid、
> OTel、go-winio（Windows Named Pipe / 原生服务）、`golang.org/x/crypto`/`sys`/`time`、
> `golang.zx2c4.com/wireguard`（wireguard-go，Node 用户态隧道）、
> `gvisor.dev/gvisor`（用户态 netstack）、protobuf 与 `mvdan.cc/sh/v3`。
> 表中标注“系统 CLI / 标准库”的组件**没有**对应 Go 依赖；仍标注“规划 / 占位”的请勿按已实现使用。

## 2. 关键依赖说明

- **为什么不用 `go-git`**：`go-git` 对 `git worktree`、`sparse-checkout`、临时索引 `GIT_INDEX_FILE` 与 `write-tree` 的组合支持不完整，大仓库性能也明显落后。Checkpoint 与跨机 Patch 的实现强依赖这些原语，因此统一封装系统 `git`。
- **为什么 Hub 用内核态 WireGuard**：Hub 承担全部跨设备转发，用户态转发会带来可观的内存拷贝与 GC（垃圾回收）抖动；内核 `wg0` 原生三层转发几乎不占 CPU。
- **为什么 Node 保留两种模式**：主力机需要宿主机网络栈可见 `10.66.0.0/16`（浏览器预览、SSH）；容器/受限环境无法改路由，只能用 netstack 进程内方案。
- **分类器适配**：`internal/llm/classify/systemone` 同时对接 TypeSafe 官方 API 与 OpenCode Console 的 System One 端点（wire-compatible，协议兼容，换个地址就能用）；`jev-1.13-free` 作为开发默认，付费 Jev / Gemini Decision 作为生产 fallback（备用方案）；OpenCode Chat 与 Gemini 走 `llm_structured` 适配器。
- **为什么桌面端选 MyGo**：原生 UI 无 webview，启动与内存开销低；看板拖拽、虚拟化列表、Code editor / Diff viewer、Markdown 流式渲染都是内置控件；纯 Go 无 cgo，单仓库共享类型与协议。取舍详见 [ADR-0008](../adr/0008-mygo-desktop-framework.md)。
- **Go 工具链与 `go.work` 解耦**：`go.work` 是 Go 的多模块工作区文件。MyGo 要求 Go 1.27.3+，`cmd/agent-desktop` 拆分为独立 `go.mod`，并**刻意不列入** `go.work`——根模块 `go build ./...` 只构建服务端；桌面子模块在 CI 中以 `GOWORK=off`（临时忽略工作区文件）单独构建/测试（`GOOS=linux/windows/darwin` 交叉编译，无原生打包矩阵，见 [#52](https://github.com/devcxl/agent-mesh/issues/52)）。服务端根模块（`agent-hub` / `agent-node` / `agent-cli`）不引入 `mygo` 依赖（见[实施路线图](roadmap.md)）。
- **为什么用 ConnectRPC**：节点间需要双向流式 gRPC；Web/移动端/桌面端希望直接 HTTPS + JSON/SSE 而不额外搭 gRPC-Gateway。

## 3. Monorepo 目录结构

```text
agent-mesh/
├── go.work                    # 仅列出服务端根模块（桌面端独立模块不列入）
├── go.mod                     # 根模块（不含 mygo）
├── cmd/
│   ├── agent-hub/             # 公网控制面 + WireGuard 控制器 + LLM Gateway
│   ├── agent-node/            # 各设备执行守护进程
│   ├── agent-desktop/         # 独立 go.mod（Go 1.27.3+，GOWORK=off 构建）：MyGo 桌面端
│   │   └── internal/desktop/  # app / platform / views / kanban / tags 视图 / sessions / approvals / cache / nodeclient / hubclient
│   └── agent-cli/             # bootstrap / token / revoke 与终端交互
├── web/                       # 极简 Web / PWA 轻客户端（审批收件箱 + 只读浏览，go:embed 托管）
├── tests/db/                  # PostgreSQL 迁移升级与契约测试（check_scope/execution/queue/auth_rls）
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
│   ├── hub/                   # 业务服务包
│   │   ├── auth/              # users / RBAC / Access JWT / Refresh Rotation / bootstrap
│   │   ├── wgrelay/           # 宿主 `wg`/UAPI 热管理 + `nft` ACL（table inet agent_mesh）+ IPAM
│   │   ├── vault/             # AES-256-GCM + AAD 凭证库与 KEK 轮换
│   │   ├── llmgw/             # 云端 LLM 统一代理、429/5xx 熔断与真实计费结算
│   │   ├── gateway/           # ConnectRPC 双平面 + SSE cursor + 流式节流落盘 + 优雅停机
│   │   ├── approval/          # 审批状态机、批次唤醒与自托管通知投递
│   │   ├── taskboard/         # 看板流转、任务依赖图与统一会话启动
│   │   ├── delegation/        # 预算预扣、委派防环、Ticket 签发与 A2A 管理
│   │   ├── reaper/            # hub_startup_reconcile 启动对账（30s 宽限）与周期巡检
│   │   ├── storage/           # S3/R2 预签名、上传确认与 storage_objects 引用计数 GC
│   │   ├── memory/            # memory_extraction_runs 队列 worker 与 HNSW iterative_scan 检索
│   │   ├── tagging/           # 标签自动分类 worker（00007 + 00008 dismiss 过滤与熔断）
│   │   ├── builtin/           # 内置工具目录、Hub 执行器、幂等键与授权校验
│   │   ├── modelcatalog/      # 模型供应商 / 模型目录管理 RPC 与计价解析
│   │   ├── notification/      # 通知渠道、投递器与投递历史
│   │   ├── connectx/          # ConnectRPC 通用解析、分页、哈希与错误映射
│   │   ├── wss/               # 443/TCP WSS 降级隧道
│   │   ├── webui/             # 内嵌 Web/PWA 静态资源与安全响应头
│   │   └── idempotency/       # hub_idempotency_keys 幂等执行封装
│   ├── node/
│   │   ├── wgclient/          # TUN / netstack 双模 + DNS 重解析
│   │   ├── lease/             # 租约续期与 Fencing 守卫
│   │   ├── gitops/            # write-tree + update-ref 快照 + 脏代码同步
│   │   ├── policy/            # agent_tools.policy_rules 参数级规则引擎
│   │   ├── sandbox/           # Seatbelt / bwrap / Docker
│   │   ├── runtime/           # Agent 状态机、压缩水位、预算
│   │   ├── toolhost/          # 内置工具 + MCP 宿主 + 进程组清理
│   │   └── a2a/               # 内网委托服务端与能力上报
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
# 生成数据库访问层（sqlc 读取 SQL 生成 Go 代码）
sqlc generate

# 应用迁移（按顺序）
goose -dir sql/migrations postgres "$DATABASE_URL" up

# 构建服务与 CLI
go build -o bin/agent-hub  ./cmd/agent-hub
go build -o bin/agent-node ./cmd/agent-node
go build -o bin/agent-cli  ./cmd/agent-cli

# 构建桌面端（独立模块；需要 Go 1.27.3+）
(cd cmd/agent-desktop && GOWORK=off CGO_ENABLED=0 go build ./...)
(cd cmd/agent-desktop && GOWORK=off go tool mygo build)

# 跨平台编译（Linux / macOS，关闭 CGO）
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./cmd/agent-node
```

约定：

- 配置一律走环境变量或配置文件，密钥只经 `vault` / KMS 与系统 secrets，不进仓库与日志；
- 已有数据库先按[数据库升级说明](../database/migrations.md)核验版本并演练恢复，不对业务库直接重放历史 SQL；
- `sqlc` 查询命名统一为 `-- name: <Method> :one|:many|:exec`，与 Go 方法一一对应；
- 桌面端在 CI 中随 Ubuntu 作业以 `GOWORK=off` 交叉编译 Linux/Windows/macOS，不做原生打包矩阵（原生安装包跟踪 [#52](https://github.com/devcxl/agent-mesh/issues/52)）；
- Proto（Protocol Buffers，接口描述格式）变更遵循向后兼容（新增字段 optional，不复用 tag）；
- 所有 RPC 带 `context.Context` 超时；禁止无界重试与异常吞噬；
- 桌面端 UI 逻辑（`cmd/agent-desktop/internal/desktop/views`，标签界面在 `views/tags.go`、Hub 标签客户端在 `hubclient/tagging.go`）保持无窗口可测试，业务状态机与 MyGo API 解耦。
