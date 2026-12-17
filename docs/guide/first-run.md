# 第一次运行：选择你的路线

> **一句话总结**：先决定你只是想“看看”，还是要在本机试跑，或者干脆部署一套自己的服务器；三条路线需要的东西完全不同。

> **读完你会知道**：
>
> - 哪条路线适合你，大约要花多久；
> - 本地体验最少需要哪些软件；
> - 部署、桌面端和命令行的入口分别在哪里；
> - 当前版本有哪些必须先知道的限制。

## 先选路线

| 你的目标 | 需要准备 | 预计时间 | 从这里开始 |
|---|---|---|---|
| **只想看看** | 一个浏览器 | 5~10 分钟 | 读[它是什么](what-is-agent-mesh.md)和[核心概念](core-concepts.md)，再翻翻[架构总览](../architecture/overview.md) |
| **本地快速体验（推荐）** | Docker + Go 1.27+ | 5 分钟 | 运行 `./scripts/dev-quickstart.sh` 或 `docker compose up -d` |
| **本地手工体验** | Go 1.27+、PostgreSQL 16 + pgvector、本机 8443/7443 端口可用 | 20 分钟 | 下面的“路线 B” |
| **正式自部署** | 一台公网 Linux VPS、域名、PostgreSQL、WireGuard | 1~2 小时 | [自托管部署指南](../ops/self-hosting.md) |
| **只想装桌面端** | 已有一个 Hub 地址和账号 | 10 分钟 | 下面的“路线 D” |

> 不确定选哪个？大多数人应该先走**路线 A**，确认它解决的是你的问题，再考虑装。

## 路线 A：只想看看（不安装任何东西）

按这个顺序读，遇到缩写先跳过：

1. [Agent-Mesh 是什么](what-is-agent-mesh.md)（5 分钟）
2. [核心概念速查](core-concepts.md)（8 分钟）
3. [系统架构总览](../architecture/overview.md)（10 分钟）
4. [实施路线图](../architecture/roadmap.md)（5 分钟，看看哪些还没做完）

如果读完觉得“这不就是我想要的”，再进入路线 B 或 C。

## 路线 B：本地体验（单机跑通）

这条路线的目标是**在一台电脑上启动 Hub、打开控制台并让本机 Node 跑完第一轮 AI 任务**。

### 方式一：一键脚本 / Docker Compose（5 分钟，推荐）

如果你装有 Docker：

```bash
./scripts/dev-quickstart.sh
```

脚本会自动启动 `pgvector/pgvector:0.8.7-pg16`、应用 `agent-hub` 内嵌数据库迁移、初始化管理员账号并打印 Web 控制台地址（默认 `http://127.0.0.1:8443`）。之后直接跳到 **B6（接入节点）** 与 **B7（跑通第一轮任务）** 即可。

### 方式二：手工步骤（无 Docker）

Windows 建议用 WSL2，macOS/Linux 直接开终端。

### B1. 准备依赖

- **Go 1.27+**（仓库 `go.mod` 要求 1.27.4）
- **PostgreSQL 16+**，并安装 `vector`（pgvector）与 `pg_trgm` 扩展
（`agent-hub migrate` 已内嵌全部迁移脚本，无需单独安装 `goose`）

```bash
# macOS（Homebrew）示例
brew install go postgresql@16 pgvector
brew services start postgresql@16

# Debian/Ubuntu 示例
sudo apt install -y golang postgresql-16 postgresql-16-pgvector
sudo systemctl enable --now postgresql
```

### B2. 建库并执行迁移

本地图省事可以用超级用户建库；生产环境请按[自托管指南](../ops/self-hosting.md)拆分迁移角色与运行角色。

