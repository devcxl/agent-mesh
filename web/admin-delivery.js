// Notification delivery history (issue #141). A read-only, tenant-scoped feed of
// durable delivery attempts: one row per channel send or test, with the final
// status, attempt number, duration, redacted error, and a masked recipient hint.
//
// The projection never contains channel config, endpoints, chat ids, email
// addresses, secret material, or notification bodies. Every value renders as a
// text node; the module performs no mutations.

import { rpc } from "./api.js";
import { listNotificationChannels } from "./admin-catalog-api.js";
import { el, formatTime, humanizeEnum, shortID } from "./dom.js";
import { hasKey, t, tn } from "./i18n/index.js";
import {
  chip,
  countLine,
  detailState,
  listState,
  rowButton,
  rowHead,
  rowMeta,
} from "./admin-kit.js";

const PATH = "/admin.v1.AdminService/ListNotificationDeliveries";

const DELIVERY_STATUS_PROTO = {
  pending: "NOTIFICATION_DELIVERY_STATUS_PENDING",
  sending: "NOTIFICATION_DELIVERY_STATUS_SENDING",
  delivered: "NOTIFICATION_DELIVERY_STATUS_DELIVERED",
  failed: "NOTIFICATION_DELIVERY_STATUS_FAILED",
  dead_letter: "NOTIFICATION_DELIVERY_STATUS_DEAD_LETTER",
};

export const DELIVERY_STATUSES = ["all", "pending", "sending", "delivered", "failed", "dead_letter"];

const NUMERIC_STATUS = {
  1: "pending",
  2: "sending",
  3: "delivered",
  4: "failed",
  5: "dead_letter",
};

function number(value) {
  const parsed = Number(value ?? 0);
  return Number.isFinite(parsed) ? parsed : 0;
}

function text(value) {
  return value === undefined || value === null ? "" : String(value);
}

function pick(raw, camel, snake) {
  return raw?.[camel] !== undefined ? raw[camel] : raw?.[snake];
}

// statusKey accepts the proto enum name, the number, or the short form.
export function deliveryStatusKey(value) {
  if (typeof value === "number") return NUMERIC_STATUS[value] || "";
  const raw = text(value).trim().toLowerCase();
  if (!raw) return "";
  if (/^\d+$/.test(raw)) return NUMERIC_STATUS[Number(raw)] || "";
  const short = raw.startsWith("notification_delivery_status_")
    ? raw.slice("notification_delivery_status_".length)
    : raw;
  return short === "unspecified" ? "" : short;
}

// channelTypeKey accepts the auth NotificationChannelType enum or short form.
export function deliveryChannelTypeKey(value) {
  if (typeof value === "number") {
    return (
      {
        1: "web_push",
        2: "webhook",
        3: "ntfy",
        4: "bark",
        5: "telegram",
        6: "slack",
        7: "feishu",
        8: "wecom",
        9: "email",
      }[value] || ""
    );
  }
  const raw = text(value).trim().toLowerCase();
  if (!raw) return "";
  if (/^\d+$/.test(raw)) return deliveryChannelTypeKey(Number(raw));
  return raw.startsWith("notification_channel_type_")
    ? raw.slice("notification_channel_type_".length)
    : raw;
}

export function normalizeDelivery(raw) {
  if (!raw) return null;
  return {
    id: text(raw.id),
    channelId: text(pick(raw, "channelId", "channel_id")),
    channelType: deliveryChannelTypeKey(pick(raw, "channelType", "channel_type")),
    channelName: text(pick(raw, "channelName", "channel_name")),
    eventType: text(pick(raw, "eventType", "event_type")),
    approvalBatchId: text(pick(raw, "approvalBatchId", "approval_batch_id")),
    approvalId: text(pick(raw, "approvalId", "approval_id")),
    status: deliveryStatusKey(raw.status),
    attempt: number(raw.attempt),
    httpStatus: number(pick(raw, "httpStatus", "http_status")),
    errorCode: text(pick(raw, "errorCode", "error_code")),
    errorRedacted: text(pick(raw, "errorRedacted", "error_redacted")),
    durationMs: number(pick(raw, "durationMs", "duration_ms")),
    recipientHint: text(pick(raw, "recipientHint", "recipient_hint")),
    createdAt: text(pick(raw, "createdAt", "created_at")),
    finishedAt: text(pick(raw, "finishedAt", "finished_at")),
  };
}

// --- transport -------------------------------------------------------------

