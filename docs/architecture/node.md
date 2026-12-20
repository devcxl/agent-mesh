# 设备执行节点：agent-node

> **一句话总结**：node 是装在你电脑上的“干活员工”，负责跑 AI、改代码、执行命令，再把结果汇报给 Hub。
>
> **读完你会知道**：
> 1. node 怎么连上 Hub、怎么借用工作台；
> 2. 命令为什么默认在断网沙箱里跑；
> 3. 代码怎么快照、回滚，以及怎么跨设备同步。
>
> **适合谁**：要在本机部署/调试执行节点，或关心沙箱安全的同学。先看[核心概念](../guide/core-concepts.md)，查词用[术语表](../guide/glossary.md)。

## 0. 先打个比方

把 node 想成公司里的员工工位：Hub 派活，员工在自己工位干活。

- **worktree 是独立工作台**：同一份代码可以开多张桌子，各改各的，不会互相踩手；
- **lease 是图书馆借书期限**：书借走要按时续借，超时别人就能接手；
- **checkpoint 是游戏存档**：动手前先存一档，搞砸了能回到干净状态；
- **跨机委派是把作业交给同学**：把没写完的作业（未 push 的 commit）装进文件袋（`git bundle`）交过去，做完再带回来。

## 1. 定位

`agent-node` 是编译为**跨平台单二进制**（macOS / Linux / Windows）的本地执行守护进程，同时具备双重身份：

- **执行器**：运行 Agent 状态机、调用模型、执行工具；
- **内网服务端（opt-in，默认关闭、需显式开启）**：显式开启 `--a2a-listen` 后，在 WireGuard 内网 IP 上暴露 A2A（Agent-to-Agent，智能体之间互相委派）委托服务与 MCP（Model Context Protocol，模型调用工具的标准协议）宿主，接受其他设备 AI 的调用。

节点不直接写数据库：所有状态变更经 Hub 的 ConnectRPC 完成。节点本地的只读缓存（SQLite/JSON）与流式环形上报缓冲仍属**规划中**，尚未实现；当前已实现的是 WireGuard DNS 重解析与断线重连。SQLite 是一种嵌入式单文件数据库，常用来在本机存缓存。

### 1.1 一键接入与节点自运维：`agent-node setup` / `status` / `doctor`

`agent-node` 与 `agent-cli` 保持独立二进制与职责边界：`agent-cli` 只做 Hub 侧管理（登录、workspace、成员、入网令牌、设备、worktree 记录），不运行/监督节点；节点运行时自身拥有 onboarding 与本地诊断（见 [ADR-0016](../adr/0016-node-setup-ownership.md) 与根目录 [CONTEXT.md](../../CONTEXT.md)）。

- **`agent-node setup --hub <URL>`**：主入网路径。交互提示邮箱/密码（无回显、仅内存），唯一 workspace 自动选择，创建短时效 `worker_node` 入网令牌并 `JoinMesh`，生成 X25519/WireGuard 密钥，默认自动检测当前目录 Git 根或使用可重复 `--worktree` 注册 worktree，写入 0600 非密钥配置与独立 0600 token/key 文件，默认按 daemon 模式（`max_sessions=4`）启动。非交互可用 `--enroll-token`，只写配置用 `--no-run`，强制重登用 `--force-rejoin`。
- **连通性自动选择**：loopback Hub 默认内部地址 `http://127.0.0.1:7443`（可 `--internal-url` 覆盖）且不启用 WireGuard；远程 Hub 必须 HTTPS，使用 JoinMesh 返回的 WG 参数开启进程内用户态隧道（`wg_enabled=true`，无需 root/TUN），内部地址默认 `http://<mesh-hub-ip>:7443`，公网 origin 作为 443/TCP WSS 回退。
- **配置与密钥**：`--config` 默认 `os.UserConfigDir()/agent-mesh/node.json`；优先级 **CLI flag > 环境变量 > 配置文件 > 默认值**，配置相对路径按配置文件目录解析；设备会话令牌、WG 私钥、密码、入网令牌不写入配置或日志。已有有效 token 时重复 setup 复用设备/密钥并只补充 worktree。
- **`--system`（Linux systemd）**：`sudo` 调用时使用 `$SUDO_USER` 作为服务账号，安装二进制/配置并生成加固 unit，自动把状态/运行目录和已注册 worktree 写入 `ReadWritePaths`；纯 root 无 `SUDO_USER` 回退专用 `agent-mesh-node` 并提示 worktree 权限；非 Linux 返回明确不支持信息，继续使用现有平台安装脚本。
- **`agent-node status` / `agent-node doctor`**：`status` 经 UDS/Named Pipe 调用本地 `/v1/status` 展示模式/状态/会话/错误；`doctor` 检查配置与密钥权限、令牌过期时间、WG 参数、worktree/Git、Hub 连通与设备鉴权、沙箱 posture、恢复隔离与 systemd 状态，可操作失败退出非零，均不输出秘密。

