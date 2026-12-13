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
| **本地体验** | Go 1.27+、PostgreSQL 16 + pgvector、本机 443/8443 端口可用 | 30~60 分钟 | 下面的“路线 B” |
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

这条路线的目标不是生产可用，而是**在一台电脑上看到 Hub 起来、CLI 能登录**。Windows 建议用 WSL2，macOS/Linux 直接开终端。

### B1. 准备依赖

- **Go 1.27+**（仓库 `go.mod` 要求 1.27.4）
- **PostgreSQL 16+**，并安装 `vector`（pgvector）与 `pg_trgm` 扩展
- **goose v3.30.2**（数据库迁移工具）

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
goose -dir sql/migrations postgres "$DATABASE_URL" up
goose -dir sql/migrations postgres "$DATABASE_URL" version   # 期望输出 16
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

### B5. 用 CLI 登录

```bash
go run ./cmd/agent-cli login \
  --hub http://127.0.0.1:8443 \
  --email you@example.com \
  --password '<Generated Password>'

go run ./cmd/agent-cli me
go run ./cmd/agent-cli workspace list
```

`me` 能打印出用户和工作空间，就说明 Hub、数据库和 CLI 已经串起来了。

### B6. 然后呢？

单机体验到这里就可以停了。要继续跑真正的编码会话，还需要一个**节点**（`agent-node`）和一张**工作树**：

- 先为本机检出目录注册工作树（使用 `node join` 得到的设备 token）：

  ```bash
  export AGENT_MESH_TOKEN="$(jq -r .sessionToken join.json)"
  agent-cli worktree register \
    --name example \
    --path /srv/agent-worktrees/example \
    --branch feat/example \
    --base-branch main \
    --base-sha "$(git -C /srv/agent-worktrees/example rev-parse HEAD)"
  ```

  命令会输出 `Worktree ID`，可用 `agent-cli worktree list` 复查。
- 节点的启动参数至少需要 `--workspace-id`、`--session-id`、`--worktree-id`、`--worktree-dir`；
  `worktree-id` 来自上一步，`session-id` 来自 `StartTaskSession` 的返回值；
- 当前版本**一个节点进程只执行一个会话**，执行完就退出；
- 自动把新会话交给同机节点仍未实现，目前需要按上面的参数手动启动或用 Desktop 监督，跟踪 [#85](https://github.com/devcxl/agent-mesh/issues/85)。

完整的节点入网、WireGuard 配置和多会话限制，见[自托管部署指南](../ops/self-hosting.md)的“Node 入网”一节。

## 路线 C：正式自部署（公网 Hub）

适合：有一台 VPS、一个域名，想让多台设备长期协作。

1. 读[自托管部署指南](../ops/self-hosting.md)，按顺序完成 PostgreSQL、迁移、systemd、WireGuard、TLS；
2. 从 [v0.0.1-beta Release](https://github.com/devcxl/agent-mesh/releases/tag/v0.0.1-beta) 下载对应产物，并用 `SHA256SUMS` 校验；
3. 用 `agent-cli node token` 签发入网令牌，再用 `agent-cli node join` 加入设备；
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

- **节点不是常驻接单进程**：`agent-node` 启动时就要指定会话，执行一次就退出；没有“空闲节点自动领任务”的实现。离线会话会按工作空间/设备并发上限安全排队，但把队列交给在线节点仍是下一步（[#140](https://github.com/devcxl/agent-mesh/issues/140)）。新启动的任务会话会把任务描述作为第一条用户消息持久化；节点仍需要你按 `StartTaskSession` 的返回值手动启动。
- **桌面端不能替你创建节点会话**：默认只观察同机节点，只有显式配置 `AGENT_MESH_NODE_AUTOSTART=1` 与绝对路径 `AGENT_MESH_NODE_BIN` 才会拉起。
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
