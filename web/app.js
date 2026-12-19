// Agent Mesh web client shell: auth, workspaces, view routing, theme/locale,
// command palette, live mesh, and the flight-console chrome.

import {
  AUTH_REFRESH_KEY,
  clearAuth,
  describeError,
  hasSession,
  loadStoredAuth,
  loginLocal,
  logoutLocal,
  refreshAccessToken,
  rpc,
  setAuthLostHandler,
} from "./api.js";
import { BoardView } from "./board.js";
import { AdminView } from "./admin.js";
import { openQuickModelDialog } from "./admin-catalog-dialogs.js";
import * as chrome from "./chrome.js";
import { buildCommands as buildCommandList } from "./commands.js";
import {
  parseDeepLink,
  readStoredWorkspace,
  rewriteDeepLink,
  sessionPath,
  storeWorkspace,
} from "./deeplink.js";
import { getLocale, getLocaleChoice, onLocaleChange, setDocumentTitle, setLocaleChoice, t, tn } from "./i18n/index.js";
import { InboxView } from "./inbox.js";
import { MeshRail } from "./mesh.js";
import { CommandPalette } from "./palette.js";
import { FilesView } from "./files.js";
import { describePasskeyError, loginWithPasskey, passkeySupport } from "./passkey.js";
import { enableWebPush, registerServiceWorker } from "./pwa.js";
import { SessionsView } from "./sessions.js";
import { SettingsView } from "./settings.js";
import { getThemeChoice, initTheme, onThemeChange, toggleTheme } from "./theme.js";
import { VIEWS } from "./views.js";

const state = {
  view: "board",
  workspaceId: readStoredWorkspace(),
  workspaces: [],
  sessionId: "",
  approvals: 0,
  tasks: 0,
  sessionsTotal: 0,
  sessionsLive: 0,
};

const refs = {};
let views = null;
let palette = null;
let onlineHandlerBound = false;