export async function listNotificationDeliveries(
  workspaceId,
  { channelId = "", status = "all", from = "", to = "", limit = 10, offset = 0 } = {},
) {
  const body = { workspaceId, limit, offset };
  const channel = text(channelId).trim();
  if (channel) body.channelId = channel;
  if (status && status !== "all" && DELIVERY_STATUS_PROTO[status]) {
    body.status = DELIVERY_STATUS_PROTO[status];
  }
  if (from) body.from = from;
  if (to) body.to = to;
  const response = await rpc(PATH, body, { workspaceId });
  return {
    deliveries: (Array.isArray(response.deliveries) ? response.deliveries : [])
      .map(normalizeDelivery)
      .filter(Boolean),
    totalCount: number(pick(response, "totalCount", "total_count")),
  };
}

// --- state transitions -----------------------------------------------------

function windowFromDate(value) {
  const raw = text(value).trim();
  return raw ? `${raw}T00:00:00.000Z` : "";
}

// windowToDate is exclusive: the selected end day is included in full.
function windowToDate(value) {
  const raw = text(value).trim();
  if (!raw) return "";
  const date = new Date(`${raw}T00:00:00.000Z`);
  if (Number.isNaN(date.getTime())) return "";
  date.setUTCDate(date.getUTCDate() + 1);
  return date.toISOString();
}

export function setDeliveryChannel(view, channelId) {
  const next = text(channelId);
  if (view.deliveryChannelId === next) return;
  view.deliveryChannelId = next;
  view.deliveryOffset = 0;
  view.load();
}

export function setDeliveryStatus(view, status) {
  const next = DELIVERY_STATUSES.includes(status) ? status : "all";
  if (view.deliveryStatus === next) return;
  view.deliveryStatus = next;
  view.deliveryOffset = 0;
  view.load();
}

export function applyDeliveryFilters(view, { from, to }) {
  view.deliveryFrom = text(from).trim();
  view.deliveryTo = text(to).trim();
  view.deliveryOffset = 0;
  view.load();
}

export function resetDeliveryFilters(view) {
  view.deliveryChannelId = "";
  view.deliveryStatus = "all";
  view.deliveryFrom = "";
  view.deliveryTo = "";
  view.deliveryOffset = 0;
  view.load();
}

export function setDeliveryPage(view, delta) {
  const next = Math.max(
    0,
    Math.min(
      view.deliveryOffset + delta * view.deliveryPageSize,
      Math.max(0, view.deliveryTotal - 1),
    ),
  );
  if (next === view.deliveryOffset) return;
  view.deliveryOffset = next;
  view.load();
}

// loadDeliveryChannels feeds the channel filter. A failed lookup leaves the
// history usable; it must never block the delivery list.
async function loadDeliveryChannels(view, workspaceId) {
  try {
    view.deliveryChannels = await listNotificationChannels(workspaceId);
  } catch {
    view.deliveryChannels = view.deliveryChannels || [];
  }
}

export async function loadDeliverySection(view) {
  const workspaceId = view.activeWorkspaceId();
  // Channels feed the filter; a failed lookup must not hide the history.
  const [result] = await Promise.all([
    listNotificationDeliveries(workspaceId, {
      channelId: view.deliveryChannelId,
      status: view.deliveryStatus,
      from: windowFromDate(view.deliveryFrom),
      to: windowToDate(view.deliveryTo),
      limit: view.deliveryPageSize,
      offset: view.deliveryOffset,
    }),
    loadDeliveryChannels(view, workspaceId),
  ]);
  view.deliveries = result.deliveries;
  view.deliveryTotal = result.totalCount;
  if (result.deliveries.length === 0 && view.deliveryOffset > 0) {
    view.deliveryOffset = 0;
  }
  if (view.selectedId && !result.deliveries.some((item) => item.id === view.selectedId)) {
    view.selectedId = "";
  }
}

export function deliveryHasRows(view) {
  return (view.deliveries || []).length > 0;
}

// --- rendering -------------------------------------------------------------

function statusLabel(status) {
  const key = `admin.deliveries.status.${status || "unknown"}`;
  return hasKey(key) ? t(key) : t("admin.deliveries.status.unknown");
}

function statusTone(status) {
  if (status === "delivered") return "chip--success";
  if (status === "failed" || status === "dead_letter") return "chip--danger";
  if (status === "sending" || status === "pending") return "chip--warn";
  return "";
}

function channelTypeLabel(type) {
  if (!type) return "—";
  const key = `admin.deliveries.channelType.${type}`;
  if (hasKey(key)) return t(key);
  return humanizeEnum(`NOTIFICATION_CHANNEL_TYPE_${type.toUpperCase()}`, "NOTIFICATION_CHANNEL_TYPE_");
}