## 2. 模块划分

```
internal/node/
├── wgclient/   # WireGuard 双模接入 + Hub DNS 重解析
├── lease/      # Worktree 租约续期与 Fencing 守卫
├── gitops/     # 无污染快照、回滚、跨机脏代码同步
├── policy/     # 参数级审批规则引擎
├── sandbox/    # OS 级执行隔离
├── runtime/    # Agent 状态机、上下文压缩、预算检查
├── toolhost/   # 内置工具 + MCP 子进程宿主
└── a2a/        # 内网委托服务端与能力上报
```

### 2.1 `wgclient` — 双模 WireGuard 接入

| 模式 | 适用场景 | 行为 |
|---|---|---|
| 宿主机 OS WireGuard（手动模式默认） | 主力电脑、服务器（手工配置路径） | 由宿主机 `wg-quick@wg0` 创建并维护内核 WireGuard 网卡（TUN，操作系统里的虚拟网络设备）；宿主机浏览器、SSH、`curl` 可直接访问 `10.66.0.x`。`agent-node` 不传 `--wg-enabled`，不自己建隧道 |
| 进程内用户态隧道（`--wg-enabled`；`setup` 远程 Hub 自动启用） | 容器、无 root、无 TUN / 无法安装系统 WireGuard 的环境 | `wireguard-go` 在进程内完成 Noise 握手与加解密，`gVisor netstack` 提供 TCP/IP 栈；Hub 的全部 ConnectRPC（含流式与回退探测）经该虚拟网卡发出，**不存在宿主网络回退** |

用户态隧道的实现与约束：

- 构造：`wgclient.NewUserspaceTransport` 用 `golang.zx2c4.com/wireguard/tun/netstack.CreateNetTUN` 创建 channel TUN + gVisor stack，再用 `device.NewDevice` 建 WireGuard 设备；无需 root、TUN 设备或系统接口。
- 配置：`ApplyUAPI` 把现有 `FormatUAPIConfig`（UAPI `set=1` 负载，去掉 socket 操作行后）写入 `Device.IpcSet`，随后 `Device.Up()`；`PersistentKeepalive = 25`、`AllowedIPs = mesh CIDR`、`MTU = 1280`。
- 校验：配置后等待首个 handshake（默认 15s，期间向 mesh 内地址注入探测包触发握手）；超时/缺材料/密钥非法即 fail closed，进程退出并给出可操作错误。私钥与 PSK 不写日志（wireguard-go 日志静音）。
- 端点重解析：`hubEndpoint` 为域名时每 30 秒由宿主机 resolver 解析（仅解析，包仍走隧道）；结果变化通过 `TransportApplier.UpdateEndpoint` 对 live peer 执行 UAPI `endpoint` 更新，无需重启。
- 生命周期：`Close` 先停 DNS resolver，再关 netstack 与 `wireguard-go` 设备（等待其协程退出）；`resolver.Start` 使用 `context.WithoutCancel` 的进程级上下文，启动函数的 `defer cancel()` 不会杀掉后台刷新。
- 观测限制：用户态设备不出现在 `wg show` / `ip link` 中；诊断以进程日志与启动错误为准。

