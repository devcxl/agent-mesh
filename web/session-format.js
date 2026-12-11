// Pure formatting/parsing helpers for the session transcript.

import { isUUID } from "./dom.js";
import { enumLabel, formatNumber, t } from "./i18n/index.js";

const BLOCK_TYPES = ["", "text", "thinking", "tool_use", "tool_result", "attachment"];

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
  if (!payload) return "";
  let parsed = payload;
  if (typeof payload === "string") {
    try {
      parsed = JSON.parse(payload);
    } catch {
      return "";
    }
  }
  if (!parsed || typeof parsed !== "object") return "";
  const candidate = parsed.downloadUrl || parsed.download_url || parsed.url || parsed.href || "";
  if (typeof candidate !== "string") return "";
  if (!/^(https?:|\/)/i.test(candidate)) return "";
  return candidate;
}

export function updateBlockContent(block, content, payload) {
  const contentNode = block.querySelector('[data-role="content"]');
  if (contentNode && content) contentNode.textContent = content;
  const payloadNode = block.querySelector('[data-role="payload"]');
  if (payloadNode && payload) payloadNode.textContent = prettyPayload(payload);
}

export function statusLabelsAsState(enumValue, transport) {
  const status = String(enumValue || "").toUpperCase().replace(/^SESSION_STATUS_/, "");
  if (status === "ACTIVE" || status === "WAITING_APPROVAL" || status === "PAUSED") {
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
