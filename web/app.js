// Agent Mesh web light client: login, cross-workspace approval inbox,
// read-only Kanban board, live session viewer, PWA routing.

import {
  AUTH_REFRESH_KEY,
  clearAuth,
  currentUser,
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
import {
  parseDeepLink,
  readStoredWorkspace,
  rewriteDeepLink,
  sessionPath,
  storeWorkspace,
} from "./deeplink.js";
import { clear, el, shortID } from "./dom.js";
import { getLocale, onLocaleChange, setDocumentTitle, setLocale, t } from "./i18n/index.js";
import { InboxView } from "./inbox.js";
import {
  disableWebPush,
  enableWebPush,
  pushSupported,
  registerServiceWorker,
  sendTestWebPush,
  webPushStatus,
} from "./pwa.js";
import { SessionView } from "./session.js";

const TABS = ["inbox", "board", "session"];

const state = {
  view: "inbox",
  workspaceId: readStoredWorkspace(),
  workspaces: [],
  sessionId: "",
};

const refs = {};
let toastTimer = null;
let views = null;
let pushStatus = { supported: false, subscribed: false, registered: false };

function boot() {
  cacheRefs();
  if (!refs.appView || !refs.loginView) return;

  views = {
    inbox: new InboxView({
      showToast,
      workspaceLabel: workspaceName,
      onResolved: () => {
        if (state.view === "board") views.board.load(state.workspaceId, {});
      },
    }),
    board: new BoardView({
      showToast,
      onOpenSession: (sessionId, workspaceId) => openSession(sessionId, workspaceId),
      onUnauthorized: async () => {
        try {
          await refreshAccessToken();
          return true;
        } catch {
          return false;
        }
      },
    }),
    session: new SessionView({
      showToast,
      onApprovalRequired: () => views.inbox.load(state.workspaceId, { silent: true }),
      onSessionOpened: (sessionId) => {
        state.sessionId = sessionId;
        rewriteSessionURL(sessionId);
      },
    }),
  };

  wireLogin();
  wireHeader();
  wireTabs();
  wireLocale();
  setAuthLostHandler(() => handleAuthLost());

  if (pushSupported()) {
    refs.pushBtn.hidden = false;
  } else {
    refs.pushBtn.hidden = true;
    if (refs.pushTestBtn) refs.pushTestBtn.hidden = true;
  }

  registerServiceWorker();
  if ("serviceWorker" in navigator) {
    navigator.serviceWorker.addEventListener("message", (event) => {
      if (!event.data || event.data.type !== "PUSH_SUBSCRIPTION_CHANGED") return;
      // The browser rotated the endpoint; re-register it with the Hub.
      enableWebPush({ workspaceId: state.workspaceId })
        .then(() => refreshPushState())
        .catch(() => {});
    });
  }

  window.addEventListener("popstate", () => applyLocation({ fromHistory: true }));
  // Logging out in one tab removes the refresh token from localStorage; every
  // other open tab must drop its in-memory session and show the login screen.
  window.addEventListener("storage", (event) => {
    if (event.key !== AUTH_REFRESH_KEY) return;
    if (event.newValue) {
      // Another tab logged in; adopt the new session on the next request.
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

  if (loadStoredAuth() || hasSession()) {
    enterApp();
  } else {
    showLogin();
  }
}

function cacheRefs() {
  refs.loginView = document.getElementById("login-view");
  refs.appView = document.getElementById("app-view");
  refs.loginForm = document.getElementById("login-form");
  refs.loginEmail = document.getElementById("login-email");
  refs.loginPassword = document.getElementById("login-password");
  refs.loginError = document.getElementById("login-error");
  refs.loginSubmit = document.getElementById("login-submit");
  refs.userLabel = document.getElementById("user-label");
  refs.workspaceSelect = document.getElementById("workspace-select");
  refs.refreshBtn = document.getElementById("refresh-btn");
  refs.pushBtn = document.getElementById("push-btn");
  refs.pushTestBtn = document.getElementById("push-test-btn");
  refs.logoutBtn = document.getElementById("logout-btn");
  refs.tablist = document.getElementById("tabs");
  refs.toast = document.getElementById("toast");
  refs.panels = {
    inbox: document.getElementById("view-inbox"),
    board: document.getElementById("view-board"),
    session: document.getElementById("view-session"),
  };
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
}

function wireHeader() {
  refs.workspaceSelect?.addEventListener("change", () => {
    state.workspaceId = refs.workspaceSelect.value || "";
    storeWorkspace(state.workspaceId);
    reloadCurrentView({ autoWorkspace: false });
    refreshPushState();
  });

  refs.refreshBtn?.addEventListener("click", async () => {
    if (refs.refreshBtn) refs.refreshBtn.disabled = true;
    try {
      await loadWorkspaces();
      await reloadCurrentView({ autoWorkspace: true });
    } catch (err) {
      showToast(describeError(err), "error");
    } finally {
      if (refs.refreshBtn) refs.refreshBtn.disabled = false;
    }
  });

  refs.logoutBtn?.addEventListener("click", async () => {
    views?.session.stop();
    await logoutLocal();
    handleAuthLost(true);
  });

  refs.pushBtn?.addEventListener("click", async () => {
    if (refs.pushBtn) refs.pushBtn.disabled = true;
    try {
      const status = await webPushStatus({ workspaceId: state.workspaceId });
      if (status.registered) {
        refs.pushBtn.textContent = t("push.disabling");
        await disableWebPush({ workspaceId: state.workspaceId });
        showToast(t("push.toast.disabled"));
      } else {
        refs.pushBtn.textContent = t("push.enabling");
        const result = await enableWebPush({ workspaceId: state.workspaceId });
        showToast(t(result.created ? "push.toast.enabled" : "push.toast.alreadyEnabled"));
      }
    } catch (err) {
      showToast(describeError(err), "error");
    } finally {
      await refreshPushState();
    }
  });

  refs.pushTestBtn?.addEventListener("click", async () => {
    if (refs.pushTestBtn) refs.pushTestBtn.disabled = true;
    try {
      await sendTestWebPush({ workspaceId: state.workspaceId });
      showToast(t("push.toast.testSent"));
    } catch (err) {
      showToast(describeError(err), "error");
    } finally {
      if (refs.pushTestBtn) refs.pushTestBtn.disabled = false;
      await refreshPushState();
    }
  });
}

// wireLocale keeps every locale <select> in sync, persists the choice, and
// re-renders the static shell plus the active view without reloading the page.
function wireLocale() {
  const selects = [...document.querySelectorAll("[data-locale-select]")];
  for (const select of selects) {
    select.value = getLocale();
    select.addEventListener("change", () => {
      setLocale(select.value);
    });
  }
  onLocaleChange(() => {
    for (const select of selects) select.value = getLocale();
    refreshLocalizedChrome();
  });
}

function refreshLocalizedChrome() {
  renderUser();
  renderWorkspaceOptions();
  renderPushButton();
  if (!refs.appView || refs.appView.hidden || !views) return;
  if (state.view === "board") views.board.refresh();
  else if (state.view === "session") views.session.refresh();
  else views.inbox.refresh();
}

function renderPushButton() {
  if (!refs.pushBtn) return;
  if (!pushSupported()) {
    refs.pushBtn.hidden = true;
    if (refs.pushTestBtn) refs.pushTestBtn.hidden = true;
    return;
  }
  refs.pushBtn.hidden = false;
  refs.pushBtn.disabled = false;
  refs.pushBtn.textContent = pushStatus.registered ? t("push.buttonOn") : t("push.button");
  refs.pushBtn.setAttribute("aria-pressed", pushStatus.registered ? "true" : "false");
  refs.pushBtn.title = pushStatus.registered ? t("push.title.disable") : t("push.title.enable");
  if (refs.pushTestBtn) refs.pushTestBtn.hidden = !pushStatus.registered;
}

async function refreshPushState() {
  if (!refs.pushBtn) return;
  if (!pushSupported()) {
    pushStatus = { supported: false, subscribed: false, registered: false };
    renderPushButton();
    return;
  }
  try {
    pushStatus = await webPushStatus({ workspaceId: state.workspaceId });
  } catch {
    // Rendering the header must never fail because push state could not load.
    pushStatus = { supported: true, subscribed: false, registered: false };
  }
  renderPushButton();
}

function wireTabs() {
  const buttons = [...document.querySelectorAll("[data-view]")];
  for (const button of buttons) {
    // Pass autoWorkspace so opening the Board after sign-in picks the first
    // readable workspace instead of rendering "Select a workspace" while the
    // header still shows an unused placeholder. The board is workspace-scoped;
    // the inbox is the view that intentionally spans all workspaces.
    button.addEventListener("click", () =>
      switchView(button.dataset.view, { autoWorkspace: true }),
    );
  }
  refs.tablist?.addEventListener("keydown", (event) => {
    if (event.key !== "ArrowRight" && event.key !== "ArrowLeft") return;
    const current = buttons.indexOf(document.activeElement);
    if (current < 0) return;
    event.preventDefault();
    const step = event.key === "ArrowRight" ? 1 : -1;
    const next = (current + step + buttons.length) % buttons.length;
    buttons[next].focus();
    switchView(buttons[next].dataset.view, { autoWorkspace: true });
  });
}

async function enterApp() {
  refs.loginView.hidden = true;
  refs.appView.hidden = false;
  setLoginError("");
  renderUser();

  try {
    await loadWorkspaces();
  } catch (err) {
    showToast(describeError(err), "error");
  }

  if (!refs.loginView.hidden) return; // auth was lost while loading workspaces

  const link = parseDeepLink(window.location.href);
  if (link.hasTarget) {
    await applyLink(link, { rewrite: true });
    return;
  }
  await switchView(state.view || "inbox", { autoWorkspace: true });
  // Refresh after auto-workspace selection so the subscribed state matches the
  // workspace the user is actually looking at.
  refreshPushState();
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
  renderWorkspaceOptions();
}

function renderWorkspaceOptions() {
  if (!refs.workspaceSelect) return;
  clear(refs.workspaceSelect);
  refs.workspaceSelect.appendChild(
    el("option", { value: "", text: t("workspace.all") }),
  );
  for (const workspace of state.workspaces) {
    const label = workspace.name || shortID(workspace.id);
    refs.workspaceSelect.appendChild(el("option", { value: workspace.id, text: label }));
  }
  refs.workspaceSelect.value = state.workspaceId;
}

function renderUser() {
  if (!refs.userLabel) return;
  const user = currentUser();
  refs.userLabel.textContent = user?.displayName || user?.email || t("user.signedIn");
}

async function switchView(view, options = {}) {
  if (!TABS.includes(view)) view = "inbox";
  state.view = view;

  for (const button of document.querySelectorAll("[data-view]")) {
    const active = button.dataset.view === view;
    button.setAttribute("aria-selected", active ? "true" : "false");
    button.tabIndex = active ? 0 : -1;
  }
  for (const [name, panel] of Object.entries(refs.panels || {})) {
    if (panel) panel.hidden = name !== view;
  }

  if (view !== "session") views?.session.stop();
  setDocumentTitle(`app.title.${view}`);

  if (view === "inbox") {
    await views.inbox.load(state.workspaceId, {
      pendingApprovalId: options.pendingApprovalId || "",
    });
    return;
  }

  if (view === "board") {
    let workspaceId = state.workspaceId;
    if (!workspaceId && options.autoWorkspace && state.workspaces.length > 0) {
      workspaceId = state.workspaces[0].id;
      state.workspaceId = workspaceId;
      storeWorkspace(workspaceId);
      renderWorkspaceOptions();
    }
    await views.board.load(workspaceId, { pendingTaskId: options.pendingTaskId || "" });
    return;
  }

  if (view === "session") {
    if (options.sessionId) {
      state.sessionId = options.sessionId;
      views.session.connect(options.sessionId, state.workspaceId);
    } else if (state.sessionId) {
      views.session.connect(state.sessionId, state.workspaceId);
    } else {
      views.session.showIdle();
      document.getElementById("session-id-input")?.focus();
    }
  }
}

async function reloadCurrentView(options = {}) {
  if (state.view === "inbox") {
    await views.inbox.load(state.workspaceId, {});
    return;
  }
  if (state.view === "board") {
    let workspaceId = state.workspaceId;
    if (!workspaceId && options.autoWorkspace && state.workspaces.length > 0) {
      workspaceId = state.workspaces[0].id;
      state.workspaceId = workspaceId;
      storeWorkspace(workspaceId);
      renderWorkspaceOptions();
    }
    await views.board.load(workspaceId, {});
    return;
  }
  if (state.sessionId) {
    views.session.connect(state.sessionId, state.workspaceId);
  } else {
    showToast(t("app.toast.sessionIdRequired"), "warn");
    document.getElementById("session-id-input")?.focus();
  }
}

function openSession(sessionId, workspaceId) {
  if (workspaceId && workspaceId !== state.workspaceId) {
    state.workspaceId = workspaceId;
    storeWorkspace(workspaceId);
    renderWorkspaceOptions();
  }
  state.sessionId = sessionId;
  rewriteSessionURL(sessionId);
  switchView("session", { sessionId });
}

function rewriteSessionURL(sessionId) {
  if (!state.workspaceId) return;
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
    renderWorkspaceOptions();
  }
  if (link.sessionId) {
    state.sessionId = link.sessionId;
  }

  if (link.sessionId) {
    await switchView("session", { sessionId: link.sessionId });
  } else if (link.approvalId) {
    await switchView("inbox", { pendingApprovalId: link.approvalId });
  } else if (link.taskId) {
    await switchView("board", { pendingTaskId: link.taskId, autoWorkspace: true });
  } else {
    await switchView("board", { autoWorkspace: true });
  }

  if (options.rewrite && link.fromAgentMesh) rewriteDeepLink(link);
  refreshPushState();
}

function handleAuthLost(manual = false) {
  views?.session.stop();
  views?.inbox.reset();
  views?.board.reset();
  views?.session.reset();
  state.workspaces = [];
  state.sessionId = "";
  state.view = "inbox";
  showLogin(manual ? "" : t("app.sessionExpired"));
}

function showLogin(message = "") {
  if (refs.appView) refs.appView.hidden = true;
  if (refs.loginView) refs.loginView.hidden = false;
  setLoginError(message);
  renderWorkspaceOptions();
  setDocumentTitle("app.title.signin");
  window.setTimeout(() => refs.loginEmail?.focus(), 0);
}

function setLoginError(message) {
  if (!refs.loginError) return;
  refs.loginError.textContent = message || "";
  refs.loginError.hidden = !message;
}

function showToast(message, tone = "info") {
  if (!refs.toast) return;
  refs.toast.textContent = String(message || "");
  refs.toast.dataset.tone = tone;
  refs.toast.hidden = false;
  if (toastTimer) clearTimeout(toastTimer);
  toastTimer = window.setTimeout(() => {
    if (refs.toast) refs.toast.hidden = true;
  }, tone === "error" ? 8000 : 5000);
}

function workspaceName(workspaceId) {
  const workspace = state.workspaces.find((item) => item.id === workspaceId);
  return workspace ? workspace.name || shortID(workspace.id) : shortID(workspaceId);
}

boot();