function boot() {
  initTheme();
  cacheRefs();
  if (!refs.appView || !refs.loginView) return;
  if (refs.localeSelect) refs.localeSelect.value = getLocaleChoice();

  views = {
    inbox: new InboxView({
      showToast,
      workspaceLabel: workspaceName,
      onOpenSession: (sessionId, workspaceId) => openSession(sessionId, workspaceId),
      onCount: (count) => {
        state.approvals = count;
        renderCounts();
        updateViewChrome();
      },
      onResolved: () => {
        if (state.view === "board") views.board.load(state.workspaceId, {});
      },
    }),
    board: new BoardView({
      showToast,
      onCount: (count) => {
        state.tasks = count;
        renderCounts();
        if (state.view === "board") updateViewChrome();
      },
      onOpenSession: (sessionId, workspaceId) => openSession(sessionId, workspaceId),
      onOpenSessions: (options) => openSessions(options),
      onNavigateAdmin: async (section) => {
        await switchView("admin", { autoWorkspace: true });
        if (section === "quick-model") {
          if (views.admin?.section === "models") await views.admin.load();
          else await views.admin?.setSection("models");
          if (views.admin) openQuickModelDialog(views.admin);
        } else if (section) {
          views.admin?.setSection(section);
        }
      },
      onUnauthorized: async () => {
        try {
          await refreshAccessToken();
          return true;
        } catch {
          return false;
        }
      },
    }),
    sessions: new SessionsView({
      showToast,
      onOpenInbox: () => switchView("inbox", { autoWorkspace: true }),
      onOpenTask: (taskId, workspaceId) =>
        applyLink({ taskId, workspaceId: workspaceId || state.workspaceId }),
      onSessionOpened: (sessionId) => {
        state.sessionId = sessionId;
        rewriteSessionURL(sessionId);
      },
      onSessions: ({ total }) => {
        state.sessionsTotal = total;
        renderCounts();
        if (state.view === "session") updateViewChrome();
      },
      onApprovalRequired: () => views.inbox.load(state.workspaceId, { silent: true }),
    }),
    files: new FilesView({
      showToast,
      getWorkspaceId: () => state.workspaceId,
      onOpenSession: (sessionId, workspaceId) => openSession(sessionId, workspaceId),
    }),
    settings: new SettingsView({
      showToast,
      getState: () => ({ workspaceId: state.workspaceId, workspaces: state.workspaces }),
      onSignOut: () => signOut(),
      onWorkspaceChange: (workspaceId) => switchWorkspace(workspaceId),
    }),
    admin: new AdminView({
      showToast,
      getState: () => ({ workspaceId: state.workspaceId, workspaces: state.workspaces }),
      onWorkspaceChange: (workspaceId) => switchWorkspace(workspaceId),
      onWorkspacesChanged: async () => {
        await loadWorkspaces();
      },
      onAccessChange: (visible) => setAdminNavVisible(visible),
    }),
    mesh: new MeshRail({
      showToast,
      onOpenSession: (sessionId) => openSession(sessionId, state.workspaceId),
      onLive: (live) => {
        state.sessionsLive = live;
        renderCounts();
        if (state.view === "session") updateViewChrome();
      },
    }),
  };
  palette = new CommandPalette({ getCommands: buildCommands });

  wireLogin();
  wireHeader();
  wireTabs();
  wireLocale();
  wireTheme();
  wireWorkspaceMenu();
  wireGlobalKeys();
  setAuthLostHandler(() => handleAuthLost());
  wireServiceWorker();

  window.addEventListener("popstate", () => applyLocation({ fromHistory: true }));
  window.addEventListener("storage", (event) => {
    if (event.key !== AUTH_REFRESH_KEY) return;
    if (event.newValue) {
      loadStoredAuth();
      return;
    }
    clearAuth();
    handleAuthLost(true);
  });
  window.addEventListener("unhandledrejection", (event) => {
    event.preventDefault();
    showToast(describeError(event.reason), "error");
  });
  if (!onlineHandlerBound) {
    onlineHandlerBound = true;
    window.addEventListener("online", () => {
      updateConnection();
      showToast(t("toast.online"));
      refreshMesh();
      if (state.view === "board" && state.workspaceId) {
        views.board.stopStream();
        views.board.startStream();
      } else if (state.view === "session" && views.sessions.transcript.sessionId) {
        views.sessions.transcript.reloadTranscript({ preserveView: true });
      }
    });
    window.addEventListener("offline", () => {
      updateConnection();
      showToast(t("toast.offline"), "warn");
    });
  }

  if (loadStoredAuth() || hasSession()) enterApp();
  else showLogin();
}

function cacheRefs() {
  refs.loginView = document.getElementById("login-view");
  refs.appView = document.getElementById("app-view");
  refs.loginForm = document.getElementById("login-form");
  refs.loginEmail = document.getElementById("login-email");
  refs.loginPassword = document.getElementById("login-password");
  refs.loginError = document.getElementById("login-error");
  refs.loginSubmit = document.getElementById("login-submit");
  refs.loginPasskey = document.getElementById("login-passkey");
  refs.ctxTitle = document.getElementById("ctx-title");
  refs.ctxCount = document.getElementById("ctx-count");
  refs.mobileTitle = document.getElementById("mb-title");
  refs.workspaceSwitch = document.getElementById("ws-switch");
  refs.workspaceMenu = document.getElementById("ws-menu");
  refs.workspaceName = document.getElementById("ws-name");
  refs.workspaceSub = document.getElementById("ws-sub");
  refs.workspaceMark = document.getElementById("ws-mark");
  refs.brandMeta = document.getElementById("brand-meta");
  refs.connChip = document.getElementById("conn-chip");
  refs.connText = document.getElementById("conn-text");
  refs.connDot = document.getElementById("conn-dot");
  refs.userLabel = document.getElementById("user-label");
  refs.userRole = document.getElementById("user-role");
  refs.railAvatar = document.getElementById("rail-avatar");
  refs.ctxAvatar = document.getElementById("ctx-avatar");
  refs.mobileAvatar = document.getElementById("mb-avatar");
  refs.localeSelect = document.getElementById("locale-select");
  refs.loginLocale = document.getElementById("login-locale-select");
  refs.refreshBtn = document.getElementById("refresh-btn");
  refs.canvas = document.getElementById("canvas");
  refs.toasts = document.getElementById("toasts");
  refs.bottomNav = document.getElementById("bottom-nav");
  refs.tabs = document.getElementById("tabs");
  refs.panels = Object.fromEntries(
    Object.entries(VIEWS).map(([name, meta]) => [name, document.getElementById(meta.panel)]),
  );
}

