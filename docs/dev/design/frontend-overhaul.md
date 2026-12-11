# Agent Mesh 前端重构：飞行控制台设计规范

> 状态：已评审，作为 Web 轻客户端与 MyGo 桌面端界面重构的实现契约。
> 适用版本：Hub/桌面端 `0.7.x`（设计基线 `b91c293`）。
> 参考实现：`docs/dev/design/flight-console.html`（静态、可离线打开）。
> 界面截图：`docs/dev/design/screenshots/`。

---

## 0. 这份文档怎么读

- 实现者先读第 1–3 章，理解“为什么长这样”；再读第 4–6 章，按令牌与组件数值落地。
- 第 4 章的令牌是 **唯一事实来源**。任何颜色、字号、间距、圆角、动效都不允许在实现里临时发明。
- 第 6 章每个组件都给出结构、尺寸、状态和文案键。Web 与 Desktop 两条实现线必须产出同一套视觉系统。
- 第 7 章是签名元素（Live mesh rail），它是这个产品区别于通用 SaaS 的关键，优先级最高。
- 第 13 章是验收清单，合并前逐条勾选。

本规范使用“令牌名（CSS 变量）+ 具体值”的写法。颜色以十六进制给出；尺寸以 CSS px 给出。桌面端（MyGo）按同名语义映射，不复制 CSS。

---

## 1. 产品、用户与任务

### 1.1 一句话

Agent Mesh 是**多设备 AI 编程 agent 的控制面**：一台 Hub 调度，多台机器执行，你从任意设备查看看板、跟随实时会话、审批高风险工具调用。

### 1.2 用户

- 同时使用 2–5 台机器的开发者：笔记本、台式机、家用 GPU 主机、小型实验室节点。
- 经常不在执行机旁边：用手机或另一台电脑确认 agent 的动作。
- 对“哪个 agent 正在哪台机器上做什么、卡在哪里、需不需要我”高度敏感。

### 1.3 主要工作（按频率排序）

1. **扫一眼状态**：有没有会话在跑、有没有审批在等我、哪台机器掉线。
2. **看看板**：任务在 Backlog / Ready / Active / Review / Done 之间怎么流动。
3. **跟进会话**：读实时 transcript，看 agent 的思考、工具调用和结果。
4. **审批**：批准、修改后批准、拒绝一个具体的工具调用。
5. **调整偏好**：语言、主题、通行密钥、通知。

设计必须让第 1 项在 **2 秒内**完成，第 2–4 项在 **两次点击内**到达。

### 1.4 这个产品真正独特的三件事

| 事实 | 界面后果 |
| --- | --- |
| **多机器**：设备有在线/离线、延迟、最后可见时间 | 设备状态必须常驻可见（mesh rail），不能藏在设置里 |
| **实时 agent**：会话是持续流动的，不是一个静态详情页 | transcript 要有“正在发生”的迹象（live dot、streaming caret、相对时间） |
| **审批**：高风险动作需要人做决定 | 审批必须有明确的风险语义、实际命令、结果导向的按钮 |

### 1.5 它不是什么

- 不是聊天 App：不要把 transcript 做成气泡聊天。
- 不是数据分析后台：不要 KPI 卡片、折线图、假 sparkline。
- 不是营销落地页：登录页不要 hero 口号和大插画。
- 不是 CRUD 模板：不要“侧栏 + 等宽圆角卡片网格 + 到处 pill 按钮”。

---

## 2. 设计原则

### 2.1 状态就是界面（Status is the interface）

用户打开产品，第一眼要看到“现在发生了什么”。状态用 **5–7px 的 LED 点 + 文字**表达，不用大面积彩色。

- 绿 = 在线/运行/健康
- 琥珀 = 等你处理/需要注意
- 红 = 失败/高风险
- 空心 = 离线/空闲/已完成归档
- 钴蓝 = 选中、主操作、焦点、信号

颜色永远不是唯一信息：点旁边必须有文字（`Running` / `运行中`）。

### 2.2 密集但安静（Dense but calm）

- 用字号、字重、间距、1px 分隔线建立层级，不要嵌套卡片。
- 静态卡片零阴影；只有抽屉、对话框、命令面板有浮层阴影。
- 一屏能放下更多信息，但每个区块只允许一个视觉重点。
- 留白是节奏，不是待填的坑。左栏导航与底部 mesh 之间的大块留白是有意为之，不要用推荐位/广告位/假图表填满。

### 2.3 一个签名元素（One signature element）

**Live mesh rail** 是唯一允许“有个性”的地方：像一个小型 patch-bay，用 LED、短 ID、相对时间表达设备与会话。其余界面保持克制、规整。

### 2.4 动作命名结果（Actions name their result）

按钮文案必须描述按下后发生什么：

- `Approve and run` / `批准并运行`（不是 `OK`、`Submit`）
- `Approve with changes` / `带修改批准`
- `Sign out others` / `退出其他设备`
- `Review approval` / `查看审批`

失败与空状态也要给出下一步，而不只是说“出错了”。

### 2.5 键盘优先（Keyboard-first）

- `⌘K` / `Ctrl+K` 打开命令面板，`Esc` 关闭最上层浮层。
- 审批页支持 `A` 批准、`M` 修改、`D` 拒绝（焦点在输入框内时不生效）。
- 命令面板支持方向键与回车。
- 所有可交互元素有可见焦点环；焦点顺序与视觉顺序一致。

---

## 3. 设计计划与自评（构建前评审）

### 3.1 第一版计划

- **色板**：冷纸底 `#EEF1F4` + 白面板；石墨深色底 `#0D1117`；钴蓝作信号色，琥珀/绿/红作语义色；不用青色、陶土色。
- **排版**：Archivo（或同类硬朗 grotesque）+ IBM Plex Mono；基准 14px；比例 11/12/13/14/16/20/26/34；CJK 使用系统字体。
- **布局**：左栏 248px、顶栏 56px、主画布、右侧 420px 抽屉；桌面 5 列看板。
- **原则**：状态即界面、密集但安静、一个签名元素、动作命名结果、键盘优先。

### 3.2 自评：哪里仍然像“任何 agent 产品都会得到的默认答案”

1. 左栏 + 等宽白卡片 + 右侧抽屉，是 2024–2026 年所有 agent 控制台的默认骨架，单靠骨架无法区分产品。
2. 五列等宽圆角卡片 + 每卡 hover 上浮 + 阴影，是最典型的“通用 SaaS 仪表盘”。
3. 状态色容易变成彩虹：每列一个颜色、每个标签一个颜色、每个按钮一个颜色。
4. 登录页容易写成 `Mission control, in your pocket.` 这类营销 hero，和真实工作无关。
5. “多机器”很可能被做成一组统计卡（4 online / 12 sessions），看起来像监控后台，而不是可操作的控制面。

### 3.3 修订：改了什么

| 原方案 | 修订后 | 原因 |
| --- | --- | --- |
| 卡片阴影 + hover 上浮 | 静态零阴影；hover 只改边框/底色 | 避免“通用卡片网格”；动效留给实时信号 |
| 五列等宽 268px，右侧抽屉 | 列宽 228px，1440 下五列正好排满；抽屉从顶栏下方开始 | 让看板完整；全局同步/主题/语言始终可达 |
| 状态色铺满列头/标签/按钮 | 颜色只出现在 5–7px LED、左侧 2px 注意条、选中态 | 一屏不出现彩虹，异常才跳出来 |
| 左栏只有导航 | 左栏底部固定 Live mesh rail（设备 + 会话 patch-bay） | 把“多机器 + 实时”变成常驻界面，而不是统计卡 |
| 登录页营销 hero | 石墨分屏：左侧一句产品事实 + 实时 mesh 片段，右侧表单 | 用户是开发者，第一眼应看到“我的机器现在怎样” |
| 全大写、加字距的小标题 | 句首大写（sentence case），不用 eyebrow | 避免模板化；中文没有大小写，字距也不应拉大 |
| 所有标签 pill 化 | 标签 = 4px 圆角细边框；只有状态 chip 用全圆角 | 语义区分：标签是分类，状态是状态 |
| 每个组件都有入场动画 | 仅一次外壳入场 + 流式光标 + 抽屉/浮层过渡 | 动效用于解释状态变化，不用于装饰 |
| 左栏用推荐卡/统计卡填空 | 保持留白，签名元素压在底部 | 不制造假数据，不让视觉噪音稀释 mesh |

