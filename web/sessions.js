// Sessions browser: real HubControlService/ListSessions data, filters,
// pagination, and the transcript pane (delegated to SessionTranscript).

import { describeError, rpc } from "./api.js";
import { CheckpointPanel } from "./checkpoints.js";
import { clear, el, formatTime, humanizeEnum, shortID } from "./dom.js";
import { formatRelativeTime, t, tn } from "./i18n/index.js";
import { SessionTranscript } from "./session.js";
import { closeSession } from "./session-api.js";
import {
  budgetLabel,
  isLiveSessionStatus,
  normalizeSessionStatus,
  statusDotClass,
} from "./session-format.js";

export { isLiveSessionStatus, normalizeSessionStatus, statusDotClass } from "./session-format.js";

const LIST_SESSIONS_PATH = "/hub.v1.HubControlService/ListSessions";
const PAGE_SIZE = 50;

export async function listSessions(workspaceId, options = {}) {
  const limit = Number(options.limit || PAGE_SIZE);
  const offset = Number(options.offset || 0);
  const body = { workspaceId, limit, offset };
  if (options.status) {
    body.status = String(options.status).startsWith("SESSION_STATUS_")
      ? options.status
      : `SESSION_STATUS_${options.status}`;
  }
  if (options.taskId) body.taskId = options.taskId;
  return rpc(LIST_SESSIONS_PATH, body, { workspaceId });
}

// fetchQueuedSessions is the board's queue projection: one ListSessions call
// filtered to SESSION_STATUS_QUEUED. The board maps task_id -> session id so a
// card can show a queued badge without a request per card.
export async function fetchQueuedSessions(workspaceId, options = {}) {
  const response = await listSessions(workspaceId, {
    status: "QUEUED",
    limit: Number(options.limit || 200),
    offset: Number(options.offset || 0),
  });
  return Array.isArray(response.sessions) ? response.sessions : [];
}

export class SessionsView {
  constructor(options = {}) {
    this.showToast = options.showToast || (() => {});
    this.onSessionOpened = options.onSessionOpened || (() => {});
    this.onSessions = options.onSessions || (() => {});
    this.onApprovalRequired = options.onApprovalRequired || (() => {});
    this.onOpenInbox = options.onOpenInbox || (() => {});
    this.onOpenTask = options.onOpenTask || (() => {});
    this.refs = {
      list: document.getElementById("sessions-list"),
      live: document.getElementById("sessions-live"),
      loadMore: document.getElementById("sessions-load-more"),
      filters: document.getElementById("session-filters"),
    };

    this.workspaceId = "";
    this.sessions = [];
    this.totalCount = 0;
    this.filter = "";
    this.selectedId = "";
    this.loadSeq = 0;
    this.loading = false;
    this.transcript = new SessionTranscript({
      showToast: this.showToast,
      onApprovalRequired: this.onApprovalRequired,
      onOpenInbox: this.onOpenInbox,
      onSessionOpened: (id) => this.onSessionOpened(id),
      onSessionClosed: () => {
        this.load(this.workspaceId, { silent: true, keepSelection: true });
      },
    });
    this.checkpoints = new CheckpointPanel({
      showToast: this.showToast,
      getWorkspaceId: () => this.workspaceId,
      getHeadMessageId: () => this.transcript.currentHeadMessageId(),
      onRestored: ({ sessionId, session, headMessageId }) => {
        // The Hub published checkpoint_restored before the RPC reply, so the
        // event path may already have reloaded for this head. Reloading from
        // the restored head here is deduplicated against it.
        if (this.transcript.sessionId === sessionId) {
          this.transcript.reloadForRestore(headMessageId, "");
          return;
        }
        this.transcript.open(sessionId, this.workspaceId, { title: session?.title || "" });
      },
    });
    this.inspectorButton = document.querySelector('[data-action="session-inspector"]');
    this.setInspectorEnabled(false);

    this.refs.loadMore?.addEventListener("click", () => this.loadMore());
    for (const button of this.refs.filters?.querySelectorAll("[data-session-filter]") || []) {
      button.addEventListener("click", () => this.setFilter(button.dataset.sessionFilter || ""));
    }
    this.transcript.showIdle();
  }

