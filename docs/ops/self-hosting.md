# 自托管部署指南（v0.0.1-beta）

> 适用版本：**v0.0.1-beta**（当前 beta.17）。数据库 schema 版本 **v27**（迁移 `00001`~`00027`，`00017` 为空号；45 张表 / 41 张 FORCE RLS）。
> 适用范围：单机公网 Hub（Linux VPS）+ PostgreSQL 16/pgvector + WireGuard 星型中继；Node 支持 Linux/macOS/Windows；Desktop 支持 Linux/macOS/Windows。
>
> 本文只覆盖**部署与运维**。架构与协议见 [overview.md](../architecture/overview.md)、[hub.md](../architecture/hub.md)、[node.md](../architecture/node.md)。数据库升级见 [migrations.md](../database/migrations.md)，密钥托管见 [backup-secrets.md](backup-secrets.md)，灾难恢复见 [dr-runbook.md](dr-runbook.md)，观测见 [observability.md](observability.md)。

## 1. 拓扑、端口与前置条件

```text
Desktop/CLI ── HTTPS 443/TCP ──┐
Node ── WireGuard 443/UDP ─────┼── Hub (agent-hub) ── PostgreSQL 16 + pgvector
Node ── HTTP 10.66.0.1:7443 ───┘         │
                                         └── 对象存储（local/S3/R2/MinIO）
```

| 端口/地址 | 协议 | 用途 | 暴露范围 |
|---|---|---|---|
| `443/TCP` | HTTPS / ConnectRPC / SSE / WSS | 登录、入网、Web/PWA、443 弱网回退隧道 | 公网 |
| `443/UDP` | WireGuard | 星型中继，Hub `wg0=10.66.0.1/16`，MTU 1280 | 公网 |
| `10.66.0.1:7443/TCP` | 明文 h2c ConnectRPC | Node 心跳/租约/LLM 代理/流式 Block | 仅 WireGuard 内网 |
| `5432/TCP` | PostgreSQL | 仅本机或私网 | 不暴露公网 |

**Hub 前置条件**：Linux（x86_64/arm64）、root/sudo、PostgreSQL 16 + `vector` + `pg_trgm` 扩展、`wireguard-tools`、`nftables`、`conntrack-tools`（`conntrack`，吊销设备时清理连接跟踪）、可用的 `wg`/`nft`/`conntrack` 命令、公网 443/TCP+UDP、域名与证书（ACME 或自有证书）、Go 1.27+（仅用于安装 goose）。

**Node 前置条件**：Linux/macOS/Windows；出站 443/UDP 与 443/TCP；Linux 需要 `wireguard-tools`；Windows 需要 Wintun（或只用 443/TCP 回退）；目标 worktree 目录可读写。

**Desktop 前置条件**：Linux 需 GTK 3；macOS/Windows 直接运行发布产物。发布产物**未签名/未公证**，首次运行需手动放行（见 §8）。

## 2. 发布产物与校验