最终方向：**飞行控制台**——冷纸/石墨表面、钴蓝信号、琥珀注意、绿色健康、红色危险；信息密度接近专业工具，情绪保持安静。

---

## 4. 设计令牌

所有令牌定义在 `flight-console.css` 的 `:root` 与 `[data-theme="dark"]`。实现时把这一段原样复制为设计系统入口，不要在组件里写死颜色。

### 4.1 颜色

#### 浅色主题（默认）

| 令牌 | CSS 变量 | 值 | 用途 |
| --- | --- | --- | --- |
| Background | `--bg` | `#EEF1F4` | 应用底色、画布、transcript 底 |
| Surface | `--surface` | `#FFFFFF` | 面板、卡片、输入框、顶栏 |
| Surface 2 | `--surface-2` | `#F4F6F8` | 看板列底、工具块头、代码块头 |
| Surface Hover | `--surface-hover` | `#EEF2F6` | 行/卡片 hover、选中行底 |
| Surface Pressed | `--surface-pressed` | `#E6EBF1` | 按下、骨架屏底 |
| Border | `--border` | `#D5DBE3` | 1px 分隔线、卡片描边 |
| Border Strong | `--border-strong` | `#B7C1CD` | hover 描边、滚动条 |
| Text | `--text` | `#101820` | 正文、标题 |
| Text Muted | `--text-muted` | `#5A6675` | 次要文字、元数据、占位符 |
| Accent | `--accent` | `#2453D6` | 主按钮、选中、焦点、链接 |
| Accent Hover | `--accent-hover` | `#1B43B4` | 主按钮 hover |
| Accent Pressed | `--accent-pressed` | `#163A9B` | 主按钮按下 |
| Accent Soft | `--accent-soft` | `#E4EAFB` | 选中底、任务 ID chip |
| Accent Text | `--accent-text` | `#FFFFFF` | 钴蓝上的文字 |
| Warning | `--warning` | `#B26A00` | 琥珀 LED、2px 注意条 |
| Warning Ink | `--warning-ink` | `#8A5200` | 小字号琥珀文字（保证 4.5:1） |
| Warning Soft | `--warning-soft` | `#FBF1DF` | 审批提示底 |
| Success | `--success` | `#17734A` | 在线/运行/通过 |
| Success Soft | `--success-soft` | `#E2F1E9` | 运行中 chip 底 |
| Danger | `--danger` | `#B3261E` | 失败、拒绝、高风险 |
| Danger Soft | `--danger-soft` | `#FBE8E6` | 危险 hover/chip 底 |
| Focus | `--focus` | `#2453D6` | 2px 焦点环 |
| Selection | `--selection` | `#D6E0F8` | 文本选区 |
| Inverse | `--inverse` | `#131A22` | toast 底 |
| Inverse Text | `--inverse-text` | `#F2F5F8` | toast 文字 |
| Scrim | `--scrim` | `rgba(13,17,23,.38)` | 浮层遮罩 |

#### 深色主题

| 令牌 | 值 | 说明 |
| --- | --- | --- |
| `--bg` | `#0D1117` | 不是纯黑，保留一点蓝灰 |
| `--surface` | `#151B23` | 面板 |
| `--surface-2` | `#1A212B` | 列/块头 |
| `--surface-hover` | `#1E2631` | hover/选中行 |
| `--surface-pressed` | `#242D39` | 按下/骨架 |
| `--border` | `#28313D` | 分隔线 |
| `--border-strong` | `#3A4553` | 强调描边 |
| `--text` | `#E6EBF2` | 正文 |
| `--text-muted` | `#99A5B4` | 次要文字 |
| `--accent` | `#7C9DFF` | 信号色变亮，保证暗底对比 |
| `--accent-hover` | `#93AFFF` | |
| `--accent-pressed` | `#A9BFFF` | |
| `--accent-soft` | `#1C2A4A` | |
| `--accent-text` | `#0B1020` | 浅蓝按钮上用深色文字 |
| `--warning` / `--warning-ink` | `#F0B25B` | 暗底小字也够亮 |
| `--warning-soft` | `#322610` | |
| `--success` | `#4CC38A` | |
| `--success-soft` | `#11291F` | |
| `--danger` | `#FF8A80` | |
| `--danger-soft` | `#351715` | |
| `--focus` | `#7C9DFF` | |
| `--selection` | `#24365E` | |
| `--inverse` | `#E6EBF2` | 深色主题的 toast 反转为浅色 |
| `--inverse-text` | `#0D1117` | |
| `--scrim` | `rgba(0,0,0,.56)` | |

#### 对比度硬指标

- 正文与背景 ≥ 4.5:1；大字（≥20px/600）≥ 3:1；非文字图形 ≥ 3:1。
- 已验证：`#5A6675` on `#EEF1F4` ≈ 5.1:1；`#17734A` on white ≈ 5.9:1；`#B3261E` on white ≈ 6.5:1；`#7C9DFF` on `#0D1117` ≈ 7.3:1。
- **`#B26A00` 在白底约 4.2:1，禁止用于 12px 以下正文**。小字号使用 `--warning-ink #8A5200`；`--warning` 只用于 LED、边框、填充和大字。
- 状态点必须搭配文字；不允许只靠颜色传达状态。

### 4.2 排版

| 角色 | 字号 | 字重 | 行高 | 用途 |
| --- | --- | --- | --- | --- |
| `--fs-11` | 11px | 400/500/600 | 1.35 | 时间戳、计数、标签、mesh 元数据 |
| `--fs-12` | 12px | 400/500 | 1.35 | 元数据、按钮小号、列头计数 |
| `--fs-13` | 13px | 400/500/600 | 1.5 | 正文、导航、卡片标题、表格行 |
| `--fs-14` | 14px | 400/600 | 1.5 | 基准字号、输入框、登录正文 |
| `--fs-16` | 16px | 600 | 1.35 | 顶栏标题、空状态标题、设置页小节 |
| `--fs-20` | 20px | 600 | 1.3 | 抽屉标题、审批详情标题、对话框标题 |
| `--fs-26` | 26px | 600 | 1.2 | 页面标题（设置）、登录移动端标题 |
| `--fs-34` | 34px | 600 | 1.12 | 登录桌面标题 |

- 字体栈：
  - UI：`"Archivo", "Helvetica Neue", "Segoe UI", "PingFang SC", "Noto Sans SC", "Noto Sans CJK SC", system-ui, sans-serif`
  - Mono：`"IBM Plex Mono", ui-monospace, "SFMono-Regular", "Cascadia Mono", Menlo, Consolas, monospace`
- 生产环境应自托管 Archivo 与 IBM Plex Mono 的 woff2（放在 `web/fonts` 与桌面资源目录），避免外网请求。**参考实现只用系统字体**，因为要求可从磁盘离线打开；未安装 Archivo 时回退到系统 sans，视觉密度不变，但字形会略有差异，这是已知限制。
- 基准 14px；行高 1.5（正文）、1.35（紧凑）、1.2（展示）。
- 仅 ≥20px 的拉丁标题使用 `letter-spacing: -0.01em`；中文不额外加字距，禁止 `text-transform: uppercase`。
- 数字、ID、时间、快捷键、计数一律使用等宽字体并开启 `font-variant-numeric: tabular-nums`。
- ID 显示为 4 位小写十六进制短码，前缀 `#`（如 `#7c1e`）；长 ID 不进入主界面，只在 tooltip/复制动作里出现。

### 4.3 间距

4px 为基数：

| 令牌 | 值 | 典型用途 |
| --- | --- | --- |
| `--s1` | 4px | 文字与点、标签内部 |
| `--s2` | 8px | 行内 gap、卡片间距 |
| `--s3` | 12px | 组件 padding、按钮间距 |
| `--s4` | 16px | 区块 padding、卡片 padding |
| `--s5` | 20px | 顶栏左右、抽屉 padding、页面边距 |
| `--s6` | 24px | 设置区块间距、对话框 padding |
| `--s7` | 32px | 页面底部留白 |
| `--s8` | 40px | 登录面板 padding |
| `--s9` | 56px | 登录分屏大留白 |

MyGo：`Theme.Spacing = 4`；用 `t.Space(n)` 计算，不要写 8/12 等魔数。

### 4.4 圆角与边框

