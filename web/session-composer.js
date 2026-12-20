// Multi-turn composer: follow-up text, attachment upload chips, optimistic send,
// and idle-session close. The transcript owns the DOM log and message maps; this
// module owns the footer form, its state, and the public AppendUserMessage /
// CloseSession calls.

import { ConnectError, describeError, newIdempotencyKey } from "./api.js";
import { clear, el } from "./dom.js";
import { AttachmentUploader } from "./file-upload.js";
import { formatBytes } from "./file-transfer.js";
import { t } from "./i18n/index.js";
import { appendUserMessage, closeSession } from "./session-api.js";
import { normalizeSessionStatus } from "./session-format.js";

const MAX_ATTACHMENT_BYTES = 20 * 1024 * 1024;
const SUPPORTED_ATTACHMENT_TYPES = new Set([
  "image/png",
  "image/jpeg",
  "image/gif",
  "image/webp",
  "application/pdf",
]);

export class SessionComposer {
  constructor(transcript, options = {}) {
    this.transcript = transcript;
    this.showToast = options.showToast || (() => {});
    this.onOpenInbox = options.onOpenInbox || (() => {});
    this.refs = {
      hint: document.getElementById("composer-hint"),
      status: document.getElementById("composer-status"),
      attachments: document.getElementById("composer-attachments"),
      uploads: document.getElementById("composer-uploads"),
      textarea: document.getElementById("composer-textarea"),
      send: document.getElementById("composer-send"),
      attach: document.getElementById("composer-attach"),
      fileInput: document.getElementById("composer-file-input"),
      close: document.getElementById("session-close"),
      reviewApproval: document.getElementById("session-review-approval"),
      cancelQueued: document.getElementById("session-cancel-queued"),
    };

    this.pendingAppend = null;
    this.retryAppend = null;
    this.pendingTurn = false;
    this.sending = false;
    this.closing = false;
    this.uploading = 0;
    this.attachments = [];
    this.statusLine = "";
    this.errorLine = "";
    this.uploader = new AttachmentUploader({
      getWorkspaceId: () => this.transcript.workspaceId,
      getSessionId: () => this.transcript.sessionId,
      showToast: this.showToast,
      progress: this.refs.uploads,
      input: this.refs.fileInput,
      onUploaded: (file, attachmentId) => this.handleUploaded(file, attachmentId),
    });
    this.bind();
    this.render();
  }

  bind() {
    if (!this.refs.textarea || this.refs.textarea.dataset.bound === "1") return;
    this.refs.textarea.dataset.bound = "1";
    this.refs.textarea.addEventListener("input", () => {
      this.autoResizeTextarea();
      this.render();
    });
    this.refs.textarea.addEventListener("paste", (event) => {
      const items = [...(event.clipboardData?.items || [])];
      const files = items
        .filter((item) => item.kind === "file")
        .map((item) => item.getAsFile())
        .filter(Boolean);
      if (files.length > 0 && this.state().enabled) {
        event.preventDefault();
        this.handleFiles(files);
      }
    });
    this.refs.textarea.addEventListener("dragover", (event) => {
      if (this.state().enabled && event.dataTransfer?.types?.includes("Files")) {
        event.preventDefault();
      }
    });
    this.refs.textarea.addEventListener("drop", (event) => {
      const files = [...(event.dataTransfer?.files || [])];
      if (files.length > 0 && this.state().enabled) {
        event.preventDefault();
        this.handleFiles(files);
      }
    });
    this.refs.textarea.addEventListener("keydown", (event) => {
      if (event.key !== "Enter" || event.shiftKey || event.isComposing) return;
      event.preventDefault();
      this.send();
    });
    this.refs.send?.addEventListener("click", () => this.send());
    this.refs.attach?.addEventListener("click", () => this.refs.fileInput?.click());
    this.refs.fileInput?.addEventListener("change", () => {
      const files = [...(this.refs.fileInput?.files || [])];
      if (this.refs.fileInput) this.refs.fileInput.value = "";
      this.handleFiles(files);
    });
    this.refs.close?.addEventListener("click", () => this.close());
    this.refs.reviewApproval?.addEventListener("click", () => this.onOpenInbox());
    this.refs.cancelQueued?.addEventListener("click", () => this.close({ abort: true }));
    this.refs.attachments?.addEventListener("click", (event) => {
      const button = event.target.closest('[data-testid="composer-attachment-remove"]');
      if (!button) return;
      this.removeAttachment(button.dataset.attachmentId || "");
    });
  }

