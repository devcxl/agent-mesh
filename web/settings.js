// Settings view: language/theme preferences, account identity, Web Push, Hub
// and workspace facts. Passkeys are a labelled seam for a later release.

import { currentUser, describeError, rpc } from "./api.js";
import { clear, el, humanizeEnum } from "./dom.js";
import { getLocaleChoice, setLocaleChoice, t } from "./i18n/index.js";
import { getThemeChoice, setTheme } from "./theme.js";
import {
  disableWebPush,
  enableWebPush,
  loadVAPIDPublicKey,
  pushSupported,
  sendTestWebPush,
  webPushStatus,
} from "./pwa.js";

const GET_ME_PATH = "/auth.v1.AuthService/GetMe";

export class SettingsView {
  constructor(options = {}) {
    this.showToast = options.showToast || (() => {});
    this.onSignOut = options.onSignOut || (() => {});
    this.onWorkspaceChange = options.onWorkspaceChange || (() => {});
    this.getState = options.getState || (() => ({}));
    this.refs = {
      locale: document.getElementById("settings-locale-select"),
      themeButtons: [...document.querySelectorAll('[data-action="set-theme"]')],
      workspace: document.getElementById("workspace-select"),
      origin: document.getElementById("settings-origin"),
      version: document.getElementById("settings-version"),
      workspaceId: document.getElementById("settings-workspace-id"),
      workspaceName: document.getElementById("settings-workspace-name"),
      accountName: document.getElementById("settings-account-name"),
      accountEmail: document.getElementById("settings-account-email"),
      accountRole: document.getElementById("settings-account-role"),
      avatar: document.getElementById("settings-avatar"),
      logout: document.getElementById("logout-btn"),
      pushStatus: document.getElementById("push-status"),
      pushDetail: document.getElementById("push-detail"),
      pushButton: document.getElementById("push-btn"),
      pushTest: document.getElementById("push-test-btn"),
    };
    this.profile = null;
    this.profileRequested = false;
    this.pushState = { supported: false, subscribed: false, registered: false, blocked: false, configured: false };
    this.pushBusy = false;
    this.bind();
  }

  bind() {
    this.refs.locale?.addEventListener("change", () => {
      setLocaleChoice(this.refs.locale.value);
      this.render();
    });
    for (const button of this.refs.themeButtons) {
      button.addEventListener("click", () => {
        setTheme(button.dataset.themeValue || "system");
        this.renderTheme();
      });
    }
    this.refs.workspace?.addEventListener("change", () => {
      this.onWorkspaceChange(this.refs.workspace.value || "");
    });
    this.refs.logout?.addEventListener("click", () => this.onSignOut());
    this.refs.pushButton?.addEventListener("click", () => this.togglePush());
    this.refs.pushTest?.addEventListener("click", () => this.testPush());
  }

  // open is called whenever the Settings tab becomes visible. Profile and push
  // status are fetched lazily (once and per visit respectively).
  open() {
    this.render();
    this.loadProfile().catch(() => {});
    this.refreshPush().catch(() => {});
  }

  render() {
    const state = this.getState() || {};
    if (this.refs.locale) this.refs.locale.value = getLocaleChoice();
    this.renderTheme();
    this.renderWorkspaces(state);
    if (this.refs.origin) {
      this.refs.origin.textContent = window.location.origin;
    }
    if (this.refs.version) {
      const version =
        window.__AGENT_MESH_VERSION__ ||
        document.querySelector('meta[name="agent-mesh-version"]')?.content ||
        "";
      this.refs.version.textContent = version ? `v${version}` : "—";
    }
    if (this.refs.workspaceId) {
      this.refs.workspaceId.textContent = state.workspaceId || t("workspace.all");
    }
    if (this.refs.workspaceName) {
      const workspace = (state.workspaces || []).find((item) => item.id === state.workspaceId);
      this.refs.workspaceName.textContent =
        workspace?.name || (state.workspaceId ? t("workspace.label") : t("workspace.all"));
    }
    this.renderAccount(state);
    this.renderPush();
  }

  renderTheme() {
    const choice = getThemeChoice();
    for (const button of this.refs.themeButtons) {
      button.setAttribute("aria-pressed", String(button.dataset.themeValue === choice));
    }
  }

  renderWorkspaces(state) {
    const select = this.refs.workspace;
    if (!select) return;
    clear(select);
    select.appendChild(el("option", { value: "", text: t("workspace.all") }));
    for (const workspace of state.workspaces || []) {
      select.appendChild(
        el("option", {
          value: workspace.id,
          text: workspace.name || workspace.id.slice(0, 8),
        }),
      );
    }
    select.value = state.workspaceId || "";
  }

  async loadProfile(force = false) {
    if (this.profileRequested && !force) return;
    this.profileRequested = true;
    try {
      const response = await rpc(GET_ME_PATH, {});
      this.profile = {
        user: response.user || null,
        memberships: Array.isArray(response.memberships) ? response.memberships : [],
        deviceId: response.currentDeviceId || response.current_device_id || "",
      };
      this.renderAccount(this.getState() || {});
    } catch {
      // Fall back to the stored login profile; settings must still render.
      this.profile = null;
      this.renderAccount(this.getState() || {});
    }
  }

