# Agent Mesh · 飞行控制台设计资产

这个目录存放前端重构（Web 轻客户端 + MyGo 桌面端）的设计规范与离线高保真参考。

| 文件 | 说明 |
| --- | --- |
| [`frontend-overhaul.md`](./frontend-overhaul.md) | **实现契约**：产品原则、设计令牌、布局、组件、mesh rail、动效、文案、i18n、可访问性、反模式、验收清单 |
| [`flight-console.html`](./flight-console.html) | 静态参考：登录、看板 + 抽屉、会话、审批、设置、命令面板、空/加载/错误状态 |
| [`flight-console.css`](./flight-console.css) | 令牌与组件样式（浅色 + 深色） |
| [`flight-console.js`](./flight-console.js) | 主题/语言切换、抽屉、命令面板、修改对话框、Toast（纯前端演示） |
| `screenshots/` | Chromium 实拍：`desktop.png`（1440×900 浅色）、`dark.png`（1440×900 深色）、`mobile.png`（390×844） |

## 打开参考

直接双击 `flight-console.html`，无需服务器、无网络依赖。图标是内联 SVG，字体使用系统字体。

```bash
xdg-open docs/dev/design/flight-console.html   # Linux
open docs/dev/design/flight-console.html       # macOS
```

- `⌘K` / `Ctrl+K`：命令面板（含登录页、状态样例、主题/语言切换）。
- URL hash：`#board`、`#sessions`、`#approvals`、`#settings`、`#states`、`#login`。
- 顶栏的月亮/太阳按钮切换深浅色；“中文/EN”切换语言（移动端在 Settings → Language）。

## 注意

- 参考页是静态演示，不连接 Hub，不包含真实数据；按钮只演示界面状态。
- 参考页使用系统字体（离线限制）；生产实现应按规范自托管 Archivo 与 IBM Plex Mono。
- 该 HTML 不在 VitePress 站点构建范围内，从仓库直接打开即可；规范中的截图会随文档站点发布。
