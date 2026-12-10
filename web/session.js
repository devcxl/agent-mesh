// Read-only live session viewer backed by the Hub SSE endpoint.
// Renders text/thinking/tool blocks and reconnects with Last-Event-ID resume.

import { getAccessToken, refreshAccessToken } from "./api.js";
import { clear, el, formatTime, humanizeEnum, isUUID, shortID } from "./dom.js";
import { SessionStream } from "./sse.js";

const BLOCK_TYPES = ["", "text", "thinking", "tool_use", "tool_result", "attachment"];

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

    this.refs.form?.addEventListener("submit", (event) => {
      event.preventDefault();
      const raw = this.refs.input?.value || "";
      const sessionId = extractSessionId(raw);
      if (!sessionId) {
        this.showToast("Enter a valid session UUID or session link.", "error");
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
      this.showToast("Enter a valid session UUID or session link.", "error");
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

  showIdle() {
    this.stop();
    this.messageEls.clear();
    this.blockEls.clear();
    this.errorNotified = false;
    if (this.refs.log) {
      clear(this.refs.log);
      this.refs.log.appendChild(
        el("div", { class: "state-card" }, [
          el("p", { class: "state-title", text: "No live session" }),
          el("p", {
            class: "muted",
            text: "Paste a session UUID or open a task with an active session. The viewer is read-only.",
          }),
        ]),
      );
    }
    if (this.refs.meta) clear(this.refs.meta);
    if (this.refs.badge) {
      this.refs.badge.dataset.state = "disconnected";
      this.refs.badge.textContent = "Offline";
    }
    if (this.refs.statusText) this.refs.statusText.textContent = "No session selected";
    if (this.refs.input) this.refs.input.value = "";
  }

  resetLog() {
    this.messageEls.clear();
    this.blockEls.clear();
    this.errorNotified = false;
    this.lastCursor = "";
    if (this.refs.log) clear(this.refs.log);
    if (this.refs.meta) clear(this.refs.meta);
    if (this.refs.badge) {
      this.refs.badge.dataset.state = "connecting";
      this.refs.badge.textContent = "Connecting";
    }
    if (this.refs.statusText) {
      this.refs.statusText.textContent = this.sessionId
        ? `Session ${shortID(this.sessionId, 13)}`
        : "No session selected";
    }
    if (this.refs.input && this.sessionId) this.refs.input.value = this.sessionId;
    if (this.refs.log) {
      this.refs.log.appendChild(
        el("div", { class: "state-card" }, [
          el("p", { class: "state-title", text: "Connecting to the session…" }),
          el("p", {
            class: "muted",
            text: "The Hub will send a snapshot, then live text, thinking, and tool blocks.",
          }),
        ]),
      );
    }
  }

  setStatus(status) {
    const labels = {
      connecting: "Connecting",
      live: "Live",
      reconnecting: "Reconnecting",
      disconnected: "Offline",
    };
    const label = labels[status] || status;
    if (this.refs.badge) {
      this.refs.badge.dataset.state = status;
      this.refs.badge.textContent = label;
    }
    if (status === "live") this.errorNotified = false;
  }

  handleStreamError(err) {
    if (!this.errorNotified) {
      this.errorNotified = true;
      const message = err && err.message ? err.message : "Live stream interrupted.";
      this.showToast(`${message} Retrying automatically…`, "warn");
    }
    if (this.refs.statusText) {
      this.refs.statusText.textContent = this.sessionId
        ? `Session ${shortID(this.sessionId, 13)}`
        : "No session selected";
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
          this.showToast("The agent is waiting for approval.", "warn");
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
        this.showToast("The agent is waiting for approval.", "warn");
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
    if (this.refs.badge) {
      this.refs.badge.dataset.state = "live";
      this.refs.badge.textContent = humanizeEnum(status, "SESSION_STATUS_") || "Live";
    }
    this.renderMeta(snapshot, status);

    if (snapshot.summary) {
      this.refs.log?.appendChild(
        el("details", { class: "summary-block" }, [
          el("summary", { text: "Compacted conversation summary" }),
          el("pre", { class: "code", text: snapshot.summary }),
        ]),
      );
    }

    const messages = Array.isArray(snapshot.messages) ? snapshot.messages : [];
    if (messages.length === 0) {
      this.refs.log?.appendChild(
        el("p", { class: "muted empty-session", text: "No messages in this session yet." }),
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
        metaItem("Session", shortID(snapshot.sessionId || snapshot.session_id, 13)),
        metaItem("Status", humanizeEnum(status, "SESSION_STATUS_") || "Unknown"),
        metaItem("Spent", snapshot.spentUsd || snapshot.spent_usd || "—"),
        metaItem(
          "Budget",
          snapshot.maxBudgetUsd || snapshot.max_budget_usd || "unlimited",
        ),
      ]),
    );
  }

  ensureMessage(message) {
    const id = message.id || `local-${this.messageEls.size + 1}`;
    const existing = this.messageEls.get(id);
    if (existing) return existing;

    const role = humanizeEnum(message.role, "MESSAGE_ROLE_") || "Message";
    const status = humanizeEnum(message.status, "MESSAGE_STATUS_");
    const article = el("article", {
      class: "message",
      dataset: { messageId: id, role: role.toLowerCase() },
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
        el("summary", { text: "Reasoning" }),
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
            el("summary", { text: "Payload" }),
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
    if (label) this.showToast(`Session status: ${label}`);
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
  const labels = {
    text: "Text",
    thinking: "Thinking",
    tool_use: "Tool call",
    tool_result: "Tool result",
    attachment: "Attachment",
  };
  return labels[type] || "Block";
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