function channelLabel(delivery) {
  if (delivery.channelName) return delivery.channelName;
  return t("admin.deliveries.deletedChannel");
}

function durationLabel(ms) {
  return ms > 0 ? t("admin.deliveries.durationValue", { ms }) : "—";
}

function compact(value, max = 80) {
  const flat = text(value).replace(/\s+/g, " ").trim();
  return flat.length > max ? `${flat.slice(0, max)}…` : flat;
}

function filterChip(view, { testId, active, label, onClick }) {
  return el("button", {
    class: `filter-chip${active ? " is-on" : ""}`,
    type: "button",
    text: label,
    attrs: { "data-testid": testId, "aria-pressed": active ? "true" : "false" },
    onClick,
  });
}

function dateInput(testId, value, label) {
  return el("input", {
    class: "input input--sm admin-filter-input",
    type: "date",
    value: value || "",
    attrs: { "data-testid": testId, "aria-label": label },
  });
}

export function renderDeliveryFilters(view, container) {
  const channels = view.deliveryChannels || [];
  const select = el(
    "select",
    {
      class: "select select--sm admin-filter-input",
      attrs: {
        "data-testid": "delivery-channel",
        "aria-label": t("admin.deliveries.channel"),
      },
    },
    [
      el("option", {
        value: "",
        text: t("admin.deliveries.channelAll"),
        selected: !view.deliveryChannelId,
      }),
      ...channels.map((channel) =>
        el("option", {
          value: channel.id,
          text: channel.name || shortID(channel.id, 10),
          selected: channel.id === view.deliveryChannelId,
        }),
      ),
    ],
  );
  select.addEventListener("change", () => setDeliveryChannel(view, select.value));
  container.appendChild(
    el("span", { class: "admin-filter-label", text: t("admin.deliveries.channel") }),
  );
  container.appendChild(select);

  container.appendChild(
    el("span", { class: "admin-filter-label", text: t("admin.deliveries.status") }),
  );
  for (const status of DELIVERY_STATUSES) {
    container.appendChild(
      filterChip(view, {
        testId: `delivery-status-${status}`,
        active: view.deliveryStatus === status,
        label:
          status === "all" ? t("admin.deliveries.status.all") : statusLabel(status),
        onClick: () => setDeliveryStatus(view, status),
      }),
    );
  }

  const from = dateInput("delivery-from", view.deliveryFrom, t("admin.deliveries.from"));
  const to = dateInput("delivery-to", view.deliveryTo, t("admin.deliveries.to"));
  const form = el(
    "form",
    {
      class: "admin-filter-form",
      novalidate: true,
      onSubmit: (event) => {
        event.preventDefault();
        applyDeliveryFilters(view, { from: from.value, to: to.value });
      },
    },
    [
      from,
      to,
      el("button", {
        class: "btn btn--sm",
        type: "submit",
        text: t("admin.deliveries.filter.apply"),
        attrs: { "data-testid": "delivery-filter-apply" },
      }),
      el("button", {
        class: "btn btn--sm btn--ghost",
        type: "button",
        text: t("admin.deliveries.filter.reset"),
        attrs: { "data-testid": "delivery-filter-reset" },
        onClick: () => resetDeliveryFilters(view),
      }),
    ],
  );
  container.appendChild(form);
  container.appendChild(countLine(tn("admin.deliveries.count", view.deliveryTotal)));
}

