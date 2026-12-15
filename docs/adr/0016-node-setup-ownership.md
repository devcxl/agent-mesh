# ADR-0016: 节点一键接入与 `agent-node` / `agent-cli` 职责边界

- 状态：已采纳
- 日期：2026-12-15
- 关联：[CONTEXT.md](../../CONTEXT.md)、[设备执行节点](../architecture/node.md)、[第一次运行](../guide/first-run.md)、[自托管部署指南](../ops/self-hosting.md)

## 背景

在此之前，Node 入网需要一个多步骤流程：用 `agent-cli node token` 签发令牌、单独生成 WireGuard 密钥、`agent-cli node join` 保存会话令牌、写 `node.env`/token 文件、注册 worktree、配置 daemon 与 systemd unit。步骤分散在 CLI、脚本和手工文档中，容易漏掉权限、WireGuard 数据面、工作树或配置优先级，且 `agent-cli` 与 `agent-node` 的职责边界不够清晰。

## 决策

1. **节点运行时保持独立**
   - `agent-node` 继续作为独立二进制；不把节点合并进 `agent-cli`。
   - `agent-cli` 只负责 Hub 侧管理（登录、工作区、成员、入网令牌、设备、工作树登记），不运行、不监督 Node。
   - `agent-node` 拥有节点生命周期与本地 onboarding：`agent-node setup`、`agent-node status`、`agent-node doctor`。

2. **`agent-node setup` 作为主入网路径**
   - 交互路径：`agent-node setup --hub <URL>` 提示邮箱/密码（密码无回显、仅内存使用），登录后选择 workspace（唯一时自动选择）、创建 `worker_node` 入网令牌、加入设备、生成 X25519/WireGuard 密钥对、自动检测当前 Git worktree 或使用可重复的 `--worktree PATH` 注册、写入配置与独立密钥文件，默认启动常驻 daemon（`max_sessions` 默认 4）。
   - 非交互/CI 路径：`--enroll-token <token>` 跳过登录与令牌创建；`--no-run` 只写配置；`--force-rejoin` 忽略已有令牌重新登录/入网。
   - 幂等重跑：已有有效设备令牌、配置和 Hub 可达时复用现有令牌与密钥（不重复创建设备/不递增 token version）；仅补充/更新 worktree。令牌过期或被拒绝时重新登录或要求显式重新入网。
   - 保留既有单会话、`--follow`、`--daemon` 与所有既有 flag/env 兼容用法。

3. **配置与密钥边界**
   - `agent-node` 支持非密钥 JSON 配置（`--config`，默认 `os.UserConfigDir()/agent-mesh/node.json`，0600，原子写入）。
   - 优先级：**显式 CLI flag > 环境变量 > 配置文件 > 默认值**；配置文件不存在时既有行为不变。配置中的相对路径相对配置文件目录解析。
   - 设备会话令牌、WireGuard 私钥、密码、入网令牌永不写入配置或日志；令牌与 WG 私钥使用独立 0600 文件（`node.token` / `node.key`）并在配置中只保存路径。
   - 配置在凭证之后最后原子替换；失败不会留下可启动的半配置。

4. **连通性自动选择**
   - Loopback Hub（`localhost` / `127.0.0.1` / `::1`）：默认使用本地内网地址 `http://127.0.0.1:7443`（可用 `--internal-url` 覆盖），不启用 WireGuard；loopback 明文 HTTP 允许但给出仅开发用警告。
   - 远程 Hub：`--hub` 必须 HTTPS；使用 JoinMesh 返回的 WireGuard 参数，默认启用进程内用户态隧道（`wg_enabled=true`），内部 URL 从 mesh CIDR 推导为 `http://<mesh-hub-ip>:7443`（如 `http://10.66.0.1:7443`），公网 Hub origin 作为 443/TCP WSS 回退地址。
   - 不扩宽 Hub 公网平面：登录/入网令牌/JoinMesh 走公网，设备专属的 worktree/discovery RPC 仍走内网平面（setup 在远程场景会先经用户态隧道验证连通性）。

5. **`--system` 的 Linux systemd 用户模型**
   - 通过 `sudo agent-node setup ... --system` 调用时，使用 `$SUDO_USER` 作为服务 `User=`/主组，保留 systemd 加固指令，并自动把已注册 worktree 路径与状态/运行目录写入 `ReadWritePaths`。
   - 安装当前二进制到 `/usr/local/bin/agent-node`，配置/令牌/WG 私钥写入 `/etc/agent-node/`（config 非密钥 0600、token/key 0600，均归服务用户），状态目录 `/var/lib/agent-node`、运行目录 `/run/agent-node`；写入 `agent-node.service` 前若内容不同则备份旧 unit 为 `.bak`；执行 `daemon-reload`、`enable`，非 `--no-run` 时重启并校验 active。
   - `--no-run` 与 `--system` 组合只安装/启用服务文件，不启动服务。
   - 纯 root 且无 `SUDO_USER` 时回退到专用账号 `agent-mesh-node` 并提示 worktree 权限要求；非 Linux 平台 `--system` 返回明确不支持信息，继续使用既有平台安装脚本。

6. **`status` / `doctor` 由 `agent-node` 提供**
   - `agent-node status` 读取配置/本地服务令牌/socket（UDS 或 Named Pipe），调用本地 `/v1/status`，输出模式、状态、会话与错误（可选 JSON），不输出密钥。
   - `agent-node doctor` 检查配置文件与令牌/密钥权限位及秘密字段、设备令牌过期时间、WG 参数、worktree/git 可用性、Hub 可达性与设备鉴权、沙箱/宿主 posture、state-dir 恢复隔离状态与系统配置下的 systemd 状态；可操作失败返回非零，不输出秘密。

## 备选方案

- **合并进 `agent-cli`**：拒绝。节点运行时需要跨平台常驻、沙箱、本地服务与系统服务集成；CLI 面向 Hub 管理，合并会扩大权限面并混淆“管理端”与“执行端”，也不利于独立发布与最小安装。
- **只保留外部安装脚本/手工流程**：拒绝作为主路径。脚本无法完成登录→选择 workspace→创建令牌→加入→登记 worktree 的交互闭环，且容易遗漏配置优先级、幂等与密钥边界；安装脚本保留为高级/离线回退。
- **`--system` 默认创建专用系统账号**：拒绝作为默认。`sudo` 调用时以调用用户运行可让 worktree 权限自然匹配，避免用户每次额外 chown；仅纯 root/无 `SUDO_USER` 时回退专用账号，并明确提示 worktree 权限。

## 后果

- 新用户可通过一条 `agent-node setup --hub <URL>` 完成本地节点入网，CI/自动化通过 `--enroll-token --no-run` 复用同一套实现与安全约束。
- `agent-cli` 命令保持不变，仍可用于 Hub 管理、服务端脚本和手工 worktree 补充。
- 新增配置/密钥/系统服务行为均由单元测试与真实二进制 E2E 覆盖；平台服务安装（Windows/macOS）仍沿用现有脚本与 plist，`--system` 当前仅支持 Linux systemd。
