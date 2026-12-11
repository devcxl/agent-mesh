// Read-only live session viewer backed by the Hub SSE endpoint.
// Renders text/thinking/tool blocks and reconnects with Last-Event-ID resume.

import { getAccessToken, refreshAccessToken } from "./api.js";
import { clear, el, formatTime, humanizeEnum, isUUID, shortID } from "./dom.js";
import { enumLabel, t } from "./i18n/index.js";
import { SessionStream } from "./sse.js";

const BLOCK_TYPES = ["", "text", "thinking", "tool_use", "tool_result", "attachment"];

const STATUS_LABELS = {
  connecting: "session.badge.connecting",
  live: "session.badge.live",
  reconnecting: "session.badge.reconnecting",
  disconnected: "session.badge.offline",
};

export class SessionView {
  constructor(options = {}) {
    this.showToast = options.showToast || (() => {});
    this.onApprovalRequired = options.onApprovalRequired || (() => {});
    this.onSessionOpened = options.onSessionOpened || (() => {});
    this.refs = {
      form: document.getElementById("session-form"),
      input: document.getElementById("session-id-input"),
      connect: document.getElementById("session-connect"),
      badge: document.getElementById("session-status-badge"),
      statusText: document.getElementById("session-status-text"),
      meta: document.getElementById("session-meta"),
      log: document.getElementById("session-log"),
    };

    this.stream = null;
    this.sessionId = "";
    this.workspaceId = "";
    this.messageEls = new Map();
    this.blockEls = new Map();
    this.errorNotified = false;
    this.lastCursor = "";
    this.status = "disconnected";
    this.snapshotStatus = "";

    this.refs.form?.addEventListener("submit", (event) => {
      event.preventDefault();
      const raw = this.refs.input?.value || "";
      const sessionId = extractSessionId(raw);
      if (!sessionId) {
        this.showToast(t("session.error.invalidId"), "error");
        return;
      }
      if (this.refs.input) this.refs.input.value = sessionId;
      this.onSessionOpened(sessionId);
      this.connect(sessionId, this.workspaceId);
    });
  }

  connect(sessionId, workspaceId) {
    const id = String(sessionId || "").trim();
    if (!isUUID(id)) {
      this.showToast(t("session.error.invalidId"), "error");
      return;
    }
    this.sessionId = id;
    this.workspaceId = workspaceId || "";
    this.resetLog();
    this.stream?.stop();
    this.stream = new SessionStream({
      sessionId: id,
      workspaceId: this.workspaceId,
      getToken: getAccessToken,
      onEvent: (event) => this.handleEvent(event),
      onStatus: (status) => this.setStatus(status),
      onError: (err) => this.handleStreamError(err),
      onUnauthorized: async () => {
        try {
          await refreshAccessToken();
          return true;
        } catch {
          return false;
        }
      },
    });
    this.stream.start();
  }

  stop() {
    this.stream?.stop();
    this.stream = null;
  }

  reset() {
    this.sessionId = "";
    this.workspaceId = "";
    this.showIdle();
  }

  // refresh re-localizes the rendered stream chrome (badge, status line, block
  // labels) without dropping the live stream.
  refresh() {
    if (!this.refs.badge) return;
    if (!this.sessionId) {
      this.showIdle();
      return;
    }
    // A snapshot carries the authoritative session status; re-localize that
    // label when present instead of the transport status.
    if (this.snapshotStatus) {
      const label = humanizeEnum(this.snapshotStatus, "SESSION_STATUS_");
      if (label && this.refs.badge) this.refs.badge.textContent = label;
      this.refs.badge.dataset.state = "live";
    } else {
      this.setStatus(this.status);
    }
    if (this.refs.statusText) {
      this.refs.statusText.textContent = t("session.status.session", {
        id: shortID(this.sessionId, 13),
      });
    }
    for (const block of this.refs.log?.querySelectorAll("[data-block-type]") || []) {
      const type = block.dataset.blockType;
      const label = block.querySelector(".block-label");
      if (label) label.textContent = blockLabel(type);
      if (type === "thinking") {
        const summary = block.querySelector("details.thinking > summary");
        if (summary) summary.textContent = t("session.thinking");
      }
      const payloadSummary = block.querySelector("details.block-payload > summary");
      if (payloadSummary) payloadSummary.textContent = t("common.payload");
    }
    const summaryHeading = this.refs.log?.querySelector("details.summary-block > summary");
    if (summaryHeading) summaryHeading.textContent = t("session.summary");
    const empty = this.refs.log?.querySelector(".empty-session");
    if (empty) empty.textContent = t("session.empty");
    for (const message of this.refs.log?.querySelectorAll("[data-message-id]") || []) {
      const role = message.querySelector(".message-role");
      if (role) {
        role.textContent = enumLabel(message.dataset.roleEnum) || t("session.roleFallback");
      }
      const badge = message.querySelector(".message-head .badge");
      if (badge) {
        const text = enumLabel(message.dataset.statusEnum);
        if (text) badge.textContent = text;
      }
    }
  }