function wireLogin() {
  refs.loginForm?.addEventListener("submit", async (event) => {
    event.preventDefault();
    setLoginError("");
    const email = refs.loginEmail?.value.trim() || "";
    const password = refs.loginPassword?.value || "";
    if (!email || !password) {
      setLoginError(t("login.required"));
      return;
    }
    if (refs.loginSubmit) refs.loginSubmit.disabled = true;
    try {
      await loginLocal(email, password);
      if (refs.loginPassword) refs.loginPassword.value = "";
      await enterApp();
    } catch (err) {
      setLoginError(describeError(err));
    } finally {
      if (refs.loginSubmit) refs.loginSubmit.disabled = false;
    }
  });

  refs.loginPasskey?.addEventListener("click", async () => {
    setLoginError("");
    const email = refs.loginEmail?.value.trim() || "";
    if (!email) {
      setLoginError(t("login.passkeyEmailRequired"));
      refs.loginEmail?.focus();
      return;
    }
    const support = passkeySupport();
    if (!support.supported) {
      setLoginError(t(`passkey.error.${support.reason}`));
      return;
    }
    refs.loginPasskey.disabled = true;
    refs.loginPasskey.textContent = t("login.passkeyWorking");
    try {
      await loginWithPasskey(email);
      await enterApp();
    } catch (err) {
      setLoginError(describePasskeyError(err));
    } finally {
      refs.loginPasskey.disabled = false;
      refs.loginPasskey.textContent = t("login.passkey");
    }
  });
}

function wireHeader() {
  for (const button of document.querySelectorAll('[data-action="theme"]')) {
    button.addEventListener("click", () => toggleTheme());
  }
  for (const button of document.querySelectorAll('[data-action="palette"]')) {
    button.addEventListener("click", () => palette?.toggle());
  }
  for (const button of document.querySelectorAll('[data-action="account"]')) {
    button.addEventListener("click", () => switchView("settings"));
  }
  for (const button of document.querySelectorAll('[data-action="needs-you"]')) {
    button.addEventListener("click", () => switchView("inbox"));
  }
  for (const button of document.querySelectorAll('[data-action="refresh-mesh"]')) {
    button.addEventListener("click", () => refreshMesh());
  }
  refs.refreshBtn?.addEventListener("click", () => refreshAll());
  for (const button of document.querySelectorAll('[data-action="sessions-refresh"]')) {
    button.addEventListener("click", () => {
      views.sessions.load(state.workspaceId, { keepSelection: true });
      refreshMesh();
    });
  }
  for (const button of document.querySelectorAll('[data-action="session-inspector"]')) {
    button.addEventListener("click", () => views.sessions.showInspector());
  }
}

function wireTabs() {
  const buttons = [...document.querySelectorAll("button[data-view]")];
  for (const button of buttons) {
    button.addEventListener("click", () => switchView(button.dataset.view, { autoWorkspace: true }));
  }
  refs.tabs?.addEventListener("keydown", (event) => {
    if (event.key !== "ArrowRight" && event.key !== "ArrowLeft") return;
    // Hidden views (Admin for non-admins) must not receive focus or selection.
    const tabButtons = [...(refs.tabs?.querySelectorAll("button[data-view]") || [])].filter(
      (button) => !button.hidden,
    );
    const current = tabButtons.indexOf(document.activeElement);
    if (current < 0) return;
    event.preventDefault();
    const step = event.key === "ArrowRight" ? 1 : -1;
    const next = (current + step + tabButtons.length) % tabButtons.length;
    tabButtons[next].focus();
    switchView(tabButtons[next].dataset.view, { autoWorkspace: true });
  });
}

