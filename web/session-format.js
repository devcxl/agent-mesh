// Pure formatting/parsing helpers for the session transcript.

import { isUUID } from "./dom.js";
import { formatBytes } from "./file-transfer.js";
import { enumLabel, formatNumber, t } from "./i18n/index.js";

const BLOCK_TYPES = ["", "text", "thinking", "tool_use", "tool_result", "attachment"];
const MESSAGE_ROLES = [
  "MESSAGE_ROLE_UNSPECIFIED",
  "MESSAGE_ROLE_SYSTEM",
  "MESSAGE_ROLE_USER",
  "MESSAGE_ROLE_ASSISTANT",
  "MESSAGE_ROLE_TOOL",
];

// SESSION_STATUS_NAMES is indexed by the proto enum number, so a JSON enum sent
// as a bare integer still normalizes. WAITING_INPUT (9) is idle, not terminal.
const SESSION_STATUS_NAMES = [
  "UNSPECIFIED",
  "QUEUED",
  "ACTIVE",
  "WAITING_APPROVAL",
  "PAUSED",
  "COMPLETED",
  "FAILED",
  "ABORTED",
  "ARCHIVED",
  "WAITING_INPUT",
];

// Live means "the session is still open and worth surfacing". WAITING_INPUT is
// attention (idle, composer enabled), not a running turn; statusDotClass keeps
// that distinction visible.
const LIVE_STATUSES = new Set(["QUEUED", "ACTIVE", "WAITING_APPROVAL", "WAITING_INPUT"]);
const TERMINAL_STATUSES = new Set(["COMPLETED", "FAILED", "ABORTED", "ARCHIVED"]);

export function normalizeSessionStatus(value) {
  if (value === undefined || value === null || value === "") return "UNSPECIFIED";
  if (typeof value === "number") return SESSION_STATUS_NAMES[value] || "UNSPECIFIED";
  const raw = String(value).toUpperCase().replace(/^SESSION_STATUS_/, "");
  return SESSION_STATUS_NAMES.includes(raw) ? raw : "UNSPECIFIED";
}

export function isLiveSessionStatus(value) {
  return LIVE_STATUSES.has(normalizeSessionStatus(value));
}

export function isTerminalSessionStatus(value) {
  return TERMINAL_STATUSES.has(normalizeSessionStatus(value));
}

export function statusDotClass(value) {
  const status = normalizeSessionStatus(value);
  if (status === "ACTIVE") return "is-running is-live";
  // Idle-but-interactive sessions wait for the user, so they use the attention
  // tone rather than the running-turn pulse.
  if (status === "WAITING_INPUT" || status === "WAITING_APPROVAL" || status === "PAUSED") {
    return "is-waiting is-live";
  }
  if (status === "QUEUED") return "is-accent";
  if (status === "COMPLETED") return "is-success";
  if (status === "FAILED" || status === "ABORTED") return "is-danger";
  return "is-idle";
}

export function normalizeMessageRole(value) {
  if (value === undefined || value === null) return "";
  if (typeof value === "number") return MESSAGE_ROLES[value] || "";
  const raw = String(value).toUpperCase();
  if (MESSAGE_ROLES.includes(raw)) return raw;
  const prefixed = `MESSAGE_ROLE_${raw.replace(/^MESSAGE_ROLE_/, "")}`;
  return MESSAGE_ROLES.includes(prefixed) ? prefixed : "";
}

export function blockTypeName(value) {
  if (typeof value === "number") return BLOCK_TYPES[value] || "text";
  const raw = String(value || "text");
  const stripped = raw.replace(/^BLOCK_TYPE_/, "").toLowerCase();
  return BLOCK_TYPES.includes(stripped) ? stripped : "text";
}

export function blockLabel(type) {
  const enumValue = `BLOCK_TYPE_${String(type || "").toUpperCase()}`;
  return enumLabel(enumValue) || t("session.block.fallback");
}