```bash
createdb agent_mesh
psql -d agent_mesh -c 'CREATE EXTENSION IF NOT EXISTS vector;'
psql -d agent_mesh -c 'CREATE EXTENSION IF NOT EXISTS pg_trgm;'

go install github.com/pressly/goose/v3/cmd/goose@v3.30.2

export DATABASE_URL='postgres://localhost:5432/agent_mesh?sslmode=disable'
go run ./cmd/agent-hub migrate up --db-url "$DATABASE_URL"
go run ./cmd/agent-hub migrate version --db-url "$DATABASE_URL"   # 期望输出 Schema version: 24
```

### B3. 初始化第一个账号

```bash
go run ./cmd/agent-hub bootstrap \
  --db-url "$DATABASE_URL" \
  --owner-email you@example.com \
  --owner-name You \
  --workspace-name Personal \
  --json
```

输出里会有 **Generated Password**（没手填密码时自动生成）和 **Enrollment Token**。把密码记下来，后面登录要用。

### B4. 启动 Hub

本地没有 TLS 证书，所以必须显式允许明文 HTTP；**只在本机开发时这样做**。

```bash
export AGENT_MESH_JWT_SIGNING_KEY="$(openssl rand -hex 32)"
# Required: `agent-hub serve` loads the vault KEK at startup and exits without it.
export AGENT_MESH_VAULT_KEK="$(openssl rand -base64 32)"
# Required for local loopback node setup/daemon without WireGuard:
export AGENT_MESH_ALLOW_LOOPBACK_DEVICE_AUTH=true

go run ./cmd/agent-hub serve \
  --public-addr 127.0.0.1:8443 \
  --internal-addr 127.0.0.1:7443 \
  --allow-insecure-http
```

另开一个终端验证：

```bash
curl -fsS http://127.0.0.1:8443/healthz
# {"status":"ok"}
```

### B5. （可选）用 CLI 管理 Hub

`agent-cli` 只负责 Hub 侧管理（登录、工作区、成员、智能体、入网令牌、设备、工作树登记），**不会运行节点**。只想跑节点时可以直接跳到 B6：

```bash
go run ./cmd/agent-cli login \
  --hub http://127.0.0.1:8443 \
  --email you@example.com \
  --password '<Generated Password>'

go run ./cmd/agent-cli me
go run ./cmd/agent-cli workspace list
go run ./cmd/agent-cli agent list
```

`me` 能打印出用户和工作空间，就说明 Hub、数据库和 CLI 已经串起来了。模型目录配置好后，可用 `agent-cli agent create --name reviewer --model-id <model-uuid> --tool task_create:require_approval` 创建智能体（`agent list|get|create|update|delete`，删除需 `--yes`）；也可重新执行 `agent-hub bootstrap --default-agent-model <model-uuid|model_code>`（或 `agent-cli bootstrap` 同名参数）幂等种一个默认智能体。

### B6. 一键接入节点（`agent-node setup`，推荐）

先在本机准备一个 Git 仓库作为 worktree（不需要提前手工 checkout 或改文件）：

```bash
cd /path/to/your/repo   # 当前目录的 Git 根会被自动识别；也可用 --worktree 指定
go run ./cmd/agent-node setup --hub http://127.0.0.1:8443
```

交互流程会：

1. 提示 Hub 邮箱；密码输入不回显，且只保存在内存中、不写日志；
2. 登录后自动选择唯一可访问的 workspace（多个时提示选择，也可用 `--workspace` 指定）；
3. 创建一个短时效 `worker_node` 入网令牌并加入设备；
4. 生成节点 X25519/WireGuard 密钥对；
5. 自动检测当前目录的 Git 根并注册 worktree（或使用可重复的 `--worktree PATH`；不修改/不 checkout 文件）；
6. 写入 0600 非密钥配置 `~/.config/agent-mesh/node.json`，以及独立的 0600 `node.token` / `node.key` 密钥文件（配置只保存路径，不保存秘密）；
7. 默认按配置启动常驻 daemon（`--daemon --max-sessions 4`）。