function wireLocale() {
  refs.localeSelect?.addEventListener("change", () => setLocaleChoice(refs.localeSelect.value));
  refs.loginLocale?.addEventListener("change", () => setLocaleChoice(refs.loginLocale.value));
  onLocaleChange(() => refreshLocalizedChrome());
}

function wireTheme() {
  onThemeChange(() => {
    syncThemeButtons();
    views?.settings.renderTheme();
  });
  syncThemeButtons();
}

function wireWorkspaceMenu() {
  refs.workspaceSwitch?.addEventListener("click", () => {
    const open = refs.workspaceMenu?.hidden !== false;
    if (refs.workspaceMenu) refs.workspaceMenu.hidden = !open;
    refs.workspaceSwitch.setAttribute("aria-expanded", open ? "true" : "false");
    if (open) renderWorkspaceMenu();
  });
  document.addEventListener("click", (event) => {
    if (!refs.workspaceMenu || refs.workspaceMenu.hidden) return;
    if (refs.workspaceMenu.contains(event.target) || refs.workspaceSwitch?.contains(event.target)) {
      return;
    }
    refs.workspaceMenu.hidden = true;
    refs.workspaceSwitch?.setAttribute("aria-expanded", "false");
  });
}

function wireGlobalKeys() {
  document.addEventListener("keydown", (event) => {
    if ((event.metaKey || event.ctrlKey) && (event.key === "k" || event.key === "K")) {
      event.preventDefault();
      palette?.toggle();
      return;
    }
    if (event.key !== "Escape") return;
    if (palette?.isOpen) {
      palette.close();
      return;
    }
    // Native dialogs own Escape (and restore focus). Do not also close the
    // inspector underneath an open board dialog.
    if (document.querySelector("dialog.dialog[open]")) return;
    if (views?.inbox.refs.dialog?.open) {
      views.inbox.closeDialog();
      return;
    }
    if (views?.board.refs.inspector?.classList.contains("is-open")) {
      views.board.closeInspector();
    }
  });
}

function wireServiceWorker() {
  registerServiceWorker();
  if (!("serviceWorker" in navigator)) return;
  navigator.serviceWorker.addEventListener("message", (event) => {
    if (!event.data || event.data.type !== "PUSH_SUBSCRIPTION_CHANGED") return;
    enableWebPush({ workspaceId: state.workspaceId })
      .then(() => views.settings.refreshPush())
      .catch(() => {});
  });
}

async function enterApp() {
  refs.loginView.hidden = true;
  refs.appView.hidden = false;
  if (refs.bottomNav) refs.bottomNav.hidden = false;
  // The staggered reveal is a single entrance; drop it so later view switches
  // and re-renders stay still.
  window.setTimeout(() => refs.appView?.classList.remove("reveal"), 700);
  setLoginError("");
  renderUser();
  renderWorkspaceChrome();
  updateConnection();

  try {
    await loadWorkspaces();
  } catch (err) {
    showToast(describeError(err), "error");
  }
  // Admin visibility is derived from GetMe memberships, not a client flag.
  await views.admin?.refreshIdentity();
  if (refs.loginView.hidden === false) return;

  syncThemeButtons();
  views.settings.render();
  const link = parseDeepLink(window.location.href);
  if (link.hasTarget) {
    await applyLink(link, { rewrite: true });
    return;
  }
  await switchView(state.view || "board", { autoWorkspace: true });
  refreshMesh();
  if (state.workspaceId) views.inbox.load(state.workspaceId, { silent: true }).catch(() => {});
}

async function loadWorkspaces() {
  const all = [];
  let pageToken = "";
  for (let page = 0; page < 20; page += 1) {
    const body = { includeArchived: false, pageSize: 200 };
    if (pageToken) body.pageToken = pageToken;
    const response = await rpc("/auth.v1.AuthService/ListWorkspaces", body);
    const workspaces = Array.isArray(response.workspaces) ? response.workspaces : [];
    all.push(...workspaces);
    pageToken = response.nextPageToken || "";
    if (!pageToken) break;
  }
  state.workspaces = all;
  if (state.workspaceId && !all.some((workspace) => workspace.id === state.workspaceId)) {
    state.workspaceId = "";
    storeWorkspace("");
  }
  renderWorkspaceChrome();
  renderWorkspaceMenu();
  views.settings.render();
}