export function prettyPayload(payload) {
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

export function attachmentLink(payload) {
  const parsed = parsePayload(payload);
  if (!parsed) return "";
  const candidate = parsed.downloadUrl || parsed.download_url || parsed.url || parsed.href || "";
  if (typeof candidate !== "string") return "";
  if (!/^(https?:|\/)/i.test(candidate)) return "";
  return candidate;
}

// attachmentMeta reads the Hub-enriched attachment payload written by
// AppendUserMessage (and the attachment block projection): clients only need the
// attachment id, the rest is presentation metadata.
export function attachmentMeta(payload) {
  const parsed = parsePayload(payload);
  if (!parsed) return { filename: "", mimeType: "", sizeBytes: 0, downloadUrl: "" };
  const size = Number(parsed.sizeBytes ?? parsed.size_bytes ?? 0);
  return {
    filename: String(parsed.filename || parsed.fileName || ""),
    mimeType: String(parsed.mimeType || parsed.mime_type || ""),
    sizeBytes: Number.isFinite(size) && size > 0 ? size : 0,
    downloadUrl: attachmentLink(parsed),
  };
}

function parsePayload(payload) {
  if (!payload) return null;
  let parsed = payload;
  if (typeof payload === "string") {
    try {
      parsed = JSON.parse(payload);
    } catch {
      return null;
    }
  }
  return parsed && typeof parsed === "object" ? parsed : null;
}

export function updateBlockContent(block, content, payload) {
  const contentNode = block.querySelector('[data-role="content"]');
  if (contentNode && content) contentNode.textContent = content;
  const payloadNode = block.querySelector('[data-role="payload"]');
  if (payloadNode && payload) payloadNode.textContent = prettyPayload(payload);
  if (block.dataset.blockType === "attachment" && payload) {
    const meta = attachmentMeta(payload);
    if (meta.filename) {
      const nameNode = block.querySelector('[data-role="content"]');
      if (nameNode) nameNode.textContent = meta.filename;
      block.dataset.filename = meta.filename;
    }
    if (meta.sizeBytes) block.dataset.sizeBytes = String(meta.sizeBytes);
    if (meta.mimeType) block.dataset.mimeType = meta.mimeType;
    const metaNode = block.querySelector('[data-role="attachment-meta"]');
    if (metaNode) metaNode.textContent = attachmentMetaLabel(meta);
  }
}

export function attachmentMetaLabel(meta) {
  const parts = [];
  if (meta?.sizeBytes) parts.push(formatBytes(meta.sizeBytes));
  if (meta?.mimeType) parts.push(meta.mimeType);
  return parts.join(" · ");
}

export function statusLabelsAsState(enumValue, transport) {
  const status = String(enumValue || "").toUpperCase().replace(/^SESSION_STATUS_/, "");
  if (
    status === "ACTIVE" ||
    status === "WAITING_APPROVAL" ||
    status === "PAUSED" ||
    status === "WAITING_INPUT"
  ) {
    return transport === "live" ? "live" : "connecting";
  }
  if (status === "QUEUED") return "connecting";
  return "disconnected";
}

export function blockKey(messageId, seq) {
  return `${messageId || "unknown"}:${seq}`;
}

export function compareCursor(a, b) {
  const sa = cursorSeq(a);
  const sb = cursorSeq(b);
  if (sa !== sb) return sa - sb;
  return String(a).localeCompare(String(b));
}

export function extractSessionId(raw) {
  const text = String(raw || "").trim();
  if (!text) return "";
  if (isUUID(text)) return text;
  const matches = text.match(/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}/gi);
  return matches && matches.length ? matches[matches.length - 1] : "";
}

export function isNearBottom(node) {
  if (!node) return true;
  return node.scrollHeight - node.scrollTop - node.clientHeight < 160;
}

export function scrollToBottom(node) {
  if (!node) return;
  node.scrollTop = node.scrollHeight;
}

function cursorSeq(cursor) {
  const seq = Number(String(cursor || "").split(":")[0]);
  return Number.isFinite(seq) ? seq : -1;
}

export function budgetLabel(session) {
  const spent = normalizeUsd(session.spentUsd ?? session.spent_usd);
  const max = normalizeUsd(session.maxBudgetUsd ?? session.max_budget_usd);
  if (max > 0) {
    return t("sessions.budget", { spent: usd(spent), budget: usd(max) });
  }
  return t("sessions.noBudget", { spent: usd(spent) });
}

function normalizeUsd(value) {
  const number = Number(value);
  return Number.isFinite(number) ? number : 0;
}

function usd(value) {
  try {
    return formatNumber(value, {
      style: "currency",
      currency: "USD",
      minimumFractionDigits: 2,
      maximumFractionDigits: 4,
    });
  } catch {
    return `$${value.toFixed(2)}`;
  }
}