本机 Hub 是 loopback 场景：默认直接使用内网地址 `http://127.0.0.1:7443`，不启用 WireGuard；如果本机 Hub 的 internal 端口不同，加 `--internal-url http://127.0.0.1:<port>`。loopback 明文 HTTP 仅用于本地开发，setup 会打印警告。

常用选项：

```bash
agent-node setup --hub http://127.0.0.1:8443 --no-run      # 只写入配置，不启动
agent-node setup --hub https://hub.example.com --system    # Linux：sudo 安装并启动 systemd 服务
agent-node setup --hub https://hub.example.com --enroll-token '<token>' --no-run  # CI/非交互
```

验证节点：

```bash
agent-node status   # 读取配置/本地令牌/socket，调用本地 /v1/status（可加 --json）
agent-node doctor   # 检查配置与密钥权限、worktree、Hub 连通/鉴权、沙箱、恢复隔离等
```

### B7. 打开 Web 控制台并完成第一轮 AI 任务

`agent-hub` 已内嵌 Web/PWA 控制台，无需额外启动前端服务：

1. 浏览器打开 `http://127.0.0.1:8443`，用 B3 拿到的邮箱和密码登录；
2. 点击顶部/左侧 **管理（Admin） → 模型（Models） → 添加供应商（Add provider）**：
   - 选择供应商类型（如 Anthropic / OpenAI / Google / Ollama，已预填默认 Base URL）；
   - 点击密码下拉框旁的 **+ 新建 API Key** 内联填写并保存模型供应商密钥；
3. 切换到 **模型** 子页签，点击 **添加模型（Add model）**，可直接点常用预设一键填入参数；
4. 进入 **智能体（Agents） → 新建智能体**，选择刚才的模型并勾选为工作区默认智能体；
5. 回到 **看板（Board）**，看板顶部的上手清单应全部打勾就绪。点击 **新建任务** → 打开任务详情 → **运行（Run）**，即可实时观看 AI 执行与工具审批流。

`agent-node` 配置优先级为 **显式 CLI flag > 环境变量 > 配置文件 > 默认值**；相对路径按配置文件目录解析。已有有效 token 时重复执行 setup 会复用设备和密钥，仅补充新 worktree；`--force-rejoin` 可强制重新登录/入网。

> 需要手工签发令牌、使用 OS WireGuard、systemd 脚本或非 Linux 平台安装包时，仍可按[自托管部署指南](../ops/self-hosting.md) §4 的高级/手动路径操作；`agent-cli node token/join` 与 `agent-cli worktree register/list` 保持可用。

## 路线 C：正式自部署（公网 Hub）

适合：有一台 VPS、一个域名，想让多台设备长期协作。