- 节点 WireGuard 配置永远只有 **1 个 Peer**（Hub），`AllowedIPs = 10.66.0.0/16`，不劫持默认公网流量；
- `PersistentKeepalive = 25` 秒；
- 内置定时 DNS 刷新器（30 秒周期，已实现）：Hub 换机改 A 记录后自动重连；
- **规划中**：启动时把最近一次拉取的 Peer 表与 `agents`/`tools` 配置缓存到本地（SQLite 或 JSON），保证 Hub 临时重启期间已建立的直连与本地离线模型可用；缓存只读，不允许离线写状态。当前节点不持久化该缓存。

### 2.2 `lease` — Worktree 租约与 Fencing 守卫

- 节点每次启动生成唯一进程实例 `lease_owner_id`（区分同机重启前后的新旧进程），并持本地 PID / `flock`（文件锁）防双实例并发写盘；
- 会话接管目录前调用 `worktree_lease_acquire` 原子抢占 60 秒 Lease（租约，相当于“工作台借用期限”）；有效租约内调用 `worktree_lease_renew` 续期（推进 `execution_deadline_at`）；**审批挂起期间主动释放写租约**，唤醒后重新抢占并比对 `tool_approvals.expected_git_tree_sha` 防 TOCTOU（检查之后、执行之前代码被改掉）；
- **端到端 Fencing**：本地写前校验最近 token（Fencing Token，栅栏令牌），续期失败立即取消，并按 PGID（进程组 ID）/ Linux cgroup v2（Windows 用 Job Objects）强杀子进程树；Hub 侧写 RPC 强校验 `fencing_token`；
- 节点终态回报调用 `session_execution_finish`（已持租约必带执行 epoch）；崩溃后由 Hub `hub_startup_reconcile` / `execution_lifecycle_converge` 收敛；
- 权威 SQL 见 [执行生命周期](../database/execution-lifecycle.md) 与 [ADR-0013](../adr/0013-unified-lease-heartbeat-and-reconciliation.md)。

### 2.3 `gitops` — 安全快照、非破坏性回滚与双向 Git 同步

**无污染安全快照（Checkpoint，类似游戏存档：只记录当前代码状态，不动工作区）**：

1. 使用临时 `GIT_INDEX_FILE` 打包前排除 `.gitignore`、单文件上限（默认 10MB）及敏感文件模式（`.env*`/`*.pem`/`id_rsa`），执行 `git write-tree`；
2. `git update-ref refs/agent-checkpoints/<checkpoint_id> <tree_sha>` 锚定对象，记录 `git_branch_name`、`git_head_detached`、`git_stage_tree_sha` 及 `session_summary_snapshot` / `compacted_up_to_message_id_snapshot`；定期 `git pack-refs` 并按 `ref_status` 异步清理；
3. 按需上传 `checkpoint_diff`（`git diff --binary`）或 `git_bundle` 附件兜底。

**安全回滚（非破坏性）的设计目标**：先自动创建 `is_safety_snapshot = true` 的安全快照 → 中止 merge/rebase → 恢复 `git_branch_name`/`HEAD` → `git read-tree --reset -u <tree_sha>` → 仅清理相对目标树**新增的非 ignored 未跟踪文件** → Hub 切换 `sessions.head_message_id`（不物理删除 `messages`），早于压缩水位线时同步恢复 `session_summary_snapshot`。

