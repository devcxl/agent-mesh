// Pure formatting/parsing helpers for the session transcript.

import { el, isUUID } from "./dom.js";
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
  // Reject control characters (and backslashes) that URL parsers may strip or
  // normalize into a protocol-relative authority.
  if (/[\u0000-\u001f\u007f\\]/.test(candidate)) return "";
  if (/^https?:\/\//i.test(candidate)) {
    try {
      const url = new URL(candidate);
      if (url.protocol === "http:" || url.protocol === "https:") return candidate;
    } catch {
      return "";
    }
    return "";
  }
  // Same-origin relative paths only: a single leading slash, never //host.
  if (candidate.startsWith("/") && !candidate.startsWith("//")) return candidate;
  return "";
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

export function updateBlockContent(block, content, payload, onCopy) {
  const contentNode = block.querySelector('[data-role="content"]');
  if (contentNode && content) {
    if (block.dataset.blockType === "text") {
      block.dataset.rawText = content;
      renderMarkdownInto(contentNode, content, onCopy);
    } else {
      contentNode.textContent = content;
    }
  }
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

export function extractToolName(payload) {
  const parsed = parsePayload(payload);
  if (!parsed) return "";
  const candidate = parsed.toolName || parsed.tool_name || parsed.tool || parsed.name || "";
  return typeof candidate === "string" ? candidate.trim() : "";
}

// renderMarkdownInto safely formats plain text (headings, lists, inline code,
// bold, https links, and fenced code blocks with copy buttons) using DOM nodes.
export function renderMarkdownInto(container, text, onCopy) {
  if (!container) return;
  container.replaceChildren();
  const source = String(text || "");
  if (!source) return;

  const lines = source.split("\n");
  let i = 0;
  let paragraphLines = [];

  const flushParagraph = () => {
    if (paragraphLines.length === 0) return;
    const p = el("p", { class: "md-p" });
    appendInlineMarkdown(p, paragraphLines.join("\n"));
    container.appendChild(p);
    paragraphLines = [];
  };

  while (i < lines.length) {
    const line = lines[i];
    const fence = line.match(/^```([A-Za-z0-9_.+-]*)\s*$/);
    if (fence) {
      flushParagraph();
      const lang = fence[1] || "";
      const codeLines = [];
      i += 1;
      while (i < lines.length && !/^```\s*$/.test(lines[i])) {
        codeLines.push(lines[i]);
        i += 1;
      }
      if (i < lines.length) i += 1;
      const codeText = codeLines.join("\n");
      const copyBtn = el("button", {
        class: "btn-link md-copy-btn",
        type: "button",
        text: t("common.copy"),
        onClick: () => {
          if (onCopy) onCopy(codeText);
        },
      });
      container.appendChild(
        el("div", { class: "md-code-wrap" }, [
          el("div", { class: "md-code-head" }, [
            el("span", { class: "mono small muted", text: lang || "text" }),
            copyBtn,
          ]),
          el("pre", { class: "md-code" }, [el("code", { text: codeText })]),
        ]),
      );
      continue;
    }

    const heading = line.match(/^(#{1,3})\s+(.+)$/);
    if (heading) {
      flushParagraph();
      const tag = heading[1].length === 1 ? "h3" : heading[1].length === 2 ? "h4" : "h5";
      const node = el(tag, { class: "md-h" });
      appendInlineMarkdown(node, heading[2]);
      container.appendChild(node);
      i += 1;
      continue;
    }

    if (/^\s*[-*]\s+/.test(line)) {
      flushParagraph();
      const ul = el("ul", { class: "md-list" });
      while (i < lines.length && /^\s*[-*]\s+/.test(lines[i])) {
        const li = el("li");
        appendInlineMarkdown(li, lines[i].replace(/^\s*[-*]\s+/, ""));
        ul.appendChild(li);
        i += 1;
      }
      container.appendChild(ul);
      continue;
    }

    if (/^\s*\d+\.\s+/.test(line)) {
      flushParagraph();
      const ol = el("ol", { class: "md-list" });
      while (i < lines.length && /^\s*\d+\.\s+/.test(lines[i])) {
        const li = el("li");
        appendInlineMarkdown(li, lines[i].replace(/^\s*\d+\.\s+/, ""));
        ol.appendChild(li);
        i += 1;
      }
      container.appendChild(ol);
      continue;
    }

    if (line.trim() === "") {
      flushParagraph();
      i += 1;
      continue;
    }

    paragraphLines.push(line);
    i += 1;
  }
  flushParagraph();
}

function appendInlineMarkdown(parent, text) {
  const pattern = /(`[^`\n]+`|\*\*[^*\n]+\*\*|\[[^\]\n]+\]\(https?:\/\/[^\s)]+\))/g;
  let last = 0;
  let match;
  while ((match = pattern.exec(text)) !== null) {
    if (match.index > last) {
      parent.appendChild(document.createTextNode(text.slice(last, match.index)));
    }
    const token = match[0];
    if (token.startsWith("`") && token.endsWith("`")) {
      parent.appendChild(el("code", { class: "md-inline-code", text: token.slice(1, -1) }));
    } else if (token.startsWith("**") && token.endsWith("**")) {
      parent.appendChild(el("strong", { text: token.slice(2, -2) }));
    } else {
      const linkMatch = token.match(/^\[([^\]\n]+)\]\((https?:\/\/[^\s)]+)\)$/);
      if (linkMatch) {
        parent.appendChild(
          el("a", {
            href: linkMatch[2],
            text: linkMatch[1],
            attrs: { target: "_blank", rel: "noopener noreferrer" },
          }),
        );
      } else {
        parent.appendChild(document.createTextNode(token));
      }
    }
    last = match.index + token.length;
  }
  if (last < text.length) {
    parent.appendChild(document.createTextNode(text.slice(last)));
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