  renderAccount(state) {
    const stored = currentUser();
    const user = this.profile?.user || stored || {};
    const name = user.displayName || user.display_name || user.email || t("user.signedIn");
    const email = user.email || "";
    const workspaceId = state.workspaceId || "";
    const memberships = this.profile?.memberships || [];
    const membership =
      memberships.find((item) => (item.workspaceId || item.workspace_id) === workspaceId) ||
      memberships[0] ||
      null;
    const roleEnum = membership?.role || user.systemRole || user.system_role || "";
    const role = humanizeEnum(roleEnum, roleEnum && String(roleEnum).startsWith("SYSTEM_ROLE_") ? "SYSTEM_ROLE_" : "WORKSPACE_ROLE_");

    if (this.refs.accountName) this.refs.accountName.textContent = name;
    if (this.refs.accountEmail) this.refs.accountEmail.textContent = email || "—";
    if (this.refs.accountRole) this.refs.accountRole.textContent = role || t("settings.role");
    const initials = initialsOf(name);
    if (this.refs.avatar) this.refs.avatar.textContent = initials;
  }

  async refreshPush() {
    if (!pushSupported()) {
      this.pushState = { supported: false, subscribed: false, registered: false, blocked: false, configured: false };
      this.renderPush();
      return;
    }
    const blocked = typeof Notification !== "undefined" && Notification.permission === "denied";
    let configured = true;
    try {
      configured = Boolean(await loadVAPIDPublicKey());
    } catch {
      configured = false;
    }
    if (!window.isSecureContext) {
      this.pushState = { supported: true, subscribed: false, registered: false, blocked, configured, insecure: true };
      this.renderPush();
      return;
    }
    try {
      const status = await webPushStatus({ workspaceId: this.getState().workspaceId || "" });
      this.pushState = { ...status, blocked, configured, insecure: false };
    } catch {
      this.pushState = { supported: true, subscribed: false, registered: false, blocked, configured, insecure: false };
    }
    this.renderPush();
  }

  renderPush() {
    const state = this.pushState;
    const chip = this.refs.pushStatus;
    const button = this.refs.pushButton;
    const test = this.refs.pushTest;
    if (!chip || !button) return;

    let chipText = t("settings.pushStatus.off");
    let detail = t("settings.pushEnable");
    let canEnable = true;
    let enabled = Boolean(state.registered);

    if (!state.supported) {
      chipText = t("settings.pushStatus.unsupported");
      detail = t("settings.pushUnsupportedHint");
      canEnable = false;
    } else if (state.insecure) {
      chipText = t("settings.pushStatus.insecure");
      detail = t("settings.pushInsecureHint");
      canEnable = false;
    } else if (state.blocked) {
      chipText = t("settings.pushStatus.denied");
      detail = t("settings.pushDeniedHint");
      canEnable = false;
    } else if (!state.configured) {
      chipText = t("settings.pushStatus.notConfigured");
      detail = t("settings.pushNotConfiguredHint");
      canEnable = false;
    } else if (enabled) {
      chipText = t("settings.pushStatus.on");
      detail = t("settings.pushOnHint");
    }

    chip.textContent = chipText;
    chip.className = "chip " + (enabled ? "chip--success" : canEnable ? "" : "chip--warn");
    button.hidden = !canEnable;
    button.disabled = this.pushBusy;
    button.textContent = enabled ? t("settings.pushDisable") : t("settings.pushEnable");
    button.setAttribute("aria-pressed", enabled ? "true" : "false");
    if (test) {
      test.hidden = !enabled;
      test.disabled = this.pushBusy;
      test.textContent = t("settings.pushTest");
    }
    if (this.refs.pushDetail) this.refs.pushDetail.textContent = detail;
  }

  async togglePush() {
    if (this.pushBusy) return;
    this.pushBusy = true;
    this.renderPush();
    const workspaceId = this.getState().workspaceId || "";
    try {
      if (this.pushState.registered) {
        await disableWebPush({ workspaceId });
        this.showToast(t("push.toast.disabled"));
      } else {
        const result = await enableWebPush({ workspaceId });
        this.showToast(t(result.created ? "push.toast.enabled" : "push.toast.alreadyEnabled"));
      }
    } catch (err) {
      this.showToast(describeError(err), "error");
    } finally {
      this.pushBusy = false;
      await this.refreshPush();
    }
  }

  async testPush() {
    if (this.pushBusy) return;
    this.pushBusy = true;
    this.renderPush();
    try {
      await sendTestWebPush({ workspaceId: this.getState().workspaceId || "" });
      this.showToast(t("push.toast.testSent"));
    } catch (err) {
      this.showToast(describeError(err), "error");
    } finally {
      this.pushBusy = false;
      await this.refreshPush();
    }
  }

  reset() {
    this.profile = null;
    this.profileRequested = false;
    this.pushState = { supported: false, subscribed: false, registered: false, blocked: false, configured: false };
  }
}

function initialsOf(name) {
  const text = String(name || "").trim();
  if (!text) return "AM";
  const parts = text.split(/\s+/).filter(Boolean);
  if (parts.length >= 2) return (parts[0][0] + parts[1][0]).toUpperCase();
  const local = text.split("@")[0];
  return local.slice(0, 2).toUpperCase();
}