function ensureWorkspace() {
  if (state.workspaceId) return state.workspaceId;
  const first = state.workspaces[0];
  if (!first) return "";
  state.workspaceId = first.id;
  storeWorkspace(first.id);
  renderWorkspaceChrome();
  renderWorkspaceMenu();
  views.settings.render();
  views.admin?.setWorkspace(first.id);
  syncAdminNav();
  return first.id;
}

async function switchWorkspace(workspaceId) {
  const next = workspaceId || "";
  if (next === state.workspaceId) {
    if (refs.workspaceMenu) refs.workspaceMenu.hidden = true;
    refs.workspaceSwitch?.setAttribute("aria-expanded", "false");
    return;
  }
  state.workspaceId = next;
  storeWorkspace(next);
  state.sessionId = "";
  renderWorkspaceChrome();
  renderWorkspaceMenu();
  views.sessions.reset();
  views.board.stopStream();
  views.files.reset();
  views.inbox.reset();
  views.settings.render();
  views.admin?.setWorkspace(next);
  syncAdminNav();
  if (refs.workspaceMenu) refs.workspaceMenu.hidden = true;
  refs.workspaceSwitch?.setAttribute("aria-expanded", "false");
  await reloadCurrentView();
  refreshMesh();
  if (state.workspaceId) views.inbox.load(state.workspaceId, { silent: true }).catch(() => {});
  showToast(t("toast.workspaceSwitched"));
}

async function switchView(view, options = {}) {
  if (!VIEWS[view]) view = "board";
  if (view === "admin" && !views?.admin?.hasAccess(state.workspaceId)) view = "board";
  state.view = view;

  for (const [name, meta] of Object.entries(VIEWS)) {
    const panel = refs.panels?.[name];
    if (panel) {
      panel.hidden = name !== view;
      panel.classList.toggle("is-active", name === view);
    }
    const tab = document.getElementById(meta.tab);
    if (tab) {
      tab.setAttribute("aria-selected", name === view ? "true" : "false");
      tab.tabIndex = name === view ? 0 : -1;
    }
  }
  for (const button of document.querySelectorAll(".bn-item[data-view]")) {
    button.classList.toggle("is-active", button.dataset.view === view);
  }

  if (view !== "session") {
    views.sessions.stop();
    views.sessions.closeInspector();
  }
  if (view !== "board") views.board.stopStream();
  if (view !== "board") views.board.closeInspector();
  setDocumentTitle(VIEWS[view].title);
  updateViewChrome();

  if (view === "inbox") {
    await views.inbox.load(state.workspaceId, { pendingApprovalId: options.pendingApprovalId || "" });
    return;
  }
  if (view === "settings") {
    views.settings.open();
    return;
  }
  if (view === "admin") {
    await views.admin.open();
    return;
  }
  if (view === "files") {
    if (!state.workspaceId && options.autoWorkspace) ensureWorkspace();
    await views.files.load(state.workspaceId, {});
    return;
  }
  if (view === "board") {
    if (!state.workspaceId && options.autoWorkspace) ensureWorkspace();
    await views.board.load(state.workspaceId, { pendingTaskId: options.pendingTaskId || "" });
    return;
  }
  if (view === "session") {
    if (!state.workspaceId && options.autoWorkspace) ensureWorkspace();
    await views.sessions.load(state.workspaceId, { selectId: "" });
    if (options.sessionId) {
      state.sessionId = options.sessionId;
      views.sessions.openExternal(options.sessionId);
      rewriteSessionURL(options.sessionId);
    } else if (options.preserveSession) {
      // The transcript is already connected; only refresh the list selection.
      views.sessions.selectSession(options.preserveSession, { silent: true });
    } else if (state.sessionId && views.sessions.sessions.some((s) => s.id === state.sessionId)) {
      views.sessions.openExternal(state.sessionId);
    }
  }
}

