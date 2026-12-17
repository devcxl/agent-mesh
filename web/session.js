// Session transcript renderer.
//
// Renders the authoritative SSE snapshot, streams block deltas, and pages older
// history through HubControlService/ListMessages. The SessionsView owns the
// list; this module owns one open transcript.

import { describeError, getAccessToken, refreshAccessToken } from "./api.js";
import { clear, el, formatTime, humanizeEnum, isUUID, shortID } from "./dom.js";
import { enumLabel, t } from "./i18n/index.js";
import { SessionComposer } from "./session-composer.js";
import {
  attachmentLink,
  attachmentMeta,
  attachmentMetaLabel,
  blockKey,
  blockLabel,
  blockTypeName,
  compareCursor,
  extractSessionId,
  extractToolName,
  isNearBottom,
  isTerminalSessionStatus,
  normalizeMessageRole,
  normalizeSessionStatus,
  prettyPayload,
  renderMarkdownInto,
  scrollToBottom,
  statusLabelsAsState,
  updateBlockContent,
} from "./session-format.js";
import { SessionStream } from "./sse.js";
import { loadInitialHistory, loadOlder, renderHistoryButton } from "./session-history.js";

const STATUS_LABELS = {
  connecting: "session.badge.connecting",
  live: "session.badge.live",
  reconnecting: "session.badge.reconnecting",
  disconnected: "session.badge.offline",
};

// A checkpoint restore is announced by a status event whose previous and new
// status are equal, and the Hub publishes it before the initiator's RPC reply.
// The peer event and the explicit reload are therefore both delivered; the
// second one within this window reuses the stream the first one opened instead
// of resubscribing again. A later restore to the same head still reloads.
const RESTORE_DEDUPE_MS = 15000;

export class SessionTranscript {
  constructor(options = {}) {
    this.showToast = options.showToast || (() => {});
    this.onApprovalRequired = options.onApprovalRequired || (() => {});
    this.onOpenInbox = options.onOpenInbox || (() => {});
    this.onSessionOpened = options.onSessionOpened || (() => {});
    this.onSessionClosed = options.onSessionClosed || (() => {});
    this.refs = {
      log: document.getElementById("session-log"),
      scroll: document.getElementById("session-scroll"),
      title: document.getElementById("session-title"),
      statusText: document.getElementById("session-status-text"),
      badge: document.getElementById("session-status-badge"),
      dot: document.getElementById("session-status-dot"),
      footDot: document.getElementById("transcript-foot-dot"),
    };

    this.stream = null;
    this.sessionId = "";
    this.workspaceId = "";
    this.title = "";
    this.snapshotStatus = "";
    this.sessionStatus = "";
    this.transportStatus = "disconnected";
    this.messageEls = new Map();
    this.blockEls = new Map();
    this.lastCursor = "";
    this.headMessageId = "";
    this.earliestId = "";
    this.historyExhausted = false;
    this.historyLoading = false;
    this.historyButton = null;
    this.snapshotRendered = false;
    this.errorNotified = false;
    this.compactedUpTo = "";
    // viewEpoch invalidates stream callbacks and in-flight pages captured by a
    // superseded transcript view; historyToken additionally resets pagination
    // whenever the branch base changes (snapshot, reload, open).
    this.viewEpoch = 0;
    this.historyToken = 0;
    this.reloadInFlight = false;
    this.pendingRestore = null;
    this.composer = new SessionComposer(this, {
      showToast: this.showToast,
      onOpenInbox: this.onOpenInbox,
    });
  }

  copyText(text) {
    if (!navigator.clipboard?.writeText) {
      this.showToast(t("error.clipboard"), "error");
      return;
    }
    navigator.clipboard
      .writeText(String(text || ""))
      .then(() => this.showToast(t("toast.copied")))
      .catch((err) => this.showToast(describeError(err), "error"));
  }