  autoResizeTextarea() {
    const el = this.refs.textarea;
    if (!el) return;
    el.style.height = "auto";
    el.style.height = `${Math.min(el.scrollHeight, 160)}px`;
  }

  // open resets per-session state whenever the transcript switches sessions.
  open() {
    this.pendingAppend = null;
    this.retryAppend = null;
    this.pendingTurn = false;
    this.sending = false;
    this.closing = false;
    this.uploading = 0;
    this.attachments = [];
    this.statusLine = "";
    this.errorLine = "";
    if (this.refs.textarea) {
      this.refs.textarea.value = "";
      this.refs.textarea.style.height = "auto";
    }
    this.render();
  }

  reset() {
    this.open();
  }

  pending() {
    return this.pendingAppend;
  }

  isSending() {
    return this.sending;
  }

  hasContent() {
    const text = this.refs.textarea?.value.trim() || "";
    return Boolean(text) || this.attachments.length > 0;
  }

  // state centralizes enablement so the UI and send path agree. The Hub enforces
  // the same rules server-side (waiting_input, no pending turn, verified
  // attachments, budget).
  state() {
    const transcript = this.transcript;
    const typed = normalizeSessionStatus(transcript.sessionStatus);
    if (!transcript.sessionId) {
      return { enabled: false, reason: t("session.composer.disabled.none") };
    }
    if (this.pendingAppend || this.sending) {
      return { enabled: false, reason: t("session.composer.sending") };
    }
    if (this.closing) {
      return { enabled: false, reason: t("session.composer.closing") };
    }
    if (typed === "WAITING_INPUT") {
      if (this.pendingTurn) return { enabled: false, reason: t("session.composer.waiting") };
      if (this.uploading > 0) {
        return { enabled: false, reason: t("session.composer.uploadingHint") };
      }
      return { enabled: true, reason: t("session.composer.ready") };
    }
    if (typed === "ACTIVE") return { enabled: false, reason: t("session.composer.disabled.active") };
    if (typed === "WAITING_APPROVAL") {
      return { enabled: false, reason: t("session.composer.disabled.approval") };
    }
    if (typed === "PAUSED") return { enabled: false, reason: t("session.composer.disabled.paused") };
    if (typed === "QUEUED") return { enabled: false, reason: t("session.composer.disabled.queued") };
    if (["COMPLETED", "FAILED", "ABORTED", "ARCHIVED"].includes(typed)) {
      return { enabled: false, reason: t("session.composer.disabled.terminal") };
    }
    return { enabled: false, reason: t("session.composer.disabled.connecting") };
  }

  setStatus(value) {
    const transcript = this.transcript;
    const next = normalizeSessionStatus(value);
    if (!next) return;
    const previous = normalizeSessionStatus(transcript.sessionStatus);
    transcript.sessionStatus = next;
    if (next !== "WAITING_INPUT" || (previous && previous !== "WAITING_INPUT")) {
      this.pendingTurn = false;
    }
    this.render();
  }

  render() {
    const state = this.state();
    const busy = this.sending || Boolean(this.pendingAppend) || this.uploading > 0;
    if (this.refs.hint) {
      this.refs.hint.textContent = state.reason;
      this.refs.hint.dataset.tone = state.enabled ? "ready" : "blocked";
    }
    if (this.refs.textarea) {
      this.refs.textarea.disabled = !state.enabled;
      this.refs.textarea.setAttribute("aria-describedby", "composer-hint");
    }
    if (this.refs.attach) this.refs.attach.disabled = !state.enabled || busy;
    if (this.refs.send) {
      this.refs.send.disabled = !state.enabled || busy || !this.hasContent();
      this.refs.send.textContent = this.sending
        ? t("session.composer.sending")
        : t("session.composer.send");
    }
    if (this.refs.close) {
      const idle =
        normalizeSessionStatus(this.transcript.sessionStatus) === "WAITING_INPUT" &&
        !this.pendingTurn;
      this.refs.close.hidden = !idle;
      this.refs.close.disabled = this.closing || this.sending || Boolean(this.pendingAppend);
      this.refs.close.textContent = this.closing
        ? t("session.composer.closing")
        : t("session.close.action");
    }
    const typedStatus = normalizeSessionStatus(this.transcript.sessionStatus);
    if (this.refs.reviewApproval) {
      this.refs.reviewApproval.hidden = typedStatus !== "WAITING_APPROVAL";
    }
    if (this.refs.cancelQueued) {
      this.refs.cancelQueued.hidden = typedStatus !== "QUEUED";
      this.refs.cancelQueued.disabled = this.closing || this.sending;
    }
    if (this.refs.status) {
      this.refs.status.textContent = this.errorLine || this.statusLine || "";
      this.refs.status.dataset.tone = this.errorLine ? "error" : "info";
    }
    this.renderChips();
  }

