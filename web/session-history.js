// Transcript history paging: ListMessages (backward) merged into the live SSE
// transcript without duplicating messages or blocks.

import { describeError, rpc } from "./api.js";
import { el } from "./dom.js";
import { t } from "./i18n/index.js";
import { scrollToBottom } from "./session-format.js";

const LIST_MESSAGES_PATH = "/hub.v1.HubControlService/ListMessages";
const HISTORY_LIMIT = 50;

export function renderHistoryButton(transcript) {
  const log = transcript.refs.log;
  if (!log) return;
  if (transcript.historyButton) transcript.historyButton.remove();
  transcript.historyButton = null;
  if (!transcript.earliestId) return;

  const row = el("div", { class: "session-history" });
  const button = el("button", {
    class: "btn btn--sm",
    type: "button",
    text: transcript.historyLoading
      ? t("sessions.history.loading")
      : t("sessions.history.loadOlder"),
    attrs: { "data-testid": "session-load-older" },
    onClick: () => loadOlder(transcript),
  });
  button.disabled = transcript.historyLoading || transcript.historyExhausted;
  if (transcript.historyExhausted) button.textContent = t("sessions.history.exhausted");
  row.appendChild(button);
  transcript.historyButton = row;
  log.insertBefore(row, log.firstChild);
}

export async function loadInitialHistory(transcript) {
  const sessionId = transcript.sessionId;
  try {
    const response = await rpc(
      LIST_MESSAGES_PATH,
      {
        sessionId,
        limit: HISTORY_LIMIT,
        direction: "LIST_MESSAGES_DIRECTION_BACKWARD",
        workspaceId: transcript.workspaceId || undefined,
      },
      { workspaceId: transcript.workspaceId || undefined },
    );
    if (transcript.sessionId !== sessionId || transcript.snapshotRendered) return;
    const messages = Array.isArray(response.messages) ? response.messages : [];
    if (messages.length === 0) return;
    transcript.refs.log.replaceChildren();
    transcript.messageEls.clear();
    transcript.blockEls.clear();
    for (const message of messages) {
      const article = transcript.ensureMessage(message);
      for (const block of message.blocks || []) transcript.ensureBlock(article, message, block);
    }
    transcript.earliestId = messages[0]?.id || "";
    renderHistoryButton(transcript);
    scrollToBottom(transcript.refs.scroll);
  } catch {
    // The SSE snapshot remains the authoritative path; a history failure is
    // surfaced only when the user asks for older messages.
  }
}

export async function loadOlder(transcript) {
  if (transcript.historyLoading || transcript.historyExhausted || !transcript.earliestId) return;
  const sessionId = transcript.sessionId;
  const before = transcript.earliestId;
  transcript.historyLoading = true;
  renderHistoryButton(transcript);
  try {
    const response = await rpc(
      LIST_MESSAGES_PATH,
      {
        sessionId,
        beforeMessageId: before,
        limit: HISTORY_LIMIT,
        direction: "LIST_MESSAGES_DIRECTION_BACKWARD",
        workspaceId: transcript.workspaceId || undefined,
      },
      { workspaceId: transcript.workspaceId || undefined },
    );
    if (transcript.sessionId !== sessionId) return;
    const messages = Array.isArray(response.messages) ? response.messages : [];
    if (messages.length === 0) {
      transcript.historyExhausted = true;
      transcript.showToast(t("toast.noEarlier"));
      return;
    }
    const anchor = transcript.refs.log?.querySelector("[data-message-id]") || null;
    const fragment = document.createDocumentFragment();
    for (const message of messages) {
      if (message.id && transcript.messageEls.has(message.id)) continue;
      const article = transcript.ensureMessage(message, { attach: false });
      for (const block of message.blocks || []) {
        transcript.ensureBlock(article, message, block, { attach: false });
      }
      fragment.appendChild(article);
    }
    transcript.refs.log?.insertBefore(fragment, anchor);
    transcript.earliestId = messages[0]?.id || transcript.earliestId;
  } catch (err) {
    transcript.showToast(describeError(err) || t("sessions.history.error"), "error");
  } finally {
    transcript.historyLoading = false;
    renderHistoryButton(transcript);
  }
}