  reset() {
    this.stop();
    this.workspaceId = "";
    this.sessions = [];
    this.totalCount = 0;
    this.filter = "";
    this.selectedId = "";
    this.loadSeq += 1;
    this.renderList();
    this.transcript.reset();
    this.closeInspector();
    this.setInspectorEnabled(false);
  }

  setInspectorEnabled(enabled) {
    if (this.inspectorButton) this.inspectorButton.disabled = !enabled;
  }

  stop() {
    this.transcript.stop();
  }

  refresh() {
    this.renderList();
    this.transcript.refresh();
    this.syncFilterButtons();
  }

  setFilter(filter) {
    if (this.filter === filter) return;
    this.filter = filter;
    this.syncFilterButtons();
    this.load(this.workspaceId, { keepSelection: true });
  }

  syncFilterButtons() {
    for (const button of this.refs.filters?.querySelectorAll("[data-session-filter]") || []) {
      button.classList.toggle("is-on", (button.dataset.sessionFilter || "") === this.filter);
    }
  }

  async load(workspaceId, options = {}) {
    this.workspaceId = workspaceId || "";
    const seq = ++this.loadSeq;
    if (!this.workspaceId) {
      this.sessions = [];
      this.totalCount = 0;
      this.renderSelectWorkspace();
      this.transcript.showIdle();
      this.emit();
      return;
    }

    if (!options.silent) this.renderLoading();
    this.loading = true;
    try {
      const response = await listSessions(this.workspaceId, {
        status: this.filter,
        limit: PAGE_SIZE,
        offset: 0,
      });
      if (seq !== this.loadSeq) return;
      this.sessions = Array.isArray(response.sessions) ? response.sessions : [];
      this.totalCount = Number(response.totalCount || this.sessions.length);
      this.loading = false;
      const selected = this.sessions.find(
        (session) => session.id === this.selectedId || session.id === this.transcript.sessionId,
      );
      if (selected) this.transcript.setSessionStatus(selected.status);
      this.renderList();
      this.emit();

      if (options.selectId) {
        this.selectSession(options.selectId, { silent: true });
      } else if (this.selectedId && !this.sessions.some((s) => s.id === this.selectedId)) {
        // Keep the transcript open across filters; only the list is filtered.
        this.selectedId = "";
        this.renderList();
      }
    } catch (err) {
      if (seq !== this.loadSeq) return;
      this.loading = false;
      this.renderError(err);
      if (!options.silent) this.showToast(describeError(err), "error");
      this.emit();
    }
  }

  async loadMore() {
    if (this.loading || this.sessions.length >= this.totalCount) return;
    const seq = this.loadSeq;
    this.loading = true;
    if (this.refs.loadMore) {
      this.refs.loadMore.disabled = true;
      this.refs.loadMore.textContent = t("sessions.loading");
    }
    try {
      const response = await listSessions(this.workspaceId, {
        status: this.filter,
        limit: PAGE_SIZE,
        offset: this.sessions.length,
      });
      if (seq !== this.loadSeq) return;
      const incoming = Array.isArray(response.sessions) ? response.sessions : [];
      const seen = new Set(this.sessions.map((item) => item.id));
      for (const session of incoming) {
        if (!session.id || seen.has(session.id)) continue;
        seen.add(session.id);
        this.sessions.push(session);
      }
      this.totalCount = Number(response.totalCount || this.totalCount);
      this.renderList();
      this.emit();
    } catch (err) {
      this.showToast(describeError(err), "error");
    } finally {
      this.loading = false;
      this.syncLoadMore();
    }
  }

  emit() {
    const live = this.sessions.filter((session) => isLiveSessionStatus(session.status)).length;
    this.onSessions({ sessions: this.sessions, total: this.totalCount, live });
  }