async function reloadCurrentView() {
  if (state.view === "inbox") {
    await views.inbox.load(state.workspaceId, {});
    return;
  }
  if (state.view === "settings") {
    views.settings.open();
    return;
  }
  if (state.view === "admin") {
    await views.admin.load();
    return;
  }
  if (state.view === "files") {
    if (!state.workspaceId) ensureWorkspace();
    await views.files.load(state.workspaceId, {});
    return;
  }
  if (state.view === "session") {
    await views.sessions.load(state.workspaceId, {});
    if (state.sessionId) views.sessions.openExternal(state.sessionId);
    return;
  }
  if (!state.workspaceId) ensureWorkspace();
  await views.board.load(state.workspaceId, {});
}

function updateViewChrome() {
  const meta = VIEWS[state.view];
  if (!meta) return;
  const title = t(meta.label);
  if (refs.ctxTitle) refs.ctxTitle.textContent = title;
  if (refs.mobileTitle) refs.mobileTitle.textContent = title;
  let count = "";
  if (state.view === "board") count = tn("board.stats.tasks", state.tasks);
  else if (state.view === "session") count = t("sessions.liveCount", { count: state.sessionsLive });
  else if (state.view === "inbox") count = t("inbox.waitingCount", { count: state.approvals });
  if (refs.ctxCount) {
    refs.ctxCount.textContent = count;
    refs.ctxCount.hidden = !count;
  }
  renderCounts();
}

function refreshLocalizedChrome() {
  if (refs.localeSelect) refs.localeSelect.value = getLocaleChoice();
  renderUser();
  renderWorkspaceChrome();
  renderWorkspaceMenu();
  views?.settings.render();
  updateViewChrome();
  if (!refs.appView || refs.appView.hidden || !views) return;
  if (state.view === "board") views.board.refresh();
  else if (state.view === "session") views.sessions.refresh();
  else if (state.view === "inbox") views.inbox.refresh();
  else if (state.view === "files") views.files.refresh();
  else if (state.view === "admin") views.admin.refresh();
  refreshMesh();
  palette?.render(palette.refs.input?.value || "");
}

async function refreshMesh() {
  await views?.mesh.refresh(state.workspaceId, { workspaceCount: state.workspaces.length });
}

async function refreshAll() {
  if (refs.refreshBtn) refs.refreshBtn.disabled = true;
  try {
    await loadWorkspaces();
    if (!state.workspaceId) ensureWorkspace();
    await reloadCurrentView();
    await refreshMesh();
    if (state.view !== "inbox" && state.workspaceId) {
      views.inbox.load(state.workspaceId, { silent: true }).catch(() => {});
    }
    views.settings.refreshPush().catch(() => {});
    showToast(t("toast.refreshed"));
  } catch (err) {
    showToast(describeError(err), "error");
  } finally {
    if (refs.refreshBtn) refs.refreshBtn.disabled = false;
  }
}

function openSession(sessionId, workspaceId) {
  if (workspaceId && workspaceId !== state.workspaceId) {
    state.workspaceId = workspaceId;
    storeWorkspace(workspaceId);
    renderWorkspaceChrome();
    renderWorkspaceMenu();
    views.settings.render();
  }
  const alreadyOpen = views?.sessions?.transcript?.sessionId === sessionId;
  state.sessionId = sessionId;
  rewriteSessionURL(sessionId);
  if (alreadyOpen) {
    // Re-use the live transcript instead of reconnecting to a session that is
    // already open (e.g. a second Run returned an existing session).
    switchView("session", { autoWorkspace: true, preserveSession: sessionId });
    return;
  }
  switchView("session", { sessionId, autoWorkspace: true });
}

// openSessions opens the browser and can apply a status filter for the queued
// run notice, so "view queued sessions" lands on the queued slice.
async function openSessions(options = {}) {
  await switchView("session", { autoWorkspace: true });
  if (options.status) views.sessions.setFilter(options.status);
  if (options.sessionId) views.sessions.openExternal(options.sessionId);
}