| 令牌 | 值 | 用途 |
| --- | --- | --- |
| `--r1` | 4px | 标签、内联代码、kbd、小块提示 |
| `--r2` | 8px | 卡片、列、按钮（组）、代码块、toast |
| `--r3` | 12px | 抽屉、对话框、命令面板、移动端 sheet 顶部 |
| `--r-pill` | 999px | 仅状态 chip、计数徽标、头像 |

- 分隔线：1px `--border`；卡片/控件描边 1px；**不使用 2px 以上的通用边框**。
- 2px 只用于：选中态（钴蓝 inset）、审批注意条（琥珀左边）、焦点环。
- 静态卡片无阴影。浮层阴影：

```css
--shadow-overlay: 0 24px 64px rgba(13, 17, 23, 0.18), 0 2px 8px rgba(13, 17, 23, 0.08);
/* 深色 */
--shadow-overlay: 0 24px 64px rgba(0, 0, 0, 0.5), 0 2px 8px rgba(0, 0, 0, 0.35);
```

### 4.5 动效

| 令牌 | 值 | 用途 |
| --- | --- | --- |
| `--dur-1` | 120ms | hover 边框/底色、按钮状态 |
| `--dur-2` | 200ms | 开关、chip、焦点过渡、palette 淡入 |
| `--dur-3` | 280ms | 抽屉、sheet、toast 入场 |
| `--dur-reveal` | 460ms | 仅首次外壳入场 |
| `--ease-out` | `cubic-bezier(.2,.7,.2,1)` | 大多数位移/淡入 |
| `--ease-in-out` | `cubic-bezier(.4,0,.2,1)` | 开关、循环动画 |

禁止：卡片 hover 位移/放大、每列错峰入场、滚动视差、渐变扫光（骨架屏除外）。

### 4.6 焦点

```css
:focus-visible {
  outline: 2px solid var(--focus);
  outline-offset: 2px;
  border-radius: 4px;
}
```

- 输入框聚焦：边框变 `--accent`，外环 2px `--focus`，offset 0（避免双框太厚）。
- 抽屉/对话框打开后，焦点移到关闭按钮（抽屉）或首个输入框（对话框/命令面板）；关闭后回到触发元素。
- 绝不移除 outline；如必须用 box-shadow ring，尺寸与颜色保持一致。

### 4.7 CSS ↔ MyGo `ui.Theme` 映射

MyGo 桌面端没有 CSS。把同一套语义映射到 `ui.Theme`（`github.com/egoist/mygo/ui`）：

| `ui.Theme` 字段 | 浅色 | 深色 | CSS 对应 |
| --- | --- | --- | --- |
| `Background` | `#EEF1F4` | `#0D1117` | `--bg` |
| `Surface` | `#FFFFFF` | `#151B23` | `--surface` |
| `SurfaceHover` | `#EEF2F6` | `#1E2631` | `--surface-hover` |
| `SurfacePressed` | `#E6EBF1` | `#242D39` | `--surface-pressed` |
| `Border` | `#D5DBE3` | `#28313D` | `--border` |
| `Text` | `#101820` | `#E6EBF2` | `--text` |
| `TextMuted` | `#5A6675` | `#99A5B4` | `--text-muted` |
| `Accent` | `#2453D6` | `#7C9DFF` | `--accent` |
| `AccentHover` | `#1B43B4` | `#93AFFF` | `--accent-hover` |
| `AccentPressed` | `#163A9B` | `#A9BFFF` | `--accent-pressed` |
| `AccentText` | `#FFFFFF` | `#0B1020` | `--accent-text` |
| `Danger` | `#B3261E` | `#FF8A80` | `--danger` |
| `Warning` | `#B26A00` | `#F0B25B` | `--warning`（小字另用 `#8A5200`） |
| `Success` | `#17734A` | `#4CC38A` | `--success` |
| `Focus` | `#2453D6` | `#7C9DFF` | `--focus` |
| `Selection` | `#D6E0F8` | `#24365E` | `--selection` |
| `Inverse` | `#131A22` | `#E6EBF2` | `--inverse` |
| `InverseText` | `#F2F5F8` | `#0D1117` | `--inverse-text` |
| `Radius` | `8` | `8` | `--r2` |
| `Spacing` | `4` | `4` | `--s1` |
| `FontSize` | `14` | `14` | `--fs-14` |
| `FocusRingWidth` | `2` | `2` | `--focus-width` |
| `FocusRingOffset` | `2` | `2` | `--focus-offset` |

Go 参考：

```go
func flightTheme(dark bool) ui.Theme {
    t := ui.Theme{
        Dark:            dark,
        Radius:          8,
        Spacing:         4,
        FontSize:        14,
        FocusRingWidth:  2,
        FocusRingOffset: 2,
        Font:            "Archivo, PingFang SC, Noto Sans SC, sans-serif",
    }
    if dark {
        t.Background = ui.Hex("#0D1117")
        t.Surface = ui.Hex("#151B23")
        t.SurfaceHover = ui.Hex("#1E2631")
        t.SurfacePressed = ui.Hex("#242D39")
        t.Border = ui.Hex("#28313D")
        t.Text = ui.Hex("#E6EBF2")
        t.TextMuted = ui.Hex("#99A5B4")
        t.Accent = ui.Hex("#7C9DFF")
        t.AccentHover = ui.Hex("#93AFFF")
        t.AccentPressed = ui.Hex("#A9BFFF")
        t.AccentText = ui.Hex("#0B1020")
        t.Danger = ui.Hex("#FF8A80")
        t.Warning = ui.Hex("#F0B25B")
        t.Success = ui.Hex("#4CC38A")
        t.Focus = ui.Hex("#7C9DFF")
        t.Selection = ui.Hex("#24365E")
        t.Inverse = ui.Hex("#E6EBF2")
        t.InverseText = ui.Hex("#0D1117")
    } else {
        t.Background = ui.Hex("#EEF1F4")
        t.Surface = ui.Hex("#FFFFFF")
        t.SurfaceHover = ui.Hex("#EEF2F6")
        t.SurfacePressed = ui.Hex("#E6EBF1")
        t.Border = ui.Hex("#D5DBE3")
        t.Text = ui.Hex("#101820")
        t.TextMuted = ui.Hex("#5A6675")
        t.Accent = ui.Hex("#2453D6")
        t.AccentHover = ui.Hex("#1B43B4")
        t.AccentPressed = ui.Hex("#163A9B")
        t.AccentText = ui.Hex("#FFFFFF")
        t.Danger = ui.Hex("#B3261E")
        t.Warning = ui.Hex("#B26A00")
        t.Success = ui.Hex("#17734A")
        t.Focus = ui.Hex("#2453D6")
        t.Selection = ui.Hex("#D6E0F8")
        t.Inverse = ui.Hex("#131A22")
        t.InverseText = ui.Hex("#F2F5F8")
    }
    return t
}
```

> 注意：MyGo 没有 `WarningSoft` / `WarningInk`。桌面端需要琥珀提示底时，用 `Warning` 以 12% 透明度叠在 `Surface` 上，或使用 `SurfacePressed` + `Warning` 文字；小字号警告文字使用 `#8A5200`（浅色）常量，并在代码中注明原因。

字号映射（MyGo `ui.Text(...).FontSize(n)`）只允许使用 11/12/13/14/16/20/26/34；圆角只用 4/8/12；间距只用 4 的倍数。

---

## 5. 布局

### 5.1 桌面（≥1120px）

```
┌──────────────────┬──────────────────────────────────────────────┐
│  rail 240        │  context bar 56                              │
│  brand           ├──────────────────────────────────────────────┤
│  workspace       │                                              │
│  nav             │  canvas                                      │
│                  │  board / sessions / approvals / settings     │
│  (quiet space)   │                                              │
│  live mesh       │                            ┌─────────────────┤
│  user            │                            │ inspector 424   │
└──────────────────┴────────────────────────────┴─────────────────┘
```

- 左栏固定 240px，全高、右侧 1px 分隔线。
- 顶栏 56px，跨主区域；左侧标题 + 计数，中间搜索触发器（232×30），右侧同步状态、主题、语言、通知、头像。
- 主画布独立滚动；页面不整体滚动。
- 右抽屉 424px，**从顶栏下方开始**（`top: 56px`），保持同步状态/主题/语言随时可见；抽屉带左描边和 `--shadow-overlay`，桌面不加遮罩，画布仍可见。
- 看板列宽 228px、间距 8px、左右 padding 12px：`5×228 + 4×8 + 24 = 1196`，在 1440 下五列完整排满；更窄时画布横向滚动。
- 抽屉打开时允许覆盖第 4–5 列；这是“上下文抽屉”，不是常驻第三栏。