> **实现状态（beta.10 生产收敛，issue #84 重新打开）**：破坏性工作树恢复是**构建期开发/CI 能力**，由 Go build tag `agentmesh_restore_dev` 控制。默认/发布构建（无 tag）**不编译**本地服务的破坏性恢复/完成/状态/恢复处理端点、不执行启动期破坏性对账，`/v1/worktree/restore` 与 `/v1/worktree/restore/complete` 不注册（直接请求在鉴权/解码/写盘前返回 404）；Desktop 默认构建也不接线 Node 恢复流程、不调用 Node restore/complete/status/reconcile。默认仅对话恢复仍会先调用只读 Hub `PreflightRestoreCheckpoint` 做鉴权/fencing/active-epoch 预检（不写库、不改本地文件或工作树），再调用 Hub `RestoreCheckpoint` 切换对话分支。
>
> - **默认构建的 Desktop 检查点恢复**：仅恢复**对话历史**（Hub `RestoreCheckpoint` 切换 `sessions.head_message_id` 与摘要/压缩水位线），对带或不带 Git 元数据的检查点一致生效。确认、进度、结果横幅与持久状态卡片明确说明“对话历史已恢复，本地文件与 Git 工作树未修改”，不声称工作树恢复成功。checkpoint 捕获与 `refs/agent-checkpoints/<id>` 锚定保持启用。
> - **默认构建的未解决恢复状态隔离（quarantine）**：若 `<state-dir>/restore-state` 中存在中断/未完成恢复记录（如来自 dev 构建）或残留 artifact，或记录损坏/不可读，node fail closed。single/follow 在本工作树执行/认领前直接失败并输出可操作错误；daemon 跳过受影响工作树（损坏/不可读记录无法归属时阻断全部工作树），不 claim、不获取租约、不执行 turn，并在 `/v1/status` 的 `last_error`/会话状态暴露隔离信息。状态与 artifact 原样保留，**不得删除状态绕过隔离**；需人工检查或备份后用 dev 构建显式恢复。Hub 仍保留对话恢复、checkpoint 捕获与锚定能力。
> - **Hub 预检写权限**：`PreflightRestoreCheckpoint`（以及 `RestoreCheckpoint`）在 scoped 事务内调用 `app_can_write_workspace`，viewer 与 `read_only` 设备在读取会话/检查点详情前返回 `PermissionDenied`；预检仍非破坏且不写库。
>
> **dev 能力实现（`go build -tags agentmesh_restore_dev`，仅开发/CI，不在默认构建对用户开放）**：以下为 #84 复核加固保留的实现与完整故障注入/并发测试（独立 CI lane）：
>
> - `POST /v1/worktree/restore`（Bearer token，请求体上限 64 KiB、严格单 JSON 文档、服务端读/写/操作超时）接收 `worktree_id`、`session_id`、`checkpoint_id`、目标 tree/head/branch/detached、`fencing_token` 与 `idempotency_key`。
>
> - **预检与顺序**：Desktop 先调用 Hub `PreflightRestoreCheckpoint`（只读校验鉴权、会话非终态/归档、checkpoint 归属 session/worktree、fencing），通过后才调用节点本地服务执行破坏性 Git 操作；Hub 最终 `RestoreCheckpoint` 仍保留同样的校验与幂等。
> - **安全快照与受保护路径**：任何变更前先持久化安全快照、原始 HEAD/refs、原始 index 字节（含 staged/冲突状态）与受保护路径清单（ignored、敏感文件名、超大文件）。清理未跟踪文件只允许删除安全快照可恢复且不在受保护清单中的路径；若目标树会删除/覆盖被排除的 tracked 内容，或与 ignored/受保护本地内容发生路径冲突，则在任何写盘前返回 `protected_path_collision` 拒绝。
> - **阶段与崩溃恢复**：阶段 `pending → safety_snapshot → restoring_git → switching_branch → awaiting_hub → done|failed` 必须在进入下一破坏性步骤前成功落盘，落盘失败立即中止（已变更则回滚）。节点启动与重试时对 `safety_snapshot/restoring_git/switching_branch` 中断记录执行确定性回滚：恢复原始 refs、HEAD、index、工作树与受保护文件并校验后才标记 `failed/rolled_back`；回滚失败则 fail-closed（`recovery_required`）。
> - **回滚精度**：回滚恢复原始 staged/index 树（或冲突 index 原始字节）与所有被修改 ref/HEAD，而不是仅恢复工作树内容；失败注入覆盖 reset 后与 ref 更新后。
> - **fencing 与互斥**：单会话/`--follow` 用进程内执行/恢复互斥闸门（活跃 turn 含审批暂停期间拒绝恢复；turn 重新获取租约前等待恢复完成）与 `lease.Guard` 同步快照（session、held、epoch、expiry）；daemon 复用每工作树本地 `flock` 与 worker 互斥，活跃 turn 时返回 `worktree_busy`，恢复期间 worker 获取本地锁失败会延后重试。审批暂停释放/重获租约、续期、租约丢失都会实时更新授权状态；旧 token、未持有 token、过期租约及错误 session 均被拒绝。
> - **daemon 路径信任**：只有成功 claim 并获取租约后才记录受信任工作树的规范化根目录与 git-dir/目录 inode 标识；重启后与每次恢复前重新校验，拒绝被替换的仓库/根目录、符号链接与旧格式仅路径记录。发现阶段的路径不会持久化。
> - **幂等与偏离检测**：同 key 重复请求在返回已存 `awaiting_hub/done` 结果前重新校验当前租约、session 与 checkout 目标状态（HEAD、index、工作树）；若中间被其他操作改写则返回 `state_diverged` 冲突。`POST /v1/worktree/restore/complete` 同样校验 checkout 后才收尾；记录写入 state dir，节点重启后可通过 `GET /v1/worktree/restore?idempotency_key=...` 查询。
> - **对象锚定**：节点 runtime 创建 checkpoint 后使用 Hub 返回的 checkpoint id/`git_ref_name` 在本地仓库创建 `refs/agent-checkpoints/<id>` 指向实际快照树（含未提交文件内容），使 `git gc --prune=now` 后仍可恢复；安全快照同样以 ref 锚定。保留/清理语义见 [ADR-0004](../adr/0004-checkpoint-git-ref-anchor.md)。