1. 读[自托管部署指南](../ops/self-hosting.md)，按顺序完成 PostgreSQL、迁移、systemd、WireGuard、TLS；
2. 从 [v0.0.1-beta Release](https://github.com/devcxl/agent-mesh/releases/tag/v0.0.1-beta) 下载对应产物，并用 `SHA256SUMS` 校验；
3. 在节点上运行 `agent-node setup --hub https://hub.example.com`（交互登录并自动创建令牌/入网/登记 worktree/写配置/启动 daemon；Linux 可加 `--system` 安装 systemd 服务）；也可继续用 `agent-cli node token` + `agent-cli node join` 手工入网；
4. 配置好[离线密钥托管](../ops/backup-secrets.md)与[灾难恢复运行手册](../ops/dr-runbook.md)之后再放真实数据。

发布产物命名固定为 `<bin>_<version>_<os>_<arch>[.exe]`，例如：

```text
agent-hub_0.0.1-beta_linux_amd64
agent-node_0.0.1-beta_darwin_arm64
agent-cli_0.0.1-beta_windows_amd64.exe
agent-desktop_0.0.1-beta_amd64.deb
```

> 不要把 beta 产物直接装到你最重要的生产仓库旁边。先用测试工作空间跑通全流程。

## 路线 D：只装桌面端

桌面端是看板和遥控器，**它需要一个已经在运行的 Hub**，不能单独工作。

1. 从 [v0.0.1-beta Release](https://github.com/devcxl/agent-mesh/releases/tag/v0.0.1-beta) 下载你系统的安装包：
   - Linux：`.deb`、`.rpm` 或 `linux-amd64.tar.gz`
   - macOS：`darwin_universal.zip`
   - Windows：`windows_amd64.exe`
2. 首次运行会被系统拦截（产物未签名），按[自托管指南](../ops/self-hosting.md)的“Desktop”一节手动放行；
3. 启动时指定 Hub 地址：

```bash
AGENT_MESH_HUB_URL=https://hub.example.com agent-desktop
```

4. 用 Hub 账号登录，选择工作空间，就能看到看板和会话。

## 当前版本的已知限制

> **一句话提醒**：下面这些不是“以后会修的小 bug”，而是使用前必须知道的边界。

- **节点模式与接单**：默认/`--follow` 仍是一会话一进程；自动接单使用 `agent-node --daemon --max-sessions N`（`WaitForWork` 发现、每轮后回到 `waiting_input`），`agent-node setup` 默认即按 daemon 模式（`max_sessions=4`）运行。没有在线 daemon/follow 节点时，追问停留在 `pending_turn_at`；单会话自动交接仍跟踪 [#85](https://github.com/devcxl/agent-mesh/issues/85)，A2A daemon 模式与 Windows live daemon E2E 仍跟踪 [#154](https://github.com/devcxl/agent-mesh/issues/154)。
- **`agent-node setup` 平台与连通性边界（beta.11 起）**：`--system` 仅支持 Linux systemd；macOS/Windows 继续使用既有安装脚本/plist。远程 Hub 的 setup 会生成用户态 WireGuard + 公网 443/TCP WSS 回退配置，但远程真实用户态 WireGuard 握手未在默认 E2E/CI 中实测；`agent-cli` 仍只管理 Hub 侧、不运行节点。
- **桌面端默认只观察节点**：只有显式配置 `AGENT_MESH_NODE_AUTOSTART=1` 与绝对路径 `AGENT_MESH_NODE_BIN` 才会拉起；设置页的本地节点设置会持久化并在自有子进程上热应用，外部节点需手动重启（Restart required）。
- **检查点恢复默认只恢复对话**：beta.10 起默认/发布构建不执行破坏性工作树恢复，不改本地文件或 Git 工作树；破坏性恢复仅 `agentmesh_restore_dev` 开发/CI 能力，[#84](https://github.com/devcxl/agent-mesh/issues/84) 仍开放待后续独立 PR 启用。未解决/损坏 `restore-state` 会隔离受影响工作树并保留 artifact。审批跨节点重启已支持，但 legacy/pre-cutover 审批 fail-closed、需人工核对，且升级需 Hub-first 并避免旧/新节点混跑同一审批暂停会话。
- **发布产物未签名**：macOS 需要右键“打开”，Windows 需要绕过 SmartScreen。
- **部分能力仍是骨架**：可观测性库、离线缓存等已有代码或设计，但运行时接线仍在推进，见[实施路线图](../architecture/roadmap.md)。

## 遇到问题去哪查

| 症状 | 先看 |
|---|---|
| Hub 起不来，提示 TLS 或监听失败 | [自托管指南](../ops/self-hosting.md)的端口与 TLS 小节 |
| 迁移报 RLS 递归（SQLSTATE 54001） | [数据库升级说明](../database/migrations.md) |
| 节点连不上 Hub | [设备执行节点](../architecture/node.md)的 WireGuard 双模接入 |
| 审批收不到通知 | [生产可观测性](../ops/observability.md)与[运维文档](../ops/dr-runbook.md) |

## 下一步

- 想知道每个参数背后的设计 → [核心概念速查](core-concepts.md)
- 想按角色系统阅读 → [阅读地图](reading-map.md)
- 准备上线 → [自托管部署指南](../ops/self-hosting.md)