  renderLoading() {
    if (!this.refs.list) return;
    clear(this.refs.list);
    this.refs.list.appendChild(
      el("div", { class: "session-empty", attrs: { "data-testid": "sessions-loading" } }, [
        el("p", { class: "state-title", text: t("sessions.loading") }),
        el("p", { class: "state-desc", text: t("sessions.eyebrow") }),
      ]),
    );
    if (this.refs.loadMore) this.refs.loadMore.hidden = true;
  }

  renderSelectWorkspace() {
    if (!this.refs.list) return;
    clear(this.refs.list);
    this.refs.list.appendChild(
      el("div", { class: "session-empty", attrs: { "data-testid": "sessions-select-workspace" } }, [
        el("p", { class: "state-title", text: t("sessions.selectWorkspace") }),
      ]),
    );
    if (this.refs.loadMore) this.refs.loadMore.hidden = true;
    if (this.refs.live) this.refs.live.textContent = "0";
  }

  renderError(err) {
    if (!this.refs.list) return;
    clear(this.refs.list);
    this.refs.list.appendChild(
      el("div", { class: "session-empty", attrs: { "data-testid": "sessions-error" } }, [
        el("p", { class: "state-title", text: t("sessions.error.title") }),
        el("p", { class: "state-desc", text: describeError(err) }),
        el("button", {
          class: "btn btn--sm",
          type: "button",
          text: t("common.retry"),
          onClick: () => this.load(this.workspaceId),
        }),
      ]),
    );
    if (this.refs.loadMore) this.refs.loadMore.hidden = true;
  }

  renderList() {
    if (!this.refs.list) return;
    clear(this.refs.list);
    const live = this.sessions.filter((session) => isLiveSessionStatus(session.status)).length;
    if (this.refs.live) this.refs.live.textContent = String(live);

    if (this.sessions.length === 0) {
      this.refs.list.appendChild(
        el("div", { class: "session-empty", attrs: { "data-testid": "sessions-empty" } }, [
          el("p", { class: "state-title", text: t("sessions.empty.title") }),
          el("p", { class: "state-desc", text: t("sessions.empty.body") }),
        ]),
      );
      this.syncLoadMore();
      return;
    }

    const fragment = document.createDocumentFragment();
    for (const session of this.sessions) fragment.appendChild(this.sessionRow(session));
    this.refs.list.appendChild(fragment);
    this.syncLoadMore();
  }

  syncLoadMore() {
    if (!this.refs.loadMore) return;
    const more = this.sessions.length < this.totalCount;
    this.refs.loadMore.hidden = !more;
    this.refs.loadMore.disabled = false;
    this.refs.loadMore.textContent = t("sessions.loadMore");
  }

  sessionRow(session) {
    const id = session.id || "";
    const rawStatus =
      this.transcript.sessionId === id && this.transcript.snapshotStatus
        ? this.transcript.snapshotStatus
        : session.status;
    const status = normalizeSessionStatus(rawStatus);
    const title =
      session.title || t("sessions.fallbackTitle", { id: shortID(id, 8) });
    const selected = id && id === this.selectedId;
    const row = el("button", {
      class: "session-row" + (selected ? " is-active" : ""),
      type: "button",
      dataset: { sessionId: id, status },
      attrs: {
        "data-testid": "session-row",
        "aria-current": selected ? "true" : "false",
      },
      onClick: () => this.selectSession(id),
    });

    row.appendChild(
      el("span", { class: "sr-top" }, [
        el("span", { class: "dot " + statusDotClass(status), attrs: { "aria-hidden": "true" } }),
        el("span", { class: "sr-task", text: title }),
        el("span", {
          class: "sr-time",
          text: formatRelativeTime(session.updatedAt || session.updated_at || session.createdAt),
        }),
      ]),
    );

    const meta = el("span", { class: "sr-meta" }, [
      el("span", { class: "mono", text: "#" + shortID(id, 8) }),
      el("span", { class: "sep", text: "/" }),
      el("span", { class: "mono", text: shortID(session.deviceId || session.device_id, 12) }),
      el("span", { class: "sep", text: "/" }),
      el("span", { text: shortID(session.agentId || session.agent_id, 10) }),
    ]);
    row.appendChild(meta);

    const statusLabel =
      humanizeEnum(`SESSION_STATUS_${status}`, "SESSION_STATUS_") || t("session.statusFallback");
    const stats = el("span", { class: "sr-stats" }, [
      el("span", {
        class: "sr-status",
        text: statusLabel,
        attrs: { "data-testid": "session-row-status" },
      }),
      el("span", { text: "·" }),
      el("span", { text: budgetLabel(session) }),
      el("span", { text: "·" }),
      el("span", {
        text: tn("sessions.messages", Number(session.messageCount ?? session.message_count ?? 0)),
      }),
    ]);
    row.appendChild(stats);
    return row;
  }