  showIdle() {
    this.stop();
    this.messageEls.clear();
    this.blockEls.clear();
    this.errorNotified = false;
    this.status = "disconnected";
    this.snapshotStatus = "";
    if (this.refs.log) {
      clear(this.refs.log);
      this.refs.log.appendChild(
        el(
          "div",
          { class: "state-card", attrs: { "data-testid": "session-state" } },
          [
            el("p", { class: "state-title", text: t("session.state.title") }),
            el("p", { class: "muted", text: t("session.state.body") }),
          ],
        ),
      );
    }
    if (this.refs.meta) clear(this.refs.meta);
    if (this.refs.badge) {
      this.refs.badge.dataset.state = "disconnected";
      this.refs.badge.textContent = t("session.badge.offline");
    }
    if (this.refs.statusText) this.refs.statusText.textContent = t("session.status.none");
    if (this.refs.input) this.refs.input.value = "";
  }

  resetLog() {
    this.messageEls.clear();
    this.blockEls.clear();
    this.errorNotified = false;
    this.lastCursor = "";
    this.status = "connecting";
    this.snapshotStatus = "";
    if (this.refs.log) clear(this.refs.log);
    if (this.refs.meta) clear(this.refs.meta);
    if (this.refs.badge) {
      this.refs.badge.dataset.state = "connecting";
      this.refs.badge.textContent = t("session.badge.connecting");
    }
    if (this.refs.statusText) {
      this.refs.statusText.textContent = this.sessionId
        ? t("session.status.session", { id: shortID(this.sessionId, 13) })
        : t("session.status.none");
    }
    if (this.refs.input && this.sessionId) this.refs.input.value = this.sessionId;
    if (this.refs.log) {
      this.refs.log.appendChild(
        el(
          "div",
          { class: "state-card", attrs: { "data-testid": "session-connecting" } },
          [
            el("p", { class: "state-title", text: t("session.connecting.title") }),
            el("p", { class: "muted", text: t("session.connecting.body") }),
          ],
        ),
      );
    }
  }

  setStatus(status) {
    this.status = status || "disconnected";
    const label = STATUS_LABELS[status] ? t(STATUS_LABELS[status]) : String(status || "");
    if (this.refs.badge) {
      this.refs.badge.dataset.state = status;
      this.refs.badge.textContent = label;
    }
    if (status === "live") this.errorNotified = false;
  }

  handleStreamError(err) {
    if (!this.errorNotified) {
      this.errorNotified = true;
      const message = err && err.message ? err.message : t("session.stream.interrupted");
      this.showToast(t("session.stream.retrying", { message }), "warn");
    }
    if (this.refs.statusText) {
      this.refs.statusText.textContent = this.sessionId
        ? t("session.status.session", { id: shortID(this.sessionId, 13) })
        : t("session.status.none");
    }
  }

  handleEvent(event) {
    const payload = event.payload;
    const cursor = event.eventId || (event.envelope && event.envelope.id) || "";
    const kind = event.kind;
    if (kind === "snapshot") {
      // A snapshot is authoritative: always render it and adopt its cursor.
      if (cursor) this.lastCursor = cursor;
      this.renderSnapshot(payload);
      return;
    }
    // Deduplicate replayed events after a reconnect using the Hub's monotonic
    // <seq>:<id> cursor; otherwise the same cumulative text would be re-applied.
    if (cursor) {
      if (this.lastCursor && compareCursor(cursor, this.lastCursor) <= 0) return;
      this.lastCursor = cursor;
    }
    switch (kind) {
      case "delta": {
        const type = payload && payload.type;
        if (type === "status_changed") {
          this.applyStatusChange(payload);
        } else if (type === "approval_required") {
          this.showToast(t("session.toast.approvalRequired"), "warn");
          this.onApprovalRequired();
        } else {
          this.applyDelta(payload);
        }
        break;
      }
      // Legacy/alternate wire spellings where kind itself carries the type.
      case "status_changed":
        this.applyStatusChange(payload);
        break;
      case "approval_required":
        this.showToast(t("session.toast.approvalRequired"), "warn");
        this.onApprovalRequired();
        break;
      case "reconnect":
        this.setStatus("reconnecting");
        break;
      default:
        break;
    }
  }

