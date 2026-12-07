# ADR-0005: 工具默认沙箱执行 + 参数级审批策略

- 状态：已采纳
- 日期：2026-12-03
- 关联：[Node 设计](../architecture/node.md)、[数据库设计](../database/schema.md)

## 背景

早期方案让 Agent 直接通过 `os/exec` 在宿主机执行 Shell，审批粒度只到「工具名」（`agent_tools.approval_policy`）。评审指出两个不可接受的缺口：

1. **粒度失效**：对 `bash` 这类万能工具，「每次审批」会烦到用户直接关闭审批；「自动放行」则意味着一次 Prompt Injection 就能执行 `rm -rf`、读取 `~/.ssh` 或横向感染内网其他设备。
2. **无隔离**：Agent 跑偏一次即可破坏宿主机环境或泄露全局凭证，审批只能事后止损。

## 决策

双层防御：

**第一层：参数级规则引擎（`policy`）**

- 规则存储在 `agent_tools.policy_rules`，按顺序判定：
  1. `deny_patterns` 命中（如 `rm -rf`、`--force`、越界路径）→ 拒绝或强制审批；
  2. `allow_cmd_prefixes` 命中（如 `git status`、`go test`）→ 自动放行；
  3. `allowed_paths` 越界 → 强制审批；
  4. 其余按 `approval_policy`（`auto` / `rule_based` / `require_approval` / `deny`）。
- 审批请求写入独立状态机 `tool_approvals`，保存 `arguments_snapshot`，支持「修改参数后批准」并留下 `modified_arguments` 审计。

**第二层：OS 级沙箱（`sandbox`）**

- macOS：`sandbox-exec`（Seatbelt），仅允许读写当前 `worktree.local_path` 与临时目录；
- Linux：`bubblewrap` 或 Docker；MCP Server 子进程同样受限；
- 默认拒绝网络出站（白名单：模型 API 与 Hub 内网地址）；
- 落库前对工具输出做密钥模式脱敏。

## 后果

**正向**

- 常驻的低风险命令不再打扰用户，高危命令强制人工确认；
- 即使规则漏判，沙箱仍提供最后一道隔离；
- 审批参数快照与修改记录形成完整审计链。

**代价**

- 规则存在误报/漏报，需要持续调优与风险分类器辅助；
- 沙箱带来兼容性与性能开销（部分工具需要额外 profile 配置）；
- Seatbelt / bubblewrap 在 Windows 上不可用，V1 的 Windows 节点以受限功能集运行（后续补充 AppContainer 方案）。

## 备选方案

| 方案 | 否决原因 |
|---|---|
| 只做工具名级审批 | 对 `bash` 类工具完全失效 |
| 只做沙箱不做审批 | 沙箱内仍可执行破坏性操作（如删除 worktree 内全部文件） |
| 全量命令人工审批 | 体验不可用，用户必然关闭审批 |

## 状态变更 / 补充（2026-12-08）

部分结论由 [ADR-0012](0012-identity-rbac-and-hub-llm-proxy.md) 修正：

- **修正沙箱出站白名单**：沙箱内工具/MCP 子进程改为**默认完全断网（Zero Egress）**，不再放行内网 Hub 与云端模型 API；包管理/Git 联网通过宿主机受控 HTTP 代理按域名白名单放行；
- **强化规则引擎**：升级为 Shell AST 解析（`mvdan.cc/sh/v3/syntax`）+ Go `os.Root` 防 symlink 逃逸；
- **脱敏前移**：密钥扫描同时覆盖发往云端 LLM/分类器前与大文件上传对象存储前。