从 [v0.0.1-beta Release](https://github.com/devcxl/agent-mesh/releases/tag/v0.0.1-beta) 下载。产物命名固定为 `<bin>_<version>_<os>_<arch>[.exe]`：

| 组件 | 主要产物 |
|---|---|
| Hub | `agent-hub_0.0.1-beta_linux_amd64`、`..._linux_arm64` |
| Node | `agent-node_0.0.1-beta_{linux_amd64,linux_arm64,windows_amd64.exe,darwin_amd64,darwin_arm64}` |
| CLI | `agent-cli_0.0.1-beta_{linux_amd64,windows_amd64.exe,darwin_arm64}` |
| Desktop | `agent-desktop-0.0.1-beta-linux-amd64.tar.gz`、`agent-desktop_0.0.1-beta_amd64.deb`、`agent-desktop-0.0.1-beta-1.x86_64.rpm`、`agent-desktop_0.0.1-beta_windows_amd64.exe`、`agent-desktop_0.0.1-beta_darwin_universal.zip` |
| 校验 | `SHA256SUMS` |

```bash
VERSION=0.0.1-beta
BASE="https://github.com/devcxl/agent-mesh/releases/download/v${VERSION}"
curl -fLO "${BASE}/agent-hub_${VERSION}_linux_amd64"
curl -fLO "${BASE}/agent-cli_${VERSION}_linux_amd64"
curl -fLO "${BASE}/SHA256SUMS"
sha256sum --ignore-missing -c SHA256SUMS
sudo install -m 0755 agent-cli_${VERSION}_linux_amd64 /usr/local/bin/agent-cli
```

`--ignore-missing` 只校验当前目录已下载的文件；任一 mismatch 立即停止，不要继续安装。

## 3. 单机 Hub 快速部署

### 3.1 PostgreSQL 16 + pgvector

以下以 Debian/Ubuntu 为例；RHEL 系用 `dnf install postgresql16-server pgvector_16`，包名按发行版调整。

```bash
sudo apt update
sudo apt install -y postgresql-16 postgresql-16-pgvector postgresql-client-16
sudo systemctl enable --now postgresql
```

创建迁移角色与数据库。`agent_mesh` 是**迁移/运维角色**，需要 `BYPASSRLS` 以满足 00009 的 `SECURITY DEFINER` 助手函数；`agent_mesh_app` 是 Hub 运行角色，必须 `NOSUPERUSER NOBYPASSRLS`，保证 RLS 失效即拒绝（Fail-Closed）。

```bash
sudo -u postgres psql <<'SQL'
CREATE ROLE agent_mesh LOGIN PASSWORD 'REPLACE_MIGRATION_PASSWORD'
  BYPASSRLS NOSUPERUSER NOCREATEDB NOCREATEROLE;
CREATE DATABASE agent_mesh OWNER agent_mesh;
\c agent_mesh
CREATE EXTENSION IF NOT EXISTS vector;
CREATE EXTENSION IF NOT EXISTS pg_trgm;
GRANT ALL ON SCHEMA public TO agent_mesh;
SQL
```

> pgvector 扩展通常需要超级用户创建；先由 `postgres` 建好扩展，再让 `agent_mesh` 执行 goose。迁移 00009 必须由拥有 `BYPASSRLS` 或超级用户的角色执行，否则 RLS 递归会以 SQLSTATE `54001` 复现。

### 3.2 安装 goose 并迁移到 v27

```bash
go install github.com/pressly/goose/v3/cmd/goose@v3.30.2
export PATH="$(go env GOPATH)/bin:$PATH"
goose -version   # 确认 v3.30.2

export MIGRATION_URL='postgres://agent_mesh:REPLACE_MIGRATION_PASSWORD@127.0.0.1:5432/agent_mesh?sslmode=disable'
goose -dir sql/migrations postgres "$MIGRATION_URL" up
goose -dir sql/migrations postgres "$MIGRATION_URL" status
goose -dir sql/migrations postgres "$MIGRATION_URL" version   # 期望 27（schema v27，45 张表 / 41 张 FORCE RLS）
```

> 升级到 v25 在 `00025_workspace_scoped_catalog.sql` 为 `model_providers`/`models` 增加可空 `workspace_id` 与 FORCE RLS，并新增 `global_idempotency_keys`。若 `agent_mesh_app` 角色在迁移前已存在，`00022`/`00023`/`00025` 会条件性授予对应新表 DML；否则请按 §3.2 的 `GRANT ... ON ALL TABLES` 补授权。`00026`（会话心跳 fencing 函数）与 `00027`（用量快照 token 字段修正函数）只替换函数，不新增表或 RLS 变更。

> 迁移文件与部署模板以仓库 `main` 分支为准；v0.0.1-beta tag 内的 systemd 单元含已废弃的 `--wg-*` 标志，本指南的 `deploy/hub-systemd/agent-hub.service` 已修正。迁移只允许前进；不要把 `goose down` 当恢复手段，详见 [migrations.md](../database/migrations.md)。

创建应用角色并授予 CI 同款权限：

```bash
sudo -u postgres psql -d agent_mesh <<'SQL'
CREATE ROLE agent_mesh_app LOGIN PASSWORD 'REPLACE_APP_PASSWORD'
  NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE;
GRANT USAGE ON SCHEMA public TO agent_mesh_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO agent_mesh_app;
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO agent_mesh_app;
GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA public TO agent_mesh_app;
ALTER DEFAULT PRIVILEGES FOR ROLE agent_mesh IN SCHEMA public
  GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO agent_mesh_app;
ALTER DEFAULT PRIVILEGES FOR ROLE agent_mesh IN SCHEMA public
  GRANT USAGE, SELECT ON SEQUENCES TO agent_mesh_app;
ALTER DEFAULT PRIVILEGES FOR ROLE agent_mesh IN SCHEMA public
  GRANT EXECUTE ON FUNCTIONS TO agent_mesh_app;
SQL
```

### 3.3 创建系统用户、目录并安装二进制

```bash
sudo useradd --system --home /var/lib/agent-hub --no-create-home \
  --shell /usr/sbin/nologin agent-hub
sudo install -d -m 0755 -o root -g root /usr/local/bin
sudo install -m 0755 agent-hub_0.0.1-beta_linux_amd64 /usr/local/bin/agent-hub
sudo install -d -m 0700 -o agent-hub -g agent-hub \
  /var/lib/agent-hub /var/lib/agent-mesh
sudo install -d -m 0750 -o root -g agent-hub /etc/agent-mesh
```

安装 systemd 单元与内核参数：

```bash
# 使用 main 分支的修正版单元；v0.0.1-beta tag 内的旧单元含不存在的 --wg-* 标志
sudo install -m 0644 deploy/hub-systemd/agent-hub.service \
  /etc/systemd/system/agent-hub.service
sudo install -m 0644 deploy/hub-systemd/99-agent-mesh.conf \
  /etc/sysctl.d/99-agent-mesh.conf
sudo sysctl --system
```

### 3.4 生成密钥并填写 hub.env

```bash
sudo install -m 0600 -o root -g root \
  deploy/hub-systemd/hub.env.example /etc/agent-mesh/hub.env

openssl rand -hex 32        # AGENT_MESH_JWT_SIGNING_KEY（>=16 字节）
openssl rand -base64 32     # AGENT_MESH_VAULT_KEK（32 字节的 base64）
openssl rand -hex 32        # AGENT_MESH_STORAGE_SIGNING_SECRET（local 存储可选）
sudo editor /etc/agent-mesh/hub.env
sudo chmod 0600 /etc/agent-mesh/hub.env
```

`AGENT_MESH_VAULT_KEK` 必须是 **32 原始字节**：64 位 hex（`openssl rand -hex 32`）或 base64（标准/URL-safe，带/不带 padding 均可）。默认版本标签 `v1`；轮换时把旧 KEK 放到 `AGENT_MESH_VAULT_KEK_PREVIOUS`，必要时用 `AGENT_MESH_VAULT_KEK_PREVIOUS_VERSION` 显式标注旧版本。若启用跨设备 A2A 委派，必须使用独立的 `AGENT_MESH_A2A_TICKET_ED25519_PRIVATE_KEY`（推荐，节点端配对应公钥）或独立 `AGENT_MESH_A2A_TICKET_KEY`，**切勿与 `AGENT_MESH_JWT_SIGNING_KEY` 共用**（见 [a2a-delegation.md](a2a-delegation.md)）。

### 3.5 WireGuard 中继（Hub 侧）

**Hub 进程不创建 `wg0`、也不读取私钥**；它只通过 UAPI/`wg` 增删 Peer、刷新 nftables。先由系统创建接口：

```bash
sudo install -d -m 0700 /etc/wireguard
wg genkey | sudo tee /etc/wireguard/wg0.key | wg pubkey | sudo tee /etc/wireguard/wg0.pub
sudo chmod 600 /etc/wireguard/wg0.key
sudo tee /etc/wireguard/wg0.conf >/dev/null <<EOF
[Interface]
Address = 10.66.0.1/16
ListenPort = 443
PrivateKey = $(sudo cat /etc/wireguard/wg0.key)
MTU = 1280
SaveConfig = false
PostUp = sysctl -p /etc/agent-mesh/wg0.sysctl
EOF
sudo install -m 0644 deploy/hub-systemd/agent-mesh-wg0.sysctl /etc/agent-mesh/wg0.sysctl
sudo systemctl enable --now wg-quick@wg0
sudo sysctl -p /etc/agent-mesh/wg0.sysctl
```

若主机是纯 nftables、`wg-quick` 的 iptables 调用失败，改用等价的内核命令：

```bash
sudo ip link add wg0 type wireguard
sudo ip addr add 10.66.0.1/16 dev wg0
sudo wg setconf wg0 <(printf '[Interface]\nPrivateKey = %s\nListenPort = 443\nMTU = 1280\n' "$(sudo cat /etc/wireguard/wg0.key)")
sudo ip link set dev wg0 mtu 1280 up
sudo sysctl -p /etc/agent-mesh/wg0.sysctl
```

在 `hub.env` 中启用并填入公开值：

```ini
AGENT_MESH_WG_ENABLED=true
AGENT_MESH_WG_INTERFACE=wg0
AGENT_MESH_WG_UAPI_DIR=/run/wireguard
AGENT_MESH_HUB_WG_PUBLIC_KEY=<粘贴 wg pubkey < /etc/wireguard/wg0.key 的输出>
AGENT_MESH_HUB_WG_ENDPOINT=hub.example.com:443
AGENT_MESH_HUB_JOIN_URL=https://hub.example.com
```

防火墙只需放行 `443/tcp` 与 `443/udp`；**不需要**为控制面做 MASQUERADE/NAT。Hub 的 `table inet agent_mesh` 由 `agent-hub` 独占管理：它只新增自己的表，不改动 Docker/UFW/fail2ban 规则；`FORWARD` 默认拒绝，仅放行已注册的 `device_endpoints`，`INPUT` 仅放行 `10.66.0.1:7443`，并拦截来自 `wg0` 的 22/5432/2112/9090/9100。`deploy/hub-systemd/99-agent-mesh.conf` 已开启 `ip_forward`、`rp_filter=2`、`fq`+`bbr` 与 UDP 缓冲。

### 3.6 TLS：ACME 或自有证书

- **ACME**：`AGENT_MESH_ACME_DOMAINS=hub.example.com`、`AGENT_MESH_ACME_EMAIL=ops@example.com`、`AGENT_MESH_ACME_CACHE_DIR=/var/lib/agent-mesh/acme`。内置 ACME **仅支持 TLS-ALPN-01**（复用 443/TCP，不监听 80 端口做 HTTP-01）。要求公网 443/TCP 直达、DNS 指向本机，且**不要**把 Cloudflare 代理打开（TLS-ALPN 会被拦截）。若必须用 HTTP-01，请在前面放一个支持它的反向代理终止 TLS。
- **自有证书**：同时设置 `AGENT_MESH_TLS_CERT` 与 `AGENT_MESH_TLS_KEY`；两者只设一个会启动失败。证书优先于 ACME。
- **开发模式**：`AGENT_MESH_ALLOW_INSECURE_HTTP=true` 才允许公网明文 HTTP；生产禁用。
- 若既无证书/ACME 又未开启不安全 HTTP，Hub 启动时报 `public plane requires TLS cert/key or ACME domains`。

### 3.6b Passkey（WebAuthn）免密码登录（可选）

Passkey 让用户用指纹、面容或硬件安全密钥登录，私钥永远留在用户设备上，Hub 只保存公钥和签名计数器。它是**可选功能**：不配置时 Hub 正常启动，只是 Passkey 相关 RPC 会返回 `FailedPrecondition`；配置错误也只会在日志里告警并保持关闭，不会让 Hub 启动失败。

启用需要三个环境变量（写入 `hub.env` 后重启 `agent-hub`）：

```bash
# 依赖方 ID：只写域名，不带 https:// 和端口，必须等于或高于页面来源的域名。
AGENT_MESH_PASSKEY_RP_ID=hub.example.com
# 展示给用户的名称，默认 Agent Mesh。
AGENT_MESH_PASSKEY_RP_NAME=Agent Mesh
# 允许的来源，逗号分隔；必须与浏览器地址栏中的 origin 完全一致（含 https:// 和端口）。
AGENT_MESH_PASSKEY_ORIGINS=https://hub.example.com
```

要点：

- **必须 HTTPS**：WebAuthn 只在安全上下文可用。只有本机开发允许 `http://localhost` / `http://127.0.0.1`；公网或内网域名请用 HTTPS。
- `AGENT_MESH_PASSKEY_RP_ID` 与 `AGENT_MESH_PASSKEY_ORIGINS` 必须匹配：RP ID 是 origin 的主机名或其父域名（例如 origin `https://hub.example.com` 可用 RP ID `hub.example.com` 或 `example.com`，不能反过来）。
- 反代终止 TLS 时，浏览器里的 origin 仍是外部域名；确保 `AGENT_MESH_PASSKEY_ORIGINS` 填对外域名，而不是内网地址。
- 挑战有效期 5 分钟且**一次性消费**；过期、已使用、RP/Origin 不匹配、未知凭据或凭据属于其他用户都会被拒绝。
- 删除 Passkey 只移除该凭据，不会自动吊销已经签发的 Access/Refresh Token；怀疑设备丢失时，请同时执行“登出所有设备”（`Logout` 的 `revoke_all_family`）。
- 计数器回退（新值非 0 且不大于已存值）会被视为克隆信号并拒绝登录；始终返回 0 的平台认证器不受影响。

**当前实现状态：Web 已接入，桌面端暂未接入**。`proto/auth/v1/auth.proto` 提供 `BeginPasskeyRegistration` / `FinishPasskeyRegistration` / `BeginPasskeyLogin` / `FinishPasskeyLogin` / `ListPasskeys` / `DeletePasskey`。Web 登录页提供“使用 Passkey 登录”，设置页提供注册/删除凭据；浏览器 E2E 用 Chromium 虚拟认证器覆盖了注册与登录（`web/e2e-real/tests/passkey.spec.mjs`）。桌面端目前没有原生 Passkey 注册入口，仍使用本地密码登录；这是已知限制，跟踪于 [`v0.0.1-beta.7` 验收矩阵](../dev/architecture/acceptance-matrix.md)。

### 3.6c Web Push VAPID 持久密钥

Web Push 需要一个稳定的 P-256 密钥对；Hub 只保存私钥并对外暴露公钥。未配置时 Alerts 按钮会提示未启用，或（仅开发环境）在 `AGENT_MESH_VAPID_ALLOW_EPHEMERAL=true` 时生成重启即失效的临时密钥。

```bash
# 1) 生成 P-256 私钥（不要在服务器外传输私钥）
openssl ecparam -name prime256v1 -genkey -noout -out /etc/agent-mesh/vapid.pem
chmod 600 /etc/agent-mesh/vapid.pem
# 2) 提取 32 字节私钥标量（64 位 hex）
VAPID_HEX=$(openssl ec -in /etc/agent-mesh/vapid.pem -text -noout 2>/dev/null \
  | awk '/priv:/{f=1;next}/pub:/{f=0}f' | tr -d ' :\n')
# 3) 写入 hub.env（只写私钥；公钥由 Hub 推导）
echo "AGENT_MESH_VAPID_PRIVATE_KEY=${VAPID_HEX}" | sudo tee -a /etc/agent-mesh/hub.env >/dev/null
sudo systemctl restart agent-hub
```

验证：`https://<hub>/config.json` 的 `vapidPublicKey` 是 base64url 编码且长度 > 80；`/readyz` 仍返回 200；浏览器设置页的 Alerts/Web Push 可以订阅并收到测试通知。`AGENT_MESH_VAPID_PUBLIC_KEY` 可选，设置时必须与推导值一致。私钥不得写进仓库、日志或发布产物。

### 3.7 Bootstrap、启动与验收

```bash
# bootstrap 使用迁移/运维角色；serve 使用 agent_mesh_app
sudo -u agent-hub env \
  DATABASE_URL='postgres://agent_mesh:REPLACE_MIGRATION_PASSWORD@127.0.0.1:5432/agent_mesh?sslmode=disable' \
  /usr/local/bin/agent-hub bootstrap \
  --owner-email owner@example.com --owner-name Owner \
  --workspace-name Personal --json | sudo tee /root/bootstrap.json
```

保存输出中的 `GeneratedPassword` 与 `EnrollmentToken`。如需自定密码，加 `--owner-password '...'`；省略时生成并打印。bootstrap 是幂等的；已有 owner 时用 `--force-new-token` 重新签发入网令牌。

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now agent-hub
sudo systemctl status agent-hub --no-pager
curl -fsS http://10.66.0.1:7443/healthz          # 内网平面
curl -fsS https://hub.example.com/healthz        # 公网平面
journalctl -u agent-hub -n 50 --no-pager
```

CLI 验收（CLI 走公网 443）：

```bash
agent-cli login \
  --hub https://hub.example.com --email owner@example.com --password 'REPLACE_PASSWORD'
agent-cli me
```

`GET /healthz` 在两个平面都返回 `{"status":"ok"}`；`me` 应打印用户与 workspace membership。CLI 只接受命令行密码；为避免 shell history 泄露，可先 `read -rs PASSWORD` 再用 `--password "$PASSWORD"`。

### 3.8 外部身份登录（OIDC）

Hub 内置生产可用的 OIDC 登录：启动时按 issuer 做一次发现（discovery），运行期用 go-oidc 的远程 JWKS 校验证书签名并自动跟随密钥轮换。**不配置即关闭**；配置不完整时 Hub 会拒绝启动（fail closed），不会出现“半开”状态。

#### 3.8.1 环境变量

| 变量 | 必填 | 说明 |
|---|---|---|
| `AGENT_MESH_OIDC_ISSUER` | 启用时必填 | 提供方 issuer，例如 `https://keycloak.example.com/realms/corp` 或 `https://accounts.google.com` |
| `AGENT_MESH_OIDC_CLIENT_ID` | 启用时必填 | OIDC 客户端 ID |
| `AGENT_MESH_OIDC_CLIENT_SECRET` | 可选 | 机密客户端做授权码交换时需要；公共客户端可留空 |
| `AGENT_MESH_OIDC_AUDIENCE` | 可选 | 校验 ID token `aud`，默认等于 client ID |
| `AGENT_MESH_OIDC_REDIRECT_URL` | 授权码流程必填 | 已在提供方登记的 redirect URI |
| `AGENT_MESH_OIDC_SCOPES` | 可选 | 默认 `openid,email,profile`，逗号或空格分隔，始终包含 `openid` |
| `AGENT_MESH_OIDC_PROVIDER_ALIAS` | 可选 | 客户端可传入的 provider 别名，默认取 issuer 主机名（小写） |
| `AGENT_MESH_OIDC_DISPLAY_NAME` | 可选 | 展示用名称（预留给 UI） |
| `AGENT_MESH_OIDC_DISCOVERY_TIMEOUT` | 可选 | 启动发现超时，默认 `10s`，必须是正时长 |

最小可用配置（只验证 ID token）：

```ini
AGENT_MESH_OIDC_ISSUER=https://id.example.com/realms/corp
AGENT_MESH_OIDC_CLIENT_ID=agent-mesh
```

启用授权码交换时再补：

```ini
AGENT_MESH_OIDC_CLIENT_SECRET=REPLACE_CLIENT_SECRET
AGENT_MESH_OIDC_REDIRECT_URL=https://hub.example.com/auth/oidc/callback
```

> **失败闭合**：只设置其中一部分（例如只有 `CLIENT_SECRET` 或只有 `SCOPES`）会得到类似 `OIDC is partially configured: AGENT_MESH_OIDC_ISSUER and AGENT_MESH_OIDC_CLIENT_ID must both be set` 的启动错误。要么把 issuer 与 client id 都配上，要么把所有 `AGENT_MESH_OIDC_*` 全部清空以彻底关闭。

#### 3.8.2 Keycloak 示例

Keycloak 侧：新建 OIDC Client，`Client authentication` 打开（机密客户端），启用 `Standard flow`，`Valid redirect URIs` 填 Hub 的 redirect URI，并确保 `email`、`email_verified` 映射到 token（内置 `email` mapper 默认会带；自定义 mapper 时务必保留 `email_verified`）。

```ini
AGENT_MESH_OIDC_ISSUER=https://keycloak.example.com/realms/corp
AGENT_MESH_OIDC_CLIENT_ID=agent-mesh
AGENT_MESH_OIDC_CLIENT_SECRET=REPLACE_CLIENT_SECRET
AGENT_MESH_OIDC_REDIRECT_URL=https://hub.example.com/auth/oidc/callback
AGENT_MESH_OIDC_PROVIDER_ALIAS=keycloak
AGENT_MESH_OIDC_SCOPES=openid,email,profile
```

#### 3.8.3 Google 示例

Google Cloud Console → APIs & Services → Credentials → OAuth client ID（Web application）：

- `Authorized redirect URIs` 填 `https://hub.example.com/auth/oidc/callback`（Google 要求 https；仅 localhost 例外）。
- Issuer 固定为 `https://accounts.google.com`。

```ini
AGENT_MESH_OIDC_ISSUER=https://accounts.google.com
AGENT_MESH_OIDC_CLIENT_ID=REPLACE.apps.googleusercontent.com
AGENT_MESH_OIDC_CLIENT_SECRET=REPLACE_CLIENT_SECRET
AGENT_MESH_OIDC_REDIRECT_URL=https://hub.example.com/auth/oidc/callback
AGENT_MESH_OIDC_PROVIDER_ALIAS=google
AGENT_MESH_OIDC_SCOPES=openid,email,profile
```

#### 3.8.4 两种登录流程

`LoginOIDC` 接收且只接收一种凭据，同时传两种或都不传都会被拒绝：

1. **ID token 直传**：请求带 `id_token` 时，Hub 直接校验签名、`iss`、`aud`、`exp` 与 `sub`。
2. **授权码交换**：请求带 `authorization_code` 时，Hub 用 `redirect_uri` 到 token endpoint 交换，再校验返回的 `id_token`。
   - 若配置了 `AGENT_MESH_OIDC_REDIRECT_URL`，请求里的 `redirect_uri` 必须与之一致（省略则使用配置值）。
   - 未配置 redirect URL 时，只能由请求提供，否则报错。

请求中的 `provider` 可以为空（单提供方部署推荐）；非空时必须等于 `AGENT_MESH_OIDC_PROVIDER_ALIAS`，否则按未知提供方拒绝。

#### 3.8.5 账号映射与安全规则

- **映射键**：`auth_provider='oidc'` + `external_subject='<alias>:<sub>'`。同一 `sub` 重复登录会复用同一本地用户；换提供方或换 alias 视为不同身份。
- **不按邮箱自动关联**：首次登录会新建 `member` 用户；如果该邮箱已属于本地账号或其他提供方，登录会被拒绝（`email is already registered with another authentication provider`），避免未验证邮箱劫持既有账号。
- **强制已验证邮箱**：ID token 必须包含非空 `sub` 与 `email`，且 `email_verified=true`（同时兼容 JSON 布尔值与 `"true"`/`"1"` 字符串）。缺失或为假一律拒绝，绝不信任未验证邮箱。
- Hub 只校验 issuer/audience/expiry/signature；**不会**记录 token、client secret 或授权码。JWKS 由 go-oidc 缓存并在遇到未知 `kid` 时刷新。
- **生产必须使用 https issuer**；`http` 仅用于本机测试。
- **PKCE**：强烈建议客户端采用授权码 + PKCE。当前 `LoginOIDC` 请求协议没有 `code_verifier` 字段，Hub 侧无法代传 PKCE；公共客户端优先使用客户端已取得的 ID token 直传流程，或改用机密客户端。

#### 3.8.6 关闭 OIDC

删除或注释掉 `hub.env` 中所有 `AGENT_MESH_OIDC_*` 变量后重启 Hub。没有 verifier 时 `LoginOIDC` 返回 `Unimplemented`（`ErrOIDCNotConfigured`），本地账号登录不受影响。

## 4. Node 入网

> **推荐主路径**：使用 `agent-node setup` 一键完成登录/入网/生成 WG 密钥/注册 worktree/写配置/启动 daemon（见 §4.0）。下面的 §4.1–§4.6 保留为**手动/高级路径**与平台安装脚本回退；`agent-cli node token/join`、`agent-cli worktree register/list` 保持不变，`agent-cli` 只做 Hub 侧管理，不运行节点。

### 4.0 推荐：`agent-node setup` 一键入网

在目标 Node 上执行（`agent-node` 是独立二进制，不与 `agent-cli` 合并）：

```bash
# 交互式：提示邮箱，密码无回显且只存内存；唯一 workspace 自动选择
agent-node setup --hub https://hub.example.com

# 本地开发 Hub（loopback 明文 HTTP 仅开发用，会打印警告；不启用 WireGuard）
agent-node setup --hub http://127.0.0.1:8443 --internal-url http://127.0.0.1:7443

# 非交互/CI：跳过登录与创建入网令牌；只写配置不启动
agent-node setup --hub https://hub.example.com --enroll-token '<ENROLLMENT_TOKEN>' --no-run

# Linux systemd（sudo 安装二进制/配置/unit，enable 并启动；--no-run 时不启动）
sudo agent-node setup --hub https://hub.example.com --system
```

流程与行为：

1. **登录/入网**：登录 Hub（`--email` 可只提示密码），选择 workspace（`--workspace`，唯一时自动选择；非交互多 workspace 会报错提示），创建短时效 `worker_node` 入网令牌，调用 `JoinMesh` 加入设备。`--enroll-token` 跳过登录和令牌创建；`--force-rejoin` 强制重新登录/入网。
2. **密钥与配置**：生成与 `wg genkey`/`wg pubkey` 兼容的 X25519 密钥对；写非密钥配置（0600，原子替换）与独立 0600 `node.token`/`node.key`（配置只存路径）。密码、入网令牌、设备会话令牌和 WG 私钥不写入配置、日志或终端输出；setup 只打印文件位置。
3. **Worktree**：默认自动检测当前目录的 Git 根；`--worktree PATH` 可重复；`--no-worktree` 跳过。推导 branch、base branch（`--base-branch` 可覆盖）与 `HEAD` SHA，只读 Git 命令，不改/不 checkout 文件；通过设备令牌调用 `RegisterWorktree`。也可继续用 `agent-cli worktree register/list` 补充/查看。
4. **连通性自动选择**：
   - Loopback Hub（`localhost`/`127.0.0.1`/`::1`）：运行时默认 `http://127.0.0.1:7443`（`--internal-url` 覆盖），不启用 WireGuard；明文 HTTP 仅本地开发并打印警告。
   - 远程 Hub：`--hub` 必须 `https://`；使用 JoinMesh 返回的 WG 参数，配置 `wg_enabled=true`（进程内用户态隧道，无需 root/TUN/系统 WireGuard），内部 URL 默认 `http://10.66.0.1:7443`（由 mesh CIDR 推导），公网 Hub origin 作为 443/TCP WSS 回退（`fallback_url`）。setup 会先经用户态隧道验证内网 RPC 再注册 worktree。
5. **配置优先级**：显式 CLI flag > 环境变量 > 配置文件 > 默认值。配置默认 `~/.config/agent-mesh/node.json`；相对路径按配置文件目录解析。`agent-node` 无参数或仅 `--config PATH` 时按配置运行；setup 默认写 `daemon=true`、`max_sessions=4`，非 `--no-run` 时前台启动常驻 daemon。既有单会话/`--follow`/`--daemon` 与全部旧 flag/env 用法保持兼容。
6. **幂等重跑**：存在有效设备令牌+配置+key 时，setup 通过内网 RPC 验证并复用现有设备令牌/密钥（不重复创建设备、不递增 token version），只补充/更新 worktree；令牌过期/被撤销时重新登录或重新入网；显式 `--enroll-token` 总是使用该令牌。
7. **`--system`（Linux systemd）**：通过 `sudo` 调用时以 `$SUDO_USER` 作为服务 `User=`/主组，保留 `ProtectSystem=strict`/`NoNewPrivileges`/`PrivateTmp` 等加固；`ReadWritePaths` 自动包含状态/运行目录及所有已注册 worktree 路径（含空格/引号/% 的转义）。安装当前二进制到 `/usr/local/bin/agent-node`，配置/令牌/私钥写入 `/etc/agent-node/`（config 非密钥 0600、token/key 0600 归服务用户），状态目录 `/var/lib/agent-node`、运行目录 `/run/agent-node`，写入 `/etc/systemd/system/agent-node.service`（已有且内容不同会备份为 `.bak`），执行 `daemon-reload`、`enable`，非 `--no-run` 时重启并校验 active。纯 root 且无 `SUDO_USER` 时回退专用账号 `agent-mesh-node` 并提示 worktree 权限；非 Linux 平台 `--system` 返回明确不支持信息（Windows/macOS 继续用 §4.6 的安装包/脚本）。
8. **验证与诊断**：

```bash
agent-node --config /etc/agent-node/node.json     # systemd 单元等价命令（默认读取配置）
agent-node status --config /etc/agent-node/node.json [--json]
agent-node doctor --config /etc/agent-node/node.json [--json]
```

`status` 读取配置/本地服务令牌/socket 并调用本地 `/v1/status`（UDS 或 Windows Named Pipe）。`doctor` 检查配置/令牌/WG 密钥权限与秘密字段、设备令牌过期时间、WG 参数、worktree/Git、Hub `/healthz` 与设备鉴权 RPC、bwrap/userns（Linux）/Seatbelt（macOS）/AppContainer+Job Objects（Windows）、`restore-state` 隔离状态，以及系统配置下的 `agent-node.service` 状态；可操作失败返回非零且不输出密钥。

### 4.1 签发入网令牌并生成节点密钥

在已登录的 CLI 上：

```bash
agent-cli node token --role worker_node \
  --workspaces <WORKSPACE_UUID> --ttl 24h --note node-a
```

在目标 Node 上生成密钥（私钥永不离开节点）：

```bash
wg genkey | tee node.key | wg pubkey > node.pub
chmod 600 node.key
```

### 4.2 加入 Mesh 并保存设备令牌

```bash
agent-cli node join --hub https://hub.example.com \
  --enroll-token '<ENROLLMENT_TOKEN>' \
  --wg-public-key "$(cat node.pub)" \
  --type server_node --name node-a --json | tee join.json
chmod 600 join.json   # 含 sessionToken，按密钥对待
```

返回字段的含义：

| 字段 | 用途 |
|---|---|
| `deviceId` | 设备 UUID；后续 `node revoke/grant/ungrant` 使用 |
| `assignedIp` | 节点 WireGuard 地址（如 `10.66.0.2`） |
| `sessionToken` | 设备 JWT；写入 Node 的 `AGENT_MESH_TOKEN_FILE`，作为 `AGENT_MESH_TOKEN` 使用 |
| `hubPublicKey` / `hubEndpoint` | Node 的 WireGuard `[Peer]` 配置 |
| `aclRole` / `workspaceIds` | 授权角色与预授权工作空间 |

> `agent-cli node join` 的普通输出只打印摘要；**必须加 `--json`** 才能拿到 `sessionToken`。该令牌是设备 JWT（`typ=device`），过期或设备被 revoke 后需重新 join。

### 4.3 Node 的 WireGuard 数据面与 443/TCP 回退

Node 有两条互斥的数据面路径：

1. **宿主机 OS WireGuard（默认推荐）**：由宿主机 `wg-quick@wg0` 维护内核 WireGuard 网卡，`agent-node` 不建隧道（不传 `--wg-enabled`），直接用 `AGENT_MESH_HUB_URL=http://10.66.0.1:7443`。宿主机上其他程序也能直接访问 `10.66.0.x`。
2. **进程内用户态隧道（`--wg-enabled`）**：适用于容器、无 root、无 TUN 设备或无法安装系统 WireGuard 的环境。`agent-node` 用 `wireguard-go` 完成 Noise 握手与加解密，用 `gVisor netstack` 终止 TCP，Hub 的全部 ConnectRPC（含流式与会话/回退探测）都从该隧道发出，**不会回退到宿主网络**。

#### 方式一：宿主机 OS WireGuard

用 `join.json` 写 `/etc/wireguard/wg0.conf`：

```ini
[Interface]
PrivateKey = <node.key 内容>
Address = <assignedIp>/32
MTU = 1280

[Peer]
PublicKey = <hubPublicKey>
Endpoint = <hubEndpoint>
AllowedIPs = 10.66.0.0/16
PersistentKeepalive = 25
```

`wg-quick up wg0` 后，Node 用 `AGENT_MESH_HUB_URL=http://10.66.0.1:7443` 访问内网平面。

#### 方式二：进程内用户态隧道（`--wg-enabled`）

所需材料来自 `join.json` 与上文生成的节点私钥：

| flag | 环境变量 | 值 |
|---|---|---|
| `--wg-enabled` | 无（必须显式传 flag；`agent-node` 不读取 `AGENT_MESH_WG_ENABLED`） | 开启用户态隧道 |
| `--wg-private-key` | `AGENT_MESH_WG_PRIVATE_KEY` | `node.key` 内容（base64，永不离开节点） |
| `--wg-hub-public-key` | `AGENT_MESH_WG_HUB_PUBLIC_KEY` | `join.json` 的 `hubPublicKey` |
| `--wg-hub-endpoint` | `AGENT_MESH_WG_HUB_ENDPOINT` | `join.json` 的 `hubEndpoint`（`host:port`，UDP 443） |
| `--wg-assigned-ip` | `AGENT_MESH_WG_ASSIGNED_IP` | `join.json` 的 `assignedIp`（如 `10.66.0.2`） |
| `--wg-mesh-cidr` | `AGENT_MESH_WG_MESH_CIDR` | 默认 `10.66.0.0/16`，与 Hub 一致 |
| `--wg-interface` | `AGENT_MESH_WG_INTERFACE` | 仅用于日志/诊断的接口名（用户态设备没有系统网卡） |

用户态隧道的行为与要求：

- **无需 root / TUN / 系统 WireGuard**；只需能出站访问 Hub 的 UDP 443。
- **MTU 固定 1280**，`PersistentKeepalive = 25` 秒；只路由 `10.66.0.0/16`，不劫持公网流量。
- **fail closed**：缺少任一材料、密钥非法、或 `15s` 内未完成首次握手时，进程直接报错退出，不会静默改走宿主网络。错误信息会提示检查 UDP 443、Hub 公钥与 assigned IP。
- **Hub 地址重解析**：`hubEndpoint` 是域名时，每 30 秒在宿主机解析一次（仅用于解析；隧道包仍走用户态设备），解析结果变化会立即改写 live peer endpoint，无需重启。
- 私钥与 PSK 不写入日志；wireguard-go 的设备日志已静音。
- 用户态设备不会出现在 `wg show` / `ip link` 中，诊断请查看 `agent-node` 启动错误与 `journalctl -u agent-node`。
- 已知限制：`/v1/status` 的 `wg_handshake_at` 通过 `wg show <iface> latest-handshakes` 采样；用户态模式没有系统网卡，因此该字段在该模式下**始终为空**，不代表隧道失败。隧道是否可用看 Hub RPC 是否成功、以及启动时首次握手是否通过。

内网平面仍是**明文 h2c**，两种方式都必须用 `http://10.66.0.1:7443`；`https://10.66.0.1:7443` 会握手失败。

弱网 / UDP 被封锁时设置 `AGENT_MESH_FALLBACK_URL=https://hub.example.com`：Node 探测直连健康度，连续失败后自动切到 Hub 公网 443/TCP 的 `/v1/node/tunnel` WSS 隧道；恢复后切回。需要出站 443/TCP 与有效证书。

### 4.4 安装 Node 二进制与配置（手动/高级回退）

```bash
VERSION=0.0.1-beta
BASE="https://github.com/devcxl/agent-mesh/releases/download/v${VERSION}"
curl -fLO "${BASE}/agent-node_${VERSION}_linux_amd64"
curl -fLO "${BASE}/SHA256SUMS"
sha256sum --ignore-missing -c SHA256SUMS
sudo ./deploy/node-install/install-linux.sh ./agent-node_${VERSION}_linux_amd64
```

> 脚本**只 `systemctl enable`，不会立即启动**：此时 `node.env` 仍是占位 UUID、token
> 也为空，直接启动会进入 5s 一次的崩溃循环。先完成下面的配置，再
> `systemctl daemon-reload && systemctl start agent-node`。脚本还会检查 token 文件必须
> 是 `0600` 且属于服务账号，并在检测到“禁用了非特权 user namespace”时警告 bwrap 沙箱
> 可能不可用（`agent-node.service` 不带 `MemoryDenyWriteExecute`，不会破坏 JIT/FFI）。

安装脚本会创建 `agent-mesh-node` 用户、`/etc/agent-node`、`/var/lib/agent-node`、`/run/agent-node`、systemd 单元与初始 `node.env`。然后：

```bash
sudo install -m 0600 -o agent-mesh-node -g agent-mesh-node /dev/null /etc/agent-node/token
sudo sh -c 'jq -r .sessionToken join.json > /etc/agent-node/token'
sudo chown agent-mesh-node:agent-mesh-node /etc/agent-node/token
# agent-node 目前不强制校验权限位；请务必保持 0600，避免同机其他用户读取设备 token。
sudo chmod 0600 /etc/agent-node/token
sudo install -m 0640 -o root -g agent-mesh-node \
  deploy/node-install/node.env.example /etc/agent-node/node.env
sudo editor /etc/agent-node/node.env   # 填 workspace/session/worktree 与路径
sudo install -d -m 0750 -o agent-mesh-node -g agent-mesh-node /srv/agent-worktrees/example

# worktree 必须显式加入 ReadWritePaths（按实际路径修改）
sudo install -d -m 0755 /etc/systemd/system/agent-node.service.d
sudo tee /etc/systemd/system/agent-node.service.d/override.conf >/dev/null <<'EOF'
[Service]
ReadWritePaths=/srv/agent-worktrees/example
EOF
sudo systemctl daemon-reload
sudo systemctl restart agent-node
```

`node.env` 的关键项见 [deploy/node-install/node.env.example](../../deploy/node-install/node.env.example)：`AGENT_MESH_HUB_URL=http://10.66.0.1:7443`、`AGENT_MESH_TOKEN_FILE=/etc/agent-node/token`、三个必填 UUID、`AGENT_MESH_WORKTREE_DIR`、`AGENT_MESH_FALLBACK_URL`、A2A 与 AppContainer 开关。

> `WORKTREE_ID` 先通过 `agent-cli worktree register --name ... --path ... --branch ... --base-sha "$(git rev-parse HEAD)"` 注册取得（使用 `node join` 的设备 token）；`SESSION_ID` 来自 `StartTaskSession` 的返回值。两者都必须是 Hub 中真实存在的记录，不能随意填占位 UUID；`WORKTREE_DIR` 必须是该 worktree 在本机的实际路径，且与注册的 `--path` 一致。

### 4.5 **运行方式：默认单轮，`--follow` 多轮**

默认启动仍要求 `WORKSPACE_ID`、`SESSION_ID`、`WORKTREE_ID`、`WORKTREE_DIR`，执行**一次** `RunTurn` + `SessionFinish(completed)` 后以 0 退出。

加 `--follow`（或 `AGENT_MESH_FOLLOW=1`）后，进程会保持同一个会话的交互链路：第一轮结束后调用 `SessionTurnEnd` 把会话停在 `waiting_input` 并释放 worktree lease；空闲期间停止 session/lease 心跳、不持有 Hub lease，但保留进程与本地 worktree flock。之后通过 `WaitForTurn` 等待 `AppendUserMessage` 排队的下一轮，重新 acquire 新 epoch 并继续同一 transcript；收到 `CloseSession` 后以 0 退出。`--max-turns=N`（`AGENT_MESH_MAX_TURNS`）在 N 轮后停在 `waiting_input`，不终止会话。默认（不加 `--follow`）行为与旧版本完全一致。

### 4.5.1 **常驻多会话 daemon（推荐用于自动接单）**

> 使用 `agent-node setup` 时已自动生成 daemon 配置并以 `agent-node --config <config>` 运行；下面保留手工配置方式。

`agent-node --daemon`（或 `AGENT_MESH_DAEMON=1`）是面向单台设备的多会话工作者，**不需要**预配置 `SESSION_ID`/`WORKTREE_ID`/`WORKSPACE_ID`：

```bash
agent-node --daemon --max-sessions 4 \
  --hub-url http://10.66.0.1:7443 \
  --token-file /etc/agent-node/token \
  --state-dir /var/lib/agent-node
```

- 进程持有 `<state-dir>/locks/daemon.lock`（未配置 device id 时）或按设备隔离的 `<state-dir>/locks/daemon-<scope>.lock`（设置 `--device-id` / `AGENT_MESH_DEVICE_ID` 时）；同一 state dir + 设备只能有一个 daemon。本地服务 socket/token 使用 daemon 专用路径（默认 `agent-node-daemon.sock`、`local-service-daemon.token`；指定 device id 时为设备作用域的 `local-service-daemon-<scope>.token` 与默认 daemon socket），可安全回收过期的 PID 锁/token/陈旧 socket，但拒绝抢占仍由存活进程服务的 socket。
- 通过内部 RPC `WaitForWork` 长轮询本设备的 `queued` 任务会话和 `waiting_input + pending_turn` 追问；拿到工作后按 `worktree_path` 建每 worker 的工具/MCP/policy，执行**一轮**，成功调用 `SessionTurnEnd` 把会话停回 `waiting_input` 并释放 lease，失败调用 `SessionFinish(failed|aborted)`。成功回合不会终止会话，后续追问可继续。每次发现都会带上本地活跃会话 `exclude_session_ids` 与活跃/忙碌工作树 `exclude_worktree_ids`；审批暂停期间节点每 5s 通过 `SessionHeartbeat(approval_batch_id=...)` 续期短 TTL `approval_waiters`（TTL 15s），崩溃后自动过期并恢复为 `APPROVAL_RESUME`；跨节点重启的审批恢复与 Hub 权威执行声明见 §6.1。
- `--max-sessions`（`AGENT_MESH_MAX_SESSIONS`，默认 4，范围 1–64）限制本机并发；Hub 仍按 workspace/device 的 `max_concurrent_sessions` 做准入。worktree 忙、容量已满、claim 竞争等属于“稍后重试”，不会把会话判死。
- daemon 必须能访问所有 worktree 的本地路径；token 是设备级。SIGTERM 会停止发现、取消 worker、释放 lease/lock 后退出，可直接由 systemd 管理并重启。
- `--daemon` 与 `--session-id`/`--follow` 互斥；入站 A2A（`--a2a-listen`）在 daemon 模式下会记录 warning 并跳过（[#154](https://github.com/devcxl/agent-mesh/issues/154) 剩余项），需要 A2A 时另起单会话节点。
- `/v1/status` 保持 `/healthz` + Bearer token 约定，但返回 daemon 聚合状态（`state`、`max_sessions`、`active_sessions`、`sessions[]`、`last_error`）。若默认构建的 `<state-dir>/restore-state` 存在未解决/损坏恢复记录，daemon 会隔离受影响工作树（不 claim/lease/执行；健康工作树继续），并在 `last_error`/会话状态显示 `quarantined`，详见 §6.1 恢复收敛。
- 同一台机器运行多个设备/daemon 时，为每个设备设置不同的 `AGENT_MESH_DEVICE_ID`（或 `--device-id`）以隔离 daemon 锁、token 与默认 socket；桌面端显式 device id 会使用 `<data-dir>/devices/<scope>/` 独立状态目录。
- 若要避免 daemon 重复认领受限或历史审批，按 §6.1 的 Hub-first 顺序升级：先迁移并升级 Hub，再排空旧节点后升级节点。

systemd 示例（替代单会话模板）：

```ini
[Service]
ExecStart=/usr/local/bin/agent-node --daemon --max-sessions 4
EnvironmentFile=/etc/agent-node/node.env
Restart=on-failure
RestartSec=5
```

其中 `node.env` 只需 `AGENT_MESH_HUB_URL`、`AGENT_MESH_TOKEN_FILE`、可选的 `AGENT_MESH_STATE_DIR`/`AGENT_MESH_WORKTREE_DIR`、fallback 与 AppContainer 开关；不再需要三个 UUID。

单会话模式仍保留：

1. **Desktop 监督**：`AGENT_MESH_NODE_AUTOSTART=1`、`AGENT_MESH_NODE_BIN=/usr/local/bin/agent-node`、`AGENT_MESH_NODE_ARGS="--workspace-id ... --session-id ... --worktree-id ... --worktree-dir ..."`；需要多轮交互时加 `--follow`。
2. **每会话 unit 实例**：`agent-node@.service` 用 `%i` 注入 session ID，由外部调度器启动。
3. **一次性 CLI/容器**：为每个会话准备 worktree/token，执行一次 `agent-node` 并回收。

**Desktop 监督**：`v0.0.1-beta.9` 起桌面端可以监督常驻 daemon 并展示 queued/reused 状态；`v0.0.1-beta.10` 起本地节点设置（`autostart`、`mode` single/daemon、`max_sessions`）持久化到 `<data-dir>/node-settings.json`（0600，原子写入，无密钥），优先级 **CLI flag > 环境变量 > 持久化文件 > 默认值**。桌面自有子进程修改 mode/max-sessions 会按现有健康/退避规则热应用重启；外部启动的节点绝不被停止或遮蔽，设置不一致时显示明确的 **Restart required** 横幅，待下次启动/外部节点退出后生效；崩溃循环需连续健康达到 `StableHealth`（默认 30s）才重置退避计数。daemon 本身仍不创建 worktree/session，只领取 Hub 已排队的任务与追问。

工作树注册/查询已经可用（`agent-cli worktree register|list`）；同机单会话自动交接仍在 [#85](https://github.com/devcxl/agent-mesh/issues/85) 跟踪。

### 4.6 Windows / macOS 补充

- **非 Linux 的 `--system`**：`agent-node setup --system` 仅支持 Linux systemd；macOS/Windows 使用本节安装脚本/plist（不带 `--system` 的 setup 仍可写配置并前台运行 daemon）。
- **Windows**：`agent-node_0.0.1-beta_windows_amd64.exe` + `install-windows.ps1`（管理员 PowerShell）。
  - **原生服务（P1-38）**：`agent-node.exe --run-service` 通过 `golang.org/x/sys/windows/svc` 实现 SCM 协议；安装器用 `New-Service` 注册真正的 Win32 服务（`agent-mesh-node`，自动启动），不再是开机计划任务，也不会再出现 Error 1053。普通控制台运行不需要 SCM，只有带 `--run-service` 时才会进入服务模式。
  - **账号**：默认以低权限内置账号 `NT AUTHORITY\LocalService`（SID `S-1-5-19`）运行，**不使用 LocalSystem**。内置服务账号已具备“作为服务登录”权限；若改成自定义账号，必须自行在 `secpol.msc → 本地策略 → 用户权限分配 → 作为服务登录` 授权，否则 `sc start` 会报 1069，安装器会给出明确提示。
  - **服务语义**：默认一次服务启动执行一个 agent-node turn 后正常退出；加 `--follow` 时同一服务进程会驻留等待该会话的后续轮次（`waiting_input` 空闲期不持有 lease），`CloseSession` 或 `--max-turns` 到达后正常退出；加 `--daemon` 时服务作为常驻多会话 worker 自动领取本设备的 queued 任务与追问（见 §4.5.1），崩溃由 SCM 恢复策略（`sc failure`）重试。
  - **权限与 token**：安装器只授予服务账号所需目录权限（InstallDir/ConfigDir 读执行、StateDir/WorktreeDir 修改），并使用通用 SID 形式（`*S-1-5-18`、`*S-1-5-32-544`、`*S-1-5-19`）调用 `icacls`，避免非英文系统组名失败；每个原生命令后都检查 `$LASTEXITCODE`。token 文件 ACL 关闭继承，仅 SYSTEM、Administrators 与服务账号（只读），安装后立即校验。
  - **Named Pipe（P1-24）**：本地服务使用 `go-winio`，DACL 仅授予当前进程用户 SID（服务模式下即服务账号 SID），并启用 `PIPE_REJECT_REMOTE_CLIENTS` 与重叠/异步 I/O；连接时还会校验客户端进程 token 的用户 SID。其他本地用户和远程 SMB 客户端无法访问。**注意**：因此本地客户端必须与 agent-node 运行在同一账号下；服务以 LocalService 运行时，普通交互式桌面用户不能直接打开该 pipe（这是有意的隔离，不是缺陷）。
  - **Shell 行为**：`bash` 工具在 Windows 上使用 `cmd.exe /c <command>`（不是 `sh -c`），语义与 POSIX shell 不同；默认超时 120s，调用方可指定但上限 600s，不存在无界子进程。
  - **AppContainer（P1-24）**：每个 worktree 使用按路径哈希派生的独立 AppContainer profile/SID，不再所有 worktree 共用一个 SID；worktree 与独立的 per-profile 临时目录只授予该 SID。`Registry.Close` 时执行 `icacls /remove ... /T` 撤销本进程添加的 ACL 并删除 profile；并发调用通过引用计数共享。进程被强杀时可能残留 ACL/profile，下一次正常关闭会清理，也可手工用 `icacls <path> /remove *<SID> /T` 清理。
  - **Wintun / 回退**：需要 Wintun 才能用 443/UDP 直连；没有 Wintun 时仍可通过 `-FallbackURL https://hub.example.com` 走 443/TCP（不需要高权限）。直连需要创建适配器时要提权；不要仅为 Wintun 就把整个 Node 跑成 LocalSystem，否则模型驱动的工具会继承本机管理员权限。
  - **服务账号与沙箱的取舍**：LocalService 是低权限账号，若它无权创建 AppContainer profile，`auto` 模式下高风险工具会 fail closed（`bash` 也属于高风险）。此时可显式设置 `AGENT_MESH_WINDOWS_APPCONTAINER=off` 改用 Job Object + 人工审批，或改用具备所需权限的专用账号；不要为此回退到 LocalSystem。
  - **仍需人工**：写入设备 token、安装 Wintun、首次 `sc.exe start`（或安装时加 `-StartService`）、自定义账号的“作为服务登录”授权，以及真机验收（[#4]）。AppContainer `auto|require|off` 与 `AGENT_MESH_WINDOWS_APPCONTAINER_FALLBACK=true` 语义不变：高风险工具在隔离不可用时 **fail closed**，且不会先弹审批再必拒。
- **macOS**：`agent-node_0.0.1-beta_darwin_arm64`（或 amd64）+ `com.agentmesh.node.plist`，放入 `~/Library/LaunchAgents` 或 `/Library/LaunchDaemons` 并 `launchctl load`。plist 默认是单会话模板（跑完即退出）；多会话自动接单请改用 `--daemon`，并删除占位 UUID、保留 token 路径与状态目录。文件内路径按 Apple Silicon 的 Homebrew 前缀 `/opt/homebrew` 编写，Intel Mac 请改成 `/usr/local`（或你实际安装的前缀）。plist 内的 `AGENT_MESH_HUB_URL` 必须是 `http://10.66.0.1:7443`。

## 5. Desktop

按 OS 选择产物安装：

```bash
# Linux (Debian/Ubuntu)
sudo apt install ./agent-desktop_0.0.1-beta_amd64.deb
# Linux (RHEL/Fedora)
sudo dnf install ./agent-desktop-0.0.1-beta-1.x86_64.rpm
# 或解压 tar.gz 后运行 agent-desktop
```

- **macOS**：解压 `agent-desktop_0.0.1-beta_darwin_universal.zip`，把 `.app` 拖入 Applications。未签名/未公证：首次右键“打开”，或 `xattr -dr com.apple.quarantine /Applications/agent-desktop.app`。
- **Windows**：运行 `agent-desktop_0.0.1-beta_windows_amd64.exe`；未签名，SmartScreen 需“仍要运行”。

```bash
AGENT_MESH_HUB_URL=https://hub.example.com agent-desktop
```

桌面端使用 `LoginLocal` 登录并持久化到系统凭据库（不可用时回退到 `<data-dir>/secrets.json`，0600）。登录后选择 workspace。若同机有 Node，设置 `AGENT_MESH_NODE_SOCKET` / `AGENT_MESH_NODE_TOKEN_FILE`；需要桌面拉起 Node 时再显式开启 `AGENT_MESH_NODE_AUTOSTART=1` 并给出绝对路径 `AGENT_MESH_NODE_BIN`（不会从 PATH 查找）。显式设置 `AGENT_MESH_DEVICE_ID`/`--device-id` 时桌面端使用 `<data-dir>/devices/<scope>/` 独立状态目录（SQLite 缓存、密钥回退、设置、Hub URL、语言/主题）；默认自动生成 device id 或遗留根 `device-id` 匹配时保持原扁平布局。

**本地节点设置（beta.10）**：设置页可切换 autostart、single/daemon 与 max-sessions（1–64），保存到 `<data-dir>/node-settings.json`（0600，原子写入，无密钥）。启动优先级为 **CLI > env > 文件 > 默认**；`--node-autostart`/`AGENT_MESH_NODE_AUTOSTART`、`--node-daemon`/`AGENT_MESH_NODE_DAEMON`、`--node-max-sessions`/`AGENT_MESH_NODE_MAX_SESSIONS` 可覆盖持久化意图。自有子进程会被热重启应用新参数；外部节点不会被停止，界面显示 **Restart required** 与将在下次启动生效的保存值；需重启外部节点（或改由桌面端拉起）才能让保存的 mode/max-sessions 生效。

**检查点恢复（beta.10 默认仅对话恢复）**：默认/发布构建不注册 Node 破坏性工作树恢复端点，Desktop 先调用只读 Hub `PreflightRestoreCheckpoint`（鉴权/fencing/active-epoch 预检）再调用 Hub `RestoreCheckpoint` 切换对话分支（带或不带 Git 元数据的检查点一致；不调用 Node restore/complete/status/reconcile），确认/进度/结果横幅与持久状态卡片明确写明“对话历史已恢复，本地文件与 Git 工作树未修改”。Hub `PreflightRestoreCheckpoint` 在 scoped 只读事务内强制写权限；若会话存在 active epoch 而当前没有匹配的 fencing token，Hub 拒绝并返回可操作错误（EN/ZH），Desktop 不显示成功横幅、不修改 head/branch/工作树。**破坏性工作树恢复仅在开发/CI 构建 `-tags agentmesh_restore_dev` 中保留**（见 §6.1 与验收矩阵），#84 仍开放待后续独立启用 PR。

**恢复状态隔离（quarantine）**：若默认构建的 Node 在 `<state-dir>/restore-state` 发现中断/未完成恢复记录（例如曾运行 dev 构建）或残留 artifact，或记录损坏/不可读，会 fail closed：single/follow 在该工作树执行/认领前拒绝启动；daemon 跳过受影响工作树（损坏记录无法归属时阻断全部工作树），健康工作树继续，并在 `/v1/status` 的 `last_error`/会话状态标出 `quarantined`。记录与 artifact 原样保留，**不要删除状态绕过隔离**；检查/备份后用 dev 构建或按运维流程显式恢复。

深链接：`agentmesh://workspace/<id>`、`agentmesh://workspace/<id>/task/<id>`、`agentmesh://workspace/<id>/session/<id>`、`agentmesh://approval/<id>?workspace=<id>`。Linux 找不到处理器时，需要把 `.desktop` 的 `MimeType=x-scheme-handler/agentmesh` 注册到默认应用。

### 5.1 发布产物桌面冒烟（Linux/Xvfb）

“二进制能启动”不等于“能登录”。`scripts/desktop-release-smoke.sh` 专门验证**发布产物**本身能接收键盘输入的邮箱/密码，并让真实 Hub 收到 `LoginLocal`：

```bash
# 需要 Xvfb、xdotool、ImageMagick、psql、gh，以及可 CREATE DATABASE 的 pgvector 实例
export SMOKE_PG_URL='postgres://agent_mesh:agent_mesh@127.0.0.1:5432/postgres?sslmode=disable'
export GH_TOKEN="$(gh auth token)"          # draft release 资产需要仓库读权限
scripts/desktop-release-smoke.sh
```

脚本会：

1. 创建一次性数据库，跑 `sql/migrations`，用 `agent-hub bootstrap` 写入已知 owner/workspace；
2. 从 `RELEASE_TAG`（脚本内默认 fallback 可能早于当前发布，请显式设置目标 tag；beta.10 示例为 `v0.0.1-beta.10`）下载 `agent-desktop-<version>-linux-amd64.tar.gz` 和 `SHA256SUMS`，逐个校验 SHA-256；
3. 用 release 里的 `agent-hub` 启动真实 Hub（local 存储、loopback 端口、一次性 JWT/KEK）；
4. 在 Xvfb 中启动解包后的 `agent-desktop --hub-url ...`，用 `xdotool search --name "Agent Mesh"` + 键盘输入 owner 邮箱和密码；
5. 在 `auth_refresh_tokens` 中查到该 owner 的新增行（Hub 确实收到了 `LoginLocal`），并确认登录后窗口在 5 秒后仍然存活；
6. 把截图、窗口列表、Hub/desktop 日志（已脱敏）、数据库证据和产物哈希写入 `artifacts/`。

失败条件：没有窗口、桌面进程崩溃、超时仍无 `LoginLocal` 行、登录成功后登录页仍然可见（按主按钮的蓝色像素判定），或 SHA-256 校验失败。数据库、Hub、Xvfb 和临时目录在退出时清理；只有 `SMOKE_KEEP=1` 才保留。

**自动化限制（实测记录）**：

- `xdotool windowactivate` 在无窗口管理器的 Xvfb 中会报 `_NET_ACTIVE_WINDOW` 不支持；脚本改用 `xdotool windowfocus --sync`（XSetInputFocus），这是无 WM 环境下可靠的聚焦方式。
- `v0.0.1-beta.5` 的密码输入框内按 Enter **不会提交**（截图可见既无 spinner 也无错误）。脚本保留这次 Enter，然后 `Tab` 到已聚焦的“登录”主按钮再按 Enter；仍是同一条 UI 事件路径，没有绕开界面直接调用 RPC。
- 只覆盖 Linux/Xvfb。Windows/macOS 的安装包、签名、系统凭据库和真机窗口仍需人工验收；本冒烟也不替代 RLS/应用角色权限测试（那由 `tests/e2e/real` 覆盖）。
- 脚本以数据库管理员角色启动 Hub，便于一次性建库/迁移；不要把它当成生产权限模型。

CI 入口是 `.github/workflows/desktop-release-smoke.yml`，只支持 `workflow_dispatch`：draft release 资产需要带 push 权限的 token，只读 `GITHUB_TOKEN` 会返回 404（PR #110 实测）；工作流仅为下载资产申请 `contents: write`，因此不挂在 PR 上。出 draft 后在分支上手动触发：

```bash
gh workflow run desktop-release-smoke.yml --ref <branch> -f version=v0.0.1-beta.10
```

`version` 为当前输入；`release_tag` 仅作为旧 runbook 的兼容别名。脚本与工作流都可指向任意 draft/已发布 tag。截图与日志作为 artifact 上传。

## 6. 日常运维

### 6.1 升级

```bash
# 1) 备份数据库 + 对象存储 + 离线 KEK/WG 私钥（见 backup-secrets.md）
# 2) 停写并停止 Hub
sudo systemctl stop agent-hub
# 3) 替换二进制（保留旧文件以便回滚）
sudo install -m 0755 agent-hub_NEW /usr/local/bin/agent-hub
# 4) 迁移到目标版本
goose -dir sql/migrations postgres "$MIGRATION_URL" up
goose -dir sql/migrations postgres "$MIGRATION_URL" version
# 5) 新表/新函数重新授权给应用角色
sudo -u postgres psql -d agent_mesh -c \
  'GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO agent_mesh_app;
   GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO agent_mesh_app;
   GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA public TO agent_mesh_app;'
# 6) 启动并冒烟
sudo systemctl start agent-hub
curl -fsS https://hub.example.com/healthz
curl -fsS https://hub.example.com/readyz   # 期望 {"status":"ok"}（带 DB Ping）
journalctl -u agent-hub -n 50 --no-pager
```

**00010 down 警告**：`goose down` 会先 `DELETE FROM task_tag_dismissals WHERE tag_id IS NULL` 再恢复非空主键，提案名拒绝记录会丢失。回滚前先导出这些行；`goose down` 不是数据恢复手段。

**beta.7 → beta.8（schema v13 → v15）**：

1. 备份数据库与当前二进制：`pg_dump -Fc` 到 `/root/backups/agent_mesh_pre_beta8_<UTC>.dump`，并保留 `/usr/local/bin/agent-hub.bak-beta.7`；同时备份 `/etc/agent-mesh/hub.env`。
2. 以迁移角色执行 `goose -dir sql/migrations postgres "$MIGRATION_URL" up`，确认 `goose version` 为 **15**。`00014_multiturn_sessions.sql` 增加 `waiting_input`、`sessions.pending_turn_at` 与租约提升/对账逻辑；`00015_admin_audit_indexes.sql` 只增加审计索引。两版都带保护的 down 迁移；有 `waiting_input` 会话时 `00014 down` 会拒绝执行。
3. 替换 `agent-hub` 二进制并重启；如升级前已把 Hub 应用角色限制为迁移后授权，请按 §6.1 第 5 步重新 GRANT。
4. 验证：`agent-hub version`、`/healthz`、`/readyz`、`goose version`=15，以及 `sessions` 上存在 `waiting_input`/`pending_turn_at`。
5. 多轮会话的节点侧有两种驻留方式：`agent-node --follow` 固定服务一个会话，`agent-node --daemon` 自动领取本设备的 queued 任务与 `pending_turn` 追问并在每轮后回到 `waiting_input`（见 §4.5.1）。没有在线节点时 `AppendUserMessage` 只会置位 `pending_turn_at`，daemon 上线后领取；桌面 supervisor 仍不会自动开启 `--follow`。

**beta.8 → beta.9（schema v15 → v21）**：

1. 备份数据库、二进制和 `hub.env`：`pg_dump -Fc` 到 `/root/backups/agent_mesh_pre_beta9_<UTC>.dump`，保留 `/usr/local/bin/agent-hub.bak-beta.8`。
2. 迁移前检查同一 task 是否有多个未关闭会话（`00016` 会创建 `uq_sessions_open_task` 部分唯一索引）。若有重复，先人工确认并关闭/迁移，不要直接删数据；迁移会 fail loudly。
3. 执行 `goose -dir sql/migrations postgres "$MIGRATION_URL" up`，确认 `goose version` 为 **21**。新增：`00016` 统一启动/容量/首条指令，`00018` `notification_deliveries`，`00019` `audit_events` + 回填，`00020` `usage_period_snapshots`，`00021` `memories.embedding_status`；`00017` 是保留空号。
4. 按 §6.1 第 5 步重新 GRANT；替换 `agent-hub` 并重启。验证 `agent-hub version`、`/healthz`、`/readyz`、`goose version`=21，以及 `sessions` 的 `waiting_input`/`pending_turn_at`、`notification_deliveries`、`audit_events`、`usage_period_snapshots` 和 `memories.embedding_status` 存在。
5. 需要查询嵌入/重嵌入时，在 `hub.env` 配置共享嵌入模型（可选；未配置时管理端搜索会显示文本回退）：
   `AGENT_MESH_MEMORY_EMBEDDING_MODEL_ID` 或 `_MODEL_CODE`，必要时 `AGENT_MESH_MEMORY_EMBEDDING_PROVIDER`。模型/provider 仍由 Vault/模型目录管理，密钥不写入 env 明文。
6. 节点自动接单使用 `agent-node --daemon --max-sessions N`（见 §4.5.1）；桌面端可监督 daemon 并展示 queued/reused。当前仍需要至少一个在线 daemon/follow 节点；没有在线节点时追问保持在 `pending_turn_at`。用量快照巡检由 `AGENT_MESH_USAGE_SNAPSHOT_SWEEP_INTERVAL`（默认 `1h`，`0` 关闭）控制。

**beta.9 → beta.10（schema v21 → v24）**：

> 破坏性工作树恢复在 beta.10 默认/发布构建**停用**（仅 `agentmesh_restore_dev` 开发/CI 能力，[#84](https://github.com/devcxl/agent-mesh/issues/84) 仍开放）。默认升级只启用“仅对话历史恢复”，不会改动本地文件与 Git 工作树。

1. **备份**：`pg_dump -Fc` 数据库到 `/root/backups/agent_mesh_pre_beta10_<UTC>.dump`，备份 `/usr/local/bin/agent-hub` 为 `/usr/local/bin/agent-hub.bak-beta.9`，备份 `/etc/agent-mesh/hub.env`、对象存储与离线 KEK/WG 私钥（见 [backup-secrets.md](backup-secrets.md)）。
2. **先迁数据库（Hub-first 前置）**：以迁移角色执行 `goose -dir sql/migrations postgres "$MIGRATION_URL" up`，确认 `goose version` 为 **24**（schema v24）。本次新增：
   - `00022_approval_waiters.sql`：`approval_waiters` 短 TTL 审批等待者租约（FORCE RLS + 4 条工作空间策略 + 条件 `agent_mesh_app` 授权）；
   - `00023_approval_execution_claims.sql`：`approval_execution_claims` Hub 权威审批执行声明（FORCE RLS + 4 条策略 + 条件 `GRANT SELECT, INSERT, UPDATE, DELETE`）；
   - `00024_approval_claim_cutover.sql`：新增 `authorized` 声明状态、更新完成一致性 CHECK、添加同域复合外键/唯一目标与 session/status 索引；不新增表/策略。
   - 验证数量：**44 张核心表 / 38 张 FORCE RLS 表**（排除 `goose_db_version`）。可执行：

   ```sql
   SELECT count(*) FROM pg_tables
   WHERE schemaname = 'public' AND tablename NOT LIKE 'goose%';  -- 期望 44
   SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
   WHERE n.nspname = 'public' AND c.relkind = 'r'
     AND c.relrowsecurity AND c.relforcerowsecurity;            -- 期望 38
   SELECT relrowsecurity, relforcerowsecurity FROM pg_class
   WHERE oid = 'public.approval_waiters'::regclass;
   SELECT relrowsecurity, relforcerowsecurity FROM pg_class
   WHERE oid = 'public.approval_execution_claims'::regclass;
   \dp approval_waiters approval_execution_claims
   ```

   并确认 `agent_mesh_app` 对 `approval_waiters` 与 `approval_execution_claims` 各自拥有 `SELECT/INSERT/UPDATE/DELETE`（迁移发现角色存在时会自动条件授权；否则按 §6.1 第 5 步重新 GRANT，或单独 `GRANT SELECT, INSERT, UPDATE, DELETE ON approval_waiters, approval_execution_claims TO agent_mesh_app;`）。可运行 `bash tests/db/migrations/run.sh` 在一次性数据库验证升级场景、00023/00024 授权与 00024 down 守卫；不要指向生产库。
3. **升级 Hub 并验证**：替换 `agent-hub` 为 beta.10 并重启（先 Hub 后节点），确认 `/healthz`、`/readyz`、`agent-hub version`、`goose version`=24，以及 `approval_waiters`/`approval_execution_claims` 结构/RLS/权限存在。新 Hub 的 `Get/Claim/CompleteApprovalExecution` 与 `execution_claim_protocol_version` 依赖 v24 schema。
4. **节点排空与升级顺序（mixed-version）**：先升级/排空正在等待审批或持有 claim-protocol 会话的旧节点，再升级节点/桌面端。旧节点在新 Hub 上对 legacy 批次仍可能沿用旧本地 journal 行为，但 claim-protocol 会话的旧节点 `AcquireWorktreeLease` 会被拒绝（`approval_claim_protocol_required`）；**不要在同一个 approval-paused/claim 会话上混跑旧节点与新节点**。新节点执行 legacy/pre-cutover 审批（没有 `authorized` claim 行）会 fail closed，返回确定性非执行结果（`legacy_cutover` / `approval_execution_legacy_cutover`），不会重放或回填；运维检查外部副作用后人工核对并创建新审批（不要手动伪造 claim 或重放旧工具调用）。
5. **升级节点/桌面端并检查恢复状态**：升级 `agent-node` 后确认无 `worktree restore state quarantined` 错误（若有，按 §7 和下方隔离说明处理，保留 `restore-state` 与 artifact）。默认构建不开放 `/v1/worktree/restore*`，Desktop 只做仅对话历史恢复；`agentmesh_restore_dev` 仅由开发者/CI 用 `go build -tags agentmesh_restore_dev` 构建，不用于生产发布。
6. **桌面设置/daemon 环境**：设置页写入 `<data-dir>/node-settings.json`（0600，字段 `autostart`/`mode`/`max_sessions`，无密钥）；优先级 CLI > env > 文件 > 默认；自有子进程热应用，外部节点显示 Restart required。相关 flag/env：`--node-autostart`/`AGENT_MESH_NODE_AUTOSTART`、`--node-daemon`/`AGENT_MESH_NODE_DAEMON`、`--node-max-sessions`/`AGENT_MESH_NODE_MAX_SESSIONS`；节点侧多设备用 `--device-id`/`AGENT_MESH_DEVICE_ID`（或 `AGENT_MESH_NODE_ARGS` 传入）隔离 `locks/daemon-<scope>.lock` 与 `local-service-daemon-<scope>.token`，并复用共享的 `internal/nodelocal` 路径布局。保留既有 `AGENT_MESH_HUB_URL`、`AGENT_MESH_TOKEN_FILE`、`AGENT_MESH_STATE_DIR`、`AGENT_MESH_FALLBACK_URL` 等配置；A2A 在 daemon 模式仍被跳过（#154）。
7. **恢复收敛行为**：默认构建的 `restore-state` 未解决/损坏记录会隔离受影响工作树（single/follow 在 lease/turn 前失败；daemon 跳过受影响工作树并让健康工作树继续；artifact 原样保留，`/v1/status` 暴露诊断）。Hub `PreflightRestoreCheckpoint`/`RestoreCheckpoint` 在 scoped 事务内强制 `app_can_write_workspace`，viewer/只读设备返回 `PermissionDenied`。默认仅对话恢复遇到 active epoch 且没有匹配 fencing token 时返回可操作错误且不改动任何状态。
8. **回滚说明**：优先使用升级前完整备份 + 旧二进制回滚，`goose down` 不是数据恢复工具。
   - `00024_approval_claim_cutover.sql` 的 Down 在存在任何 `status='authorized'` 的 `approval_execution_claims` 行时会显式 `RAISE EXCEPTION`（`00024 down refused`）并中止，不修改 schema/行；只有 `claimed`/`completed` 行时可降级到 23 并重新 `up` 到 24。若必须降级到 v23 且存在 `authorized` 行，需先人工核对/处理这些审批声明，或直接恢复升级前数据库备份（推荐）。
   - `00022`/`00023` 的 Down 会 `DROP TABLE`（丢失 waiter/claim 行）；生产回滚应恢复完整备份与旧版 `agent-hub`/`agent-node`，并核对升级期间写入的审批/会话，不要只靠 `goose down`。
   - 回滚到 beta.9 前确认没有仍活跃的 beta.10 claim-protocol 审批会话，避免旧 Hub/旧节点无法解释这些行。

**beta.10 → beta.11（schema v24 不变，无数据库迁移）**：

1. **无需迁移**：beta.11 仅新增 `agent-node setup`/`status`/`doctor`、非密钥配置/0600 token/key 与 Linux `--system` systemd 安装；Hub proto/RPC 与 SQL 迁移未变化，`goose version` 保持 **24**（44 张表 / 38 FORCE RLS）。升级前无需执行 `goose up`；如仍想确认，检查 `goose -dir sql/migrations postgres "$MIGRATION_URL" version` 为 24、`agent_mesh_app` 权限与 v24 对象完整即可。
2. **备份（建议保留）**：`pg_dump -Fc` 到 `/root/backups/agent_mesh_pre_beta11_<UTC>.dump`（`pg_restore -l` 校验可读），复制当前 `/usr/local/bin/agent-hub` 为 `/usr/local/bin/agent-hub.bak-beta.10`（记录 SHA-256），备份 `/etc/agent-mesh/hub.env.bak-beta11-<UTC>`；保留既有 beta.10 备份，不要覆盖。
3. **Hub 可选升级/版本对齐**：把 `agent-hub` 替换为 beta.11 Linux 产物（校验 `SHA256SUMS`、`agent-hub version` = `0.0.1-beta.11`，原子替换后 `systemctl restart agent-hub`），验证 `/healthz`、`/readyz` 200，`goose version`=24，日志无 error/panic/fatal。beta.11 没有 Hub 行为/协议变化，因此该二进制替换是可选的版本对齐；若要使用新节点功能只需升级 `agent-node`，Hub 可继续运行 beta.10（同 schema v24）。
4. **节点升级**：下载新 `agent-node` 并校验 `SHA256SUMS`，`agent-node version` 应为 `0.0.1-beta.11`。新节点可直接用 `agent-node setup --hub <URL>` 入网；已有手工配置节点可继续使用既有 flag/env 或改用 `--config`。远程 Hub 的 setup 生成用户态 WireGuard 配置 + 公网 443/TCP WSS 回退；loopback Hub 使用本地直连内网地址。`--system` 仅 Linux systemd，Windows/macOS 继续既有安装脚本/plist。升级后用 `agent-node status` / `agent-node doctor` 验证，不输出秘密。
5. **回滚**：数据库未变（仍为 v24，且未应用新迁移），回滚到 beta.10 只需恢复旧二进制并重启：`cp /usr/local/bin/agent-hub.bak-beta.10 /usr/local/bin/agent-hub && systemctl restart agent-hub`；节点可换回 beta.10 `agent-node`，既有 flag/env/token 文件仍兼容。增加的 `node.json`/`node.token`/`node.key` 与 `--system` 单元可保留或手工移除；回滚前如已创建新的 setup 设备/worktree/配置，按需在 Hub 侧吊销设备或清理记录。升级前 dump 仅作意外恢复保险。

**beta.11 → beta.12（schema v24 不变，无数据库迁移）**：

1. **无需迁移**：beta.12 新增 `AdminService.GetAgent`/`CreateAgent`/`UpdateAgent`/`DeleteAgent`、`agent-cli agent list|get|create|update|delete` 与 bootstrap `--default-agent-model`，并更新 Web/Desktop 管理台智能体表单；SQL 迁移未变化，`goose version` 保持 **24**（44 张表 / 38 张 FORCE RLS）。
2. **备份（建议保留）**：`pg_dump -Fc` 到 `/root/backups/agent_mesh_pre_beta12_<UTC>.dump`（`pg_restore -l` 校验可读），复制当前 `/usr/local/bin/agent-hub` 为 `/usr/local/bin/agent-hub.bak-beta.11`（记录 SHA-256），备份 `/etc/agent-mesh/hub.env.bak-beta12-<UTC>`。
3. **Hub 升级（推荐，含 Web 管理台）**：替换 `/usr/local/bin/agent-hub` 为 beta.12 Linux 产物（校验 `SHA256SUMS`、`agent-hub version` = `0.0.1-beta.12`，原子替换后 `systemctl restart agent-hub`），验证 `/healthz`、`/readyz` 200、`goose version`=24、日志无 error/panic/fatal。`agent-hub` 内嵌 Web 资源，升级后确认 `admin-agents.js`/`admin-agents-dialogs.js` 可访问且 Service Worker 缓存版本为 `agentmesh-shell-v11`；在管理台「智能体」页验证新建/编辑/删除与工具授权。旧版 Hub 没有新 RPC，但数据库行保持兼容，可回滚二进制。
4. **CLI / Desktop 可选升级**：`agent-cli` 升级后可用 `agent-cli agent list|get|create|update|delete`（删除需 `--yes`）与 `bootstrap --default-agent-model <model-uuid|model_code>`；Desktop 升级后管理台提供智能体创建/编辑/删除表单。`agent-node` 无变化，可保持 beta.11。
5. **回滚**：数据库未变（仍为 v24，且未应用新迁移），回滚到 beta.11 只需恢复旧二进制并重启：`cp /usr/local/bin/agent-hub.bak-beta.11 /usr/local/bin/agent-hub && systemctl restart agent-hub`；beta.12 新建/修改的智能体行仍是合法 `agents`/`agent_tools` 数据，beta.11 可读但管理台只读；升级前 dump 仅作意外恢复保险。

**beta.12 → beta.13（包含 schema v25 迁移：`00025_workspace_scoped_catalog.sql`）**：

1. **备份与数据库迁移（必需）**：先执行 `pg_dump -Fc` 全量备份，再运行 `goose -dir sql/migrations postgres "$MIGRATION_URL" up` 迁移至 **v25**（45 张表 / 41 张 FORCE RLS）。`00025` 会为 `model_providers`/`models` 添加可空 `workspace_id`、启用/强制 RLS 并创建 `global_idempotency_keys`（若 `agent_mesh_app` 已存在会自动授予该表 DML）。
2. **Hub 与内嵌 Web 升级**：替换 `agent-hub` 为 beta.13 二进制并重启 `agent-hub`，验证 `/healthz`、`/readyz` 200 与 Service Worker 缓存版本 `agentmesh-shell-v13`；工作区所有者/管理员现在可管理工作区级模型与供应商，同时支持 `UpdateTaskRequest.clear_due_at`、`CheckpointRestoreScope`、统一 `notification.v1.NotificationService` 与强类型 Proto 字段（保留旧 RPC/`*_json` 双栈兼容）。
3. **Desktop / CLI / Node 升级**：Desktop beta.13 默认启用本地 `daemon` 模式（除非显式传递静态会话/worktree 参数）、支持发现 `$XDG_CONFIG_HOME/agent-mesh/node.json` 与 `/etc/agent-node/node.json` 并在未配置时提供初始化引导；`agent-cli model list` 支持按工作区与全局过滤并输出作用域。
4. **回滚**：因 beta.13 包含 `00025` 结构变更，若已运行 `00025` 且写入了工作区私有模型目录行，请优先恢复升级前 `pg_dump` 备份 + beta.12 二进制，避免仅靠 `goose down` 丢失工作区目录数据。

**beta.14 → beta.15（包含 schema v26/v27 函数迁移：`00026_session_heartbeat_fencing.sql`、`00027_fix_usage_snapshot_token_keys.sql`）**：

1. **备份与数据库迁移（必需）**：先执行 `pg_dump -Fc` 全量备份，再运行 `goose -dir sql/migrations postgres "$MIGRATION_URL" up` 迁移至 **v27**（45 张表 / 41 张 FORCE RLS；`00026`/`00027` 仅替换函数，不新增表）。
2. **Hub 与内嵌 Web 升级**：替换 `agent-hub` 为 beta.15 二进制并重启 `agent-hub`，验证 `/healthz`、`/readyz` 200 与 Service Worker 缓存版本 `agentmesh-shell-v15`。本版本修复审批决策越权、设备目录跨工作区读取、LLM 网关重放/fencing/deadline/模型 fail-closed、会话心跳 fencing、WSS 流管理、用量 token 统计、HTTP SSE 设备来源 IP 绑定、审批锁顺序/wakeup 恢复与 task-less 子会话派发。
3. **Node / CLI / Desktop 升级**：替换为 beta.15 产物；节点租约/心跳传递配置的 execution timeout 并携带 fence token，修复 A2A/MCP/restore/本地工具、daemon MCP schema 指纹跨轮持久化、队列重试与启动恢复 fail-closed。HTTP SSE 设备 JWT 现在要求来源 IP 匹配 `devices.wg_ip`（loopback 需显式 `AGENT_MESH_ALLOW_LOOPBACK_DEVICE_AUTH`），请确认反向代理/设备配置正确。
4. **回滚**：`00026`/`00027` 不改变表结构且 down 恢复旧函数签名；若需回退二进制，先执行 `goose ... down-to 25` 或恢复升级前 `pg_dump` 备份 + beta.14 二进制，避免旧 Hub 与新函数语义不一致。

**beta.15 → beta.16（schema v27 不变，无数据库迁移）**：

1. **无需迁移**：beta.16 仅调整节点命令审批策略，不新增迁移或表结构；`goose version` 保持 **27**（45 张表 / 41 张 FORCE RLS）。
2. **Hub 与内嵌 Web 升级**：替换 `agent-hub` 为 beta.16 二进制并重启，验证 `/healthz`、`/readyz` 200 与 Service Worker 缓存版本 `agentmesh-shell-v15`（Web 资源未变）。Hub 侧行为与 beta.15 一致。
3. **Node 升级（推荐，功能生效点）**：替换 `agent-node` 为 beta.16 产物并重启节点。默认 `rule_based` 且未配置 `allow_cmd_prefixes` 时，工作树根内非危险的简单命令与根内读写直接免审批；危险可执行文件、破坏性 git 子命令与 `find -delete/-exec` 仍强制审批，Shell AST 守卫与显式策略语义不变。
4. **回滚**：数据库与 Web 未变，回滚只需恢复 beta.15 的 `agent-hub`/`agent-node` 二进制并重启（`cp /usr/local/bin/agent-hub.bak-beta.15 /usr/local/bin/agent-hub && systemctl restart agent-hub`）。

**beta.16 → beta.17（schema v27 不变，无数据库迁移）**：

1. **无需迁移**：beta.17 不新增迁移或表结构；`goose version` 保持 **27**（45 张表 / 41 张 FORCE RLS）。
2. **Hub 与内嵌 Web 升级**：替换 `agent-hub` 为 beta.17 二进制并重启，验证 `/healthz`、`/readyz` 200 与 Service Worker 缓存版本 `agentmesh-shell-v16`。Web 修复移动端管理入口、看板审批收件箱入口、键盘拖拽焦点、会话状态文字、文件上传成功行、设置推送说明、命令面板提示、管理台记忆信任筛选文案；管理台智能体编辑器现在可通过公网只读 `ListBuiltinCatalog` 获取内置工具目录，执行类工具 RPC 仍保持 WireGuard 内网限制。
3. **Node / CLI / Desktop 升级**：按需替换为 beta.17 产物并重启（本题主要变更在 Hub 内嵌 Web 与公网网关）。
4. **回滚**：数据库与 Web 不涉及迁移，恢复 beta.16（或 beta.15）的 `agent-hub` 二进制并重启即可；若需回退工具目录公开读取能力，同时回退到 beta.16 二进制。

### 6.2 密钥轮换

- **JWT 签名密钥**：没有 kid/双密钥并存机制。更换后所有 access/refresh/device token 立即失效；用户需重新登录，Node 需重新 `agent-node setup --force-rejoin`（或 `node join`）。安排在维护窗口；A2A 票据使用独立的 `AGENT_MESH_A2A_TICKET_ED25519_PRIVATE_KEY`（或 `AGENT_MESH_A2A_TICKET_KEY`），不与 JWT 密钥共用。
- **Vault KEK**：新 KEK 设为 `AGENT_MESH_VAULT_KEK`，旧 KEK 设为 `AGENT_MESH_VAULT_KEK_PREVIOUS` 并标注版本（`AGENT_MESH_VAULT_KEK_VERSION` / `AGENT_MESH_VAULT_KEK_PREVIOUS_VERSION`），重启后旧密文仍可解密。`agent-hub vault rotate-kek`（#91 起提供）用迁移/系统角色重加密全部密文：先加 `--dry-run` 确认可解密行数，再正式执行；轮换完成且 `RotatedCount=0` 前不要移除 previous KEK。
- **Hub WG 私钥**：轮换后更新 `AGENT_MESH_HUB_WG_PUBLIC_KEY`，节点重新 join 获取新 `hubPublicKey`；旧私钥归档销毁。

### 6.3 常用调优项（hub.env）

| 变量 | 默认 | 说明 |
|---|---|---|
| `AGENT_MESH_REAPER_INTERVAL` | `15s` | 过期租约/审批/幂等键巡检周期 |
| `AGENT_MESH_REAPER_LIMIT` | `200` | 单轮扫描上限 |
| `AGENT_MESH_REAPER_LEASE_GRACE_SECONDS` | `30` | 重启宽限，避免误杀存活会话 |
| `AGENT_MESH_QUEUE_DISPATCH_INTERVAL` | `15s` | 离线排队会话派发；`0` 关闭 |
| `AGENT_MESH_USAGE_SNAPSHOT_SWEEP_INTERVAL` | `1h` | 空闲工作区已结束预算周期的快照巡检；`0` 关闭；启用时启动先扫一次 |
| `AGENT_MESH_BLOCK_FLUSH_INTERVAL` | `750ms` | 流式 Block 批量落盘间隔 |
| `AGENT_MESH_RATE_LIMIT_RPS` / `_BURST` | `50` / `100` | 公网按 IP+Token 限流 |
| `AGENT_MESH_MAX_BODY_BYTES` | `4194304` | 公网请求体上限（4 MiB） |
| `AGENT_MESH_SHUTDOWN_TIMEOUT` | `30s` | SIGTERM 优雅停机上限 |

**用量周期快照**：预算回滚（结算/流式 preflight）会在同一事务内先把旧周期写入只追加的 `usage_period_snapshots`，再覆盖 `budget_period_spent_usd`；空闲工作区由 `AGENT_MESH_USAGE_SNAPSHOT_SWEEP_INTERVAL` 巡检补齐。历史周期可通过 `ListUsageSnapshots` 或 `GetUsageSummary`（`source=snapshot`）读取。快照是聚合行，**不是逐笔账本**；除 `dimensions` 中的模型/设备/Agent/UTC 日聚合外没有逐日消息历史，也没有按日重算能力。

**记忆 LLM**：默认 `AGENT_MESH_MEMORY_EXTRACTOR=deterministic`（无网络）。改为 `llm` 时需先通过 Vault/模型目录配置 provider，并用 `AGENT_MESH_MEMORY_MODEL_ID` / `_MODEL_CODE` / `_PROVIDER` 选择模型；配置失败会 fail-open 回退确定性提取，不会阻止启动。

**存储**：`local` 用 `AGENT_MESH_STORAGE_LOCAL_DIR`；S3/R2/MinIO 用 `AGENT_MESH_S3_*` 与 `AGENT_MESH_S3_FORCE_PATH_STYLE`，并按 [ADR-0006](../adr/0006-object-storage-direct-transfer.md) 使用预签名直传。

**附件与多模态上限**：LLM 转发按**单附件 20 MiB、单轮合计 40 MiB** 限制，仅支持 `image/png|jpeg|gif|webp` 与 `application/pdf`；上传配额另由 `AGENT_MESH_ATTACHMENT_WORKSPACE_QUOTA_BYTES` 控制，两者独立。Anthropic 与 Gemini 原生支持图片/PDF；OpenAI 兼容供应商默认只支持图片，PDF 输入需在模型 `capabilities` 中声明 `{"file_input":true}`（并确认上游实现 Chat Completions `file`/`file_data`）。流式 usage 与 reasoning 模型分别通过其中 `{"stream_options":true}`、`{"max_completion_tokens":true}` 开启，默认关闭以兼容基础代理。

**观测**：OTel 变量见 [observability.md](observability.md)。未配置 `OTEL_EXPORTER_OTLP_ENDPOINT` 或设置 `OTEL_SDK_DISABLED=true` 时自动 no-op，不影响启动。

**备份/DR**：[pgbackrest.conf](../../deploy/backup/pgbackrest.conf)、[wal-g.env.example](../../deploy/backup/wal-g.env.example)、[restore-drill.sh](../../deploy/backup/restore-drill.sh)；完整步骤见 [dr-runbook.md](dr-runbook.md) 与 [backup-secrets.md](backup-secrets.md)。

### 6.4 Web Push 浏览器 E2E

PWA 的 Service Worker（`web/sw.js`）推送投递与点击路由由 `web/e2e/` 下的独立 Playwright 工程验证，不依赖外部推送服务或仓库内的 VAPID 私钥：

```sh
cd web/e2e
npm ci
npx playwright install --with-deps chromium
npx playwright test
```

覆盖：Service Worker 注册/激活与页面托管、通知权限、通过 CDP `ServiceWorker.deliverPushMessage` 注入真实 `push` 事件、通知标题/正文/tag/深链映射、`notificationclick` 的聚焦/导航/新窗口行为与 `/workspace/<id>/...` 前缀、`pushsubscriptionchange` 轮换逻辑（注入 `pushManager`，使用固定 dummy 公钥）。CI 工作流 `.github/workflows/web-push-e2e.yml` 仅在 `web/**` 变更时触发。

不覆盖：到 FCM/autopush 的真实加密推送与 VAPID JWT 签名（由 Hub 的 Go `httptest` 覆盖），也不会保存或使用 VAPID 私钥。

### 6.5 真实二进制 E2E（opt-in）

`tests/e2e/real/` 用构建后的 `agent-hub`、`agent-node`、`agent-cli` 在一次性 PostgreSQL/pgvector 数据库和本地 OpenAI-compatible 模型替身上验证默认构建功能矩阵（当前共 **39** 个子测试）：无工具回合、附件本地对象存储、标签策略/手动重分类/建议接受、检查点创建与仅对话恢复/终态拒绝、默认构建禁用破坏性恢复端点与 `restore-state` quarantine（follow/daemon）、审批批准/修改后批准/绑定不匹配/崩溃最多一次/状态目录丢失/legacy cutover fail-closed/普通 head 变化 CAS、内置控制面工具 `builtin_control_tools`、`agent-node setup` 交互/令牌/远程配置/`--system --no-run` 场景、跨节点重启审批恢复（one-shot/follow/daemon）、等待者/发现排空、多轮与 daemon、管理端 Phase A/A2A/B1/审计/历史/用量快照等。断言覆盖最终回复、会话终态、租约释放、工作树边界、Node 重启/删除状态目录不重复执行、approval/claim 状态与幂等。默认 CI 的 `ci` job 不含真实 E2E，`e2e-real` workflow 仅 dispatch/夜间/带 `e2e-real` 标签的 PR 触发；破坏性恢复子测试仅在 `dev-capability-restore` job 用 `-tags agentmesh_restore_dev` 运行（3 个真实二进制恢复场景）。它默认不运行，避免拖慢/波动日常 CI：

```sh
# 已有一次性数据库（角色需能 CREATE DATABASE）
AGENT_MESH_REAL_E2E=1 DATABASE_URL='postgres://agent_mesh:agent_mesh@127.0.0.1:5432/agent_mesh_e2e?sslmode=disable' go test -race -count=1 ./tests/e2e/real/... -v -timeout 20m

# 或由脚本启动一次性 pgvector 容器
scripts/real-e2e-local.sh
```

CI 入口为 `.github/workflows/e2e-real.yml`：仅 `workflow_dispatch`、夜间计划或 PR 标记 `e2e-real` 时运行。失败日志写入 `AGENT_MESH_REAL_E2E_ARTIFACTS` 并作为 artifact 上传。细节与未覆盖范围见 [tests/e2e/real/README.md](../../tests/e2e/real/README.md)。

测试专用的 `AGENT_MESH_ALLOW_LOOPBACK_DEVICE_AUTH=1` 只用于 loopback 上的真实进程冒烟；它会跳过设备 JWT 的 WireGuard 源 IP 绑定（仍校验 token 状态/版本与工作区授权），**不得在可达的 Hub 上启用**。同一次冒烟还要求 Hub 以 `AGENT_MESH_WG_ENABLED=0` 运行，此时 enrollment 只写数据库，不调用 `wg`/`nft`/`conntrack`。

### 6.6 真实 Hub Web UI 浏览器 E2E（opt-in）

`tests/e2e/webui/` + `web/e2e-real/` 在真实 Hub 与 PostgreSQL 上验证 PWA 本身：登录表单、工作区/看板、任务创建与移动、标签、审批、会话视图与 token 刷新。Hub 由 `internal/testhub` 在进程内启动（真实 ConnectRPC/SSE，`web.Assets` 挂载在 `/`），**不 mock 任何 Hub RPC**。测试会创建一次性数据库、执行 goose 迁移，并在结束时删除。

```sh
# 一次性 PostgreSQL/pgvector（角色需能 CREATE DATABASE）
cd web/e2e-real && npm ci && npx playwright install --with-deps chromium && cd ../..

AGENT_MESH_WEB_UI_E2E=1 \
DATABASE_URL='postgres://agent_mesh:agent_mesh@127.0.0.1:5432/agent_mesh_webui?sslmode=disable' \
go test -count=1 ./tests/e2e/webui/... -v -timeout 12m
```

覆盖：错误密码拒绝、真实密码登录、工作区发现、5 列看板、任务创建/移动与刷新后持久化（通过真实 `TaskBoardService`，因为轻客户端看板按设计只读）、标签与 `ListTasks(tag_ids)` 过滤、从 PostgreSQL 读取并在 UI 中批准的待审批项、真实 SSE 会话视图（含未知 session 的 404 处理）、登出与访问令牌过期后刷新。CI 入口为 `.github/workflows/web-real-e2e.yml`，仅在 `web/**` 或该工作流变更时触发。

不覆盖：需要真实 Node 的 agent 会话执行与模型流式输出，仍由 §6.5 的真实二进制 E2E 负责。

## 7. 故障排查

| 现象 | 可能原因 | 处理 |
|---|---|---|
| Hub 启动报 `permission denied for table ...`（SQLSTATE `42501`） | `DATABASE_URL` 用了迁移角色或应用角色缺表权限 | 用 `agent_mesh_app` 连接；重跑 §3.2 的 GRANT（每次迁移后） |
| RLS 策略报 `stack depth limit exceeded`（`54001`） | 迁移 00009 未在 `BYPASSRLS`/超级用户角色下执行，或 RLS helper 函数属主不是 `agent_mesh` | 用 `agent_mesh` 依次执行 `ALTER FUNCTION app_can_read_workspace(uuid) OWNER TO agent_mesh;`，以及 `app_can_write_workspace` / `app_is_workspace_admin` 的同样语句。注意：`SECURITY DEFINER` 只改变执行身份，**不会**改变函数属主，无法让函数获得 `BYPASSRLS`；或按指南重建库 |
| ACME 申请失败 / 443 被占用 | 反向代理、Cloudflare 代理、或旧进程占用 443 | 释放 443/TCP；关闭 TLS 终止代理；确认 DNS 直达 |
| `wg show wg0` 无 peer / 节点握手失败 | Hub 未设置 `AGENT_MESH_HUB_WG_*`，443/UDP 被防火墙拦截，或 Node 未 join | 检查 `--wg-enabled`、公钥/Endpoint；放行 443/UDP；重新 join |
| `--wg-enabled` 启动报 `wireguard handshake failed` | UDP 443 不可达、Hub 公钥不匹配、assigned IP 冲突或 PrivateKey 不是本次 join 的节点密钥 | 按报错检查 `AGENT_MESH_WG_HUB_ENDPOINT`/`_HUB_PUBLIC_KEY`/`_ASSIGNED_IP`；`nc -u -v <hub> 443` 验证 UDP；确认 Hub 侧 peer 公钥与 `--wg-private-key` 对应 |
| 用户态隧道启动后 `wg show` / `ip link` 看不到设备 | `--wg-enabled` 使用进程内 wireguard-go + gVisor，不创建系统网卡 | 属正常现象；排查看 `journalctl -u agent-node` 与启动错误，不要依赖 `wg show` |
| 用户态隧道下 `/v1/status` 的 `wg_handshake_at` 为空 | 该字段通过 `wg show <iface> latest-handshakes` 采样，而用户态设备没有系统网卡，命令取不到值 | 已知限制，不是隧道故障；以 Hub RPC 是否正常与启动时首次握手是否通过为准 |
| Node 显示 `queued`/`offline` | 设备离线、daemon 未运行或租约未续 | 启动/重启 `agent-node --daemon`；检查 `journalctl -u agent-node` 的 discovery/lease 错误；单会话模式则为每个会话启动新进程 |
| `missing access token` / `invalid or expired access token` | CLI 未登录、token 过期、设备被 revoke | `agent-cli login`；重新 `node join` 并更新 token 文件 |
| `sha256sum` 校验失败 | 下载不完整或被篡改 | 删除重下；核对 `SHA256SUMS` 与 Release 页面 |
| Desktop 一直 offline | `AGENT_MESH_HUB_URL` 错、证书不受信、或 443 不可达 | 用 `curl -v https://hub.example.com/healthz` 排查；检查系统时间与 CA |
| Desktop 登录报 `invalid device_id` | Hub 低于 v0.0.1-beta.2，把 `desktop-<hex>` 指纹当成 UUID 校验 | 升级 Hub 到 v0.0.1-beta.2+；该版本把非 UUID `device_id` 当指纹别名，旧 desktop 无需升级 |
| Desktop 登录页密码无法输入（每次按键被清空） | v0.0.1-beta.4 及更早的桌面端在非 ready 阶段清空密码缓冲 | 升级 Desktop 到 v0.0.1-beta.5（#106）；Hub/Node 无需变更 |
| Node 连 `https://10.66.0.1:7443` 失败 | 内网平面是明文 h2c | 改为 `http://10.66.0.1:7443` |
| `goose` 报 extension 不存在 | 未以超级用户预建 `vector`/`pg_trgm` | 以 `postgres` 执行 `CREATE EXTENSION` 后再迁移 |
| Hub 启动报 `OIDC is partially configured` | 只设置了部分 `AGENT_MESH_OIDC_*` | 同时设置 issuer 与 client id，或清空全部 OIDC 变量（见 §3.8） |
| Hub 启动报 `discover issuer ...` | issuer 不可达、证书不受信、或路径不是 OIDC discovery 根 | `curl -fsS <issuer>/.well-known/openid-configuration` 验证；生产用 https |
| OIDC 登录报 `email is not verified` | 提供方未返回 `email_verified=true`，或 scope 未包含 `email` | 在提供方补齐 `email` scope 与 verified 映射 |
| OIDC 登录报 `email is already registered with another authentication provider` | 该邮箱已被本地账号或其他提供方占用 | 属预期的防劫持行为；改用该账号原有登录方式，或更换邮箱/provider |
| Node 启动/daemon 报 `worktree restore state quarantined` 或 `/v1/status` 出现 `quarantined` | `<state-dir>/restore-state` 存在未解决/中断恢复记录（可能来自 dev 构建/旧版本）或损坏/残留 artifact | 不要删除状态文件绕过隔离；先备份并检查 `restore-state`/artifact，确认原始工作树状态后按恢复流程处理（必要时使用带 `agentmesh_restore_dev` 的 dev 构建显式恢复），排查完成前受影响工作树不会执行，daemon 其他健康工作树仍可继续 |
| Node/Hub 报 `approval_claim_protocol_required`、`approval_execution_legacy_cutover` 或 `legacy_cutover` | 旧节点尝试租用 claim-protocol 审批会话，或新节点执行未回填的 legacy/pre-cutover 审批 | 升级并排空旧节点，避免混跑；legacy 审批 fail closed 是预期行为：检查外部副作用后人工核对并创建新审批，不要重放或伪造 claim |
| Hub 管理写入报 `permission denied for table approval_waiters` / `approval_execution_claims` | 迁移前已存在 `agent_mesh_app` 但未补授权，或升级后未重新 GRANT | 以迁移角色执行 `GRANT SELECT, INSERT, UPDATE, DELETE ON approval_waiters, approval_execution_claims TO agent_mesh_app;` 或按 §6.1 第 5 步全量 GRANT |
| Desktop 设置页显示 **Restart required** 横幅 | 外部启动的 node 与保存的设置不一致，桌面端按约束不会停止外部节点 | 手动重启外部 node 使其读取新参数，或改用桌面端自有子进程（显式配置 `AGENT_MESH_NODE_BIN`） |
| 默认构建点击恢复后本地文件/Git 工作树未变化 | beta.10 默认仅恢复对话历史；破坏性工作树恢复仅在 `agentmesh_restore_dev` 开发/CI 构建保留 | 这是预期行为（UI/横幅会明确提示）；如需代码恢复请跟踪 [#84](https://github.com/devcxl/agent-mesh/issues/84)，不要把 dev 构建用于生产 |
| 默认构建恢复提示 active epoch / fencing token 错误 | Hub `PreflightRestoreCheckpoint` 对 active epoch 要求匹配 fencing token，拒绝时不改动状态 | 刷新会话状态/等待当前租约稳定后重试；确认错误文案中缺少 token 的提示，不要反复提交同一幂等键 |

## 8. 安全清单与已知限制

**上线前必做**：

- [ ] `hub.env` 0600、root 所有；KEK/JWT/S3 密钥不在仓库、日志、命令行或工单中。
- [ ] Hub 使用 `agent_mesh_app`（`NOBYPASSRLS`）运行；迁移角色只用于 goose/bootstrap。
- [ ] 公网仅开放 443/TCP+UDP；5432、22、7443 不对公网暴露。
- [ ] ACME 或自有证书有效；生产未开启 `AGENT_MESH_ALLOW_INSECURE_HTTP`。
- [ ] Node token 文件 0600；worktree 目录最小权限；沙箱默认断网。
- [ ] 已配置数据库 WAL 归档 + 离线 KEK/WG 私钥托管，并完成一次恢复演练。
- [ ] 若启用 OIDC：issuer 为 https、redirect URI 与提供方登记一致、要求 `email_verified=true`；确认不会按未验证邮箱关联既有账号（见 §3.8）。
- [ ] 定期轮换 JWT/KEK；吊销离职设备（`agent-cli node revoke`）。

**v0.0.1-beta 已知限制**：

- **Node 多会话**：默认/`--follow` 仍是一会话一进程；多会话请使用 `agent-node --daemon`（见 §4.5.1），新入网可用 `agent-node setup`（默认 daemon、`max_sessions=4`，见 §4.0）。桌面端 supervisor 已支持 queued/reused 状态与本地节点设置持久化/热应用（beta.10 起），但单会话 auto-follow 交接仍跟踪 [#85](https://github.com/devcxl/agent-mesh/issues/85)；[#154](https://github.com/devcxl/agent-mesh/issues/154) 剩余项为 Windows live daemon E2E 与 A2A daemon 模式共存。
- **节点 `setup` 的边界（beta.11）**：`--system` 仅支持 Linux systemd（Windows/macOS 继续使用既有安装脚本/plist）；远程 Hub 的 setup 生成用户态 WireGuard + 443/TCP WSS 回退配置，但远程真实用户态 WireGuard 握手未在默认 E2E/CI 中实测（配置生成/单元/假 TLS 路径已覆盖）。`agent-cli` 保持只做 Hub 侧管理，不运行/监督节点。
- **破坏性工作树恢复默认停用（#84 仍开放）**：beta.10 起默认/发布构建不提供 Node `/v1/worktree/restore*`、不执行启动期破坏性对账、Desktop 不调用 Node 恢复；默认只做显式**仅对话历史恢复**（不修改本地文件与 Git 工作树，含带/不带 Git 元数据的检查点；active epoch 无匹配 fencing token 时拒绝且不显示成功）。`-tags agentmesh_restore_dev` 构建保留实现与故障注入/真实 UI/真实二进制测试（独立 `dev-capability-restore` CI job），但**不是发布产物**。未解决/损坏 `restore-state` 会隔离受影响工作树并保留 artifact；#84 待后续独立启用 PR。
- **审批 cutover / 恢复限制**：跨节点重启审批恢复已支持，但 legacy/pre-cutover 审批不回填并 fail closed（需人工核对外部副作用后重建审批）；`claimed` 在途声明在崩溃后 fail closed 不自动重放；旧节点/新节点不得混跑同一 approval-paused/claim 会话（Hub-first 升级、先排空旧节点）；对旧 Hub 的先进审批操作会因 `Unimplemented`/claim 不可用而 fail closed。
- **桌面端限制**：Windows/macOS 真机交互与签名仍未自动化；桌面端无原生 Passkey 注册；外部节点设置变更需手动重启（Restart required 横幅）。
- **Windows AppContainer**：`auto` 依赖系统能力；不可用时高风险工具 fail closed。每 worktree 独立 profile，正常关闭会撤销 ACL 并删除 profile；进程强杀可能残留，需下次正常关闭或手工 `icacls /remove` 清理。`#42` 的真实桌面验证仍待完成。
- **无签名/公证**：macOS `.app`、Windows `.exe` 均未签名；无 `.dmg`、无 Windows 安装器。平台签名/公证由 [#87](https://github.com/devcxl/agent-mesh/issues/87) 跟踪。
- **`#4` 手工视觉检查**：macOS/Windows 的 IME、拖拽、大 Diff、流式 Markdown、剪贴板截图仍需人工验证。
- **A2A 端点**：默认关闭；开启即远程命令执行入口，必须只在 WireGuard 内网监听并保持短 TTL。
- **KEK 重加密**：使用 `agent-hub vault rotate-kek`（支持 `--dry-run`），轮换期间保留 `AGENT_MESH_VAULT_KEK_PREVIOUS`，确认全部密文重加密后再移除旧密钥。
- **入网命令提示**：`CreateEnrollmentTokenResponse.join_command` 返回 `agent-node setup --hub <URL> --enroll-token <TOKEN>`（推荐直接使用）；手工/自动化路径也可使用 `agent-cli node token/join`。