  renderChips() {
    if (!this.refs.attachments) return;
    clear(this.refs.attachments);
    for (const attachment of this.attachments) {
      const chip = el("span", {
        class: "composer-chip",
        dataset: {
          attachmentId: attachment.attachmentId,
          filename: attachment.filename,
        },
        attrs: { "data-testid": "composer-attachment" },
      });
      chip.appendChild(
        el("span", {
          class: "composer-chip-name",
          text: attachment.filename,
          attrs: { "data-testid": "composer-attachment-name" },
        }),
      );
      chip.appendChild(
        el("span", {
          class: "composer-chip-meta",
          text: formatBytes(attachment.sizeBytes),
          attrs: { "data-testid": "composer-attachment-size" },
        }),
      );
      chip.appendChild(
        el(
          "button",
          {
            class: "icon-btn composer-chip-remove",
            type: "button",
            dataset: { attachmentId: attachment.attachmentId },
            attrs: {
              "data-testid": "composer-attachment-remove",
              "aria-label": t("session.composer.removeAttachment", { name: attachment.filename }),
            },
            onClick: () => this.removeAttachment(attachment.attachmentId),
          },
          [
            el("svg", { width: 12, height: 12, attrs: { "aria-hidden": "true" } }, [
              el("use", { attrs: { href: "#i-close" } }),
            ]),
          ],
        ),
      );
      this.refs.attachments.appendChild(chip);
    }
  }

  handleFiles(files) {
    if (!files || files.length === 0) return;
    const accepted = [];
    for (const file of files) {
      const name = file.name || t("sessions.attachment");
      const mime =
        String(file.type || "").toLowerCase() ||
        (name.toLowerCase().endsWith(".pdf") ? "application/pdf" : "");
      if (!SUPPORTED_ATTACHMENT_TYPES.has(mime)) {
        this.showToast(t("session.composer.unsupported", { name }), "warn");
        continue;
      }
      if (file.size > MAX_ATTACHMENT_BYTES) {
        this.showToast(
          t("session.composer.tooLarge", { name, limit: formatBytes(MAX_ATTACHMENT_BYTES) }),
          "warn",
        );
        continue;
      }
      accepted.push(file);
    }
    if (accepted.length === 0) return;
    this.uploading += accepted.length;
    this.errorLine = "";
    this.statusLine = t("session.composer.uploading", { name: accepted[0].name });
    this.render();
    this.uploader
      .uploadFiles(accepted)
      .catch(() => {})
      .finally(() => {
        this.uploading = Math.max(0, this.uploading - accepted.length);
        this.render();
      });
  }

  handleUploaded(file, attachmentId) {
    if (!attachmentId) return;
    this.attachments.push({
      attachmentId,
      filename: file.name || t("sessions.attachment"),
      mimeType: file.type || "",
      sizeBytes: Number(file.size || 0),
    });
    this.statusLine = t("session.composer.uploadDone", { name: file.name });
    this.render();
  }

  removeAttachment(attachmentId) {
    if (this.sending || !attachmentId) return;
    this.attachments = this.attachments.filter((item) => item.attachmentId !== attachmentId);
    this.render();
  }

