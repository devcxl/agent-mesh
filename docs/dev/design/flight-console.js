/* Agent Mesh · flight console reference — static demo only, no network. */
(function () {
  "use strict";

  const root = document.documentElement;
  const $ = (sel, scope = document) => scope.querySelector(sel);
  const $$ = (sel, scope = document) => Array.from(scope.querySelectorAll(sel));

  /* ---------------------------------------------------------------- i18n */
  const DICT = {
    en: {
      "nav.views": "Views",
      "nav.board": "Board",
      "nav.sessions": "Sessions",
      "nav.approvals": "Approvals",
      "nav.settings": "Settings",
      "mesh.title": "Mesh",
      "mesh.open": "All sessions",
      "board.title": "Board",
      "board.count": "26 tasks",
      "session.title": "Sessions",
      "session.count": "3 live",
      "approval.title": "Approvals",
      "approval.count": "2 waiting",
      "settings.count": "",
      "states.title": "State specimens",
      "ctx.search": "Search or jump",
      "ctx.synced": "Synced 12s ago",
      "ctx.langSwitch": "中文",
      "board.all": "All tasks",
      "board.mine": "Assigned to me",
      "board.needsYou": "Needs you · 2",
      "board.filter": "Filter",
      "board.new": "New task",
      "board.col.backlog": "Backlog",
      "board.col.ready": "Ready",
      "board.col.active": "Active",
      "board.col.review": "Review",
      "board.col.done": "Done",
      "board.add": "Add task",
      "board.showMore": "Show 10 more",
      "session.live": "3 live",
      "session.allDevices": "All devices",
      "session.readonly": "Live follow · this browser is read-only",
      "session.review": "Review approval",
      "approval.waiting": "2 waiting",
      "approval.waitingOne": "Waiting for you",
      "risk.medium": "Medium risk",
      "risk.high": "High risk",
      "risk.low": "Low risk",
      "approval.device": "Device",
      "approval.task": "Task",
      "approval.worktree": "Worktree",
      "approval.command": "Resolved command",
      "approval.why": "Why this needs you.",
      "approval.whyBody":
        "The command opens a network connection to the hub and reads event data. It does not write files, but the output can contain task content.",
      "approval.scope": "What the agent may do",
      "approval.approve": "Approve and run",
      "approval.modify": "Modify…",
      "approval.deny": "Deny",
      "approval.expire": "expire after 30m",
      "hint.approve": "approve",
      "hint.modify": "modify",
      "hint.deny": "deny",
      "settings.title": "Settings",
      "settings.sub":
        "Preferences apply to this browser and this account. Device settings live on the desktop app.",
      "settings.language": "Language",
      "settings.languageDesc": "Interface language. System follows your browser.",
      "settings.timezone": "Time zone",
      "settings.timezoneDesc": "Used for timestamps and daily digests.",
      "settings.format": "Date and number format",
      "settings.formatDesc": "Preview uses the chosen locale.",
      "settings.appearance": "Appearance",
      "settings.theme": "Theme",
      "settings.themeDesc": "Dark theme is tuned for long sessions, not pure black.",
      "settings.light": "Light",
      "settings.dark": "Dark",
      "settings.system": "System",
      "settings.motion": "Reduce motion",
      "settings.motionDesc": "Skips the shell reveal and turns off the streaming caret.",
      "settings.security": "Security",
      "settings.passkeys": "Passkeys",
      "settings.passkeysDesc": "Sign in without a password on this and other trusted devices.",
      "settings.addPasskey": "Add passkey",
      "settings.sessions": "Other browser sessions",
      "settings.sessionsDesc": "2 active · Shanghai, MacBook Air",
      "settings.signOut": "Sign out others",
      "settings.notifications": "Notifications",
      "settings.push": "Push notifications",
      "settings.pushDesc": "Browser push for approvals and finished sessions.",
      "settings.approvalAlerts": "Approval alerts",
      "settings.approvalAlertsDesc": "Always notify when a tool call waits for you.",
      "settings.digest": "Daily digest",
      "settings.digestDesc": "One summary at 09:00 in your time zone.",
      "settings.workspace": "Workspace",
      "settings.defaultWs": "Default workspace",
      "settings.defaultWsDesc": "Opened first on sign-in.",
      "settings.role": "Your role",
      "settings.copyId": "Copy user ID",
      "states.emptyTitle": "No sessions yet",
      "states.emptyDesc":
        "Move a task to Active. The agent picks it up on the assigned device and the transcript appears here.",
      "states.goBoard": "Open board",
      "states.docs": "Read the guide",
      "states.errorTitle": "Can't reach the Hub",
      "states.errorDesc": "Showing the board from 12:38. Retrying in 4 seconds.",
      "states.retry": "Retry now",
      "states.cached": "View cached board",
      "states.meshFallback":
        "Device status is unavailable. Sessions still show their last known state; latencies are hidden rather than estimated.",
      "insp.column": "Column",
      "insp.priority": "Priority",
      "insp.worktree": "Worktree",
      "insp.updated": "Updated",
      "insp.about": "Description",
      "insp.approval": "Waiting for approval",
      "insp.approvalLine": "Reads 30 seconds of event replay from hub-01. No file writes.",
      "insp.files": "Files changed",
      "insp.tags": "Tags",
      "insp.activity": "Activity",
      "status.running": "Running",
      "status.idle": "idle",
      "palette.navigate": "Navigate",
      "palette.actions": "Actions",
      "palette.newTask": "New task",
      "palette.toggleTheme": "Toggle theme",
      "palette.toggleLang": "Switch language",
      "palette.login": "Show sign-in screen",
      "palette.states": "State specimens",
      "palette.devices": "Devices",
      "palette.move": "move",
      "palette.open": "open",
      "palette.commands": "commands",
      "modify.title": "Modify before approving",
      "modify.sub":
        "The original request stays in the session log. The agent is told exactly what changed.",
      "modify.command": "Command",
      "modify.reason": "Reason shown to the agent",
      "modify.confirm": "Approve with changes",
      "common.cancel": "Cancel",
      "login.eyebrow": "4 devices online · 2 sessions live",
      "login.title": "One console for every machine.",
      "login.sub":
        "Approve risky tool calls, follow live sessions, and move the board forward — from whichever device is in your hand.",
      "login.signIn": "Sign in",
      "login.signInSub": "Use your workspace account. Sessions are kept in this browser.",
      "login.email": "Email",
      "login.password": "Password",
      "login.remember": "Keep me signed in",
      "login.forgot": "Forgot password",
      "login.signInAction": "Sign in",
      "login.or": "or",
      "login.passkey": "Use a passkey",
      "login.invite": "No account? Ask a workspace admin for an invite.",
      "login.legal": "No tokens in logs",
      "login.back": "Back to console",
      "toast.approved": "Approved run_shell on macbook-pro. The agent will continue.",
      "toast.denied": "Denied. The agent is told to stop and ask.",
      "toast.modified": "Approval sent with a 20-line output limit.",
      "toast.copied": "Copied to clipboard.",
      "toast.passkey": "Passkey setup opens in a secure window.",
      "toast.signout": "Other browser sessions would be signed out.",
      "toast.retry": "Retrying the Hub connection.",
      "toast.mesh": "Filtering by this device is a demo-only affordance.",
      "toast.static": "This reference is static — no backend is connected.",
      "toast.notify": "Notifications are up to date.",
      "toast.account": "Signed in as chen@mesh.internal.",
    },
    zh: {
      "nav.views": "视图",
      "nav.board": "看板",
      "nav.sessions": "会话",
      "nav.approvals": "审批",
      "nav.settings": "设置",
      "mesh.title": "Mesh",
      "mesh.open": "全部会话",
      "board.title": "看板",
      "board.count": "26 个任务",
      "session.title": "会话",
      "session.count": "3 个进行中",
      "approval.title": "审批",
      "approval.count": "2 个待处理",
      "settings.count": "",
      "states.title": "状态样例",
      "ctx.search": "搜索或跳转",
      "ctx.synced": "12 秒前同步",
      "ctx.langSwitch": "EN",
      "board.all": "全部任务",
      "board.mine": "分配给我",
      "board.needsYou": "待处理 · 2",
      "board.filter": "筛选",
      "board.new": "新建任务",
      "board.col.backlog": "待办",
      "board.col.ready": "就绪",
      "board.col.active": "进行中",
      "board.col.review": "待审",
      "board.col.done": "已完成",
      "board.add": "添加任务",
      "board.showMore": "展开 10 项",
      "session.live": "3 个进行中",
      "session.allDevices": "全部设备",
      "session.readonly": "实时跟随 · 此浏览器只读",
      "session.review": "查看审批",
      "approval.waiting": "2 个待处理",
      "approval.waitingOne": "等待你处理",
      "risk.medium": "中风险",
      "risk.high": "高风险",
      "risk.low": "低风险",
      "approval.device": "设备",
      "approval.task": "任务",
      "approval.worktree": "工作树",
      "approval.command": "实际执行命令",
      "approval.why": "为什么需要你确认。",
      "approval.whyBody":
        "该命令会连接 Hub 并读取事件数据，不写文件，但输出可能包含任务内容。",
      "approval.scope": "允许范围",
      "approval.approve": "批准并运行",
      "approval.modify": "修改…",
      "approval.deny": "拒绝",
      "approval.expire": "30 分钟后过期",
      "hint.approve": "批准",
      "hint.modify": "修改",
      "hint.deny": "拒绝",
      "settings.title": "设置",
      "settings.sub": "这些偏好仅作用于当前浏览器和账号。设备设置请在桌面端调整。",
      "settings.language": "语言",
      "settings.languageDesc": "界面语言。跟随系统即使用浏览器语言。",
      "settings.timezone": "时区",
      "settings.timezoneDesc": "用于时间戳与每日摘要。",
      "settings.format": "日期与数字格式",
      "settings.formatDesc": "预览随语言变化。",
      "settings.appearance": "外观",
      "settings.theme": "主题",
      "settings.themeDesc": "深色主题为长时间会话调校，不是纯黑。",
      "settings.light": "浅色",
      "settings.dark": "深色",
      "settings.system": "跟随系统",
      "settings.motion": "减少动效",
      "settings.motionDesc": "跳过外壳入场动画，关闭流式光标。",
      "settings.security": "安全",
      "settings.passkeys": "通行密钥",
      "settings.passkeysDesc": "在受信任设备上免密码登录。",
      "settings.addPasskey": "添加通行密钥",
      "settings.sessions": "其他浏览器会话",
      "settings.sessionsDesc": "2 个活跃 · 上海 · MacBook Air",
      "settings.signOut": "退出其他设备",
      "settings.notifications": "通知",
      "settings.push": "推送通知",
      "settings.pushDesc": "审批与新会话完成时接收浏览器推送。",
      "settings.approvalAlerts": "审批提醒",
      "settings.approvalAlertsDesc": "有工具调用等待你时始终提醒。",
      "settings.digest": "每日摘要",
      "settings.digestDesc": "每天 09:00 按你的时区发送一次汇总。",
      "settings.workspace": "工作空间",
      "settings.defaultWs": "默认工作空间",
      "settings.defaultWsDesc": "登录后优先打开。",
      "settings.role": "你的角色",
      "settings.copyId": "复制用户 ID",
      "states.emptyTitle": "还没有会话",
      "states.emptyDesc": "把任务移到「进行中」。agent 会在指定设备上接手，过程会显示在这里。",
      "states.goBoard": "打开看板",
      "states.docs": "阅读指南",
      "states.errorTitle": "无法连接 Hub",
      "states.errorDesc": "当前显示 12:38 的缓存看板，4 秒后重试。",
      "states.retry": "立即重试",
      "states.cached": "查看缓存看板",
      "states.meshFallback":
        "设备状态不可用。会话仍显示最后已知状态；延迟数据直接隐藏，不做猜测。",
      "insp.column": "列",
      "insp.priority": "优先级",
      "insp.worktree": "工作树",
      "insp.updated": "更新",
      "insp.about": "描述",
      "insp.approval": "等待审批",
      "insp.approvalLine": "从 hub-01 读取 30 秒事件回放，不写文件。",
      "insp.files": "变更文件",
      "insp.tags": "标签",
      "insp.activity": "动态",
      "status.running": "运行中",
      "status.idle": "空闲",
      "palette.navigate": "跳转",
      "palette.actions": "操作",
      "palette.newTask": "新建任务",
      "palette.toggleTheme": "切换主题",
      "palette.toggleLang": "切换语言",
      "palette.login": "显示登录页",
      "palette.states": "状态样例",
      "palette.devices": "设备",
      "palette.move": "移动",
      "palette.open": "打开",
      "palette.commands": "条命令",
      "modify.title": "批准前修改",
      "modify.sub": "原始请求会保留在会话日志中，agent 会被告知具体改动。",
      "modify.command": "命令",
      "modify.reason": "给 agent 的说明",
      "modify.confirm": "带修改批准",
      "common.cancel": "取消",
      "login.eyebrow": "4 台设备在线 · 2 个会话进行中",
      "login.title": "一个控制台，管所有机器。",
      "login.sub": "批准高风险工具调用、跟随实时会话、推进看板——用你手上的任意设备。",
      "login.signIn": "登录",
      "login.signInSub": "使用工作空间账号登录，会话保存在此浏览器。",
      "login.email": "邮箱",
      "login.password": "密码",
      "login.remember": "保持登录",
      "login.forgot": "忘记密码",
      "login.signInAction": "登录",
      "login.or": "或",
      "login.passkey": "使用通行密钥",
      "login.invite": "没有账号？向工作空间管理员索取邀请。",
      "login.legal": "日志不含令牌",
      "login.back": "返回控制台",
      "toast.approved": "已批准 macbook-pro 上的 run_shell，agent 将继续执行。",
      "toast.denied": "已拒绝。agent 会停止并请求说明。",
      "toast.modified": "已带 20 行输出上限批准。",
      "toast.copied": "已复制。",
      "toast.passkey": "通行密钥设置将在安全窗口中打开。",
      "toast.signout": "其他浏览器会话将被退出（演示）。",
      "toast.retry": "正在重试 Hub 连接。",
      "toast.mesh": "按设备筛选仅为演示交互。",
      "toast.static": "此参考页为静态页面，未连接后端。",
      "toast.notify": "通知已是最新状态。",
      "toast.account": "已登录：chen@mesh.internal。",
    },
  };

  const VIEW_META = {
    board: { title: "board.title", count: "board.count" },
    sessions: { title: "session.title", count: "session.count" },
    approvals: { title: "approval.title", count: "approval.count" },
    settings: { title: "settings.title", count: "settings.count" },
    states: { title: "states.title", count: "settings.count" },
  };

  let lang = "en";

  const t = (key) =>
    DICT[lang] && Object.prototype.hasOwnProperty.call(DICT[lang], key)
      ? DICT[lang][key]
      : Object.prototype.hasOwnProperty.call(DICT.en, key)
        ? DICT.en[key]
        : key;

  function applyLanguage(next) {
    lang = next === "zh" ? "zh" : "en";
    root.dataset.lang = lang;
    root.lang = lang === "zh" ? "zh-CN" : "en";

    $$("[data-i18n]").forEach((node) => {
      const key = node.dataset.i18n;
      node.textContent = t(key);
    });
    $$("[data-i18n-placeholder]").forEach((node) => {
      node.placeholder = t(node.dataset.i18nPlaceholder);
    });
    $$("[data-i18n-aria-label]").forEach((node) => {
      node.setAttribute("aria-label", t(node.dataset.i18nAriaLabel));
    });

    const select = $("#language-select");
    if (select) select.value = lang;

    const preview = $("#format-preview");
    if (preview) {
      preview.textContent =
        lang === "zh" ? "2026-12-12 · 14:02 · 1,284" : "Dec 12, 2026 · 2:02 PM · 1,284";
    }
    refreshViewChrome();
  }

  /* --------------------------------------------------------------- theme */
  const systemQuery = window.matchMedia("(prefers-color-scheme: dark)");
  let themeChoice = "light";

  function applyTheme(choice) {
    themeChoice = choice;
    const resolved = choice === "system" ? (systemQuery.matches ? "dark" : "light") : choice;
    root.dataset.theme = resolved;
    $$("[data-action='set-theme']").forEach((btn) => {
      btn.setAttribute("aria-pressed", String(btn.dataset.themeValue === choice));
    });
    $$("[data-action='theme']").forEach((btn) => {
      btn.setAttribute(
        "aria-label",
        resolved === "dark" ? "Switch to light theme" : "Switch to dark theme"
      );
    });
  }

  systemQuery.addEventListener("change", () => {
    if (themeChoice === "system") applyTheme("system");
  });

  /* --------------------------------------------------------------- views */
  let currentView = "board";

  function showView(name, opts) {
    if (!VIEW_META[name]) name = "board";
    currentView = name;
    $$(".view").forEach((view) => {
      view.classList.toggle("is-active", view.dataset.view === name);
    });
    $$("[data-view-target]").forEach((btn) => {
      if (btn.classList.contains("nav-item") || btn.classList.contains("bn-item")) {
        btn.classList.toggle("is-active", btn.dataset.viewTarget === name);
      }
    });
    const meta = VIEW_META[name];
    const title = t(meta.title);
    const count = t(meta.count);
    const ctxTitle = $("#ctx-title");
    const ctxCount = $("#ctx-count");
    const mbTitle = $("#mb-title");
    if (ctxTitle) ctxTitle.textContent = title;
    if (ctxCount) ctxCount.textContent = count;
    if (mbTitle) mbTitle.textContent = title;
    closeInspector();
    closePalette();
    if (!opts || !opts.keepScroll) $("#canvas").scrollTop = 0;
    if (location.hash !== "#" + name) history.replaceState(null, "", "#" + name);
  }

  function refreshViewChrome() {
    const meta = VIEW_META[currentView];
    if (!meta) return;
    const ctxCount = $("#ctx-count");
    const mbTitle = $("#mb-title");
    if (ctxCount) ctxCount.textContent = t(meta.count);
    if (mbTitle) mbTitle.textContent = t(meta.title);
    const ctxTitle = $("#ctx-title");
    if (ctxTitle) ctxTitle.textContent = t(meta.title);
  }

  /* ------------------------------------------------------------ inspector */
  let lastFocus = null;

  function openInspector(trigger) {
    const panel = $("#inspector");
    if (!panel) return;
    lastFocus = trigger || document.activeElement;
    panel.classList.add("is-open");
    panel.setAttribute("aria-hidden", "false");
    document.body.classList.add("inspector-open");
    const closeBtn = $("[data-action='inspector-close']", panel);
    if (closeBtn) closeBtn.focus();
  }

  function closeInspector() {
    const panel = $("#inspector");
    if (!panel || !panel.classList.contains("is-open")) return;
    panel.classList.remove("is-open");
    panel.setAttribute("aria-hidden", "true");
    document.body.classList.remove("inspector-open");
    if (lastFocus && document.contains(lastFocus)) lastFocus.focus();
    lastFocus = null;
  }

  /* -------------------------------------------------------------- palette */
  let paletteReturnFocus = null;

  function paletteItems() {
    return $$(".palette-item", $("#palette")).filter((item) => item.style.display !== "none");
  }

  function openPalette() {
    const layer = $("#palette");
    if (!layer) return;
    paletteReturnFocus = document.activeElement;
    layer.hidden = false;
    const input = $("#palette-input");
    input.value = "";
    filterPalette("");
    const first = paletteItems()[0];
    $$(".palette-item").forEach((item) => item.classList.remove("is-active"));
    if (first) first.classList.add("is-active");
    input.focus();
  }

  function closePalette() {
    const layer = $("#palette");
    if (!layer || layer.hidden) return;
    layer.hidden = true;
    const shell = $("#shell");
    const canRestore = paletteReturnFocus && document.contains(paletteReturnFocus) && (!shell || !shell.hidden);
    if (canRestore) paletteReturnFocus.focus();
    paletteReturnFocus = null;
  }

  function filterPalette(query) {
    const q = query.trim().toLowerCase();
    $$(".palette-item", $("#palette")).forEach((item) => {
      item.style.display = !q || item.textContent.toLowerCase().includes(q) ? "" : "none";
    });
    $$(".palette-group-label", $("#palette")).forEach((label) => {
      let node = label.nextElementSibling;
      let any = false;
      while (node && !node.classList.contains("palette-group-label")) {
        if (node.classList.contains("palette-item") && node.style.display !== "none") any = true;
        node = node.nextElementSibling;
      }
      label.style.display = any ? "" : "none";
    });
    const active = paletteItems().find((item) => item.classList.contains("is-active"));
    if (!active) {
      $$(".palette-item").forEach((item) => item.classList.remove("is-active"));
      const first = paletteItems()[0];
      if (first) first.classList.add("is-active");
    }
  }

  function movePalette(delta) {
    const items = paletteItems();
    if (!items.length) return;
    let index = items.findIndex((item) => item.classList.contains("is-active"));
    if (index < 0) index = 0;
    index = (index + delta + items.length) % items.length;
    items.forEach((item) => item.classList.remove("is-active"));
    items[index].classList.add("is-active");
    items[index].scrollIntoView({ block: "nearest" });
  }

  /* --------------------------------------------------------------- dialog */
  function setDialog(open) {
    const layer = $("#modify-dialog");
    if (!layer) return;
    layer.hidden = !open;
    if (open) {
      const textarea = $(".textarea", layer);
      if (textarea) textarea.focus();
    }
  }

  /* ---------------------------------------------------------------- login */
  function setLogin(open) {
    const layer = $("#login");
    if (!layer) return;
    layer.hidden = !open;
    const shell = $("#shell");
    const bottomnav = $(".bottomnav");
    if (shell) shell.hidden = open;
    if (bottomnav) bottomnav.hidden = open;
    if (open) {
      closePalette();
      closeInspector();
      const email = $("input[name='email']", layer);
      if (email) email.focus();
      history.replaceState(null, "", "#login");
    }
  }

  /* ---------------------------------------------------------------- toast */
  function showToast(message, tone) {
    const stack = $("#toasts");
    if (!stack) return;
    const node = document.createElement("div");
    node.className = "toast";
    node.setAttribute("role", "status");
    const dot = document.createElement("span");
    dot.className = "dot " + (tone === "danger" ? "is-danger" : "is-success");
    dot.setAttribute("aria-hidden", "true");
    const body = document.createElement("span");
    body.className = "t-body";
    body.textContent = message;
    node.append(dot, body);
    stack.appendChild(node);
    window.setTimeout(() => {
      node.style.opacity = "0";
      node.style.transition = "opacity 200ms";
      window.setTimeout(() => node.remove(), 220);
    }, 3200);
  }

  /* --------------------------------------------------------------- actions */
  const TOAST_KEYS = {
    "toast-create": "toast.static",
    "toast-filter": "toast.static",
    "toast-more": "toast.static",
    "toast-copied": "toast.copied",
    "toast-download": "toast.static",
    "toast-passkey": "toast.passkey",
    "toast-signout": "toast.signout",
    "toast-reset": "toast.static",
    "toast-retry": "toast.retry",
    "toast-tag": "toast.static",
    "toast-ws": "toast.static",
    "toast-notify": "toast.notify",
  };

  function handleAction(action, el) {
    switch (action) {
      case "theme": {
        const resolved = root.dataset.theme;
        applyTheme(resolved === "dark" ? "light" : "dark");
        break;
      }
      case "lang":
        applyLanguage(lang === "zh" ? "en" : "zh");
        break;
      case "set-theme":
        applyTheme(el.dataset.themeValue || "light");
        break;
      case "palette":
        openPalette();
        break;
      case "inspector":
        openInspector(el);
        break;
      case "inspector-close":
        closeInspector();
        break;
      case "modify":
        closePalette();
        setDialog(true);
        break;
      case "modify-close":
        setDialog(false);
        break;
      case "approve":
        setDialog(false);
        showToast(t("toast.approved"), "success");
        break;
      case "approve-modified":
        setDialog(false);
        showToast(t("toast.modified"), "success");
        break;
      case "deny":
        setDialog(false);
        showToast(t("toast.denied"), "danger");
        break;
      case "login-show":
        setLogin(true);
        break;
      case "login-hide":
        setLogin(false);
        history.replaceState(null, "", "#board");
        showView("board");
        break;
      case "toggle":
        el.setAttribute("aria-checked", el.getAttribute("aria-checked") === "true" ? "false" : "true");
        break;
      case "reduce-motion": {
        const on = el.getAttribute("aria-checked") !== "true";
        el.setAttribute("aria-checked", String(on));
        root.classList.toggle("no-motion", on);
        break;
      }
      case "filter-chip":
        $$(".filter-chip[data-action='filter-chip']").forEach((chip) =>
          chip.classList.toggle("is-on", chip === el)
        );
        break;
      case "filter-device":
        showToast(t("toast.mesh"));
        break;
      case "filter-mesh":
        showView("sessions");
        break;
      case "refresh-mesh":
        showToast(t("ctx.synced"));
        break;
      case "account":
        showToast(t("toast.account"));
        break;
      default:
        if (TOAST_KEYS[action]) showToast(t(TOAST_KEYS[action]), action === "toast-signout" ? "danger" : "success");
    }
  }

  document.addEventListener("click", (event) => {
    const viewBtn = event.target.closest("[data-view-target]");
    if (viewBtn) {
      event.preventDefault();
      setLogin(false);
      showView(viewBtn.dataset.viewTarget);
      return;
    }

    const taskCard = event.target.closest("[data-task]");
    if (taskCard) {
      $$("[data-task]").forEach((card) => {
        card.classList.remove("is-selected");
        card.removeAttribute("aria-current");
      });
      taskCard.classList.add("is-selected");
      taskCard.setAttribute("aria-current", "true");
      openInspector(taskCard);
      return;
    }

    const sessionRow = event.target.closest("[data-session]");
    if (sessionRow) {
      $$("[data-session].is-selected, [data-session].is-active").forEach((row) => {
        row.classList.remove("is-selected");
        row.classList.remove("is-active");
      });
      sessionRow.classList.add(sessionRow.classList.contains("session-jack") ? "is-selected" : "is-active");
      showView("sessions", { keepScroll: true });
      return;
    }

    const approvalRow = event.target.closest("[data-approval]");
    if (approvalRow) {
      $$("[data-approval]").forEach((row) => row.classList.remove("is-active"));
      approvalRow.classList.add("is-active");
      return;
    }

    const actionEl = event.target.closest("[data-action]");
    if (actionEl) {
      if (actionEl.tagName === "A") event.preventDefault();
      const insidePalette = Boolean(actionEl.closest("#palette"));
      handleAction(actionEl.dataset.action, actionEl);
      if (insidePalette) closePalette();
    }
  });

  $("#palette")?.addEventListener("click", (event) => {
    if (event.target.id === "palette") closePalette();
  });

  window.addEventListener("hashchange", () => {
    const hash = location.hash.replace("#", "");
    if (hash === "login") {
      setLogin(true);
    } else if (VIEW_META[hash] && hash !== currentView) {
      showView(hash);
    }
  });

  $("#modify-dialog")?.addEventListener("click", (event) => {
    if (event.target.id === "modify-dialog") setDialog(false);
  });

  $("#palette-input")?.addEventListener("input", (event) => {
    filterPalette(event.target.value);
  });

  $("#language-select")?.addEventListener("change", (event) => {
    const value = event.target.value;
    applyLanguage(value === "zh" ? "zh" : value === "en" ? "en" : navigatorLanguage());
  });

  $("#login-form")?.addEventListener("submit", (event) => {
    event.preventDefault();
    setLogin(false);
    history.replaceState(null, "", "#board");
    showView("board");
  });

  document.addEventListener("keydown", (event) => {
    const key = event.key;
    const paletteOpen = $("#palette") && !$("#palette").hidden;
    const dialogOpen = $("#modify-dialog") && !$("#modify-dialog").hidden;
    const loginOpen = $("#login") && !$("#login").hidden;

    if ((event.metaKey || event.ctrlKey) && (key === "k" || key === "K")) {
      event.preventDefault();
      if (paletteOpen) closePalette();
      else openPalette();
      return;
    }

    if (key === "Escape") {
      if (dialogOpen) setDialog(false);
      else if (paletteOpen) closePalette();
      else if (loginOpen) setLogin(false);
      else closeInspector();
      return;
    }

    if (paletteOpen) {
      if (key === "ArrowDown") {
        event.preventDefault();
        movePalette(1);
      } else if (key === "ArrowUp") {
        event.preventDefault();
        movePalette(-1);
      } else if (key === "Enter") {
        const active = paletteItems().find((item) => item.classList.contains("is-active"));
        if (active) {
          event.preventDefault();
          active.click();
        }
      }
    }
  });

  function navigatorLanguage() {
    return (navigator.language || "en").toLowerCase().startsWith("zh") ? "zh" : "en";
  }

  /* ----------------------------------------------------------------- boot */
  function boot() {
    const params = new URLSearchParams(location.search);
    const requestedLang = params.get("lang");
    applyLanguage(requestedLang === "zh" || requestedLang === "en" ? requestedLang : navigatorLanguage());
    applyTheme(themeChoice);

    const hash = location.hash.replace("#", "");
    if (hash === "login") {
      setLogin(true);
    } else if (hash && hash !== "board") {
      showView(hash);
    } else {
      showView("board");
    }

    // The reveal is one orchestrated entrance; remove it so later interactions stay still.
    const shell = $("#shell");
    if (shell) window.setTimeout(() => shell.classList.remove("reveal"), 700);
  }

  boot();
})();