### 5.2 平板（768–1119px）

- 左栏折叠为 64px 图标栏：只留品牌、工作空间字母、导航图标、mesh 入口图标、头像。
- 隐藏搜索文字（保留图标触发器）、mesh 会话行、rail 用户名。
- 顶栏仍 56px；抽屉 424px 覆盖画布。
- 看板横向滚动；会话/审批双栏收窄（会话列表 320px、审批列表 330px）。

### 5.3 手机（<768px，目标 390×844）

- 隐藏左栏与顶栏，改为：
  - 顶部 52px bar：品牌 mark + 当前页标题 + 搜索 + 头像。
  - 其下 44px 的横向 mesh strip：`4/5` + 最多 3 个活跃会话（点 + 短 ID + 时长），可横向滚动。
  - 底部固定 56px 导航（+ 安全区）：Board / Sessions / Approvals（琥珀徽标）/ Settings，图标 18px + 10px 文字。
- 主画布 padding 12px，底部额外留 `58px + safe-area-inset-bottom`。
- 看板列宽 300px，`max-width: calc(100vw - 48px)`，横向滚动 + `scroll-snap-type: x proximity`。
- 抽屉变成底部 sheet：全宽、高度 `100dvh - 24px`、顶部 12px 圆角，遮罩可省略但必须有明确关闭按钮。
- 命令面板全屏；对话框贴底；审批操作条固定在底部导航之上。
- 所有 PWA padding 使用 `env(safe-area-inset-*)`，尤其顶部 bar、底部导航、sheet、palette footer。

### 5.4 密度与尺寸

| 元素 | 高度 | 说明 |
| --- | --- | --- |
| 导航项 | 34px | padding 7/8，图标 16 |
| 工作空间切换 | 45px | padding 7/8，圆角 8 |
| 看板列头 | ~40px | padding 10/12 |
| 任务卡 | 内容驱动（约 129px） | padding 10/11 |
| 按钮 | 32px（默认）/ 26px（小号）/ 44px（移动主操作） | |
| 状态 chip | 20px | 全圆角 |
| 标签 | 18px | 4px 圆角 |
| mesh 设备行 | 28px | |
| mesh 会话行 | 25px | |
| 会话列表行 | ~72px | padding 10/12 |
| 设置行 | ≥56px | padding 12/16 |
| 命令面板输入 | 48px | 条目 32px（移动 44px） |
| 顶栏 | 56px | |

### 5.5 层级（z-index）

| 层 | 值 |
| --- | --- |
| 移动 mesh strip | 29 |
| 移动顶栏 | 30 |
| 移动审批操作条 | 35 |
| 底部导航 | 40 |
| 右抽屉 / sheet | 60 |
| 登录全屏 | 90 |
| 命令面板 | 100 |
| 对话框 | 110 |
| Toast | 120 |

不要引入第 7 个层级；浮层按“后出现者在上”顺序使用。

---

## 6. 组件规范

所有组件默认使用 14px/13px 文字与 `--border` 1px 分隔。下列尺寸为桌面值，移动端覆盖在括号中注明。

### 6.1 左栏导航项（rail nav item）

结构：`icon 16 → label 13/500 → count/mono 或 alert chip`。

- 高度 34px；padding 7px 8px；圆角 6px；图标与文字 gap 10px。
- 默认：文字 `--text-muted`，图标同色，背景透明。
- hover：背景 `--surface-hover`，文字 `--text`。
- 选中：背景 `--surface-hover`，文字 `--text`/500；左侧 2px 钴蓝条，位置对齐栏的 8px gutter（视觉上贴栏边）。
- 计数：11px mono，`--text-muted`；审批待办用琥珀 chip（18px 高、全圆角、`--warning-soft` 底、`--warning-ink` 字）。
- 不使用图标底色、不放大图标；选中态没有阴影。

### 6.2 工作空间切换（workspace switcher）

- 215×45（栏宽 240，左右 8px padding），1px `--border`，圆角 8。
- 左侧 22×22 圆角 4 的 workspace 字标（`--accent-soft` 底、`--accent` 字，11px mono/600）。
- 名称 13/500，下一行 10px mono `personal · 4 devices`。
- 右侧 14px chevron；hover 边框 `--border-strong`、底 `--surface-hover`。
- 无下拉箭头动画；点击打开原生菜单/浮层（浮层用 `--shadow-overlay`）。

### 6.3 Live mesh rail（签名元素见第 7 章）

- 固定在左栏底部，上方 1px 分隔线；头部 24px 高：live 绿点 + `Mesh` + `4/5` mono；右侧两个 28px 图标按钮（筛选、刷新）。
- 设备行：LED 7 + 名称 12/400 + 延迟 10 mono 右对齐；28px 高，hover 6px 圆角底。
- 会话行：缩进 22px；左侧 1px 竖线连接设备（信息层级，不是装饰）；LED 7 + `#7c1e` 11 mono + 任务名 11（截断）+ 时长 10 mono；25px 高。
- 选中会话：竖线变 2px `--accent`，底色 `--surface-hover`。
- 底部：`synced 12s` 10 mono + `All sessions` 链接。
- 深色模式 LED 保持语义色，不发光/不加 glow。

### 6.4 状态点与标签（status dot + label）

- 点直径：行内 7px；chip 内 5px；移动 mesh strip 6px。
- 语义：
  | 状态 | 点 | 文案（EN / ZH） |
  | --- | --- | --- |
  | 在线/运行 | 实心 `--success` + 2.4s 脉冲环 | `Running` / `运行中` |
  | 等待/审批 | 实心 `--warning` + 脉冲 | `Waiting for you` / `等待你处理` |
  | 失败 | 实心 `--danger` | `Failed` / `失败` |
  | 离线/空闲/完成归档 | 空心 1.5px `--border-strong` | `Offline` / `Idle` / `Done` |
  | 信息/思考 | 实心 `--accent` | 不单独使用，需配文字 |
- 标签：14 行高、12px、`--text`；点与文字 gap 6px。**状态必须“点 + 文字”出现**。
- 脉冲环：`inset -3px`，1px，透明度 0.55→0，2400ms，`--ease-out`；`prefers-reduced-motion` 下关闭。

### 6.5 状态 chip 与标签（chips / tags）

- 状态 chip：20px 高、全圆角、11/500；默认 `--surface-2` 底 + 深色文字；`warn` 用琥珀浅底/深字；`danger` 用红浅底/红字；`success` 用绿浅底/绿字；`accent` 用于任务 ID（钴蓝浅底/钴蓝字）。
- 深色下 chip 背景统一用 `--surface-pressed`，文字用对应语义色（避免大面积高饱和底色）。
- 标签（tag）：18px 高、4px 圆角、1px `--border`、透明底、10px `--text-muted`；不可点击的用 `<span>`，可添加的用 `<button>` 且文字变 `--accent`。
- 禁止把普通标签做成全圆角；禁止所有标签使用不同颜色。

### 6.6 任务卡（task card）

- 宽 = 列宽 - 16（228 → 212），padding 10/11，1px `--border`，圆角 8，背景 `--surface`，**无阴影**。
- 结构：
  1. 顶行：任务 ID 11 mono muted + 右侧优先级 10 mono muted。
  2. 标题：13/500，最多 2 行（`-webkit-line-clamp: 2`），行高 1.4。
  3. 标签行：最多 2–3 个 tag，gap 4。
  4. 元信息行：LED 7 + 设备/会话短码 10 mono + `·` + 相对时间 10。
- hover：底 `--surface-hover`，边框 `--border-strong`；**不位移、不放大、不加阴影**。
- 选中（对应打开的抽屉）：边框 `--accent` + `inset 0 0 0 1px --accent`，无外发光。
- 焦点：2px `--focus` 外环 offset 2。
- 移动：卡片宽度随列（约 276），点击区域 ≥44px。

### 6.7 看板列（board column）

- 桌面宽 228、间距 8、圆角 8、背景 `--surface-2`、无边框、无阴影。
- 列头：高约 40，padding 10/12，1px 底分隔；名称 13/600 + 计数 11 mono；Active 列头有 live 绿点；Review 用琥珀点；Done 用空心点；右侧 22px 加号按钮。
- 列体：padding 8，卡片间距 8；独立滚动，最大高度 `100dvh - 56px - 64px`。
- 列脚：`Add task` 行 30px，muted，hover 底色；Done 列显示 `Show 10 more`。
- 移动：宽 300（max `100vw - 48px`），列体不滚动（页面滚动），横向 snap。

