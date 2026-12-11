// Live mesh rail: up to five active/waiting/queued sessions from the real
// ListSessions projection, plus the workspace count. No fake latency.

import { describeError } from "./api.js";
import { clear, el, shortID } from "./dom.js";
import { formatRelativeTime, t, tn } from "./i18n/index.js";
import { isLiveSessionStatus, listSessions, statusDotClass, normalizeSessionStatus } from "./sessions.js";

const MAX_JACKS = 5;

export class MeshRail {
  constructor(options = {}) {
    this.showToast = options.showToast || (() => {});
    this.onOpenSession = options.onOpenSession || (() => {});
    this.onLive = options.onLive || (() => {});
    this.refs = {
      list: document.getElementById("mesh-list"),
      strip: document.getElementById("mesh-strip"),
      count: document.getElementById("mesh-count"),
      stripCount: document.getElementById("mesh-strip-count"),
      foot: document.getElementById("mesh-synced"),
    };
    this.loadSeq = 0;
    this.sessions = [];
  }

  reset() {
    this.sessions = [];
    this.loadSeq += 1;
    this.onLive(0);
    this.renderEmpty(t("mesh.empty"));
    if (this.refs.count) this.refs.count.textContent = "0";
    if (this.refs.stripCount) this.refs.stripCount.textContent = "0";
    if (this.refs.foot) this.refs.foot.textContent = "—";
  }

  async refresh(workspaceId, options = {}) {
    const workspaceCount = Number(options.workspaceCount || 0);
    const seq = ++this.loadSeq;
    if (!workspaceId) {
      this.sessions = [];
      this.renderEmpty(t("mesh.noWorkspace"));
      this.onLive(0);
      if (this.refs.count) this.refs.count.textContent = "0";
      if (this.refs.stripCount) this.refs.stripCount.textContent = "0";
      if (this.refs.foot) {
        this.refs.foot.textContent = tn("mesh.workspaces", workspaceCount);
      }
      return;
    }

    try {
      const response = await listSessions(workspaceId, { limit: 50, offset: 0 });
      if (seq !== this.loadSeq) return;
      const all = Array.isArray(response.sessions) ? response.sessions : [];
      this.sessions = all.filter((session) => isLiveSessionStatus(session.status)).slice(0, MAX_JACKS);
      this.render(workspaceCount);
    } catch (err) {
      if (seq !== this.loadSeq) return;
      this.renderError(err, workspaceCount);
    }
  }

  render(workspaceCount) {
    if (!this.refs.list) return;
    clear(this.refs.list);
    const live = this.sessions.length;
    this.onLive(live);
    if (this.refs.count) this.refs.count.textContent = String(live);
    if (this.refs.stripCount) this.refs.stripCount.textContent = String(live);
    if (this.refs.foot) this.refs.foot.textContent = tn("mesh.workspaces", workspaceCount);

    if (live === 0) {
      this.refs.list.appendChild(
        el("p", { class: "mesh-empty muted small", text: t("mesh.empty") }),
      );
      this.renderStrip();
      return;
    }

    for (const session of this.sessions) {
      this.refs.list.appendChild(this.jack(session));
    }
    this.renderStrip();
  }

  jack(session) {
    const id = session.id || "";
    const status = normalizeSessionStatus(session.status);
    const age = formatRelativeTime(session.updatedAt || session.updated_at || session.createdAt);
    const button = el("button", {
      class: "session-jack",
      type: "button",
      dataset: { sessionId: id, status },
      attrs: { "data-testid": "mesh-session", title: session.title || "" },
      onClick: () => this.onOpenSession(id),
    });
    button.appendChild(
      el("span", { class: "dot " + statusDotClass(status), attrs: { "aria-hidden": "true" } }),
    );
    button.appendChild(el("span", { class: "jack-id", text: "#" + shortID(id, 4) }));
    button.appendChild(
      el("span", { class: "jack-task", text: session.title || t("sessions.fallbackTitle", { id: shortID(id, 6) }) }),
    );
    button.appendChild(el("span", { class: "jack-age", text: age }));
    return button;
  }

  renderStrip() {
    if (!this.refs.strip) return;
    // Keep the label node; rebuild only the session chips.
    for (const node of [...this.refs.strip.querySelectorAll(".strip-item")]) node.remove();
    for (const session of this.sessions) {
      const id = session.id || "";
      const button = el("button", {
        class: "strip-item",
        type: "button",
        attrs: { "data-testid": "mesh-strip-session" },
        onClick: () => this.onOpenSession(id),
      });
      button.appendChild(
        el("span", {
          class: "dot " + statusDotClass(session.status),
          attrs: { "aria-hidden": "true" },
        }),
      );
      button.appendChild(el("span", { class: "jack-id", text: "#" + shortID(id, 4) }));
      button.appendChild(
        el("span", {
          text: formatRelativeTime(session.updatedAt || session.updated_at || session.createdAt),
        }),
      );
      this.refs.strip.appendChild(button);
    }
  }

  renderEmpty(message) {
    if (!this.refs.list) return;
    clear(this.refs.list);
    this.refs.list.appendChild(el("p", { class: "mesh-empty muted small", text: message }));
    this.renderStrip();
  }

  renderError(err, workspaceCount) {
    if (!this.refs.list) return;
    clear(this.refs.list);
    this.onLive(0);
    this.refs.list.appendChild(
      el("div", { class: "mesh-fallback", attrs: { "data-testid": "mesh-error" } }, [
        el("svg", { width: 14, height: 14, attrs: { "aria-hidden": "true" } }, [
          el("use", { attrs: { href: "#i-alert" } }),
        ]),
        el("span", { text: t("mesh.error") }),
      ]),
    );
    if (this.refs.count) this.refs.count.textContent = "—";
    if (this.refs.foot) this.refs.foot.textContent = tn("mesh.workspaces", workspaceCount);
    this.showToast(describeError(err), "warn");
  }
}