  // startPending inserts the optimistic user message so the send feels instant.
  // The Hub-generated id is adopted later, so an SSE delta and the RPC response
  // converge on one article.
  startPending(text, attachments, idempotencyKey = "") {
    const transcript = this.transcript;
    const localId = `local-${Date.now()}-${Math.random().toString(16).slice(2)}`;
    const createdAt = new Date().toISOString();
    const blocks = [];
    let seq = 0;
    if (text) blocks.push({ blockType: "text", content: text, payloadJson: "", seqIndex: seq++ });
    for (const attachment of attachments) {
      blocks.push({
        blockType: "attachment",
        content: "",
        payloadJson: JSON.stringify({
          attachment_id: attachment.attachmentId,
          filename: attachment.filename,
          mime_type: attachment.mimeType,
          size_bytes: attachment.sizeBytes,
        }),
        attachmentId: attachment.attachmentId,
        seqIndex: seq++,
      });
    }
    const message = {
      id: localId,
      role: "MESSAGE_ROLE_USER",
      status: "MESSAGE_STATUS_COMPLETED",
      createdAt,
    };
    const article = transcript.ensureMessage(message);
    article.dataset.pending = "true";
    for (const block of blocks) transcript.ensureBlock(article, message, block);
    this.pendingAppend = {
      localId,
      messageId: "",
      text,
      attachments: [...attachments],
      blocks,
      createdAt,
      idempotencyKey: idempotencyKey || newIdempotencyKey(),
    };
    if (transcript.refs.scroll) transcript.refs.scroll.scrollTop = transcript.refs.scroll.scrollHeight;
    this.render();
  }

  adoptPendingMessage(realId) {
    const transcript = this.transcript;
    const pending = this.pendingAppend;
    if (!pending || !realId) return;
    pending.messageId = realId;
    const local = transcript.messageEls.get(pending.localId);
    const real = transcript.messageEls.get(realId);
    if (local && !real) {
      local.dataset.messageId = realId;
      delete local.dataset.pending;
      transcript.messageEls.delete(pending.localId);
      transcript.messageEls.set(realId, local);
      for (const [key, node] of [...transcript.blockEls]) {
        const prefix = `${pending.localId}:`;
        if (!key.startsWith(prefix)) continue;
        transcript.blockEls.delete(key);
        transcript.blockEls.set(`${realId}:${key.slice(prefix.length)}`, node);
      }
      if (!local.isConnected) transcript.refs.log?.appendChild(local);
      return;
    }
    if (real) {
      // The SSE delta already created the real message; drop the optimistic one.
      this.removePendingArticle(pending.localId);
      return;
    }
    const article = transcript.ensureMessage({
      id: realId,
      role: "MESSAGE_ROLE_USER",
      status: "MESSAGE_STATUS_COMPLETED",
      createdAt: pending.createdAt,
    });
    for (const block of pending.blocks) transcript.ensureBlock(article, { id: realId }, block);
  }

  removePendingArticle(localId) {
    const transcript = this.transcript;
    for (const [key] of [...transcript.blockEls]) {
      if (key.startsWith(`${localId}:`)) transcript.blockEls.delete(key);
    }
    const article = transcript.messageEls.get(localId);
    if (article) article.remove();
    transcript.messageEls.delete(localId);
  }

  rollbackPending() {
    const pending = this.pendingAppend;
    if (!pending) return;
    if (!pending.messageId) this.removePendingArticle(pending.localId);
    this.pendingAppend = null;
  }

  reconcile(response) {
    const messageId = response?.messageId || response?.message_id || "";
    if (this.pendingAppend && messageId && this.pendingAppend.messageId !== messageId) {
      this.adoptPendingMessage(messageId);
    }
    this.pendingAppend = null;
    if (response?.headMessageId || response?.head_message_id) {
      this.transcript.headMessageId = response.headMessageId || response.head_message_id;
    }
    const status = normalizeSessionStatus(response?.status);
    if (status && status !== "UNSPECIFIED") this.transcript.sessionStatus = status;
    this.pendingTurn = status === "WAITING_INPUT";
  }

  sendSignature(workspaceId, sessionId, blocks) {
    return JSON.stringify([
      workspaceId || "",
      sessionId || "",
      (Array.isArray(blocks) ? blocks : []).map((block) => [
        block.blockType || "",
        block.attachmentId || "",
        block.content || "",
      ]),
    ]);
  }

  // resolveSendKey binds one idempotency key to the pending turn's content.
  // Retrying the same failed turn reuses it; editing the message gets a new key.
  resolveSendKey(signature) {
    if (this.retryAppend && this.retryAppend.signature === signature) {
      return this.retryAppend.idempotencyKey;
    }
    return newIdempotencyKey();
  }

  isAmbiguousSendError(err) {
    if (!(err instanceof ConnectError)) return true;
    if (err.httpStatus === 0 || err.httpStatus === 408 || err.httpStatus >= 500) return true;
    return [
      "unavailable",
      "deadline_exceeded",
      "aborted",
      "internal",
      "unknown",
      "canceled",
    ].includes(err.code);
  }

