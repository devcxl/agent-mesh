// Settings view: language/theme preferences, account identity, Web Push,
// passkeys, Hub and workspace facts.

import { ConnectError, currentUser, describeError, newIdempotencyKey, rpc } from "./api.js";
import { mountDialog } from "./dialog-kit.js";
import { clear, el, formatTime, humanizeEnum } from "./dom.js";
import { getLocaleChoice, setLocaleChoice, t } from "./i18n/index.js";
import { describePasskeyError, deletePasskey, listPasskeys, passkeySupport, registerPasskey } from "./passkey.js";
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
      passkeyList: document.getElementById("settings-passkeys"),
      passkeyAdd: document.getElementById("passkey-add"),
      passkeyLabel: document.getElementById("passkey-label"),
      passkeyStatus: document.getElementById("passkey-status"),
      passkeyHint: document.getElementById("passkey-hint"),
    };
    this.profile = null;
    this.profileRequested = false;
    this.pushState = { supported: false, subscribed: false, registered: false, blocked: false, configured: false };
    this.pushBusy = false;
    this.passkeys = [];
    this.passkeyState = "loading";
    this.passkeyError = "";
    this.passkeyBusy = false;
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
    this.refs.passkeyAdd?.addEventListener("click", () => this.addPasskey());
  }

  // open is called whenever the Settings tab becomes visible. Profile and push
  // status are fetched lazily (once and per visit respectively).
  open() {
    this.render();
    this.loadProfile().catch(() => {});
    this.refreshPush().catch(() => {});
    this.refreshPasskeys().catch(() => {});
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
    this.renderPasskeys();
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

  async refreshPasskeys() {
    const support = passkeySupport();
    if (!support.supported) {
      this.passkeyState = support.reason === "insecure" ? "insecure" : "unsupported";
      this.passkeys = [];
      this.renderPasskeys();
      return;
    }
    this.passkeyState = this.passkeys.length > 0 ? "ready" : "loading";
    this.renderPasskeys();
    try {
      this.passkeys = await listPasskeys();
      this.passkeyState = "ready";
      this.passkeyError = "";
    } catch (err) {
      this.passkeys = [];
      if (err instanceof ConnectError && err.code === "failed_precondition") {
        this.passkeyState = "disabled";
      } else {
        this.passkeyState = "error";
        this.passkeyError = describeError(err);
      }
    }
    this.renderPasskeys();
  }

  renderPasskeys() {
    const state = this.passkeyState;
    const canAdd = state !== "unsupported" && state !== "insecure" && state !== "disabled";
    if (this.refs.passkeyAdd) {
      this.refs.passkeyAdd.disabled = !canAdd || this.passkeyBusy;
      this.refs.passkeyAdd.textContent = this.passkeyBusy
        ? t("passkey.registering")
        : t("passkey.add");
    }
    if (this.refs.passkeyLabel) {
      this.refs.passkeyLabel.disabled = !canAdd || this.passkeyBusy;
    }
    if (this.refs.passkeyStatus) {
      this.refs.passkeyStatus.textContent = t(`passkey.state.${state}`);
      this.refs.passkeyStatus.dataset.state = state;
    }
    if (this.refs.passkeyHint) {
      this.refs.passkeyHint.textContent =
        state === "error" ? this.passkeyError : t(`passkey.hint.${state}`);
    }

    const list = this.refs.passkeyList;
    if (!list) return;
    clear(list);
    if (state === "loading") {
      list.appendChild(el("div", { class: "set-row" }, [
        el("div", { class: "set-copy" }, [
          el("div", { class: "set-desc", text: t("passkey.loading") }),
        ]),
      ]));
      return;
    }
    if (this.passkeys.length === 0) {
      list.appendChild(el("div", { class: "set-row" }, [
        el("div", { class: "set-copy" }, [
          el("div", { class: "set-desc", text: t("passkey.empty") }),
        ]),
      ]));
      return;
    }
    for (const credential of this.passkeys) {
      list.appendChild(this.passkeyRow(credential));
    }
  }

  passkeyRow(credential) {
    const label = credential.label || t("passkey.defaultLabel");
    const created = formatTime(credential.createdAt);
    const lastUsed = credential.lastUsedAt ? formatTime(credential.lastUsedAt) : "";
    const row = el("div", {
      class: "set-row passkey-row",
      attrs: { "data-testid": "passkey-row" },
    });
    const copy = el("div", { class: "set-copy" }, [
      el("div", { class: "set-title", text: label, attrs: { "data-testid": "passkey-row-label" } }),
      el("div", { class: "set-desc", text: t("passkey.meta.created", { time: created }) }),
    ]);
    if (lastUsed) {
      copy.appendChild(el("div", { class: "set-desc", text: t("passkey.meta.lastUsed", { time: lastUsed }) }));
    }
    row.appendChild(copy);

    const backup = el("span", {
      class: "chip",
      text: credential.backupState
        ? t("passkey.backup.synced")
        : credential.backupEligible
          ? t("passkey.backup.eligible")
          : t("passkey.backup.deviceBound"),
      attrs: { "data-testid": "passkey-backup" },
    });
    row.appendChild(backup);
    row.appendChild(
      el("button", {
        class: "btn btn--sm btn--ghost btn--danger-ghost",
        type: "button",
        text: t("passkey.delete"),
        attrs: { "data-testid": "passkey-delete" },
        onClick: () => this.confirmDeletePasskey(credential),
      }),
    );
    return row;
  }

  async addPasskey() {
    if (this.passkeyBusy) return;
    const label = String(this.refs.passkeyLabel?.value || "").trim() || t("passkey.defaultLabel");
    this.passkeyBusy = true;
    this.renderPasskeys();
    try {
      await registerPasskey(label);
      if (this.refs.passkeyLabel) this.refs.passkeyLabel.value = "";
      this.showToast(t("passkey.toast.added"));
      await this.refreshPasskeys();
    } catch (err) {
      this.showToast(describePasskeyError(err), "error");
    } finally {
      this.passkeyBusy = false;
      this.renderPasskeys();
    }
  }

  confirmDeletePasskey(credential) {
    const { dialog, close } = mountDialog("passkey-delete-dialog");
    dialog.appendChild(
      el("div", { class: "dialog-head" }, [
        el("h2", { text: t("passkey.delete.title"), attrs: { tabindex: "-1" } }),
        el("button", {
          class: "icon-btn",
          type: "button",
          attrs: { "data-testid": "passkey-delete-cancel-x", "aria-label": t("common.close") },
          onClick: () => close(),
        }, [
          el("svg", { width: 15, height: 15, attrs: { "aria-hidden": "true" } }, [
            el("use", { attrs: { href: "#i-close" } }),
          ]),
        ]),
      ]),
    );
    dialog.appendChild(
      el("div", { class: "dialog-body" }, [
        el("p", {
          class: "state-desc",
          text: t("passkey.delete.body", { name: credential.label || t("passkey.defaultLabel") }),
        }),
      ]),
    );
    dialog.appendChild(
      el("div", { class: "dialog-foot" }, [
        el("span", { class: "spacer" }),
        el("button", {
          class: "btn",
          type: "button",
          text: t("common.cancel"),
          attrs: { "data-testid": "passkey-delete-cancel" },
          onClick: () => close(),
        }),
        el("button", {
          class: "btn btn--danger",
          type: "button",
          text: t("passkey.delete.confirm"),
          attrs: { "data-testid": "passkey-delete-confirm" },
          onClick: async (event) => {
            event.currentTarget.disabled = true;
            try {
              await deletePasskey(credential.id, newIdempotencyKey());
              close();
              this.showToast(t("passkey.toast.deleted"));
              await this.refreshPasskeys();
            } catch (err) {
              event.currentTarget.disabled = false;
              this.showToast(describePasskeyError(err), "error");
            }
          },
        }),
      ]),
    );
    if (typeof dialog.showModal === "function") dialog.showModal();
    else dialog.setAttribute("open", "");
    dialog.querySelector("h2")?.focus();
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
    let detail = t("settings.pushEnableHint");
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
    this.passkeys = [];
    this.passkeyState = "loading";
    this.passkeyError = "";
    this.passkeyBusy = false;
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
