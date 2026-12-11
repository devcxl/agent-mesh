# 桌面端真实 UI / Hub 集成测试

本文说明 `.github/workflows/desktop-ui-e2e.yml` 守卫的门禁：用 MyGo 的
`ui.NewTester` 驱动**真实**的 `views.Shell`，通过真实键盘/指针事件登录，
再经真实 `app.App` + `hubclient.Client` 访问 `internal/testhub` 启动的
进程内 Hub（PostgreSQL + pgvector）。它不伪造任何 Hub 响应。

测试文件：`cmd/agent-desktop/internal/desktop/views/ui_e2e_test.go`。

## 为什么需要它

beta.5 之前的登录密码缺陷（#106 / `948f23e`）无法被渲染单测或编译门禁发现：
单测用固定的 `app.State` 渲染两帧，而真实运行时应用会在每次按键后重绘登录
表单，`syncLoginPassword` 在非 ready 阶段清空了密码缓冲。这个门禁在真实
重绘节奏下复现问题：把 `syncLoginPassword` 改回“非 ready 就清空”时，
`TestUIE2ELoginBoardCreateMoveTagsApprovals` 会立即失败并报告
`password lost while typing`。

## 覆盖范围

- **登录（成功）**：逐字符输入邮箱/密码（每个 text event 触发一次重绘），
  点击「登录」，等待 `app.PhaseReady`；断言 Hub owner 工作空间出现、看板列
  渲染、密码缓冲被清空。
- **登录（失败）**：错误密码后回到 `PhaseLoggedOut`，`LastError` 在界面上
  可见，密码仍保留在输入框中，可继续修正。
- **登出**：点击「退出登录」回到登录表单，密码缓冲被清空。
- **看板**：通过「新建任务」表单创建任务，用真实拖拽把卡片移到
  `In Progress`，并通过 `hubclient.FetchBoard` 确认写入已到达 Hub。
- **标签**：切到「标签」页，等待真实 `ListTags`/`ListTagSuggestions`，通过
  表单创建标签，并用 `hubclient.ListTags` 确认落库。
- **审批**：切到「审批」页，断言收件箱渲染且不崩溃。

`internal/testhub` 现在同时挂载真实的 `TaggingService` 与 `TaskGraphService`
（此前只挂 Board/Approval/Checkpoint，标签 RPC 返回 Unimplemented），与
`cmd/agent-hub` 的接线保持一致。

## 如何运行

需要已执行全部迁移的 PostgreSQL，以及 `DATABASE_URL`：

```bash
cd cmd/agent-desktop
GOWORK=off \
AGENT_MESH_DESKTOP_UI_E2E=1 \
DATABASE_URL='postgres://user:pass@127.0.0.1:5432/agent_mesh_e2e?sslmode=disable' \
go test -race ./internal/desktop/views/... -run UI -v
```

未设置 `AGENT_MESH_DESKTOP_UI_E2E=1` 时测试跳过；未设置 `DATABASE_URL` 时
`testhub.New` 自行跳过。CI 中由 `desktop-ui-e2e.yml` 提供一次性
PostgreSQL 服务并执行 goose 迁移。

## 不覆盖的范围

- **原生窗口 / 合成器 / 系统输入法**：`ui.NewTester` 是无头运行时，覆盖
  视图构建、布局、命中测试、可访问性树与输入事件路由，但不创建真实
  OS 窗口，不验证窗口管理器、HiDPI、GPU 合成、系统托盘或平台输入法。
- **账号/设备真实凭据存储**：测试使用 `hubclient.MemoryTokenStore`，不验证
  OS keychain 或 0600 回退文件。
- **原生安装包与代码签名**：打包、签名、自动更新不在本门禁内。
- **SSE 实时推送的端到端时序**：测试用 `FetchBoard`/`ListTags` 复核写入，
  不等待看板 SSE 增量；流式续传由 `hubclient` 的集成测试覆盖。
- **多设备 / WireGuard 隧道**：Hub 只在进程内通过 httptest 暴露公网平面。