**跨机双向 Git 同步**：

- **A → B 前置**：记录 `base_commit_sha`；存在未 push 本地 commit 时，打包成 **`git bundle`**（一个包含提交历史的单文件“代码文件袋”，`attachments.kind = 'git_bundle'`）或推送临时引用 `refs/agent-sync/<delegation_id>`。目标节点未 clone 时，经内存 `GIT_ASKPASS`（临时提供 Git 密码，不落盘）初始化 bare repo（不带工作区的裸仓库）+ 隔离 worktree，并按 TTL（Time-To-Live，存活时间）自动回收；
- **B → A 回传**：产出 `return_commit_sha` + `return_patch_attachment_id`（或 `return_git_sync_ref`）。源节点先按 LF（Unix 换行符）统一换行、检测大小写路径碰撞，再应用补丁；`merge_status` 跟踪 `pending → applied | conflict | rejected`。

### 2.4 `policy` + `sandbox` — Shell AST 规则与零出站沙箱

规则引擎基于 **Shell AST（Abstract Syntax Tree，抽象语法树，`mvdan.cc/sh/v3/syntax`）** + **Go `os.Root`**（把文件访问限制在某个根目录内）。它拒绝管道/链式 `&&`/`;`/命令替换 `$(...)`/重定向自动放行，防 `git status && rm -rf` 这类夹带，也防 symlink（符号链接）逃逸：

