// Shell chrome rendering: brand meta, workspace switcher, user chip, nav
// counts, connection chip, and toasts. Pure DOM helpers so app.js stays focused
// on routing and auth.

import { currentUser } from "./api.js";
import { el, humanizeEnum, shortID } from "./dom.js";
import { t, tn } from "./i18n/index.js";

export function showToast(refs, message, tone = "info") {
  const stack = refs.toasts;
  if (!stack) return;
  const dot = tone === "error" ? "is-danger" : tone === "warn" ? "is-waiting" : "is-success";
  const node = el("div", { class: "toast", attrs: { role: "status", "data-testid": "toast" } }, [
    el("span", { class: `dot ${dot}`, attrs: { "aria-hidden": "true" } }),
    el("span", { class: "t-body", text: String(message || "") }),
  ]);
  stack.appendChild(node);
  while (stack.children.length > 3) stack.firstElementChild?.remove();
  window.setTimeout(() => node.remove(), tone === "error" ? 8000 : 4200);
}

export function renderUser(refs) {
  const user = currentUser();
  const name = user?.displayName || user?.email || t("user.signedIn");
  setText("user-label", name);
  setText(
    "user-role",
    humanizeEnum(user?.systemRole || user?.system_role, "SYSTEM_ROLE_") || t("settings.role"),
  );
  const initials = initialsOf(name);
  for (const id of ["rail-avatar", "ctx-avatar", "mb-avatar", "settings-avatar"]) {
    setText(id, initials);
  }
}

export function renderWorkspaceChrome(refs, state) {
  const selected = state.workspaces.find((workspace) => workspace.id === state.workspaceId);
  const name =
    selected?.name || (state.workspaceId ? shortID(state.workspaceId, 10) : t("workspace.all"));
  if (refs.workspaceName) refs.workspaceName.textContent = name;
  if (refs.workspaceMark) refs.workspaceMark.textContent = initialsOf(name);
  if (refs.workspaceSub) {
    refs.workspaceSub.textContent = tn("workspace.count", state.workspaces.length);
  }
  if (refs.brandMeta) {
    refs.brandMeta.textContent = `${window.location.host} · ${webVersion()}`;
  }
  const loginOrigin = document.getElementById("login-origin");
  if (loginOrigin) loginOrigin.textContent = window.location.host;
}

export function renderWorkspaceMenu(refs, state, onSelect) {
  if (!refs.workspaceMenu) return;
  refs.workspaceMenu.replaceChildren();
  for (const workspace of state.workspaces) {
    const current = workspace.id === state.workspaceId;
    const button = el("button", {
      type: "button",
      attrs: { role: "menuitem", "aria-current": current ? "true" : "false" },
      onClick: () => onSelect(workspace.id),
    });
    button.appendChild(
      el("span", { class: "ws-menu-mark", text: initialsOf(workspace.name || workspace.id) }),
    );
    button.appendChild(
      el("span", { class: "ws-menu-label", text: workspace.name || shortID(workspace.id, 10) }),
    );
    if (current) button.appendChild(el("span", { class: "set-note", text: t("palette.current") }));
    refs.workspaceMenu.appendChild(button);
  }
  if (state.workspaces.length === 0) {
    refs.workspaceMenu.appendChild(el("p", { class: "muted small", text: t("workspace.all") }));
  }
}

export function renderCounts(refs, state) {
  setText("board-nav-count", String(state.tasks));
  setText("session-nav-count", String(state.sessionsLive));
  setText("inbox-count", String(state.approvals));
  const mobileBadge = document.getElementById("bn-inbox-count");
  if (mobileBadge) {
    mobileBadge.textContent = String(state.approvals);
    mobileBadge.hidden = state.approvals === 0;
  }
  const needsYou = document.getElementById("board-needs-you");
  if (needsYou) {
    needsYou.textContent =
      state.approvals > 0
        ? t("board.needsYouCount", { count: state.approvals })
        : t("board.needsYou");
  }
}

export function updateConnection(refs) {
  const online = navigator.onLine !== false;
  if (refs.connText) refs.connText.textContent = online ? t("conn.online") : t("conn.offline");
  if (refs.connDot) refs.connDot.className = "dot " + (online ? "is-online" : "is-danger");
}

export function syncThemeButtons() {
  for (const button of document.querySelectorAll('[data-action="theme"]')) {
    button.setAttribute("aria-label", t("theme.toggle"));
    button.setAttribute("title", t("theme.toggle"));
  }
}

export function workspaceName(state, workspaceId) {
  const workspace = state.workspaces.find((item) => item.id === workspaceId);
  return workspace ? workspace.name || shortID(workspace.id) : shortID(workspaceId);
}

export function initialsOf(name) {
  const text = String(name || "").trim();
  if (!text) return "AM";
  const parts = text.split(/\s+/).filter(Boolean);
  if (parts.length >= 2) return (parts[0][0] + parts[1][0]).toUpperCase();
  return text.replace(/^#/, "").slice(0, 2).toUpperCase();
}

export function webVersion() {
  return (
    window.__AGENT_MESH_VERSION__ ||
    document.querySelector('meta[name="agent-mesh-version"]')?.content ||
    "web"
  );
}

export function setText(id, value) {
  const node = document.getElementById(id);
  if (node) node.textContent = value;
}
