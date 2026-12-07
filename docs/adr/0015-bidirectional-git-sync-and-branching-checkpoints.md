# ADR-0015: 非破坏性消息分支回滚、Checkpoint 完整性与双向 Git 同步

- 状态：已采纳
- 日期：2026-12-08
- 关联：[ADR-0004](0004-checkpoint-git-ref-anchor.md)、[Node 设计](../architecture/node.md)、[运行时链路](../architecture/runtime-flows.md)
- 迁移：`sql/migrations/00008_auth_rls_delegation_hardening.sql`

## 背景

ADR-0004 解决了 `git gc` 回收悬空树对象的问题，但 Checkpoint 回滚与跨机 A2A 脏代码同步在真实 Coding Agent 场景中仍存在关键缺口：

1. **物理截断消息破坏审计与账单**：若回滚时物理 `DELETE` 后续 `messages`，会级联删除后续 `checkpoints`（无法 redo）并丢失已结算的 `cost_usd` 账单（`messages.settled_at`）；若保留树分支，原 `sessions` 表缺少活跃叶节点指针；
2. **仅 `git read-tree --reset -u` 无法完整还原工作区**：不会清理回滚点后新建的未跟踪文件，也不会恢复原 `HEAD`/分支、`rebase`/`merge` 状态；临时索引若盲目 `git add -A`，会把 `.env` 或超大构建产物打进快照；
3. **压缩水位线倒挂**：回滚到早于 `sessions.compacted_up_to_message_id` 的点时，当前 `sessions.summary` 仍包含“未来”被回滚的消息；
4. **跨机委派只有单向 `git diff HEAD`**：若源节点存在未 `git push` 的本地 commit，目标节点缺少基线 commit 会直接 `git apply` 失败；且缺少目标节点改完代码后**回传合并**到源节点的闭环。

## 决策

1. **非破坏性消息分支回滚**
   - `sessions` 新增 `head_message_id`（复合外键 `(head_message_id, id) → messages(id, session_id)`），指向当前活跃对话分支的叶节点；
   - 回滚时**绝不物理删除 `messages`**，仅切换 `sessions.head_message_id` 至目标 `checkpoints.message_id`，后续新消息以该节点为 `parent_id` 衍生新分支；
   - 重放上下文沿 `parent_id` 递归回溯至 `compacted_up_to_message_id`，完整保留账单、审批审计与 redo 能力。

2. **Checkpoint 快照与回滚安全边界**
   - **安全过滤**：打包未跟踪文件前排除 `.gitignore`、单文件上限（默认 10MB）及敏感文件模式（`.env*`/`*.pem`/`id_rsa`）；
   - **完整元数据**：`checkpoints` 新增 `git_branch_name`、`git_head_detached`、`git_stage_tree_sha`、`is_safety_snapshot`、`bundle_attachment_id`（`git_bundle` 兜底）及 `ref_status`（`active`/`pending_prune`/`pruned`）；
   - **回滚前安全快照**：回滚前自动创建 `is_safety_snapshot = true` 的快照，避免覆盖用户手写代码；
   - **完整还原步骤**：中止 merge/rebase → 恢复 `git_branch_name`/`git_head_sha` → `git read-tree --reset -u <tree_sha>` → 仅清理相对目标树**新增的非 ignored 未跟踪文件**（不触碰 `node_modules`/`.env`/`target`）；
   - **Summary 快照联动**：`checkpoints` 保存 `session_summary_snapshot` 与 `compacted_up_to_message_id_snapshot`，回滚早于压缩水位线时同步恢复历史 `summary`。

3. **跨设备双向 Git 同步**
   - **A → B 前置**：记录 `agent_delegations.base_commit_sha`；存在未 push 本地 commit 时用 **`git bundle`** 上传 `attachments.kind = 'git_bundle'`（`git_bundle_attachment_id`），或推送临时 ref `refs/agent-sync/<delegation_id>`；基线 commit 已在远端时用 `git diff --binary`；
   - **冷启动与 GC**：目标节点未克隆仓库时，经内存 `GIT_ASKPASS` 注入 `git_secret_id`（不落盘）初始化 bare repo + 隔离 worktree，结束后按 TTL 回收；
   - **B → A 回传**：产出 `return_commit_sha` + `return_patch_attachment_id`（或 `return_git_sync_ref`），`merge_status` 跟踪 `none → pending → applied | conflict | rejected`；冲突交人工/主 Agent 解决，不静默覆盖；
   - **跨平台规范**：patch 统一 LF、保留可执行位，大小写不敏感文件系统应用前做路径碰撞检测。

## 后果

**正向**
- 回滚安全可逆、账单精确、不丢失手写代码、不被未来 summary 污染；
- 跨机委派在未 push commit、二进制文件与双向冲突下均可控落地。

**代价**
- 上下文查询需沿 `parent_id` 做递归 CTE（配合 `(id, session_id)` 索引开销极小）；
- 双向同步与冲突解决 UI 规划在 Phase 2 交付。