### 6.8 任务详情抽屉（inspector）

- 宽 424（移动全宽 sheet），`--surface`，左侧 1px `--border`，`--shadow-overlay`；桌面 `top: 56px`，移动 `top: auto; height: calc(100dvh - 24px)`，顶部圆角 12。
- 头部 56（移动 48）：任务 ID mono 12 muted + 状态 chip + 右侧 28 关闭按钮。
- 标题 20/600（移动 16），行高 1.3。
- 状态行：LED + 短会话 ID mono + 设备/模型 12 muted + 右侧时长 10 mono。
- 元信息网格：2 列，padding 16 0，上下 1px 分隔；label 11 muted，value 13。
- 区块：padding 20 0 + 底分隔；标题 13/600；最后一个区块无分隔。
- 审批内联卡：1px border + 左侧 2px 琥珀，圆角 4，padding 12；工具名 mono 12；风险 chip；命令单行 mono 11；按钮 26 高。
- 文件行见 6.11；动态见下方；标签见 6.5。
- 抽屉内容独立滚动，底部留 32px；移动底部再加安全区。

### 6.9 会话消息块（session message blocks）

统一网格：`64px gutter + 1fr content`，gap 12；gutter 右对齐，角色 11/600 muted，时间 10 mono muted。移动端 gutter 变成行内一行（角色 + 时间），内容全宽。

- **text**：13/1.6；段落间距 8；行内代码 mono 12，`--surface-2` 底 + 1px 边框 + 4px 圆角 + 0/4 padding。
- **thinking**：左侧 2px `--border`，padding-left 12；标签 `Thinking · 6s` 11/500 muted，前面 5px 钴蓝点；正文 12 muted，行高 1.55。
- **tool_use**：1px 边框 + 圆角 8，白底；头部 `--surface-2` 底、底分隔、7/12 padding：16px 工具图标 + 工具名 mono 12/500 + 参数 mono 11 muted（截断）+ 时长 10 mono；正文 `pre` 11 mono、行高 1.55、最大高 148px、可滚动；底部 6/12：成功状态（绿点 + `Exit 0 · 42 lines`）或失败状态（红点），右侧 `Copy` 链接 11。
- **tool_result**：并入 tool_use 的正文与 footer，不单独做卡片；结果超过 8 行时折叠，显示 `Show N more lines`。
- **attachment**：最大宽 420，1px 边框、圆角 8、padding 8/10；16px 附件图标 + 文件名 mono 11（截断）+ 大小 10 mono + 28px 下载按钮。
- **streaming**：最后一段文字末尾 7×14px 钴蓝方块 caret，`steps(2)` 1.05s 闪烁；reduced motion 下隐藏。
- 整段 transcript `role="log" aria-live="polite" aria-relevant="additions text"`，但不要把每个 token 都播报；节流到“消息完成/工具结果到达”。

### 6.10 审批卡与修改对话框（approval card + modify dialog）

**列表/内联审批卡**

- 1px `--border`，左侧 2px `--warning`，圆角 4，padding 12。
- 头行：工具名 mono 12/500 + 风险 chip（低=中性、中=琥珀、高=红）+ 右侧等待时长 10 mono。
- 命令单行 mono 11 muted 截断；说明 12 muted，行高 1.45。
- 操作：`Approve and run`（主）/ `Modify…`（次）/ `Deny`（危险 ghost），gap 8；按钮 26–32 高，移动 44。
- 高风险不得用红色实心大按钮；拒绝保持边框或 ghost，避免误触。

**审批详情页**

- 左列表 372（桌面）/ 330（平板）；右详情最大内容宽 780。
- 详情：kicker chip + 请求时间 10 mono；标题 20/600；副行 mono 12 muted（工具、会话、工作区、过期时间）。
- 三列元信息（Device / Task / Worktree），上下 1px 分隔。
- `Resolved command` 代码块：头 `--surface-2`、mono 10 muted + Copy；正文 mono 12/1.6、横向滚动。
- 风险说明：琥珀浅底、左侧 2px 琥珀、14px 图标 + 12px 文字；深色下用 `--surface-2` 底。
- 底部 actionbar sticky：主/次/危险按钮 + 右侧键盘提示（`A`/`M`/`D` 10px kbd）。
- 移动：列表最多 300px 高，详情顺序排列；actionbar 固定在底部导航之上，按钮 44 高。

**修改对话框**

- 宽 560（移动全宽贴底），圆角 12，`--shadow-overlay`；头部 16/600 + 关闭。
- 说明 12 muted；命令 textarea mono 12、最小高 108、可纵向 resize；原因 input 13。
- 底部：右对齐 `Cancel` + `Approve with changes`；移动按钮 44。

### 6.11 文件行与标签行

**文件行（file row）**

- 高约 29px，padding 6 0，底 1px 分隔（最后一行无）。
- 13px 文件图标 muted + 路径 mono 11（单行截断，支持 tooltip 全路径）+ 右侧统计 mono 10：`+38` 绿、`−9` 红、`unchanged` muted。
- 不做整行 hover 底色（只读信息），除非可点击打开 diff；可点击时 hover 加 `--surface-hover`。

**标签行（tag row）**

- 水平排列 gap 4，允许换行；每个 tag 18px 高（见 6.5）。
- 行尾 `+ add` 用文字按钮，钴蓝 11/500，不单独做 pill。

### 6.12 设置行（settings row）

- 最小高 56，padding 12/16，底 1px 分隔；左侧标题 13/500 + 说明 12 muted（行高 1.45）；右侧控件。
- 分组：1px 边框 + 圆角 8 的容器，行间分隔；section 标题 12/600 muted，上空 24。
- 控件：select 30 高、圆角 6；segmented 26 高；switch 36×20，轨道 `--border-strong`，选中 `--success`，白色滑块 16；危险操作按钮只描边/文字红。
- 移动：行内换行，控件占满整行；select 宽 100%；点击区 ≥44。

### 6.13 命令面板（command palette）

- 桌面：`min(600px, calc(100% - 32px))`，顶部 12vh，最大高 `min(560px, 76vh)`，圆角 12，1px 边框，`--shadow-overlay`。
- 输入行 48：16 搜索图标 + 输入 14 + `esc` kbd 17 高。
- 分组标签 10 muted；条目 32 高、圆角 6、gap 10：16 图标 + 标签 13 + 右侧元信息 10 mono；hover/active 用 `--surface-hover`，不用钴蓝底。
- 底部条：`↑ ↓ move`、`↵ open`、右侧 `12 commands`，10px，`--surface-2` 底。
- 移动：全屏、顶部 52 输入、条目 44、底部安全区。
- 打开时焦点进输入；`Esc` 关闭并回到触发点；方向键循环；回车执行当前项；输入即时过滤，分组无结果时隐藏。

### 6.14 空状态 / 加载 / 错误 / Toast

**空状态**

- 最大宽 360，居中；40×40 图标盒（1px 边框、圆角 8、`--surface`）；标题 16/600；说明 13 muted、1.5、最多 2 行；主操作 1 个 + 次操作链接。
- 文案必须说明“什么会出现在这里”以及下一步。禁止插画、吉祥物、emoji。

**加载**

- 骨架：`--surface-pressed` 底、9px 高、4px 圆角、行宽 40/70/55%；卡片骨架为 1px 边框 + 11 padding，**不带阴影**。
- shimmer：1.4s `--ease-in-out` 平移；reduced motion 下静态灰块。
- 骨架数量：首屏列数 × 2–3 张，避免布局跳动。

**错误**

- 与空状态同构：标题 `Can't reach the Hub` / `无法连接 Hub`，说明包含“最后同步时间 + 重试倒计时”，主操作 `Retry now`，次操作 `View cached board`。
- 不清空已有数据；离线时顶栏同步点变空心并在看板顶部显示 1px 边框的只读提示条（琥珀文字）。

**Toast**

- 底部居中，最大宽 420，`--inverse` 底、`--inverse-text`、圆角 8、padding 9/12、12px；左侧 6px 语义点；可选 1 个下划线动作。
- `role="status"` + `aria-live="polite"`；3.2s 自动消失，入场 280ms，退场 200ms 淡出。
- 移动：位于底部导航上方 68px + 安全区。
- 不同时堆叠超过 2 条；错误 toast 不自动消失或延长到 6s。