  renderSnapshot(snapshot) {
    if (!snapshot) return;
    const nearBottom = isNearBottom(this.refs.log);
    this.messageEls.clear();
    this.blockEls.clear();
    if (this.refs.log) clear(this.refs.log);

    const status = snapshot.status || "";
    this.snapshotStatus = status;
    if (this.refs.badge) {
      this.refs.badge.dataset.state = "live";
      this.refs.badge.textContent = humanizeEnum(status, "SESSION_STATUS_") || t("session.badge.live");
    }
    this.renderMeta(snapshot, status);

    if (snapshot.summary) {
      this.refs.log?.appendChild(
        el("details", { class: "summary-block" }, [
          el("summary", { text: t("session.summary") }),
          el("pre", { class: "code", text: snapshot.summary }),
        ]),
      );
    }

    const messages = Array.isArray(snapshot.messages) ? snapshot.messages : [];
    if (messages.length === 0) {
      this.refs.log?.appendChild(
        el("p", {
          class: "muted empty-session",
          text: t("session.empty"),
          attrs: { "data-testid": "session-empty" },
        }),
      );
    }
    for (const message of messages) {
      const article = this.ensureMessage(message);
      const blocks = Array.isArray(message.blocks) ? message.blocks : [];
      for (const block of blocks) {
        const type = blockTypeName(block.blockType ?? block.block_type);
        const seq = Number(block.seqIndex ?? block.seq_index ?? 0);
        const element = this.createBlockElement(
          type,
          seq,
          block.content || "",
          block.payloadJson ?? block.payload_json ?? "",
          block.toolCallId ?? block.tool_call_id ?? "",
        );
        this.blockEls.set(blockKey(message.id, seq), element);
        article.querySelector(".message-blocks")?.appendChild(element);
      }
    }
    if (nearBottom) scrollToBottom(this.refs.log);
  }

  renderMeta(snapshot, status) {
    if (!this.refs.meta) return;
    clear(this.refs.meta);
    this.refs.meta.appendChild(
      el("div", { class: "session-meta-grid" }, [
        metaItem(t("session.meta.session"), shortID(snapshot.sessionId || snapshot.session_id, 13)),
        metaItem(
          t("session.meta.status"),
          humanizeEnum(status, "SESSION_STATUS_") || t("session.statusFallback"),
        ),
        metaItem(t("session.meta.spent"), snapshot.spentUsd || snapshot.spent_usd || "—"),
        metaItem(
          t("session.meta.budget"),
          snapshot.maxBudgetUsd || snapshot.max_budget_usd || t("session.meta.unlimited"),
        ),
      ]),
    );
  }

  ensureMessage(message) {
    const id = message.id || `local-${this.messageEls.size + 1}`;
    const existing = this.messageEls.get(id);
    if (existing) return existing;

    const role = humanizeEnum(message.role, "MESSAGE_ROLE_") || t("session.roleFallback");
    const status = humanizeEnum(message.status, "MESSAGE_STATUS_");
    const article = el("article", {
      class: "message",
      dataset: {
        messageId: id,
        role: role.toLowerCase(),
        roleEnum: String(message.role || ""),
        statusEnum: String(message.status || ""),
      },
      attrs: { "data-testid": "session-message" },
    });
    article.appendChild(
      el("div", { class: "message-head" }, [
        el("span", { class: "message-role", text: role }),
        status ? el("span", { class: "badge", text: status }) : null,
        el("time", {
          class: "muted",
          text: formatTime(message.createdAt || message.created_at),
        }),
      ]),
    );
    article.appendChild(el("div", { class: "message-blocks" }));
    this.messageEls.set(id, article);
    this.refs.log?.appendChild(article);
    return article;
  }

  createBlockElement(type, seq, content, payload, toolCallId) {
    const wrapper = el("div", {
      class: `block block-${type}`,
      dataset: { seq: String(seq), blockType: type },
      attrs: { "data-testid": "session-block" },
    });
    const label = blockLabel(type);
    wrapper.appendChild(
      el("div", { class: "block-head" }, [
        el("span", { class: "block-label", text: label }),
        toolCallId ? el("span", { class: "muted", text: shortID(toolCallId, 12) }) : null,
      ]),
    );

    if (type === "thinking") {
      const details = el("details", { class: "thinking", open: true }, [
        el("summary", { text: t("session.thinking") }),
      ]);
      details.appendChild(
        el("pre", { class: "block-content", text: content || "", attrs: { "data-role": "content" } }),
      );
      wrapper.appendChild(details);
    } else {
      wrapper.appendChild(
        el("pre", {
          class: "block-content",
          text: content || "",
          attrs: { "data-role": "content" },
        }),
      );
    }

    if (type === "tool_use" || type === "tool_result") {
      const payloadText = prettyPayload(payload);
      if (payloadText && payloadText !== "{}") {
        wrapper.appendChild(
          el("details", { class: "block-payload" }, [
            el("summary", { text: t("common.payload") }),
            el("pre", {
              class: "code",
              text: payloadText,
              attrs: { "data-role": "payload" },
            }),
          ]),
        );
      }
    }
    return wrapper;
  }