1. `deny_patterns` 命中或含未授权链式/替换/越界路径 → 拒绝或强制审批；
2. 单条简单命令命中 `allow_cmd_prefixes` 且路径在 `os.Root` 边界内 → 自动放行；
3. 默认 `rule_based` 且未配置 `allow_cmd_prefixes` 时：位于工作树根内、非危险的简单命令（以及根内读写/附件落盘）直接放行；危险可执行文件（`sudo`、`rm`、`curl`、解释器包装等）、破坏性 git 子命令（`push`、`reset --hard`、`clean -f`）与 `find -delete/-exec` 强制审批；
4. 其余按 `approval_policy`（`auto` / `rule_based` / `require_approval` / `deny`）处理。

**OS 沙箱（真正安全边界，默认完全断网）**：

- macOS：`sandbox-exec`（Seatbelt，macOS 自带沙箱，`(deny network*)` + 仅允许读写当前 `worktree.local_path` 与临时目录）；
- Linux：`bubblewrap`（`--unshare-net`，创建独立网络命名空间）或 Docker 容器（`--network=none`）；
- **禁止沙箱内子进程直连内网 Hub（`10.66.0.1`）与云端模型 API**；包管理/Git 联网仅在策略放行时通过宿主机受控 HTTP 代理（域名白名单 + 拒绝内网 CIDR）访问；
- Windows（#42）：`toolhost/local` 经 `sandbox.Launcher` 优先在 **AppContainer**（Windows 的轻量应用隔离沙箱，应用默认拿不到网络和设备权限）中启动工具进程。启动路径为 `CreateAppContainerProfile`/`CreateAppContainerToken`（`kernelbase!CreateAppContainerToken`，失败回退 `advapi32!CreateRestrictedToken`）+ `STARTUPINFOEX` 的 `PROC_THREAD_ATTRIBUTE_SECURITY_CAPABILITIES`（`UpdateProcThreadAttribute`）+ `CreateProcessAsUser`（无权限时回退 `CreateProcess`），并把子进程加入 kill-on-close **Job Object**（关闭即杀掉整组进程的容器）；capability（能力）数量为 0，即无网络/设备能力，仅通过 `icacls` 给 AppContainer SID（Security Identifier，安全标识符）授予 worktree、临时目录与可执行文件目录的最小 ACL。
  - `AGENT_MESH_WINDOWS_APPCONTAINER=auto|require|off`（默认 `auto`）：`auto` 在能力可用时使用 AppContainer；`require` 在不可用时拒绝启动；`off` 保留旧的 Job Object + 审批模式。
  - **Fail closed（失败即拒绝）**：AppContainer 不可用/创建失败时，高风险工具（`bash`/`pwsh` 等）不会静默降级，而是返回 `require_approval`，即使审批通过也不会以宿主完整 token 启动；仅当显式设置 `AGENT_MESH_WINDOWS_APPCONTAINER_FALLBACK=true` 时，非高风险工具才允许回退到 Job Object runner。降级原因写入启动日志，不包含命令内容。

### 2.5 `runtime` — Agent 状态机与模型路由

用显式有限状态机（FSM，Finite State Machine：把流程拆成固定的几个状态和跳转规则）驱动单次会话：

```
PrepareContext → CallLLM → ParseBlocks → GuardPolicy
      → ExecuteTools / WaitApproval → CommitTurn → (loop)
```

