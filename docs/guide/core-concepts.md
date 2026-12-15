# 核心概念速查

> **一句话总结**：Agent-Mesh 的数据模型可以浓缩成“**一个工作空间里，有看板、任务、会话、工作树和存档**”，其余概念都是围绕这五样东西的安全与控制机制。

> **读完你会知道**：
>
> - 十几个常见名词的大白话含义；
> - 每个概念在真实使用中长什么样；
> - 想深入时应该点进哪篇文档。

## 一张表看懂

不必按顺序背。遇到看不懂的词，回到这里查即可。

| 概念 | 白话解释 | 例子 | 深入阅读 |
|---|---|---|---|
| **工作空间**<br>workspace | 一个互相隔离的“项目圈”。任务、代码、成员、标签都归它管，别的空间看不到。 | “公司官网”是一个空间，“个人练手”是另一个空间。 | [数据库设计](../database/schema.md) · [ADR-0012](../adr/0012-identity-rbac-and-hub-llm-proxy.md) |
| **任务**<br>task | 看板上的一张卡片，描述一件要做的具体事情。它是会话的入口。 | “给登录页加记住密码”。 | [核心运行时闭环](../architecture/runtime-flows.md) |
| **看板 / 列**<br>board / column | 任务卡片按阶段摆放的墙。默认五列：Backlog → Ready → Active → Review → Done。 | 卡片从 Ready 拖到 Active，就开始干活。 | [ADR-0009](../adr/0009-task-board-per-workspace.md) |
| **会话**<br>session | 一次完整的 AI 工作过程，包含消息流、工具调用和状态。 | 你提需求、AI 改代码、你验收，这一整段就是一个会话。 | [核心运行时闭环](../architecture/runtime-flows.md) |
| **消息 / 块**<br>message / block | 会话里的对话由消息组成，消息又拆成一块块内容（文字、思考、工具调用、Diff）。 | 一条“我来改这个文件”是消息，其中的代码片段是块。 | [中心控制面](../architecture/hub.md) |
| **工作树**<br>worktree | 同一个 Git 仓库开出的独立工作目录。不同任务各用一张“工作台”，互不踩脚。 | 修 bug 和写新功能可以同时进行，不用来回切分支。 | [ADR-0003](../adr/0003-worktree-lease-fencing.md) · [ADR-0015](../adr/0015-bidirectional-git-sync-and-branching-checkpoints.md) |
| **智能体**<br>agent | 被配置好的 AI 角色：用哪个模型、能做哪些工具、预算是多少。 | “代码审查员”只允许读代码和写评论，不允许改文件。 | [内置工具目录](../architecture/builtin-tools.md) |
| **工具**<br>tool | AI 可以调用的具体能力，比如读文件、跑命令、建子会话。 | `read_file`、`run_shell`、`session_create`。 | [内置工具目录](../architecture/builtin-tools.md) |
| **审批**<br>approval | 高危工具调用前的“签字环节”。没人批准，操作就停在那里。 | AI 要执行删除命令，推送通知等你点同意。 | [ADR-0005](../adr/0005-sandboxed-tool-execution.md) |
| **检查点**<br>checkpoint | 把“当时的对话 + 当时的代码”一起存档。beta.10 默认只恢复对话历史，不修改本地文件或 Git 工作树；破坏性工作树恢复默认停用（#84 仍开放）。 | 改乱了？回到“加完接口、还没动样式”的存档点，聊天记录会回到那个时刻（默认不改磁盘代码）。 | [ADR-0004](../adr/0004-checkpoint-git-ref-anchor.md) · [ADR-0015](../adr/0015-bidirectional-git-sync-and-branching-checkpoints.md) |
| **标签**<br>tag | 工作空间自己维护的分类词表，一张卡片可以贴多个标签。 | “前端”“紧急”“等 review”。 | [标签自动分类](../architecture/tag-classification.md) |
| **委派**<br>delegation | 把一部分工作交给另一台设备或另一个 AI，并跟踪结果。 | 笔记本把“跑基准测试”交给 GPU 主机。 | [A2A 委派端点](../ops/a2a-delegation.md) · [核心运行时闭环](../architecture/runtime-flows.md) |
| **记忆**<br>memory | 从历史会话中提炼出的长期知识，下次可以检索复用。 | “这个项目用 pnpm，不用 npm。” | [长期记忆提炼](../architecture/memory.md) |
| **设备**<br>device | 加入 Mesh 的一台电脑或手机，有固定身份和网络地址。 | 你的 MacBook、家里的台式机、团队的 GPU 主机。 | [设备执行节点](../architecture/node.md) |
| **入网令牌**<br>enrollment token | 一次性“临时门禁卡”，用来让一台新设备安全加入 Mesh。 | 管理员签发 24 小时有效的令牌，装节点时用掉。 | [核心运行时闭环](../architecture/runtime-flows.md) |
| **租约 / 栅栏令牌**<br>lease / fencing token | 防止两台机器同时改同一份代码的“限时钥匙”和“编号”。 | 旧进程以为自己还持有钥匙，但编号过期，写操作被拒绝。 | [ADR-0003](../adr/0003-worktree-lease-fencing.md) · [ADR-0013](../adr/0013-unified-lease-heartbeat-and-reconciliation.md) |
| **幂等**<br>idempotency | 同一个请求重复发多次，效果和发一次一样。 | 网络抖动导致“批准”点了两次，不会批准两次。 | [ADR-0011](../adr/0011-builtin-control-plane-tools.md) |
| **唯一写入口**<br>single writer | 所有修改都只能经过 Hub，节点和客户端不能直接改数据库。 | 手机、桌面端、CLI 都向 Hub 发请求，由 Hub 统一记账。 | [ADR-0002](../adr/0002-hub-first-single-writer.md) |

## 把这些概念串起来

用一个具体任务走一遍：

1. 你在**工作空间**“公司官网”的**看板**上新建一张**任务**卡片；
2. 你把卡片拖到 Active，系统创建一个**会话**，并分配一张**工作树**；
3. **智能体**开始工作，调用**工具**读写代码；
4. 遇到危险命令，系统创建**审批**，你批准后它才继续；
5. 每完成一个阶段，系统保存一个**检查点**；
6. 工作完成后，你给任务贴上**标签**，会话内容可能被提炼成**记忆**；
7. 如果任务太重，可以**委派**给另一台**设备**。

## 容易混淆的三组词

| 容易混淆 | 区别 |
|---|---|
| 任务 vs 会话 | 任务是“要做什么”，会话是“实际做的一次过程”。一个任务可以有多轮会话。 |
| 工作树 vs 分支 | 分支是 Git 里的提交线；工作树是磁盘上的独立目录。Agent-Mesh 用工作树让多个分支同时存在。 |
| 检查点 vs 普通 Git commit | 检查点同时保存对话上下文和代码状态，是“对话 + 代码”的联合存档；普通 commit 只有代码。beta.10 默认恢复只切换对话分支，不修改本地文件/Git 工作树。 |

## 下一步

- 想直接动手 → [第一次运行](first-run.md)
- 想按角色安排顺序 → [阅读地图](reading-map.md)
- 查更细的术语 → [术语表](glossary.md)