  selectSession(sessionId, options = {}) {
    if (!sessionId) return;
    const session = this.sessions.find((item) => item.id === sessionId);
    this.selectedId = sessionId;
    this.closeInspector();
    this.setInspectorEnabled(true);
    this.renderList();
    if (!options.silent) {
      this.transcript.open(sessionId, this.workspaceId, {
        title: session?.title || "",
        status: session?.status || "",
      });
    }
  }

  // openExternal is used by deep links and the inspector: the session may not
  // be on the current page yet.
  openExternal(sessionId) {
    const known = this.sessions.find((item) => item.id === sessionId);
    this.selectedId = sessionId;
    this.closeInspector();
    this.setInspectorEnabled(true);
    this.renderList();
    this.transcript.open(sessionId, this.workspaceId, {
      title: known?.title || "",
      status: known?.status || "",
    });
  }

  showIdle() {
    this.setInspectorEnabled(false);
    this.transcript.showIdle();
  }

  // showInspector fills the shared right-hand drawer with the selected
  // session's Hub metadata (no prompts or hidden content).
  showInspector() {
    const id = this.selectedId || this.transcript.sessionId;
    if (!id) return;
    const session = this.sessions.find((item) => item.id === id) || { id };
    const container = document.getElementById("task-detail");
    if (!container) return;
    clear(container);

    const rawStatus =
      this.transcript.sessionId === id && this.transcript.snapshotStatus
        ? this.transcript.snapshotStatus
        : session.status;
    const status = normalizeSessionStatus(rawStatus);
    const statusLabel =
      humanizeEnum(`SESSION_STATUS_${status}`, "SESSION_STATUS_") || t("session.statusFallback");
    const title =
      session.title || t("sessions.fallbackTitle", { id: shortID(id, 8) });
    const device = session.deviceId || session.device_id || "";
    const agent = session.agentId || session.agent_id || "";
    const task = session.taskId || session.task_id || "";
    const updated = session.updatedAt || session.updated_at || session.createdAt;

    container.appendChild(
      el("header", { class: "insp-head" }, [
        el("span", { class: "insp-id", text: "#" + shortID(id, 8) }),
        el("span", { class: "chip" }, [
          el("span", { class: "dot " + statusDotClass(status), attrs: { "aria-hidden": "true" } }),
          el("span", { text: statusLabel }),
        ]),
        el("button", {
          class: "icon-btn",
          type: "button",
          attrs: { "data-testid": "session-detail-close", "aria-label": t("common.close") },
          onClick: () => this.closeInspector(),
        }, [el("svg", { width: 15, height: 15, attrs: { "aria-hidden": "true" } }, [el("use", { attrs: { href: "#i-close" } })])]),
      ]),
    );

    const body = el("div", { class: "insp-body" }, [
      el("h2", { class: "insp-title", text: title }),
      el("div", { class: "insp-statusline" }, [
        el("span", { class: "status" }, [
          el("span", { class: "dot " + statusDotClass(status), attrs: { "aria-hidden": "true" } }),
          el("span", { class: "mono", text: "#" + shortID(id, 8) }),
        ]),
        el("span", {
          class: "muted small",
          text: [shortID(device, 14), shortID(agent, 10)].filter(Boolean).join(" · ") || t("session.roleFallback"),
        }),
        el("span", { class: "ctx-spacer" }),
        el("span", { class: "set-note", text: formatRelativeTime(updated) }),
      ]),
    ]);

    body.appendChild(
      el("div", { class: "insp-meta" }, [
        detailItem(t("session.meta.status"), statusLabel, false),
        detailItem(t("inbox.meta.device"), shortID(device, 14), true),
        detailItem(t("board.meta.assignee"), shortID(agent, 12), true),
        detailItem(t("insp.updated"), formatTime(updated), true),
      ]),
    );

    body.appendChild(
      el("section", { class: "insp-section" }, [
        el("div", { class: "section-head" }, [el("h3", { text: t("sessions.budgetTitle") })]),
        el("p", { class: "insp-desc mono", text: budgetLabel(session) }),
        el("p", {
          class: "insp-desc muted",
          text: tn("sessions.messages", Number(session.messageCount ?? session.message_count ?? 0)),
        }),
      ]),
    );

    if (task) {
      body.appendChild(
        el("section", { class: "insp-section" }, [
          el("div", { class: "section-head" }, [el("h3", { text: t("board.meta.task") })]),
          el("button", {
            class: "btn-link mono",
            type: "button",
            text: "#" + shortID(task, 12),
            onClick: () => this.onOpenTask(task, this.workspaceId),
          }),
        ]),
      );
    }

    if (status === "QUEUED") {
      body.appendChild(
        el("section", { class: "insp-section" }, [
          el("div", { class: "section-head" }, [el("h3", { text: t("session.cancelQueued") })]),
          el("div", { class: "insp-actions" }, [
            el("button", {
              class: "btn btn--sm btn--danger",
              type: "button",
              text: t("session.cancelQueued"),
              attrs: { "data-testid": "session-abort-queued-inspector" },
              onClick: () => this.closeSessionFromInspector(id, true),
            }),
          ]),
        ]),
      );
    }

    if (status === "WAITING_INPUT") {
      body.appendChild(
        el("section", { class: "insp-section" }, [
          el("div", { class: "section-head" }, [el("h3", { text: t("session.close.section") })]),
          el("p", { class: "insp-desc muted", text: t("session.close.hint") }),
          el("div", { class: "insp-actions" }, [
            el("button", {
              class: "btn btn--sm btn--primary",
              type: "button",
              text: t("session.close.action"),
              attrs: { "data-testid": "session-close-inspector" },
              onClick: () => this.closeSessionFromInspector(id, false),
            }),
            el("button", {
              class: "btn btn--sm",
              type: "button",
              text: t("session.abort.action"),
              attrs: { "data-testid": "session-abort-inspector" },
              onClick: () => this.closeSessionFromInspector(id, true),
            }),
          ]),
        ]),
      );
    }

    body.appendChild(this.checkpoints.section(session));
    container.appendChild(body);
    container.classList.add("is-open");
    container.setAttribute("aria-hidden", "false");
    container.setAttribute("aria-label", t("sessions.inspector"));
  }

  closeSessionFromInspector(sessionId, abort) {
    if (this.transcript.sessionId === sessionId) {
      this.transcript.closeSession({ abort });
      return;
    }
    if (window.confirm(t(abort ? "session.abort.confirm" : "session.close.confirm"))) {
      closeSession({
        workspaceId: this.workspaceId,
        sessionId,
        abort,
        reason: abort ? "aborted_by_user" : "closed_by_user",
      })
        .then(() => {
          this.showToast(t(abort ? "session.abort.done" : "session.close.closed"));
          this.closeInspector();
          return this.load(this.workspaceId, { silent: true, keepSelection: true });
        })
        .catch((err) => this.showToast(describeError(err), "error"));
    }
  }

  closeInspector() {
    const container = document.getElementById("task-detail");
    this.checkpoints.close();
    if (!container) return;
    container.classList.remove("is-open");
    container.setAttribute("aria-hidden", "true");
    clear(container);
  }
}

function detailItem(label, value, mono) {
  return el("div", {}, [
    el("div", { class: "meta-label", text: label }),
    el("div", { class: "meta-value" + (mono ? " mono" : ""), text: value || "—" }),
  ]);
}