---

## 7. 签名元素：Live mesh rail

### 7.1 它是什么

左栏底部的一块“配线架”：把**设备**和**运行/等待中的会话**放在同一个紧凑视图里。用户不需要进入 Sessions 就能看到：

- 哪台机器在线，延迟多少；
- 哪些会话在跑，属于哪个任务，跑了多久，是否在等审批；
- 点击任意会话直接筛选/跳转到对应会话。

### 7.2 视觉规则

- 仅使用 LED、短 ID、相对时间、1px 竖线；不做节点图、不做连线动画、不做 sparkline。
- 设备行 28px，会话行 25px；设备与所属会话缩进 22px，用 1px 竖线表达从属关系。
- 等待审批的会话必须排在同设备运行中会话之前；LED 用琥珀 + 脉冲。
- 最多显示 6 个会话；更多时显示 `+N more` 文字链接（不占一整行）。
- 延迟使用 10px mono；无数据显示 `—`，**绝不估算**。
- 离线设备保留在列表中（空心 LED + `last seen 2d`），让用户知道它存在；如果设备很多，在线优先、离线折叠到 `+N offline`。

### 7.3 所需数据

字段名可映射到现有 Hub RPC/SSE；不要求新增接口，但以下信息必须能取到：

```json
{
  "devices": [
    {
      "id": "dev_01H...",
      "name": "macbook-pro",
      "online": true,
      "latencyMs": 12,
      "lastSeenAt": "2026-12-12T04:40:12Z"
    }
  ],
  "sessions": [
    {
      "id": "ses_01H...",
      "shortId": "7c1e",
      "taskId": "AM-142",
      "taskTitle": "SSE reconnect backoff drops events",
      "state": "running",           // running | waiting | failed
      "deviceId": "dev_01H...",
      "startedAt": "2026-12-12T04:28:00Z",
      "waitingSince": null,
      "updatedAt": "2026-12-12T04:40:40Z"
    }
  ],
  "syncedAt": "2026-12-12T04:40:52Z"
}
```

- 相对时间由客户端根据时间戳计算，使用 `Intl.RelativeTimeFormat`；每 10 秒刷新一次，页面隐藏时暂停。
- 短 ID 由服务端提供或从完整 ID 稳定派生；必须在刷新后保持不变。
- 设备延迟为最近一次心跳的 RTT；没有心跳则 `null`。
- 会话状态只允许 `running | waiting | failed` 进入 mesh；已完成会话不进入。

### 7.4 降级顺序（必须实现）

1. **完整**：设备 + 会话都可用 → 设备行 + 会话行 + 延迟。
2. **设备不可用**：保留会话行（按最后已知状态），隐藏延迟与设备分组；mesh 头部下方显示一条 1px 边框提示：`Device status is unavailable. Sessions still show their last known state; latencies are hidden rather than estimated.` / `设备状态不可用。会话仍显示最后已知状态；延迟数据直接隐藏，不做猜测。`
3. **会话不可用**：只显示设备行与 `No active sessions` 一行；点击 `All sessions` 进入空状态。
4. **SSE 断开**：保留最后一次快照，顶部显示空心同步点 + `Last synced 12:38`；不伪造实时状态，不显示“live”脉冲。
5. **首次加载**：3 行骨架（设备 1 行 + 会话 2 行），高度与真实行一致，避免跳动。

禁止：没有数据时显示假设备、假延迟、假会话；把“设备不可用”渲染成全屏错误，遮挡已经可用的看板。

### 7.5 交互与可访问性

- 点击会话 → 进入 Sessions 并选中该会话；点击设备 → 按设备筛选会话/看板（若产品暂不支持筛选，降级为进入 Sessions 并显示提示，不能无响应）。
- 每行是 `<button>`，桌面最小 25px 高；移动端 strip 条目 44px 高，保证点击区。
- 设备行 `aria-label` 包含名称、在线状态、延迟；会话行包含 `#7c1e`、任务名、状态、时长。
- mesh 区域是 `<section aria-labelledby>`；会话状态列表变化用 `aria-live="polite"`，但只在状态变化时播报，不播报每次心跳。

---

## 8. 动效

### 8.1 外壳入场（只发生一次）

首次加载/登录成功后：

- 左栏：460ms，`opacity 0→1` + `translateX(-8px→0)`，`--ease-out`。
- 顶栏：延迟 40ms，`opacity 0→1` + `translateY(-6px→0)`。
- 画布：延迟 80ms，`opacity 0→1` + `translateY(6px→0)`。
- 700ms 后移除 `reveal` 类，后续视图切换**不再**播放入场。
- 刷新页面重新登录会再次播放；这是唯一允许的“全屏编排”。

### 8.2 实时信号

- live LED 脉冲 2.4s，无限循环；`prefers-reduced-motion` 或“减少动效”设置下关闭。
- 流式光标 1.05s `steps(2, start)`；reduced motion 下隐藏。
- 相对时间每 10s 更新，不做数字滚动。

### 8.3 浮层

- 抽屉：280ms `translateX(100%→0)`（移动 `translateY`）；关闭 200ms。
- 命令面板/对话框：200ms `opacity` + `scale(.98→1)`（只对面板，不对背景）。
- Toast：280ms 淡入 + 上移 8px；200ms 淡出。
- 骨架 shimmer：1.4s；reduced motion 下静态。

### 8.4 禁止

- 卡片 hover 上浮/缩放/加阴影。
- 列表交错入场（stagger）、数字计数动画、滚动视差、装饰性脉冲背景。
- 对滚动容器使用平滑滚动以外的大位移。

### 8.5 减少动效

同时响应系统 `prefers-reduced-motion: reduce` 与设置项 `Reduce motion`：

- 动画/过渡时长压到 0.01ms；
- 关闭 LED 脉冲、shimmer、caret；
- 保留必要的状态变化（颜色/文本立即更新）；
- 不隐藏内容，不做“无动画即不可用”。

---

## 9. 文案声音（Copy voice）

### 9.1 规则

- 直接、具体、句子短；中文为主，英文 sentence case。
- **不用感叹号**；不用 `Oops`、`Whoops`、`Uh oh`、`Welcome back!`。
- 不用营销口号（`Mission control in your pocket`、`Supercharge your workflow`）。
- 不用 `Submit`、`OK`、`Yes/No` 这类不说明结果的按钮。
- 错误说清楚：发生了什么 + 影响 + 下一步。
- 空状态说清楚：这里会出现什么 + 一个动作。
- 数字与 ID 用 mono；时间用相对时间，tooltip 给绝对时间。
- 中文标点使用全角；中英混排时保留英文单词原样，不强行翻译 `workspace` 以外的专有名词（Agent、Hub、Mesh、passkey 可按场景保留）。

### 9.2 对照示例

| 位置 | English | 中文 |
| --- | --- | --- |
| 导航 | Board / Sessions / Approvals / Settings | 看板 / 会话 / 审批 / 设置 |
| 登录标题 | Sign in | 登录 |
| 登录副文 | Use your workspace account. Sessions are kept in this browser. | 使用工作空间账号登录，会话保存在此浏览器。 |
| 无账号 | No account? Ask a workspace admin for an invite. | 没有账号？向工作空间管理员索取邀请。 |
| 会话空状态 | No sessions yet. Move a task to Active; the transcript appears here. | 还没有会话。把任务移到「进行中」，过程会显示在这里。 |
| 看板空列 | No tasks. Add one, or drag a card here. | 暂无任务。新建一个，或把卡片拖到这里。 |
| Hub 错误 | Can't reach the Hub. Showing the board from 12:38. Retrying in 4 seconds. | 无法连接 Hub。当前显示 12:38 的缓存看板，4 秒后重试。 |
| 审批主操作 | Approve and run | 批准并运行 |
| 审批修改 | Approve with changes | 带修改批准 |
| 审批拒绝 | Deny | 拒绝 |
| 审批原因 | Why this needs you. | 为什么需要你确认。 |
| 审批提示 | The command opens a network connection and reads event data. It does not write files. | 该命令会建立网络连接并读取事件数据，不写文件。 |
| 设置·主题 | Theme / Dark theme is tuned for long sessions, not pure black. | 主题 / 深色主题为长时间会话调校，不是纯黑。 |
| 设置·动效 | Reduce motion | 减少动效 |
| 设置·安全 | Add passkey / Sign out others | 添加通行密钥 / 退出其他设备 |
| Toast | Approved run_shell on macbook-pro. The agent will continue. | 已批准 macbook-pro 上的 run_shell，agent 将继续执行。 |
| Mesh 降级 | Device status is unavailable. Latencies are hidden rather than estimated. | 设备状态不可用。延迟数据直接隐藏，不做猜测。 |