function rewriteSessionURL(sessionId) {
  if (!state.workspaceId || !sessionId) return;
  window.history.replaceState({}, "", sessionPath(state.workspaceId, sessionId));
}

async function applyLocation(options = {}) {
  const link = parseDeepLink(window.location.href);
  if (!link.hasTarget) return;
  await applyLink(link, { rewrite: options.fromHistory !== true });
}

async function applyLink(link, options = {}) {
  if (link.workspaceId) {
    state.workspaceId = link.workspaceId;
    storeWorkspace(state.workspaceId);
    renderWorkspaceChrome();
    renderWorkspaceMenu();
  }
  if (link.sessionId) state.sessionId = link.sessionId;

  if (link.sessionId) {
    await switchView("session", { sessionId: link.sessionId, autoWorkspace: true });
  } else if (link.approvalId) {
    await switchView("inbox", { pendingApprovalId: link.approvalId });
  } else if (link.taskId) {
    await switchView("board", { pendingTaskId: link.taskId, autoWorkspace: true });
  } else {
    await switchView("board", { autoWorkspace: true });
  }
  if (options.rewrite && link.fromAgentMesh) rewriteDeepLink(link);
}

async function signOut() {
  views?.sessions.stop();
  views?.board.stopStream();
  await logoutLocal();
  handleAuthLost(true);
}

function handleAuthLost(manual = false) {
  views?.sessions.reset();
  views?.board.reset();
  views?.inbox.reset();
  views?.inbox.closeDialog();
  views?.files.reset();
  views?.settings.reset();
  views?.admin.reset();
  views?.mesh.reset();
  palette?.close();
  state.workspaces = [];
  state.sessionId = "";
  state.view = "board";
  state.approvals = 0;
  state.tasks = 0;
  state.sessionsTotal = 0;
  state.sessionsLive = 0;
  showLogin(manual ? "" : t("app.sessionExpired"));
}

function showLogin(message = "") {
  if (refs.appView) refs.appView.hidden = true;
  if (refs.loginView) refs.loginView.hidden = false;
  if (refs.bottomNav) refs.bottomNav.hidden = true;
  setAdminNavVisible(false);
  setLoginError(message);
  renderWorkspaceChrome();
  setDocumentTitle("app.title.signin");
  window.setTimeout(() => refs.loginEmail?.focus(), 0);
}

function setLoginError(message) {
  if (!refs.loginError) return;
  refs.loginError.textContent = message || "";
  refs.loginError.hidden = !message;
}

// Thin adapters keep the routing code above declarative while the rendering
// helpers live in chrome.js and the command list in commands.js.
function showToast(message, tone) {
  chrome.showToast(refs, message, tone);
}

function renderUser() {
  chrome.renderUser(refs);
}

function renderWorkspaceChrome() {
  chrome.renderWorkspaceChrome(refs, state);
}

function renderWorkspaceMenu() {
  chrome.renderWorkspaceMenu(refs, state, switchWorkspace);
}

function renderCounts() {
  chrome.renderCounts(refs, state);
}

function updateConnection() {
  chrome.updateConnection(refs);
}

function syncThemeButtons() {
  chrome.syncThemeButtons();
}

function setAdminNavVisible(visible) {
  for (const id of ["tab-admin", "bn-admin"]) {
    const node = document.getElementById(id);
    if (node) node.hidden = !visible;
  }
}

function syncAdminNav() {
  setAdminNavVisible(Boolean(views?.admin?.hasAccess(state.workspaceId)));
}

function workspaceName(workspaceId) {
  return chrome.workspaceName(state, workspaceId);
}

function buildCommands() {
  return buildCommandList({
    state,
    getLocale,
    getThemeChoice,
    canAdmin: Boolean(views?.admin?.hasAccess(state.workspaceId)),
    actions: {
      switchView,
      switchWorkspace,
      refreshAll,
      toggleTheme,
      setLocaleChoice,
      signOut,
      createTask: async () => {
        await switchView("board", { autoWorkspace: true });
        views.board.openCreateTask();
      },
    },
  });
}

boot();