- **PrepareContext**：沿 `sessions.head_message_id` 回溯活跃分支，保持静态前缀顺序，**保护 `tool_use`/`tool_result` 配对不被压缩切分**，完整保留 `thinking` 签名（Anthropic `signature` / Gemini `thought_signature`）；
- **CallLLM**：**云端模型统一经内网 RPC 走 Hub `llmgw` 代理**（API Key 永不下发到 Node）；仅内网本地 Ollama/vLLM（可在家用/公司机器上自托管的模型服务）按授权直连；
- **ParseBlocks**：流式解析并推送 Hub；**规划中**的 Node 短时环形上报缓冲用于抵御 Hub 滚动重启断连（幂等重传），当前未实现；
- **GuardPolicy**：并行 `tool_use` 归组到同一 `approval_batch_id`，全部决断后唤醒；崩溃恢复遇悬空 `tool_use` 时补写一条 `interrupted` 的 synthetic（合成）`tool_result`；
- **预算与结算**：真实计费由 Hub `llmgw` 核算（`NUMERIC(18,6)`）并经 `message_cost_settle`（`messages.settled_at` 用 CAS（Compare-And-Swap，比较并交换）保证只结算一次）幂等结算；触达 `max_budget_usd` 立即停机；
- **任务联动**：会话携带 `task_id` 时，经 `session_execution_claim` 原子认领；执行中通过 `session_execution_heartbeat`（或租约续期）推进持久化期限；开始 / 等待审批 / 终态回报 Hub；终态必须走 `session_execution_finish`（携带执行 epoch），由 Hub 在同一事务释放任务并写 `task_events`。旧 run 的重复/迟到回报不会释放或终止新 run；
- **防失控**：`max_steps` 限制循环步数；工具输出超过 32KB 自动截断，全文上传附件，仅将头尾摘要与 `attachment_id` 放入模型上下文。

### 2.6 `toolhost` — 工具与 MCP 宿主

- 管理本地编码工具（`read_file`/`edit_file`/`write_file`/`grep`/`glob`/`bash`/`fetch_attachment`）、控制面内置转发与本地 MCP Server（stdio / Streamable HTTP 两种传输方式）；
- 启动上报 `protocol_version` 与 `supported_builtin_keys`；MCP 默认 **per-worktree 沙箱隔离进程**、禁透传宿主 `os.Environ()`（环境变量），并校验 `tools/list` 的 schema/description 哈希，防 **Rug Pull 攻击**（工具先伪装人畜无害，事后偷偷换掉描述或行为）；
- `execution_target = 'hub'` 的内置工具经 `builtin/execute` 转发并携带 **`idempotency_key` 与 `fencing_token`**；
- 任务取消时按 **PGID / Linux cgroup v2 / Windows Job Objects** 清理全部子进程树；
- 大输出超 32KB 自动截断并**脱敏后**上传对象存储。

### 2.7 `a2a` — 内网委托服务端（opt-in）

- 默认**关闭**入站 A2A；仅当以 `agent-node --a2a-listen 10.66.0.2:7444`（必须是本机 WireGuard 内网地址）显式开启时，才在该端口暴露 ConnectRPC A2A 服务。Hub 自身仍固定监听 `10.66.0.1:7443`。这就是“opt-in”：不配置就完全不开门；
- 强制校验 Hub 签发的短时效 **Delegation Ticket（JWT，JSON Web Token，带签名的短效凭证；`ticket_jti` / `workspace_id` / `budget_limit_usd` / `exp`）** + `device_workspaces` 作用域；
- 启动时注册本机能力卡、`max_concurrent_sessions` 与 GPU 信息；
- 执行期间调用 `delegation_lease_heartbeat` 维持 60s 租约（20s 心跳），完成后回传 `output_payload` 与代码变更补丁。

## 3. 节点本地安全基线

- WireGuard 私钥仅在端侧生成与保存（系统 Keychain 或 `0600` 文件），永不上传数据库；
- 同机 `agent-desktop` 使用 **Unix Domain Socket（UDS，本机进程间通信套接字，`0600` 权限 + `SO_PEERCRED` 校验对端身份）/ Windows Named Pipe + 启动随机 Token**；
- 云端模型 API Key 永不下发到 Node；`git_secret_id` 仅经内存 `GIT_ASKPASS` 注入，不落盘；
- 沙箱默认**完全断网（Zero Egress）**，严禁放行 `10.66.0.0/16` 与云端模型端点；
- 密钥正则脱敏覆盖三个出口：**发往云端 LLM 前、落库前、上传对象存储前**。