### 9.3 禁用词表

`Oops`、`Whoops`、`Uh oh`、`Yay`、`Awesome`、`Mission control`、`Supercharge`、`Unleash`、`Blazing fast`、`Seamless`、`Revolutionary`、`!!`、全大写英文单词（除 ID/协议名）。

---

## 10. i18n 契约

### 10.1 语言与默认值

- 支持 `en` 与 `zh-CN`；默认跟随系统（`navigator.languages`，桌面端为系统语言），无法判断时回退 `en`。
- 首次运行写入偏好：Web `localStorage["agentmesh.locale"]`；桌面端写入现有偏好存储。
- 三种选择：`system` / `en` / `zh-CN`。设置页显示 `System` / `English` / `简体中文`。
- 切换语言**不刷新页面**、不重置看板滚动位置、不重新拉取业务数据；只重渲染 chrome。
- 语言切换入口：
  - 桌面/平板：顶栏右侧文字按钮，显示**目标语言**（英文界面显示“中文”，中文界面显示“EN”）。
  - 登录页：右上角同一控件。
  - 移动端：Settings → Language（顶栏空间不足，不单独放语言按钮）；命令面板提供 `Switch language`。
  - 命令面板：`Switch language` / `切换语言`。

### 10.2 键命名

使用命名空间 + 点号，禁止句子级拼接：

```
nav.board / nav.sessions / nav.approvals / nav.settings
mesh.title / mesh.open / mesh.fallback.deviceUnavailable
board.title / board.all / board.mine / board.needsYou / board.col.active
session.title / session.live / session.readonly / session.review
approval.waiting / approval.approve / approval.modify / approval.deny / risk.high
settings.language / settings.languageDesc / settings.theme / settings.passkey
login.title / login.email / login.password / login.passkey / login.invite
common.cancel / common.close / common.copy / common.retry
errors.hubUnreachable / errors.approvalExpired / errors.nodeOffline
toast.approved / toast.denied / toast.copied
palette.navigate / palette.actions / palette.devices
time.secondsAgo / time.minutesAgo / time.hoursAgo / time.daysAgo
```

- 占位符用 `{count}` / `{name}` / `{time}`，由 ICU MessageFormat 或等价实现处理；中文无复数变化，英文需要 `one/other`。
- 不允许把两段翻译用 `+ " " +` 拼接；语序不同会坏。
- 业务数据（任务标题、会话内容、工具输出、用户名、设备名、文件名）**不翻译**；chrome（按钮、标题、状态、提示、错误）全部翻译。

### 10.3 日期、相对时间、数字

- 绝对时间：`Intl.DateTimeFormat(locale, { dateStyle: "medium", timeStyle: "short" })`；tooltip/详情显示完整时间与秒。
- 相对时间：`Intl.RelativeTimeFormat(locale, { numeric: "auto" })`，单位阈值：<60s 秒、<60m 分、<24h 时、<7d 天；超过 7 天显示日期。
- 数字：`Intl.NumberFormat(locale)`；计数、延迟、行号、文件大小全部 tabular。
- 时长：`12m 41s`（英文）/ `12 分 41 秒`（中文），但 rail 的紧凑场景可保留 `12m`，tooltip 给全量。
- ID、短码、版本号、协议名不本地化、不换行、不被截断到不可辨认（允许中间省略但保留后缀）。

### 10.4 服务端错误映射

所有服务端错误先映射为稳定错误码，再显示本地文案；禁止直接展示原始英文 message。

| 错误码 | 英文 | 中文 |
| --- | --- | --- |
| `AUTH_REQUIRED` | Your session expired. Sign in again. | 登录已过期，请重新登录。 |
| `WS_FORBIDDEN` | You don't have access to this workspace. | 你没有该工作空间的访问权限。 |
| `TASK_NOT_FOUND` | This task was deleted or moved. | 任务已被删除或移动。 |
| `APPROVAL_EXPIRED` | This approval expired before it was decided. | 该审批在决定前已过期。 |
| `APPROVAL_ALREADY_DECIDED` | Another device already decided this approval. | 另一台设备已经处理了该审批。 |
| `NODE_OFFLINE` | The device is offline. Reconnect it, then retry. | 设备已离线。请先恢复连接再重试。 |
| `RATE_LIMITED` | Too many requests. Trying again in {seconds}s. | 请求过多，{seconds} 秒后重试。 |
| `INTERNAL` | The Hub hit an error. The details were logged with code {code}. | Hub 发生错误，详情已记录，错误码 {code}。 |

展示方式：主文案 13px + 错误码 10px mono muted（可复制）；重试按钮只在可重试错误出现。审批过期/已被处理时，刷新该审批并显示只读状态，不要继续允许点击。

---

## 11. 可访问性

### 11.1 语义与顺序

- 地标：左栏 `<aside>` / `<nav>`、主画布 `<main>`、抽屉 `<aside aria-label="Task detail">`、命令面板/对话框 `role="dialog" aria-modal="true"`。
- 每页一个 `<h1>`（画布标题）；区块用 `h2`/`h3`，不跳级。
- DOM 顺序 = 视觉顺序：rail → 顶栏 → 画布 → 抽屉（抽屉在 DOM 末尾，打开时移动焦点）。
- 提供“跳到主内容”链接（键盘首次 Tab 可见）。
- 状态点 `aria-hidden`，状态文字始终存在；或给行一个完整 `aria-label`。

### 11.2 焦点与键盘

- 焦点环 2px `--focus` + offset 2，任何情况下不可移除。
- Tab 顺序：
  1. 跳过链接 → 工作空间切换 → 导航项 → mesh 设备/会话 → 用户菜单；
  2. 顶栏：搜索 → 同步（不可聚焦则跳过）→ 主题 → 语言 → 通知 → 头像；
  3. 画布：筛选 chips → 新建 → 列头加号 → 卡片（按列顺序）→ 列脚；
  4. 抽屉打开：关闭 → 内容中的链接/按钮 → 审批动作。
- 抽屉/面板/对话框：焦点陷阱；`Esc` 关闭；关闭后焦点回到触发元素。
- 命令面板：`⌘K` 开/关，`↑/↓` 移动，`↵` 执行，`Esc` 关闭；输入框保持焦点。
- 审批页快捷键 `A/M/D` 仅在焦点不在 input/textarea/select 时生效，并在 UI 中用 kbd 提示。
- 不用 `tabindex > 0`；不用 div 模拟按钮。

### 11.3 对比度与触控

- 正文 4.5:1、大字 3:1、非文字 3:1；小字号琥珀使用 `--warning-ink`。
- 只读信息（`12s`、`4 files`）也需 ≥4.5:1；`--text-muted` 已满足。
- 移动端主要可点击目标 ≥44×44px：底部导航、筛选 chips、主/次按钮、列表行、sheet 关闭、命令面板条目；桌面最小 28px。
- 图标按钮必须有 `aria-label`；纯图标不承载唯一语义。
- 200% 缩放/320px 宽度下不出现横向溢出（看板在自身容器内滚动，页面不横向滚动）。

### 11.4 播报

- transcript：`role="log" aria-live="polite"`，节流到“消息/工具结果完成”。
- Toast：`role="status" aria-live="polite"`；错误可用 `assertive`。
- 审批到达：一条 `aria-live="polite"` 摘要（`New approval: run_shell from #7c1e`），不要读整段命令。
- 相对时间每 10s 更新不播报（`aria-live="off"`）。
- 状态 LED 脉冲纯视觉；reduced motion 关闭。

---

## 12. 明确禁止的反模式

1. **暖米色 + 衬线标题 + 陶土橙** 的“温暖编辑风”。
2. **近黑背景 + 荧光绿** 的“黑客终端风”。
3. **全大写 + 大字距的 eyebrow**（`LIGHT CLIENT`、`MISSION CONTROL`）。
4. **一模一样的圆角卡片网格**（每张卡同尺寸、同阴影、同 padding）。
5. **所有东西都做成 pill 按钮**（导航、标签、筛选、状态全用胶囊）。
6. **渐变光晕/背景 wash/彩色模糊球**。
7. **装饰性拓扑连线、节点图、网格线**（mesh 的竖线只表达从属关系，不是装饰）。
8. **假数据可视化**（假 sparkline、假吞吐曲线、假在线人数）。
9. **每张卡 hover 上浮 + 大阴影 + 缩放**；动效只用于状态解释。
10. 营销 hero、超大插画、emoji 状态、彩虹色图标、满屏彩色 tag。