export function renderDeliveryList(view, rows) {
  const deliveries = view.deliveries || [];
  if (deliveries.length === 0) {
    rows.appendChild(listState("empty", { title: t("admin.deliveries.empty") }));
    return;
  }
  for (const delivery of deliveries) {
    const status = chip(statusLabel(delivery.status), statusTone(delivery.status));
    status.setAttribute("data-testid", "delivery-status");
    status.dataset.status = delivery.status;
    const node = rowButton(view, "delivery-row", delivery.id, () => view.select(delivery.id), [
      rowHead(channelLabel(delivery), [status, chip(delivery.eventType || "—")]),
      rowMeta([
        channelTypeLabel(delivery.channelType),
        `${t("admin.deliveries.attempt")} ${delivery.attempt || 1}`,
        delivery.httpStatus ? `HTTP ${delivery.httpStatus}` : "",
        compact(delivery.errorRedacted),
        durationLabel(delivery.durationMs),
        formatTime(delivery.createdAt),
      ]),
    ]);
    node.dataset.status = delivery.status;
    node.dataset.channelId = delivery.channelId;
    node.dataset.eventType = delivery.eventType;
    rows.appendChild(node);
  }

  if (view.deliveryTotal <= view.deliveryPageSize && view.deliveryOffset === 0) return;
  const pageStart = view.deliveryOffset + 1;
  const pageEnd = Math.min(view.deliveryOffset + deliveries.length, view.deliveryTotal);
  rows.appendChild(
    el("div", { class: "admin-pager admin-pager--list" }, [
      el("button", {
        class: "btn btn--sm",
        type: "button",
        text: t("admin.page.prev"),
        attrs: { "data-testid": "delivery-prev" },
        disabled: view.deliveryOffset <= 0,
        onClick: () => setDeliveryPage(view, -1),
      }),
      el("span", {
        class: "set-note",
        text: t("admin.page.range", { from: pageStart, to: pageEnd, total: view.deliveryTotal }),
        attrs: { "data-testid": "delivery-page" },
      }),
      el("button", {
        class: "btn btn--sm",
        type: "button",
        text: t("admin.page.next"),
        attrs: { "data-testid": "delivery-next" },
        disabled: pageEnd >= view.deliveryTotal,
        onClick: () => setDeliveryPage(view, 1),
      }),
    ]),
  );
}

function fact(label, value, testId) {
  return el("div", { class: "admin-fact" }, [
    el("span", { class: "admin-fact-label", text: label }),
    el("span", {
      class: "admin-fact-value",
      text: value || "—",
      attrs: testId ? { "data-testid": testId } : undefined,
    }),
  ]);
}

export function renderDeliveryDetail(view, detail) {
  detail.appendChild(el("p", { class: "set-note", text: t("admin.deliveries.readonlyDesc") }));
  const delivery = (view.deliveries || []).find((item) => item.id === view.selectedId);
  if (!delivery) {
    detail.appendChild(
      detailState(t("admin.deliveries.title"), t("admin.deliveries.selectFirst")),
    );
    return;
  }

  detail.appendChild(
    el("div", { class: "admin-detail-head" }, [
      el("h2", {
        class: "admin-detail-title",
        text: channelLabel(delivery),
        attrs: { "data-testid": "delivery-detail-channel" },
      }),
      chip(statusLabel(delivery.status), statusTone(delivery.status)),
      chip(channelTypeLabel(delivery.channelType)),
    ]),
  );

  detail.appendChild(
    el("div", { class: "admin-facts" }, [
      fact(t("admin.deliveries.id"), delivery.id, "delivery-detail-id"),
      fact(t("admin.deliveries.event"), delivery.eventType, "delivery-detail-event"),
      fact(t("admin.deliveries.status"), statusLabel(delivery.status), "delivery-detail-status"),
      fact(t("admin.deliveries.attempt"), String(delivery.attempt || 1), "delivery-detail-attempt"),
      fact(t("admin.deliveries.httpStatus"), delivery.httpStatus ? String(delivery.httpStatus) : "—", "delivery-detail-http"),
      fact(t("admin.deliveries.duration"), durationLabel(delivery.durationMs), "delivery-detail-duration"),
      fact(t("admin.deliveries.recipientHint"), delivery.recipientHint, "delivery-detail-recipient"),
      fact(t("admin.deliveries.created"), formatTime(delivery.createdAt), "delivery-detail-created"),
      fact(
        t("admin.deliveries.finished"),
        delivery.finishedAt ? formatTime(delivery.finishedAt) : "—",
        "delivery-detail-finished",
      ),
      fact(t("admin.deliveries.approvalBatch"), delivery.approvalBatchId || "—", "delivery-detail-batch"),
      fact(t("admin.deliveries.approval"), delivery.approvalId || "—", "delivery-detail-approval"),
    ]),
  );

  detail.appendChild(
    el("h3", { class: "admin-section-title", text: t("admin.deliveries.error") }),
  );
  if (!delivery.errorRedacted && !delivery.errorCode) {
    detail.appendChild(
      el("p", {
        class: "set-note",
        attrs: { "data-testid": "delivery-error-empty" },
        text: t("admin.deliveries.errorNone"),
      }),
    );
    return;
  }
  detail.appendChild(
    el("div", { class: "admin-facts" }, [
      fact(t("admin.deliveries.errorCode"), delivery.errorCode, "delivery-detail-error-code"),
      fact(t("admin.deliveries.error"), delivery.errorRedacted, "delivery-detail-error"),
    ]),
  );
}
