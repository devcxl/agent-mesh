# Agent-Mesh 项目缺口分析

审查基线为 `dcdf827`，日期为 2026-12-11；beta.4 复审基线为 `83d8484`（2026-12-11）。范围覆盖 Hub、Node、Desktop/Web、数据库集成测试与自托管发布。优先级按实际使用影响划分。P1 涉及执行状态、数据完整性或核心流程，P2 涉及后台可靠性与发布验收。标为「源码确认」的条目已追踪生产调用路径，影响场景基于该路径推断。

## 优先级概览

| 优先级 | 缺口 | 用户或运维影响 | 复核状态（2026-12-11，beta.4 基线 `83d8484`） |
|---|---|---|---|
| P1 | [回复交付与终态脱节](#p1-回复交付与终态脱节) | 会话可显示完成，最终回复却未写入 Hub。增量确认后也可能出现恢复缺口 | 已修复（#81/#83），回归断言保留；beta.4 全量竞态测试通过 |
| P1 | [检查点只恢复对话分支](#p1-检查点只恢复对话分支) | Desktop 显示恢复成功时，本地工作树可能仍处于原状态 | UI/文档已改为“仅对话分支”；工作树闭环仍由 [#84](https://github.com/devcxl/agent-mesh/issues/84) 跟踪，本轮未实现 |
| P1 | [首次执行缺少工作树注册与派发](#p1-首次执行缺少工作树注册与派发) | 全新部署可入网和创建会话，启动真实执行仍依赖额外配置或外部编排 | 注册/查询 RPC + CLI 已实现；单会话自动派发仍由 [#85](https://github.com/devcxl/agent-mesh/issues/85) 跟踪 |
| P2 | [后台队列会漏掉待处理记录](#p2-后台队列会漏掉待处理记录) | 突发负载、入队失败或重启后，标签和记忆可能一直缺失 | 启动对账已完成（#90，记忆/标签，含单测）；进程内突发丢弃窗口仍按后续增强处理 |
| P2 | [发布验收缺少真实执行链路](#p2-发布验收缺少真实执行链路) | 控制面测试通过后，仍需验证实际进程、网络切换与桌面交互 | 已实现（#103）并关闭 [#86](https://github.com/devcxl/agent-mesh/issues/86)；beta.4 门禁中 `TestRealBinariesEndToEnd` 再次通过 |
| P2 | [跨进程 Trace 与运维文档不完整](#p2-跨进程-trace-与运维文档不完整) | 可查看局部信号，跨 Hub 和 Node 的排障仍需手工关联 | 文档已校正接线矩阵；出站传播仍由 [#88](https://github.com/devcxl/agent-mesh/issues/88) 跟踪 |
| P2 | [桌面发布包缺少平台签名](#p2-桌面发布包缺少平台签名) | macOS 和 Windows 用户首次安装需要手动放行 | 未实现且未伪造；仍由 [#87](https://github.com/devcxl/agent-mesh/issues/87) 跟踪 |

## beta.4 复审：本轮修复的审计项（2026-12-11）

下表只列 alpha 审计后已合入 `main` 的修复。提交号为合入提交，括号内为 PR。未列出的条目仍按上方优先级概览处理。

| 审计项 | 修复内容 | PR / 提交 |
|---|---|---|
| P1-3 | 全局 Secret 与 KEK 轮换接线：管理端可创建 `workspace_id IS NULL` 的全局 Secret，补齐 `agent-hub vault rotate-kek` 入口 | #91 `af20d48` |
| P1-14 | 标签分类策略 CRUD（版本化乐观并发、幂等、校验）、`ReclassifyTask` 强制重跑、标签父子环检测、`builtin.TaskChangeHook` 内建钩子；迁移 00011 | #98 `78ab3bc` |
| P1-15 | 附件生命周期 API：列表、删除（墓碑 + 对象清理）、用量/配额（advisory lock、`ResourceExhausted`、重放安全）；迁移 00012；启动存储 GC | #97 `cc71ad7`、#91 |
| P1-18 | `--wg-enabled` 接入真实 `wireguard-go` + gVisor netstack 用户态隧道，握手失败即关闭；移除宿主网络回退；双 peer 真实隧道测试 | #96 `2b13183` |
| P1-24 | Windows 沙箱/命名管道加固：`shell32` 加载、`LocalFree`、挂起启动后赋 Job Object、每 worktree 独立 AppContainer、`go-winio` + 用户 SID DACL + `PIPE_REJECT_REMOTE_CLIENTS` | #95 `740bef7` |
| P1-31 | Web Push 生产化：VAPID 配置、动态 `/config.json`、订阅/取消/测试、真实浏览器 service worker E2E | #93、#94 `241fc0c` |
| P1-38 | Windows 原生 SCM 服务：`--run-service` 走 `windows/svc`，安装器注册低权限服务，`icacls` 使用通用 SID 并检查退出码 | #95 `740bef7` |
| P1-40 | `/readyz`（带 DB Ping）+ 队列深度采集器 + 心跳 gauge + Collector 回环/告警指标/成本单位修正 | #104 `7998298` |
| A2A | Delegation Ticket 改用 Ed25519/EdDSA（kid 轮换、算法固定），HS256 保留为兼容回退 | #100 `2349532` |
| 认证 | OIDC 生产登录：discovery、JWKS 校验、授权码交换；适配器隔离以保持 desktop 模块依赖面 | #101 `0a10136` |
| 认证 | Passkey/WebAuthn 生产注册与登录（迁移 00013，challenge/credential 表）；当前仅服务端 API，Web/Desktop 按钮与设置页待前端版本 | #105 `83d8484` |
| LLM | 多模态附件转发：PNG/JPEG/GIF/WebP/PDF，单附件 20 MiB、单轮 40 MiB，OpenAI/Anthropic/Gemini 原生块，服务端按工作空间复核并校验 SHA-256 | #102 `63c5579` |
| Desktop | P3 打磨：分页、节点重启、状态/复制、macOS plist 路径 | #99 `49dfee9` |
| 发布 | 真实二进制 E2E（opt-in）落地并关闭 #86 | #103 `3e808c1` |

本轮 beta.4 门禁（新库 goose v13、`agent_mesh_app` NOSUPERUSER NOBYPASSRLS）复核：根模块 620 个顶层用例通过、1 个 opt-in 跳过；Desktop 198 个通过；Web Push 浏览器 E2E 14 个通过；真实二进制 E2E 1 个通过。仍未闭环的人工作业：#4 五项目视检查、#84 工作树恢复、#85 单会话派发、#87 平台签名、#88 出站 Trace。

## beta.5 补丁（2026-12-11）

`v0.0.1-beta.5` 是桌面端补丁版本，仅包含登录表单修复：#106 `948f23e` 让 `syncLoginPassword` 按阶段决定是否清空密码缓冲，登录页在 `PhaseLoggedOut`/`PhaseLoading` 输入时不再被每次重渲染清空；只有认证成功或已认证会话结束（登出/初始化）才丢弃密码。随后合入的文档提交不影响 tag 指向。Hub、Node、CLI 的功能代码与 beta.4 相同，仅版本号更新，Hub 部署无需变更。

## 架构与运行时缺口

### P1 回复交付与终态脱节

**复核状态（已修复）。** #81 让 `Runtime.push` 在首次推送与环缓冲补发都失败时返回错误，`consume` 的最终 Block 推送失败会使 `RunTurn` 进入 `StateFailed`；`cmd/agent-node` 只在无错误时调用 `Finish(completed)`。#83 让 Hub 在幂等重试且事务已提交、广播未完成的场景重新发送终态 Block，并在终态消息后调用 `FlushAndEvictMessage`。本仓库新增：

- `TestRunTurn_FinalPushFailureBlocksCompletionAndReplaysOnce`：最终推送及其立即补发都失败时断言不会进入完成态，Hub 恢复后 `ReplayUnacked` 只成功落一次；
- `TestPushMessageBlocksTerminalRepublishIntegration`：同一幂等键重放会再次广播终态 SSE，响应保持 deduplicated，数据库只有一条 Block，Flusher 不再跟踪该消息。

**修复前现状（基线 `dcdf827`）。** Node 在模型流结束后组装最终 Block。`consume` 捕获 `e.push` 的错误，只写入 `lastErr` 并返回成功。纯文本轮次随即进入 `StateDone`，入口随后调用 `Finish(completed)`。`ReplayUnacked` 已实现，但没有生产调用入口。一次短暂的推送失败后，若 Hub 恢复得足够快以接受 `Finish`，用户就可能看到已完成的会话和缺失的最终回复。[Node 流式收尾](../../../internal/node/runtime/stream.go#L128-L164) · [会话状态机](../../../internal/node/runtime/fsm.go#L195-L211) · [补发逻辑](../../../internal/node/runtime/fsm.go#L100-L112) · [Node 进程收尾](../../../cmd/agent-node/main.go#L262-L280)

**Hub 侧也存在独立的确认问题。** `PushMessageBlocks` 在同一事务里保存 Block 行和幂等响应。对已存在的非最终 Block，事务保留旧内容，新增片段交给提交后的 Flusher。提交后若处理失败或进程中断，同键重试直接返回缓存响应。另一个长期运行风险是 Flusher 的常规刷盘路径保留聚合内容和元数据，已有的 `FlushAndEvictMessage` 只被测试调用。当前 Node 的助手回复主要经轮次末尾的最终 Block 路径交付，增量问题应通过 Gateway 接口单独验收。[Gateway 写入与重试](../../../internal/hub/gateway/server.go#L1247-L1366) · [Flusher 内存生命周期](../../../internal/hub/gateway/flusher.go#L127-L219) · [ADR-0007](../../adr/0007-stream-persistence-throttling.md)

**建议。** 加深回复交付模块，把待确认批次、同键补发、持久化确认与允许进入完成态的条件收在一起。先处理最终 Block，保留相同批次标识和租约 fencing 校验，再明确增量确认语义。ADR-0007 接受崩溃后短时间的增量缺失，验收应确保缺口可识别并按快照或失败状态收敛。若承诺已确认的增量在重启后可恢复，需同时记录可重放输入。最终写入确认后清理内存聚合，限制长期运行成本。

**验收。** 在无工具轮次的最终推送处注入一次失败，确认成功重试只落一次，持续失败时会话不会显示完成。使用真实 PostgreSQL 验证增量提交后、Flusher 处理前的重启与同键重试，并检查快照重连结果。批量结束会话后核对 Flusher 保留量随活跃会话收敛。

当前

```mermaid
flowchart LR
    R[Node 状态机] --> D[消息交付]
    D --> H[Hub 持久化]
    D -. 错误留在内存 .-> R
    R --> S[会话终态]
```

建议

```mermaid
flowchart LR
    R[Node 状态机] --> D[消息交付]
    D <-->|确认和同键补发| H[Hub 持久化]
    D -->|最终块确认| S[会话终态]
```

**推荐强度** · Strong

### P1 检查点只恢复对话分支

**复核状态（范围已收紧，工作树侧待实现）。** Desktop 确认窗口与成功提示已明确为“只恢复对话分支，本地工作区文件不变”，`docs/architecture/desktop.md`、`runtime-flows.md`、`node.md` 已注明 `gitops.RestoreSnapshot` 尚未接线。完整工作树恢复需要 Desktop → 同机 agent-node 本地服务的请求、fencing 校验与进度/失败处理，已拆为 [#84](https://github.com/devcxl/agent-mesh/issues/84)，附验收标准。

**修复前现状（基线 `dcdf827`）。** Desktop 的确认窗口承诺恢复工作区文件与对话。实际操作只调用 Hub `RestoreCheckpoint` 并重订阅对话快照。Hub 切换消息头，在需要时恢复摘要和压缩水位，生成的安全检查点保存对话状态，没有写入 Git ref 或 tree。Node 端 `gitops.RestoreSnapshot` 只有测试调用。因此，桌面提示的恢复范围超出了当前生产路径，后续执行还可能在另一版工作树上使用已回滚的上下文。[Desktop 确认窗口](../../../cmd/agent-desktop/internal/desktop/views/session_view.go#L183-L206) · [Desktop 恢复动作](../../../cmd/agent-desktop/internal/desktop/app/session_actions.go#L319-L348) · [Hub 恢复事务](../../../internal/hub/gateway/server.go#L1603-L1674) · [Git 恢复实现](../../../internal/node/gitops/restore.go#L32-L39) · [ADR-0015](../../adr/0015-bidirectional-git-sync-and-branching-checkpoints.md#决策)

**建议。** 先让界面和文档准确说明当前恢复范围。随后将恢复进度、目标 Node 确认和失败处理集中在检查点恢复模块，通过现有 Git 恢复实现处理工作树。只有会话分支和工作树都确认后才显示完整恢复成功。借助现有租约和 fencing 管理恢复期间的写入，并保留旧消息分支与可用的 Git 安全快照。

**验收。** 在临时 Git 仓库中同时修改文件和对话分支，通过 Desktop 入口恢复。验证文件、Git 状态和消息头都回到同一个检查点，安全快照可以找回恢复前的改动。覆盖目标 Node 离线、重复请求以及工作树更新后 Hub 暂时不可用的情形，并验证客户端状态与恢复进度一致。

当前

```mermaid
flowchart LR
    D[Desktop] --> C[检查点恢复]
    C --> H[Hub 对话分支]
    W[Node 工作树] ---|仅独立测试| G[Git 恢复]
```

建议

```mermaid
flowchart LR
    D[Desktop] --> C[检查点恢复]
    C <-->|记录恢复进度并确认分支| H[Hub 对话分支]
    C <-->|持租约执行并确认| G[Git 恢复]
    G --> W[Node 工作树]
```

**推荐强度** · Strong

### P1 首次执行缺少工作树注册与派发

**复核状态（注册已实现，自动派发待实现）。** 新增 `HubControlService.RegisterWorktree` / `ListWorktrees`（proto 与 gateway handler），以设备为作用域，按 `(device_id, local_path)` 幂等 upsert，支持显式 UUID 更新、幂等键重放、工作区/设备归属校验；`agent-cli worktree register|list` 提供正式入口并输出 `Worktree ID`。`docs/guide/first-run.md` 与 `docs/ops/self-hosting.md` 已改为先注册再启动。`StartTaskSession` 之后自动拉起同机 agent-node 的单会话交接仍缺失，由 [#85](https://github.com/devcxl/agent-mesh/issues/85) 跟踪。

**修复前现状（基线 `dcdf827`）。** Node 启动要求实际的工作树 UUID 和本机路径。`StartTaskSessionTx` 引用请求或任务上已有的工作树并插入会话，仓库中找到的 `worktrees` 插入均来自测试或 SQL 检查夹具，生产入口里只找到工作树租约相关操作。入门文档指向 Desktop 或控制面生成这些 UUID，却缺少全新环境取得工作树 UUID 的步骤。Desktop 启动会话后打开会话视图，其 Node 监督器启动的是预配置参数指定的进程。目前已有 Hub 离线会话队列，设备上线后的队列状态变更仍需外部编排或本地配置启动实际进程。[Node 参数验证](../../../cmd/agent-node/config.go#L195-L222) · [创建会话](../../../internal/hub/orchestrator/board_service.go#L1530-L1579) · [Desktop 启动会话](../../../cmd/agent-desktop/internal/desktop/app/board_actions.go#L207-L239) · [Desktop 进程监督](../../../cmd/agent-desktop/internal/desktop/app/supervisor.go#L178-L205) · [Hub 队列启动](../../../cmd/agent-hub/main.go#L333-L344) · [第一次运行](../../guide/first-run.md#b6-然后呢)

**建议。** 先补齐工作树的注册、查询和设备归属校验，并用现有单会话进程实现一次可重复的任务交接。会话创建、排队和 Node 实际接手分别有可观察状态，Desktop 根据状态提示。派发模块收敛工作树与会话的配对、重复领取和进程启动失败的处理，常驻和并发执行可以在单会话链路验收后推进。[自托管部署指南 §4.5](../../ops/self-hosting.md)

**验收。** 从空库迁移、bootstrap、Node 入网开始，通过正式入口注册本机工作树并启动任务。真实 Node 进程取得租约，完成一次使用本地模型替身的对话并释放任务。整个流程无需直接写 `worktrees` 表。重复交接至同一会话时只启动一次，设备离线时状态清楚可见。

当前

```mermaid
flowchart LR
    D[Desktop 看板] --> H[Hub 会话]
    W[工作树记录] --> H
    H -. 外部配置或编排 .-> N[Node 进程]
    W -. UUID 与路径手工关联 .-> N
```

建议

```mermaid
flowchart LR
    D[Desktop 看板] --> H[Hub 会话]
    N[Node 进程] -->|注册与核对| W[工作树记录]
    W --> H
    H <-->|派发与接手确认| N
```

**推荐强度** · Strong

### P2 后台队列会漏掉待处理记录

**复核状态（启动对账已实现，突发丢弃窗口仍存在）。** 记忆队列新增 `MemoryTerminalSessionsMissingExtraction` 查询与 `Worker.Reconcile`：启动时回填最近 7 天内“终态会话 + 最新 completed 消息没有任何提取 run”的会话，`Enqueue` 仍负责幂等。标签队列新增 `TaggingReconcileCandidates` 与 `Worker.Reconcile`：回填最近更新但没有 run 的任务，先尝试 `task.updated`，默认策略只允许 `task.created` 时回退到创建触发器。两个 worker 在 `Run` 启动时执行对账，单测覆盖回填与不重复入队。内存回调在并发名额耗尽时仍会丢弃，但重启后由对账补回；若要求进程不重启也不丢，需要持久化 pending 记录，作为后续增强。

**修复前现状（基线 `dcdf827`）。** 记忆提炼由 `SessionFinish` 更新终态后触发，标签分类由看板写入后的回调触发。两条路径各有四个并发入队名额，满载时直接丢弃触发，入队错误也只记日志。数据库中的 worker 租约与重试机制可以恢复已创建的 run。业务提交到 run 建立之间缺少补录记录，Hub 在这段时间退出或遇到数据库抖动时，任务已有变更或会话已结束，后台产物却可能一直缺失。[会话终态回调](../../../internal/hub/gateway/server.go#L781-L803) · [看板回调接线](../../../cmd/agent-hub/main.go#L345-L353) · [两条入队路径](../../../cmd/agent-hub/main.go#L641-L730) · [记忆入队和租约](../../../internal/hub/memory/worker.go#L167-L220)

**建议。** 在现有队列模块里收敛待处理记录、重复投递与补录规则。可以在业务事务里持久化待处理记录，也可以基于已提交的会话消息头或任务输入版本对账。两条队列沿用各自的资格和去重规则，让模型执行和外部请求继续异步，主流程无需等待提炼或分类结果。

**验收。** 用超出并发名额的提交、一次数据库错误、一次重启覆盖丢失窗口。符合条件的输入版本最终各有一条有效 run，已完成项不会被重算，队列积压可观测。[分类队列契约](../../database/classification-queue.md)

当前

```mermaid
flowchart LR
    C[业务提交] -. 提交后内存回调 .-> T[待处理记录]
    T --> Q[现有队列]
    Q --> W[Worker]
```

建议

```mermaid
flowchart LR
    C[业务提交] -->|持久记录或启动对账| T[待处理记录]
    T -->|按输入版本幂等补录| Q[现有队列]
    Q --> W[Worker]
```

**推荐强度** · Strong

## 交付与运维缺口

### P2 发布验收缺少真实执行链路

**复核状态（已实现，opt-in；#86 已关闭）。** `tests/e2e/real` 在 `AGENT_MESH_REAL_E2E=1` 时构建当前源码的 `agent-hub`、`agent-node`、`agent-cli`，创建一次性 PostgreSQL 数据库并运行 goose 迁移，按自托管文档创建 `agent_mesh_app`（`NOSUPERUSER NOBYPASSRLS`）角色。测试通过真实 CLI 完成 owner/workspace bootstrap、登录、enrollment token、设备入网与工作树注册，共享一个真实 Hub 按功能矩阵跑子测试：无工具回合、附件本地对象存储（Presigned HTTP PUT/GET、校验和、幂等确认、墓碑与配额）、标签策略与手动重分类/建议接受、检查点创建/恢复/终态拒绝，以及模型请求 `write_file` 后由真实 Node 创建审批批次、通过 `ApprovalService` 批准、Node 恢复并落库最终回复。断言覆盖最终 assistant 消息恰好一次、会话终态、租约释放、工作树边界（无工具回合不变、审批后写入预期文件）、已完成会话上再次启动 Node 不重复落库，以及成功回合 Hub/Node 均以 `0` 退出。失败时把 Hub/Node 日志复制到 `AGENT_MESH_REAL_E2E_ARTIFACTS` 并由 CI 上传。该用例由 #103 合入并关闭 [#86](https://github.com/devcxl/agent-mesh/issues/86)，功能矩阵在后续变更中扩展。[真实二进制用例](../../../tests/e2e/real/real_e2e_test.go) · [覆盖矩阵](../../../tests/e2e/real/README.md#coverage-matrix) · [工作流](../../../.github/workflows/e2e-real.yml) · [本地脚本](../../../scripts/real-e2e-local.sh)

落地过程中修复了两处真实链路问题：Hub 在 `--wg-enabled=false` 时不再调用 `wg`/`nft`/`conntrack`（此前无特权部署无法完成 enrollment），Node 的控制面 HTTP transport 在明文内网启用 h2c，使 bidi `StreamChat` 可在 WireGuard 内网明文面工作。测试仅通过显式 `AGENT_MESH_ALLOW_LOOPBACK_DEVICE_AUTH=1` 允许 loopback 设备令牌，默认仍按 WireGuard 源 IP 绑定，文档已标注不得在生产启用。

现有 CI 仍覆盖 PostgreSQL 迁移与升级、RLS 契约、根模块竞态测试和桌面交叉构建；本用例拆到独立工作流，只在手动触发、夜间计划或 PR 标记 `e2e-real` 时运行，默认 CI 不增加耗时。控制面 E2E 与 Desktop E2E 继续使用进程内 Hub/客户端驱动，作为快速回归层保留。[主 CI](../../../.github/workflows/ci.yml#L109-L137) · [控制面 E2E](../../../tests/e2e/control_plane_test.go#L165-L187) · [Desktop E2E](../../../cmd/agent-desktop/internal/desktop/hubclient/e2e_test.go#L20-L24)

**剩余范围。** 未覆盖：Node 回合中途崩溃后的恢复、真实内核 WireGuard/nftables 数据面、macOS/Windows 真机与打包 Desktop 交互、审批的拒绝/修改参数与通知渠道、S3/R2/MinIO 对象存储与存储 GC 收敛。这些仍按发布目标补做；Windows Node 的 AppContainer 行为继续由独立工作流验证。[实施路线图 §2.1](../../architecture/roadmap.md) · [Windows 部署说明 §4.6](../../ops/self-hosting.md)

### P2 跨进程 Trace 与运维文档不完整

**复核状态（文档已校正，代码未接线）。** `docs/ops/observability.md` 原来链接已关闭的 #48，并含“跨设备 RPC 都注入/提取 traceparent”的错误描述。现改为接线矩阵：Hub 入站已接线；Node 入站本地 HTTP、Node → Hub unary/stream、Hub → Node/A2A/LLM 均未接线。原 #48 已关闭，新的跟踪 issue 为 [#88](https://github.com/devcxl/agent-mesh/issues/88)。

Hub 与 Node 已初始化 OTel，Hub 的 ConnectRPC 拦截器会建立入口 span 并提取传入的 `traceparent`。生产 Node 的 Connect 客户端目前只装配了设备认证拦截器。运维文档同时保留了「运行时还没接线」和「启动时调用 `obs.NewFromEnv`」两种描述，难以判断哪些路径已覆盖。[Hub 拦截器接线](../../../cmd/agent-hub/main.go#L525-L537) · [Trace 拦截器](../../../internal/hub/gateway/tracing.go#L26-L63) · [Node 初始化和客户端装配](../../../cmd/agent-node/main.go#L61-L123) · [可观测性手册 §6](../../ops/observability.md)

**验收建议。** 更新手册中的接线状态。先选一条真实的 Node → Hub `StreamChat` 路径，通过 OTLP 测试接收端验证两端的父子 span 和日志 `trace_id`，再将覆盖扩展到工具与审批链路。

### P2 桌面发布包缺少平台签名

**复核状态（未实现，未伪造）。** 发布脚本与工作流未加入签名/公证步骤，本次不生成假签名产物；macOS 公证 + Windows Authenticode 由 [#87](https://github.com/devcxl/agent-mesh/issues/87) 跟踪，验收基于最终签名产物校验。

发布脚本生成校验和，发布工作流创建 draft。macOS `.app` 和 Windows `.exe` 当前未签名，部署文档要求用户首次运行时手动放行。校验和可用于比对下载内容，安装体验和发布者身份则依赖平台签名验收。[发布脚本](../../../scripts/release-build.sh#L20-L25) · [发布工作流](../../../.github/workflows/release.yml#L107-L131) · [Desktop 安装 §5](../../ops/self-hosting.md)

**验收建议。** 在支持的平台 runner 上签名，完成 macOS 公证与 Windows 签名验证，校验和基于最终产物生成。用干净系统安装 draft 产物，记录签名验证与启动结果。

## 验证范围与推进顺序

- 复核基线为 `8f04c17`（Waves 1–3 合并后），beta.4 复审基线为 `83d8484`。本工作树执行了 `gofmt`、`buf lint`、`buf generate`（两次）、`sqlc generate`（两次）、`go build ./...`（linux/windows/darwin）、`go vet ./...`、根模块与 Desktop `-race` 全量测试。
- 新增 `TestRunTurn_FinalPushFailureBlocksCompletionAndReplaysOnce`（Node 最终推送失败/补发唯一性）、`TestPushMessageBlocksTerminalRepublishIntegration`（Hub 终态重发 + Flusher 驱逐，需 PostgreSQL）、`TestRegisterAndListWorktreesIntegration`（需 PostgreSQL）、`TestWorkerReconcileBackfillsMissingSessions` 与 `TestWorkerReconcileFallsBackToCreatedTrigger`。
- beta.4 门禁使用全新 PostgreSQL 16 + pgvector 数据库，goose 迁移到当时的 v13（39 张核心表、33 张 FORCE RLS 表；当前 beta.12 为 v24/44/38），`tests/db/check_*.sql` 全部通过，`goose down-to 0 && up` 往返成功；真实二进制 E2E 与 Web Push 浏览器 E2E 均通过。
- 已关闭/推进：最终回复确认顺序；检查点提示范围；工作树注册与查询；后台队列启动对账；Trace 文档准确性；#86 真实二进制 E2E（Linux 主链路，opt-in，已关闭）。仍由 issue 跟踪：#84 工作树恢复、#85 单会话派发、#87 平台签名、#88 出站 Trace。
