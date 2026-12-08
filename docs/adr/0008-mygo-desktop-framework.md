# ADR-0008: 桌面端采用 MyGo 原生 UI

- 状态：已采纳
- 日期：2026-12-03
- 关联：[桌面端设计](../architecture/desktop.md)、[技术栈](../architecture/tech-stack.md)

## 背景

需要一套 Go 桌面客户端，承载任务看板、流式会话、代码 Diff 与审批收件箱。候选框架：

| 框架 | 特点 | 主要顾虑 |
|---|---|---|
| Wails | WebView + Web 前端，生态成熟 | 需维护完整 Web 前端栈；内存与启动开销更高 |
| Fyne | 纯 Go、跨平台 | 控件偏移动端风格，代码编辑器/虚拟化列表能力有限 |
| Gio | 纯 Go、低层 GPU 渲染 | 控件需大量自研，开发成本高 |
| MyGo（`github.com/egoist/mygo`） | 原生 UI（GPU 绘制）+ WebView 双模式，纯 Go 无 cgo，内置虚拟化列表、拖拽、Code editor、Diff viewer、Markdown、托盘、通知、深链接、打包与自动更新 | v0.11.x 仍在快速演进；要求 Go 1.27.3+；Linux 原生 UI 依赖 GTK 3 |

## 决策

桌面端采用 **MyGo 原生 UI（`ui` 包）**：

- 主窗口不引入 Web 前端栈，看板、会话、审批、Diff 全部用 Go 视图函数实现；
- 使用 MyGo 桌面 API：托盘、系统通知、深链接、系统 secrets、跟随系统主题（命令面板为规划中能力，尚未接入）；
- 使用 MyGo 打包链（`go tool mygo build`）产出 macOS `.app/.dmg`、Windows 安装器、Linux `.deb/.rpm`；当前 CI 只做 `GOWORK=off` 交叉编译，未接入原生打包与发布流水线（[#52](https://github.com/devcxl/agent-mesh/issues/52)）；
- 通过 `cmd/agent-desktop/internal/desktop/platform` 适配层隔离 MyGo API，锁定版本，降低框架演进带来的迁移成本；
- `cmd/agent-desktop` 保持独立 `go.mod` 并**刻意不列入** `go.work`：根模块 `go build ./...` 只构建服务端，桌面端在 CI 中以 `GOWORK=off` 单独构建/测试；
- WebView 窗口作为可选能力保留（未来嵌入第三方网页/富文档），V1 不启用。

## 后果

**正向**

- 单一 Go 技术栈，UI 与业务共享类型与协议代码；
- 无 webview 依赖、启动快、内存可控；
- 看板拖拽、虚拟化列表、代码 Diff 等核心控件开箱即用；
- View 可在无窗口环境运行单元测试，UI 逻辑可回归。

**代价**

- MyGo 版本较新，需锁定版本并关注 API 变更；
- Go 1.27.3+ 成为全仓库最低工具链版本；
- Linux 用户需要 GTK 3（多数桌面发行版已预装）；
- 32 位平台不支持；移动端需等待 MyGo 的 iOS/Android 成熟度评估。

## 备选方案

| 方案 | 否决原因 |
|---|---|
| Wails | 需要额外 Web 前端工程与构建链，启动/内存开销更大 |
| Fyne | 缺少成熟的代码编辑器、Diff 与虚拟化控件 |
| Gio | 控件层需自研，交付周期不可接受 |
| Electron | 非 Go 技术栈，包体与内存远高于目标 |