  applyDelta(delta) {
    if (!delta) return;
    const nearBottom = isNearBottom(this.refs.log);
    const messageId = delta.messageId || delta.message_id || "";
    const seq = Number(delta.seqIndex ?? delta.seq_index ?? 0);
    const type = blockTypeName(delta.blockType ?? delta.block_type);
    const key = blockKey(messageId, seq);
    let block = this.blockEls.get(key);

    if (!block) {
      const article = this.ensureMessage({ id: messageId, role: "MESSAGE_ROLE_ASSISTANT" });
      block = this.createBlockElement(
        type,
        seq,
        "",
        delta.payloadJson ?? delta.payload_json ?? "",
        delta.toolCallId ?? delta.tool_call_id ?? "",
      );
      this.blockEls.set(key, block);
      article.querySelector(".message-blocks")?.appendChild(block);
    }

    const contentDelta = delta.contentDelta ?? delta.content_delta ?? "";
    if (contentDelta) {
      const content = block.querySelector('[data-role="content"]');
      if (content) {
        const existing = content.textContent || "";
        // The Hub publishes the assembled block content (cumulative). Replace
        // when the new value extends what is rendered; append genuine deltas.
        if (existing && contentDelta !== existing && contentDelta.startsWith(existing)) {
          content.textContent = contentDelta;
        } else if (contentDelta !== existing) {
          content.textContent = existing + contentDelta;
        }
        block.classList.add("has-content");
      }
    }

    const payload = delta.payloadJson ?? delta.payload_json ?? "";
    if (payload) {
      const payloadNode = block.querySelector('[data-role="payload"]');
      if (payloadNode) payloadNode.textContent = prettyPayload(payload);
    }
    if (delta.isFinal || delta.is_final) block.classList.add("is-final");
    if (nearBottom) scrollToBottom(this.refs.log);
  }

  applyStatusChange(change) {
    if (!change) return;
    const next = change.newStatus ?? change.new_status;
    const label = humanizeEnum(next, "SESSION_STATUS_");
    if (this.refs.badge && label) {
      this.refs.badge.dataset.state = "live";
      this.refs.badge.textContent = label;
    }
    if (label) this.showToast(t("session.toast.status", { status: label }));
  }
}

function blockKey(messageId, seq) {
  return `${messageId || "unknown"}:${seq}`;
}

function cursorSeq(cursor) {
  const seq = Number(String(cursor || "").split(":")[0]);
  return Number.isFinite(seq) ? seq : -1;
}

function compareCursor(a, b) {
  const sa = cursorSeq(a);
  const sb = cursorSeq(b);
  if (sa !== sb) return sa - sb;
  return String(a).localeCompare(String(b));
}

function blockTypeName(value) {
  if (typeof value === "number") return BLOCK_TYPES[value] || "text";
  const raw = String(value || "text");
  const stripped = raw.replace(/^BLOCK_TYPE_/, "").toLowerCase();
  return BLOCK_TYPES.includes(stripped) ? stripped : "text";
}

function blockLabel(type) {
  const enumValue = `BLOCK_TYPE_${String(type || "").toUpperCase()}`;
  return enumLabel(enumValue) || t("session.block.fallback");
}

function prettyPayload(payload) {
  if (!payload) return "";
  if (typeof payload === "object") {
    try {
      return JSON.stringify(payload, null, 2);
    } catch {
      return "";
    }
  }
  try {
    return JSON.stringify(JSON.parse(payload), null, 2);
  } catch {
    return String(payload);
  }
}

function metaItem(label, value) {
  return el("div", { class: "meta-item" }, [
    el("dt", { text: label }),
    el("dd", { text: value || "—" }),
  ]);
}

function isNearBottom(node) {
  if (!node) return true;
  return node.scrollHeight - node.scrollTop - node.clientHeight < 160;
}

function scrollToBottom(node) {
  if (!node) return;
  node.scrollTop = node.scrollHeight;
}

export function extractSessionId(raw) {
  const text = String(raw || "").trim();
  if (!text) return "";
  if (isUUID(text)) return text;
  const matches = text.match(
    /[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}/gi,
  );
  return matches && matches.length ? matches[matches.length - 1] : "";
}