  async send() {
    if (this.sending || this.pendingAppend) return;
    const state = this.state();
    if (!state.enabled) return;
    const text = this.refs.textarea?.value.trim() || "";
    const attachments = this.attachments.filter((item) => item.attachmentId);
    if (!text && attachments.length === 0) {
      this.errorLine = t("session.composer.empty");
      this.render();
      return;
    }
    const blocks = [];
    if (text) blocks.push({ blockType: "BLOCK_TYPE_TEXT", content: text });
    for (const attachment of attachments) {
      blocks.push({ blockType: "BLOCK_TYPE_ATTACHMENT", attachmentId: attachment.attachmentId });
    }

    const workspaceId = this.transcript.workspaceId;
    const sessionId = this.transcript.sessionId;
    const signature = this.sendSignature(workspaceId, sessionId, blocks);
    const idempotencyKey = this.resolveSendKey(signature);
    this.sending = true;
    this.errorLine = "";
    this.statusLine = t("session.composer.sending");
    this.startPending(text, attachments, idempotencyKey);
    this.render();

    try {
      const response = await appendUserMessage({
        workspaceId,
        sessionId,
        blocks,
        idempotencyKey,
      });
      if (this.transcript.sessionId !== sessionId) return;
      this.sending = false;
      this.retryAppend = null;
      this.reconcile(response);
      if (this.refs.textarea) this.refs.textarea.value = "";
      this.attachments = [];
      this.statusLine = t("session.composer.sent");
      this.render();
      if (!this.refs.textarea?.disabled) this.refs.textarea?.focus();
    } catch (err) {
      if (this.transcript.sessionId !== sessionId) return;
      const adopted = Boolean(this.pendingAppend?.messageId);
      const ambiguous = this.isAmbiguousSendError(err);
      // Keep the key bound to this exact turn so a retry replays the same
      // AppendUserMessage request instead of appending a duplicate.
      this.retryAppend = { signature, idempotencyKey };
      this.sending = false;
      this.rollbackPending();
      this.statusLine = "";
      this.errorLine = t("session.composer.sendFailed", { message: describeError(err) });
      this.render();
      this.showToast(this.errorLine, "error");
      // If the stream already produced the message, or the transport/server
      // failed ambiguously, reload the transcript for authoritative state.
      if (adopted || ambiguous) this.transcript.reloadTranscript();
    }
  }

  async close(options = {}) {
    const transcript = this.transcript;
    const currentStatus = normalizeSessionStatus(transcript.sessionStatus);
    const abort = Boolean(options.abort);
    const allowed =
      currentStatus === "WAITING_INPUT" || (abort && currentStatus === "QUEUED");
    if (
      !transcript.sessionId ||
      this.closing ||
      this.sending ||
      this.pendingAppend ||
      this.pendingTurn ||
      !allowed
    ) {
      return;
    }
    if (typeof window !== "undefined" && typeof window.confirm === "function") {
      if (!window.confirm(t(abort ? "session.abort.confirm" : "session.close.confirm"))) return;
    }
    const sessionId = transcript.sessionId;
    this.closing = true;
    this.errorLine = "";
    this.render();
    let response;
    try {
      response = await closeSession({
        workspaceId: transcript.workspaceId,
        sessionId,
        abort,
        reason: abort ? "aborted_by_user" : "closed_by_user",
      });
    } catch (err) {
      // Only the RPC can fail the close. Keeping the post-success UI work out
      // of this block is what stopped a successful close from reporting a
      // false "close failed" toast.
      if (transcript.sessionId !== sessionId) return;
      this.closing = false;
      this.errorLine = t("session.close.failed", { message: describeError(err) });
      this.render();
      this.showToast(this.errorLine, "error");
      return;
    }
    if (transcript.sessionId !== sessionId) return;
    this.closing = false;
    const status = normalizeSessionStatus(response?.status) || (abort ? "ABORTED" : "COMPLETED");
    transcript.sessionStatus = status;
    transcript.snapshotStatus = status;
    this.pendingTurn = false;
    this.statusLine = t(abort ? "session.abort.done" : "session.close.closed");
    this.render();
    transcript.onSessionClosed(sessionId, status);
    // The Hub also publishes the terminal status; reloading now shows the final
    // transcript immediately instead of waiting for the stream event.
    transcript.reloadTranscript();
  }
}