  // open connects a session and starts both the live stream and a first
  // ListMessages page, so history is visible even before the snapshot arrives.
  open(sessionId, workspaceId, meta = {}) {
    const id = String(sessionId || "").trim();
    if (!isUUID(id)) {
      this.showToast(t("session.error.invalidId"), "error");
      return false;
    }
    if (this.sessionId !== id) this.stop();
    // Bump the epoch before resetting so queued events, snapshots and pages for
    // the previous view cannot render into the new one.
    this.viewEpoch += 1;
    this.sessionId = id;
    this.workspaceId = workspaceId || "";
    this.title = String(meta.title || "");
    this.snapshotStatus = "";
    this.sessionStatus = normalizeSessionStatus(meta.status);
    this.composer.open();
    this.lastCursor = "";
    this.headMessageId = "";
    this.earliestId = "";
    this.historyExhausted = false;
    this.historyLoading = false;
    this.snapshotRendered = false;
    this.errorNotified = false;
    this.compactedUpTo = "";
    this.pendingRestore = null;
    this.resetLog();
    this.renderComposer();
    this.renderConnecting();
    this.onSessionOpened(id);
    this.connectStream();
    this.loadInitialHistory();
    return true;
  }

  connectStream() {
    // Each subscription gets its own epoch. Callbacks from a superseded stream
    // are dropped, so a late snapshot cannot override the current view.
    const epoch = (this.viewEpoch += 1);
    this.stream?.stop();
    this.stream = new SessionStream({
      sessionId: this.sessionId,
      workspaceId: this.workspaceId,
      getToken: getAccessToken,
      onEvent: (event) => {
        if (epoch !== this.viewEpoch) return;
        this.handleEvent(event);
      },
      onStatus: (status) => {
        if (epoch !== this.viewEpoch) return;
        this.setStatus(status);
      },
      onError: (err) => {
        if (epoch !== this.viewEpoch) return;
        this.handleStreamError(err);
      },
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
    this.title = "";
    this.sessionStatus = "";
    this.composer.reset();
    this.showIdle();
  }

  setTitle(title) {
    this.title = String(title || "");
    this.renderChrome();
  }

  showIdle() {
    this.viewEpoch += 1;
    this.stop();
    this.sessionId = "";
    this.title = "";
    this.snapshotStatus = "";
    this.sessionStatus = "";
    this.transportStatus = "disconnected";
    this.messageEls.clear();
    this.blockEls.clear();
    this.lastCursor = "";
    this.headMessageId = "";
    this.earliestId = "";
    this.historyButton = null;
    this.historyExhausted = false;
    this.historyLoading = false;
    this.snapshotRendered = false;
    this.compactedUpTo = "";
    this.pendingRestore = null;
    this.composer.reset();
    this.renderChrome();
    if (!this.refs.log) return;
    clear(this.refs.log);

    const form = el("form", {
      class: "session-follow-form",
      attrs: { id: "session-form", "data-testid": "session-form", novalidate: "novalidate" },
      onSubmit: (event) => {
        event.preventDefault();
        const raw = this.inputValue();
        const id = extractSessionId(raw);
        if (!id) {
          this.showToast(t("session.error.invalidId"), "error");
          return;
        }
        this.onSessionOpened(id);
        this.open(id, this.workspaceId);
      },
    });
    form.appendChild(
      el("input", {
        class: "input",
        type: "text",
        id: "session-id-input",
        inputmode: "text",
        autocomplete: "off",
        spellcheck: false,
        placeholder: t("session.input.placeholder"),
        attrs: {
          "data-testid": "session-input",
          "aria-label": t("session.input.label"),
        },
      }),
    );
    form.appendChild(
      el("button", {
        class: "btn btn--primary",
        type: "submit",
        text: t("sessions.followAction"),
        attrs: { id: "session-connect", "data-testid": "session-connect" },
      }),
    );

    this.refs.log.appendChild(
      el(
        "div",
        { class: "state", attrs: { "data-testid": "session-state" } },
        [
          el("span", { class: "state-mark", attrs: { "aria-hidden": "true" } }, [
            el("svg", { width: 16, height: 16, attrs: { "aria-hidden": "true" } }, [
              el("use", { attrs: { href: "#i-session" } }),
            ]),
          ]),
          el("p", { class: "state-title", text: t("sessions.noSelectionTitle") }),
          el("p", { class: "state-desc", text: t("sessions.noSelectionBody") }),
          form,
        ],
      ),
    );
  }

  inputValue() {
    return document.getElementById("session-id-input")?.value || "";
  }

  // currentHeadMessageId is the newest message the transcript has applied. The
  // checkpoint form uses it so a created checkpoint points at real content.
  currentHeadMessageId() {
    return this.headMessageId;
  }

  // Delegators keep the composer implementation in session-composer.js while the
  // transcript (and SessionsView) keep a stable surface.
  renderComposer() {
    this.composer.render();
  }

  setSessionStatus(value) {
    this.composer.setStatus(value);
  }

  closeSession(options = {}) {
    return this.composer.close(options);
  }

  resetLog() {
    this.messageEls.clear();
    this.blockEls.clear();
    this.headMessageId = "";
    this.earliestId = "";
    this.historyExhausted = false;
    this.historyLoading = false;
    this.historyButton = null;
    this.snapshotRendered = false;
    this.errorNotified = false;
    this.compactedUpTo = "";
    // Pagination belongs to one branch base; a reset invalidates it.
    this.historyToken += 1;
    if (this.refs.log) clear(this.refs.log);
  }

  // reloadTranscript drops the current view and resubscribes without a cursor,
  // so the Hub answers with an authoritative snapshot. Reconnects, turn
  // boundaries, checkpoint restores and failed appends use this path: resuming
  // from a cursor whose base messages are no longer held replays deltas into a
  // blank panel (the beta.8 regression that removed this method).
  reloadTranscript(options = {}) {
    if (!this.sessionId) return false;
    if (this.reloadInFlight) return false;
    this.reloadInFlight = true;
    try {
      this.lastCursor = "";
      if (!options.preserveView) {
        this.resetLog();
        this.renderConnecting();
      }
      this.connectStream();
      if (!options.preserveView) {
        this.loadInitialHistory();
      }
      return true;
    } finally {
      this.reloadInFlight = false;
    }
  }

  // reloadForRestore reloads after a checkpoint restore. The Hub publishes the
  // checkpoint_restored event before the initiator's RPC reply, so the peer
  // event and the explicit reload both arrive: the second one is absorbed
  // instead of opening another stream.
  reloadForRestore(head, eventId) {
    const restoreHead = String(head || "");
    const restoreEvent = String(eventId || "");
    const pending = this.pendingRestore;
    if (pending && Date.now() - pending.at < RESTORE_DEDUPE_MS) {
      if (restoreEvent && pending.eventId === restoreEvent) return false;
      if (restoreHead && pending.head === restoreHead) {
        if (restoreEvent) pending.eventId = restoreEvent;
        return false;
      }
    }
    if (!this.reloadTranscript()) return false;
    this.pendingRestore = { head: restoreHead, eventId: restoreEvent, at: Date.now() };
    return true;
  }

  renderConnecting() {
    if (!this.refs.log) return;
    clear(this.refs.log);
    this.refs.log.appendChild(
      el("div", { class: "state", attrs: { "data-testid": "session-connecting" } }, [
        el("p", { class: "state-title", text: t("session.connecting.title") }),
        el("p", { class: "state-desc", text: t("session.connecting.body") }),
      ]),
    );
    this.transportStatus = "connecting";
    this.renderChrome();
  }

  renderChrome() {
    const id = this.sessionId;
    if (this.refs.title) {
      this.refs.title.textContent = id
        ? this.title || t("sessions.fallbackTitle", { id: shortID(id, 8) })
        : t("sessions.title");
    }
    if (this.refs.statusText) {
      this.refs.statusText.textContent = id
        ? t("session.status.session", { id: shortID(id, 13) })
        : t("session.status.none");
    }
    const status = id ? this.transportStatus : "disconnected";
    const badge = this.refs.badge;
    if (badge) {
      // A snapshot status is more meaningful than the transport badge: once the
      // session state is known the chip keeps showing it, even while the stream
      // reconnects.
      const sessionLabel = id && this.snapshotStatus
        ? humanizeEnum(this.snapshotStatus, "SESSION_STATUS_")
        : "";
      badge.dataset.state = sessionLabel
        ? statusLabelsAsState(this.snapshotStatus, status)
        : status;
      badge.textContent = sessionLabel || (STATUS_LABELS[status] ? t(STATUS_LABELS[status]) : status);
    }
    const dotClass = status === "live" ? "is-running is-live" : status === "disconnected" ? "is-idle" : "is-waiting is-live";
    for (const node of [this.refs.dot, this.refs.footDot]) {
      if (!node) continue;
      node.className = `dot ${dotClass}`;
    }
  }

  setStatus(status) {
    const previous = this.transportStatus;
    this.transportStatus = status || "disconnected";
    if (this.transportStatus === "live") this.errorNotified = false;
    this.renderChrome();
    // After an interrupted stream, resubscribe from scratch so the snapshot
    // fills any turn that finished while this tab was disconnected. The new
    // stream is connecting at this point, so this reload happens once per
    // reconnect rather than looping.
    if (this.transportStatus === "live" && previous === "reconnecting" && this.sessionId) {
      this.reloadTranscript();
    }
    this.renderComposer();
  }

  handleStreamError(err) {
    if (!this.errorNotified) {
      this.errorNotified = true;
      const message = describeError(err) || t("session.stream.interrupted");
      this.showToast(t("session.stream.retrying", { message }), "warn");
    }
    this.renderChrome();
  }

  handleEvent(event) {
    const payload = event.payload;
    const cursor = event.eventId || (event.envelope && event.envelope.id) || "";
    const kind = event.kind;
    if (kind === "snapshot") {
      if (cursor) this.lastCursor = cursor;
      this.renderSnapshot(payload);
      return;
    }
    if (cursor) {
      if (this.lastCursor && compareCursor(cursor, this.lastCursor) <= 0) return;
      this.lastCursor = cursor;
    }
    switch (kind) {
      case "delta":
        if (payload && payload.type === "status_changed") {
          this.applyStatusChange(payload, { eventId: cursor });
        } else if (payload && payload.type === "approval_required") {
          this.showToast(t("session.toast.approvalRequired"), "warn");
          this.onApprovalRequired();
        } else this.applyDelta(payload);
        break;
      case "status_changed":
        this.applyStatusChange(payload, { eventId: cursor });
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
    const nearBottom = isNearBottom(this.refs.scroll);
    this.messageEls.clear();
    this.blockEls.clear();
    if (this.refs.log) clear(this.refs.log);
    this.snapshotRendered = true;
    // A snapshot is a fresh branch base: pages fetched against the previous
    // transcript no longer apply.
    this.historyButton = null;
    this.historyExhausted = false;
    this.historyLoading = false;
    this.historyToken += 1;

    const status = snapshot.status || "";
    this.snapshotStatus = status;
    this.composer.setStatus(status);
    this.headMessageId = snapshot.headMessageId || snapshot.head_message_id || "";
    // The summary and the compaction boundary come from the snapshot, so a
    // restore or reconnect cannot leave a stale summary on screen.
    this.compactedUpTo =
      snapshot.compactedUpToMessageId || snapshot.compacted_up_to_message_id || "";
    this.renderChrome();

    if (snapshot.summary) {
      this.refs.log?.appendChild(
        el("details", { class: "summary-block block-payload" }, [
          el("summary", { text: t("session.summary") }),
          el("pre", { class: "code", text: snapshot.summary }),
        ]),
      );
    }
    if (this.compactedUpTo) {
      this.refs.log?.appendChild(
        el("p", {
          class: "muted compacted-note",
          text: t("session.compacted"),
          attrs: { "data-testid": "session-compacted-boundary" },
        }),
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
    } else if (messages[0]?.id) {
      this.earliestId = messages[0].id;
    }
    for (const message of messages) {
      const article = this.ensureMessage(message);
      for (const block of message.blocks || []) this.ensureBlock(article, message, block);
    }
    this.renderHistoryButton();
    if (nearBottom) scrollToBottom(this.refs.scroll);
  }

  renderHistoryButton() {
    renderHistoryButton(this);
  }

  async loadInitialHistory() {
    await loadInitialHistory(this);
  }

  async loadOlder() {
    await loadOlder(this);
  }

  ensureMessage(message, options = {}) {
    const id = message.id || `local-${this.messageEls.size + 1}`;
    const existing = this.messageEls.get(id);
    if (existing) return existing;

    const roleEnum = normalizeMessageRole(message.role) || String(message.role || "");
    const role = humanizeEnum(roleEnum, "MESSAGE_ROLE_") || t("session.roleFallback");
    const status = humanizeEnum(message.status, "MESSAGE_STATUS_");
    const article = el("article", {
      class: "msg",
      dataset: {
        messageId: id,
        role: role.toLowerCase(),
        roleEnum,
        statusEnum: String(message.status || ""),
      },
      attrs: { "data-testid": "session-message" },
    });
    article.appendChild(
      el("div", { class: "msg-gutter" }, [
        el("span", { class: "msg-role", text: role }),
        el("span", { class: "msg-time", text: formatTime(message.createdAt || message.created_at) }),
      ]),
    );
    const body = el("div", { class: "msg-body" });
    if (status) body.appendChild(el("span", { class: "message-status", text: status }));
    body.appendChild(el("div", { class: "message-blocks" }));
    article.appendChild(body);
    this.messageEls.set(id, article);
    if (options.attach !== false) this.refs.log?.appendChild(article);
    return article;
  }

  ensureBlock(article, message, block, options = {}) {
    const type = blockTypeName(block.blockType ?? block.block_type);
    const seq = Number(block.seqIndex ?? block.seq_index ?? 0);
    const key = blockKey(message.id || article.dataset.messageId, seq);
    const existing = this.blockEls.get(key);
    if (existing) {
      updateBlockContent(
        existing,
        block.content || "",
        block.payloadJson ?? block.payload_json ?? "",
        (text) => this.copyText(text),
      );
      return existing;
    }
    const element = this.createBlockElement(
      type,
      seq,
      block.content || "",
      block.payloadJson ?? block.payload_json ?? "",
      block.toolCallId ?? block.tool_call_id ?? "",
      block.attachmentId ?? block.attachment_id ?? "",
    );
    this.blockEls.set(key, element);
    const container = article.querySelector(".message-blocks");
    if (options.attach === false && container) container.appendChild(element);
    else container?.appendChild(element);
    return element;
  }

  createBlockElement(type, seq, content, payload, toolCallId, attachmentId) {
    const wrapper = el("div", {
      class: `block block-${type}`,
      dataset: { seq: String(seq), blockType: type },
      attrs: { "data-testid": "session-block" },
    });

    if (type === "attachment") {
      const meta = attachmentMeta(payload);
      const link = meta.downloadUrl || attachmentLink(payload);
      const node = el("div", { class: "block-attachment" }, [
        el("svg", { width: 15, height: 15, class: "muted", attrs: { "aria-hidden": "true" } }, [
          el("use", { attrs: { href: "#i-paperclip" } }),
        ]),
      ]);
      const name = meta.filename || attachmentId || content || t("sessions.attachment");
      wrapper.dataset.filename = name;
      if (meta.sizeBytes) wrapper.dataset.sizeBytes = String(meta.sizeBytes);
      if (meta.mimeType) wrapper.dataset.mimeType = meta.mimeType;
      if (link) {
        node.appendChild(
          el("a", {
            href: link,
            text: name,
            attrs: {
              target: "_blank",
              rel: "noopener noreferrer",
              "data-role": "content",
              "aria-label": t("session.attachment.download", { name }),
            },
          }),
        );
      } else {
        node.appendChild(
          el("span", { class: "attach-name", text: name, attrs: { "data-role": "content" } }),
        );
      }
      const metaLabel = attachmentMetaLabel(meta);
      if (metaLabel) {
        node.appendChild(
          el("span", {
            class: "attach-meta",
            text: metaLabel,
            attrs: { "data-role": "attachment-meta", "data-testid": "session-attachment-meta" },
          }),
        );
      }
      wrapper.appendChild(node);
      if (link && String(meta.mimeType || "").startsWith("image/")) {
        wrapper.appendChild(
          el("a", {
            href: link,
            class: "block-image-link",
            attrs: { target: "_blank", rel: "noopener noreferrer" },
          }, [
            el("img", {
              class: "block-image-preview",
              attrs: { src: link, alt: name, loading: "lazy" },
            }),
          ]),
        );
      }
      return wrapper;
    }

    const toolName = (type === "tool_use" || type === "tool_result") ? extractToolName(payload) : "";
    const label = toolName ? `${blockLabel(type)} · ${toolName}` : blockLabel(type);
    if (type === "thinking") {
      const details = el("details", { class: "thinking-details" }, [
        el("summary", { class: "block-label", text: label }),
        el("div", { class: "block-content", text: content || "", attrs: { "data-role": "content" } }),
      ]);
      wrapper.appendChild(details);
      return wrapper;
    }

    wrapper.appendChild(
      el("div", { class: "block-head" }, [
        el("span", { class: "block-label", text: label }),
        toolCallId ? el("span", { class: "muted mono", text: shortID(toolCallId, 12) }) : null,
        type === "text" && content
          ? el("button", {
              class: "btn-link md-copy-btn",
              type: "button",
              text: t("common.copy"),
              onClick: () => this.copyText(wrapper.dataset.rawText || content),
            })
          : null,
      ]),
    );

    if (type === "text") {
      const contentNode = el("div", {
        class: "block-content md-body",
        attrs: { "data-role": "content" },
      });
      if (content) {
        wrapper.dataset.rawText = content;
        renderMarkdownInto(contentNode, content, (text) => this.copyText(text));
      }
      wrapper.appendChild(contentNode);
    } else {
      const contentNode = el("pre", {
        class: "block-content",
        text: content || "",
        attrs: { "data-role": "content" },
      });
      wrapper.appendChild(contentNode);
    }

    if (type === "tool_use" || type === "tool_result") {
      const payloadText = prettyPayload(payload);
      if (payloadText && payloadText !== "{}") {
        wrapper.appendChild(
          el("details", { class: "block-payload" }, [
            el("summary", { text: t("common.payload") }),
            el("pre", { class: "code", text: payloadText, attrs: { "data-role": "payload" } }),
          ]),
        );
      }
    }
    return wrapper;
  }

  applyDelta(delta) {
    if (!delta) return;
    const nearBottom = isNearBottom(this.refs.scroll);
    const messageId = delta.messageId || delta.message_id || "";
    if (messageId) this.headMessageId = messageId;
    const role = normalizeMessageRole(delta.role) || "MESSAGE_ROLE_ASSISTANT";
    const seq = Number(delta.seqIndex ?? delta.seq_index ?? 0);
    const type = blockTypeName(delta.blockType ?? delta.block_type);
    const key = blockKey(messageId, seq);
    let block = this.blockEls.get(key);

    // A user delta that arrives before the AppendUserMessage response adopts the
    // optimistic article, so the transcript never renders the message twice.
    const pending = this.composer.pending();
    if (role === "MESSAGE_ROLE_USER" && messageId && pending && !pending.messageId) {
      this.composer.adoptPendingMessage(messageId);
    }

    if (!block) {
      const article = this.ensureMessage({ id: messageId, role });
      block = this.createBlockElement(
        type,
        seq,
        "",
        delta.payloadJson ?? delta.payload_json ?? "",
        delta.toolCallId ?? delta.tool_call_id ?? "",
        delta.attachmentId ?? delta.attachment_id ?? "",
      );
      this.blockEls.set(key, block);
      article.querySelector(".message-blocks")?.appendChild(block);
    }

    const contentDelta = delta.contentDelta ?? delta.content_delta ?? "";
    if (contentDelta) {
      const content = block.querySelector('[data-role="content"]');
      if (content) {
        const existing = block.dataset.rawText || content.textContent || "";
        let nextText = existing;
        if (existing && contentDelta !== existing && contentDelta.startsWith(existing)) {
          nextText = contentDelta;
        } else if (contentDelta !== existing) {
          nextText = existing + contentDelta;
        }
        block.dataset.rawText = nextText;
        if (type === "text" && (delta.isFinal || delta.is_final)) {
          renderMarkdownInto(content, nextText, (text) => this.copyText(text));
        } else {
          content.textContent = nextText;
        }
        block.classList.add("has-content");
      }
    }
    const payload = delta.payloadJson ?? delta.payload_json ?? "";
    if (payload) {
      updateBlockContent(block, "", payload, (text) => this.copyText(text));
    }
    if (delta.isFinal || delta.is_final) {
      block.classList.add("is-final");
      if (type === "text" && block.dataset.rawText) {
        const content = block.querySelector('[data-role="content"]');
        if (content) renderMarkdownInto(content, block.dataset.rawText, (text) => this.copyText(text));
      }
    }
    if (nearBottom) scrollToBottom(this.refs.scroll);
  }

  applyStatusChange(change, options = {}) {
    if (!change) return;
    const next = change.newStatus ?? change.new_status;
    const reason = String(change.reason || "");
    const head = change.headMessageId || change.head_message_id || "";
    const previous = normalizeSessionStatus(this.sessionStatus);
    if (head) this.headMessageId = head;
    this.snapshotStatus = next;
    this.composer.setStatus(next);
    this.renderChrome();
    const normalized = normalizeSessionStatus(next);
    const changed = Boolean(normalized) && normalized !== previous;
    const label = humanizeEnum(next, "SESSION_STATUS_");
    if (changed && label) this.showToast(t("session.toast.status", { status: label }));
    // A checkpoint restore rewrites the branch head while the status enum stays
    // the same, so equality is the wrong signal: the old branch must go.
    if (reason === "checkpoint_restored") {
      this.reloadForRestore(head, options.eventId || "");
      this.renderComposer();
      return;
    }
    // A turn boundary or terminal transition changes the transcript; resubscribe
    // for an authoritative snapshot instead of relying on deltas alone.
    if (
      changed &&
      !this.composer.isSending() &&
      (normalized === "WAITING_INPUT" || isTerminalSessionStatus(normalized))
    ) {
      this.reloadTranscript({ preserveView: true });
    }
  }

  // refresh re-localizes chrome and static block labels without dropping the
  // live stream or the loaded history.
  refresh() {
    this.renderChrome();
    for (const block of this.refs.log?.querySelectorAll("[data-block-type]") || []) {
      const label = block.querySelector(".block-label");
      if (label) label.textContent = blockLabel(block.dataset.blockType);
      const payloadSummary = block.querySelector("details.block-payload > summary");
      if (payloadSummary) payloadSummary.textContent = t("common.payload");
    }
    const summary = this.refs.log?.querySelector("details.summary-block > summary");
    if (summary) summary.textContent = t("session.summary");
    const compacted = this.refs.log?.querySelector('[data-testid="session-compacted-boundary"]');
    if (compacted) compacted.textContent = t("session.compacted");
    for (const message of this.refs.log?.querySelectorAll("[data-message-id]") || []) {
      const role = message.querySelector(".msg-role");
      if (role) role.textContent = enumLabel(message.dataset.roleEnum) || t("session.roleFallback");
      const status = message.querySelector(".message-status");
      if (status) status.textContent = enumLabel(message.dataset.statusEnum) || "";
    }
    if (this.historyButton) this.renderHistoryButton();
    this.renderComposer();
    if (!this.sessionId) this.showIdle();
  }
}