---

## 13. 实现验收清单

Web 与 Desktop 两条线合并前逐条确认：

**令牌**

- [ ] 颜色全部来自令牌，组件内无硬编码十六进制。
- [ ] 浅/深主题都通过对比度检查；小字号琥珀用 `#8A5200`。
- [ ] 字号只使用 11/12/13/14/16/20/26/34；mono 只用于 ID/时间/计数/快捷键。
- [ ] 圆角只用 4/8/12（chip 全圆角例外）；静态卡片无阴影。
- [ ] MyGo 端 `ui.Theme` 映射与本规范 4.7 一致，`Radius=8`、`Spacing=4`、`FontSize=14`。

**布局**

- [ ] 1440×900：五列看板完整可见，顶栏 56，左栏 240；抽屉从顶栏下方打开。
- [ ] 768–1119：左栏 64 图标栏，画布横向滚动，无页面横向溢出。
- [ ] 390×844：顶栏 52、mesh strip、底部导航 56 + 安全区；看板在容器内滚动；页面 `scrollWidth === clientWidth`。
- [ ] 抽屉在移动端是底部 sheet，关闭按钮可达，操作条不被底部导航遮挡。

**签名元素**

- [ ] 设备行、会话行、短 ID、时长、LED 语义正确；等待会话排在前面。
- [ ] 设备数据不可用时有降级提示，不显示假延迟/假设备。
- [ ] 点击会话进入对应会话；点击设备有筛选或明确反馈。
- [ ] 最多 6 条会话 + `+N more`；相对时间每 10s 刷新且页面隐藏时暂停。

**交互与可访问性**

- [ ] `⌘K`/`Ctrl+K`、`Esc`、方向键、回车可用；焦点陷阱与返回焦点正确。
- [ ] 所有图标按钮有 `aria-label`；状态点有文字。
- [ ] 焦点环可见；审批快捷键在输入框内不触发。
- [ ] transcript/toast 的 `aria-live` 生效且不过度播报。
- [ ] 移动端主要点击目标 ≥44px；200% 缩放不横向溢出。

**i18n**

- [ ] 中英文切换即时生效，不刷新、不丢滚动位置。
- [ ] 所有 chrome 文案有键；无拼接；无硬编码英文。
- [ ] 日期/相对时间/数字使用 `Intl`；ID 不翻译。
- [ ] 8 个服务端错误码有本地文案；未知错误回退 `INTERNAL` 并显示错误码。

**动效**

- [ ] 仅一次外壳入场；切换视图不再播放入场。
- [ ] 抽屉/面板/对话框过渡 200–280ms；卡片无 hover 位移。
- [ ] `prefers-reduced-motion` 与设置项都关闭脉冲/caret/shimmer。

---

## 14. 参考实现与证据

### 14.1 文件

| 文件 | 作用 |
| --- | --- |
| `docs/dev/design/frontend-overhaul.md` | 本规范（设计与实现契约） |
| `docs/dev/design/flight-console.html` | 静态高保真参考（7 个界面 + 状态样例） |
| `docs/dev/design/flight-console.css` | 令牌与全部组件样式 |
| `docs/dev/design/flight-console.js` | 主题/语言/抽屉/面板/对话框/Toast 演示逻辑 |
| `docs/dev/design/screenshots/desktop.png` | 1440×900 浅色看板 + 任务抽屉 |
| `docs/dev/design/screenshots/dark.png` | 1440×900 深色会话 transcript |
| `docs/dev/design/screenshots/mobile.png` | 390×844 浅色看板 |

### 14.2 打开方式

直接双击 `flight-console.html`，或：

```bash
xdg-open docs/dev/design/flight-console.html   # Linux
open docs/dev/design/flight-console.html       # macOS
```

不需要本地服务器、不需要网络。所有图标为内联 SVG，字体为系统字体。

演示入口：

- 默认：Board（点击 AM-142 打开任务抽屉）。
- 命令面板（`⌘K` / `Ctrl+K`）内含 `Show sign-in screen`、`State specimens`、主题/语言切换。
- URL hash：`#board`、`#sessions`、`#approvals`、`#settings`、`#states`、`#login`。
- 语言：桌面顶栏“中文/EN”、登录页右上角、Settings → Language、命令面板。
- 主题：顶栏月亮/太阳按钮、Settings → Theme。

### 14.3 参考实现的边界

- 纯静态：没有后端、没有 SSE、没有真实审批；按钮只演示状态变化与 Toast。
- 使用系统字体：离线环境无法加载 Archivo / IBM Plex Mono；生产实现应自托管字体文件，字体族与字号保持不变。
- 示例数据为演示用，任务标题、会话内容、命令均为虚构；不要把示例中的用户名/令牌当真实值。
- 该静态页不在 VitePress 导航中（VitePress 只构建 Markdown 页面）；仓库内直接打开即可。截图由真实 Chromium 渲染，非手绘。

### 14.4 截图证据

- `screenshots/desktop.png`：1440×900，浅色，Board + AM-142 inspector，语言 EN。
- `screenshots/dark.png`：1440×900，深色，Sessions + live transcript，语言 EN。
- `screenshots/mobile.png`：390×844，浅色，Board + mesh strip + 底部导航，语言 EN。
- 已在 Chromium 中验证：1440/390 无页面横向溢出、无 console 错误、主题/语言切换生效、抽屉与命令面板可开关、`Esc` 关闭、`node --check` 通过。

![桌面浅色：看板与任务抽屉](./screenshots/desktop.png)

![桌面深色：实时会话与工具调用](./screenshots/dark.png)

![移动端 390px：看板与 Live mesh strip](./screenshots/mobile.png)

---

## 附录 A：令牌速查（CSS）

```css
:root {
  --bg:#EEF1F4; --surface:#FFFFFF; --surface-2:#F4F6F8;
  --surface-hover:#EEF2F6; --surface-pressed:#E6EBF1;
  --border:#D5DBE3; --border-strong:#B7C1CD;
  --text:#101820; --text-muted:#5A6675;
  --accent:#2453D6; --accent-hover:#1B43B4; --accent-pressed:#163A9B;
  --accent-soft:#E4EAFB; --accent-text:#FFFFFF;
  --warning:#B26A00; --warning-ink:#8A5200; --warning-soft:#FBF1DF;
  --success:#17734A; --success-soft:#E2F1E9;
  --danger:#B3261E; --danger-soft:#FBE8E6;
  --focus:#2453D6; --selection:#D6E0F8;
  --inverse:#131A22; --inverse-text:#F2F5F8;
  --r1:4px; --r2:8px; --r3:12px;
  --fs-11:11px; --fs-12:12px; --fs-13:13px; --fs-14:14px;
  --fs-16:16px; --fs-20:20px; --fs-26:26px; --fs-34:34px;
  --s1:4px; --s2:8px; --s3:12px; --s4:16px; --s5:20px; --s6:24px;
  --dur-1:120ms; --dur-2:200ms; --dur-3:280ms; --dur-reveal:460ms;
  --ease-out:cubic-bezier(.2,.7,.2,1);
}
```

深色值、MyGo 映射与完整组件样式见第 4 章与 `flight-console.css`。

---

## 附录 B：给两位实现者的“同图判定”

如果两条实现线各自完成后，把以下 6 个截图放在一起，应当无法区分：

1. 1440 浅色看板（左栏 + 五列 + 顶栏）。
2. 1440 浅色看板 + 任务抽屉（抽屉从顶栏下方开始）。
3. 1440 深色会话 transcript（工具块、thinking、caret）。
4. 1440 浅色审批详情（琥珀注意条 + 底部操作条）。
5. 390 浅色看板（mesh strip + 底部导航 + 单列）。
6. 390 深色设置（语言/主题/通行密钥/通知）。

判定点：颜色、字号/字重、行高、1px 分隔线、圆角、阴影有无、按钮文案、状态点语义、mesh 行高与缩进、抽屉起始位置、移动端 44px 触控、无横向溢出。
