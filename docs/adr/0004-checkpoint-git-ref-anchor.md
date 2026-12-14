# ADR-0004: Checkpoint 用自定义 Git Ref 锚定，免疫 git gc

- 状态：已采纳
- 日期：2026-12-03
- 关联：[Node 设计](../architecture/node.md)、[数据库设计](../database/schema.md)

## 背景

「对话-代码联合时光机」依赖在工具执行前生成快照。早期方案只用临时索引 `git write-tree` 得到树对象 SHA 存入 `checkpoints.git_tree_sha`。评审指出：

- 该树对象没有任何分支/标签引用，属于悬空对象（Dangling Object）；
- `git gc` 默认会在约两周后回收悬空对象；
- 结果是历史回滚点在用户无感知的情况下静默损坏。

## 决策

**生成树对象后立即用自定义 ref 锚定**：

1. 使用临时 `GIT_INDEX_FILE` 执行 `git write-tree`（包含未提交变更，不产生垃圾 Commit）；
2. `git update-ref refs/agent-checkpoints/<checkpoint_id> <tree_sha>`；
3. 同时在 `checkpoints.git_ref_name` 记录该 ref 名，便于清理与审计；
4. 可选把完整 Diff 上传为 `attachments.kind = 'checkpoint_diff'`，用于跨设备恢复或本地对象丢失时的兜底。

**清理策略**：Checkpoint 记录被标记删除（或所属 Worktree `pruned`）时，同步 `git update-ref -d` 删除对应 ref，避免 ref 无界增长。节点 runtime 创建 checkpoint 后会使用 Hub 返回的 checkpoint id/`git_ref_name` 在本地仓库写入 `refs/agent-checkpoints/<id>` 锚定实际快照树（包含未提交文件内容）；恢复前创建的 `refs/agent-checkpoints/safety-*` 安全快照 ref 保留用于审计/人工恢复，不随 `git gc` 回收，需由后续清理策略显式删除。节点恢复前会校验锚定树对象仍存在。

## 后果

**正向**

- 树对象被 ref 引用，不再是悬空对象，`git gc` 不会回收；
- 不需要创建临时 Commit，仓库历史保持干净；
- 回滚只需 `git read-tree --reset -u <tree_sha>`，Diff 附件可跨设备还原。

**代价**

- 仓库 ref 数量随 Checkpoint 增长，需要清理作业；
- 回滚会丢弃回滚点之后的工作区状态（属预期行为，需 UI 明确确认）；
- 依赖系统 `git` 的 `write-tree` / `update-ref` 能力（这也是弃用 `go-git` 的原因之一）。

## 备选方案

| 方案 | 否决原因 |
|---|---|
| 仅存树 SHA（悬空对象） | 被 `git gc` 静默回收，回滚点损坏 |
| 临时 Commit + branch | 污染仓库历史，产生大量垃圾 Commit |
| 只存 Diff Patch | 无法恢复未跟踪文件与二进制，且应用 Patch 易冲突 |

## 状态变更 / 补充（2026-12-08）

由 [ADR-0015](0015-bidirectional-git-sync-and-branching-checkpoints.md) 与 `sql/migrations/00008_auth_rls_delegation_hardening.sql` 扩展：

- 补齐未跟踪文件排除规则（`.gitignore`、单文件上限、`.env`/私钥）、回滚前安全快照（`is_safety_snapshot`）、新增非 ignored 文件清理、`git_branch_name`/`HEAD` 还原与 `git_bundle` 兜底；
- `checkpoints` 新增 `session_summary_snapshot` / `compacted_up_to_message_id_snapshot` 与 `ref_status`；
- 回滚改为切换 `sessions.head_message_id`，不再物理删除 `messages`。
