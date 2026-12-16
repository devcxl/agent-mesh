// Read-only audit/event feed (issue #123, Phase B3). Transport, filters, list
// and detail pane live together because one section owns one cohesive view.
//
// The feed is the Hub's tenant-scoped union of existing task_events and
// tool_approvals rows. Approval rows never carry arguments, modified arguments,
// decision notes, or ticket material; only the tool name and risk are summarized.
// Task payloads arrive already redacted and length-bounded, and are rendered as
// text (never HTML) in a collapsible <pre>. This module performs no mutations.

import { rpc } from "./api.js";
import { el, formatTime, humanizeEnum, prettyJSON, shortID } from "./dom.js";
import { hasKey, t, tn } from "./i18n/index.js";
import {
  chip,
  countLine,
  detailState,
  fact,
  listState,
  rowButton,
  rowHead,
  rowMeta,
  textInput,
} from "./admin-kit.js";

const PATH = "/admin.v1.AdminService/ListAuditEvents";

const SOURCE_PROTO = {
  task: "AUDIT_EVENT_SOURCE_TASK",
  approval: "AUDIT_EVENT_SOURCE_APPROVAL",
  notification: "AUDIT_EVENT_SOURCE_NOTIFICATION",
  workspace: "AUDIT_EVENT_SOURCE_WORKSPACE",
  member: "AUDIT_EVENT_SOURCE_MEMBER",
  device: "AUDIT_EVENT_SOURCE_DEVICE",
  catalog: "AUDIT_EVENT_SOURCE_CATALOG",
  secret: "AUDIT_EVENT_SOURCE_SECRET",
  memory: "AUDIT_EVENT_SOURCE_MEMORY",
};

// New durable audit sources (issue #141) join the task/approval projections.
const SOURCES = [
  "all",
  "task",
  "approval",
  "notification",
  "workspace",
  "member",
  "device",
  "catalog",
  "secret",
  "memory",
];

// DURABLE_EVENT_TYPES mirrors the event_type values internal/hub/audit writers
// persist. They are matched verbatim by the Hub, so the datalist stays exact.
export const DURABLE_EVENT_TYPES = [
  "notification.channel_created",
  "notification.channel_deleted",
  "workspace.updated",
  "workspace.archived",
  "workspace.unarchived",
  "member.added",
  "member.updated",
  "member.removed",
  "device.grant_upserted",
  "device.grant_removed",
  "device.revoked",
  "device.enrollment_token_created",
  "catalog.provider_upserted",
  "catalog.provider_deleted",
  "catalog.model_upserted",
  "catalog.model_deleted",
  "agent.created",
  "agent.updated",
  "agent.deleted",
  "secret.created",
  "secret.deleted",
  "memory.verified",
  "memory.unverified",
  "memory.deleted",
];

export const APPROVAL_EVENT_TYPES = [
  "approval.created",
  "approval.approved",
  "approval.modified_approved",
  "approval.rejected",
  "approval.expired",
  "approval.cancelled",
];

// TASK_EVENT_TYPES mirrors the task_events.event_type CHECK constraint. Task
// event types are matched verbatim by the Hub, so the suggestions stay exact.
export const TASK_EVENT_TYPES = [
  "created",
  "updated",
  "moved",
  "assigned",
  "session_started",
  "session_waiting_approval",
  "session_completed",
  "session_failed",
  "session_aborted",
  "session_cancelled",
  "session_reaped",
  "wip_override",
  "review_rejected",
  "archived",
  "unarchived",
  "tag_added",
  "tag_removed",
  "tag_dismissed",
  "classification_applied",
  "classification_failed",
];

export const KNOWN_EVENT_TYPES = [
  ...APPROVAL_EVENT_TYPES,
  ...TASK_EVENT_TYPES,
  ...DURABLE_EVENT_TYPES,
];

const DATALIST_ID = "admin-audit-event-types";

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

// sourceKey accepts the proto enum name ("AUDIT_EVENT_SOURCE_TASK"), the number,
// or the short "task"/"approval" form a proxy might produce.
export function sourceKey(value) {
  const raw = text(value).trim().toLowerCase();
  if (!raw) return "";
  const short = raw.startsWith("audit_event_source_")
    ? raw.slice("audit_event_source_".length)
    : raw;
  if (short === "unspecified" || short === "0") return "";
  const numeric = {
    1: "task",
    2: "approval",
    3: "notification",
    4: "workspace",
    5: "member",
    6: "device",
    7: "catalog",
    8: "secret",
    9: "memory",
  };
  if (/^\d+$/.test(short)) return numeric[Number(short)] || short;
  return short;
}

export function normalizeAuditEvent(raw) {
  if (!raw) return null;
  return {
    id: text(raw.id),
    source: sourceKey(raw.source),
    eventType: text(pick(raw, "eventType", "event_type")),
    actorType: text(pick(raw, "actorType", "actor_type")).toLowerCase(),
    actorUserId: text(pick(raw, "actorUserId", "actor_user_id")),
    actorDeviceId: text(pick(raw, "actorDeviceId", "actor_device_id")),
    actorAgentId: text(pick(raw, "actorAgentId", "actor_agent_id")),
    taskId: text(pick(raw, "taskId", "task_id")),
    sessionId: text(pick(raw, "sessionId", "session_id")),
    approvalId: text(pick(raw, "approvalId", "approval_id")),
    resourceType: text(pick(raw, "resourceType", "resource_type")),
    resourceId: text(pick(raw, "resourceId", "resource_id")),
    summary: text(raw.summary),
    payloadJson: text(pick(raw, "payloadJson", "payload_json")),
    createdAt: text(pick(raw, "createdAt", "created_at")),
  };
}

// --- transport -------------------------------------------------------------

export async function listAuditEvents(
  workspaceId,
  {
    source = "all",
    eventType = "",
    actorUserId = "",
    actorDeviceId = "",
    from = "",
    to = "",
    limit = 10,
    offset = 0,
  } = {},
) {
  const body = { workspaceId, limit, offset };
  if (source && source !== "all" && SOURCE_PROTO[source]) body.source = [SOURCE_PROTO[source]];
  const type = text(eventType).trim();
  if (type) body.eventType = [type];
  const actorUser = text(actorUserId).trim();
  if (actorUser) body.actorUserId = actorUser;
  const actorDevice = text(actorDeviceId).trim();
  if (actorDevice) body.actorDeviceId = actorDevice;
  if (from) body.from = from;
  if (to) body.to = to;
  const response = await rpc(PATH, body, { workspaceId });
  return {
    events: (Array.isArray(response.events) ? response.events : [])
      .map(normalizeAuditEvent)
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

export function setAuditSource(view, source) {
  const next = SOURCES.includes(source) ? source : "all";
  if (view.auditSource === next) return;
  view.auditSource = next;
  view.auditOffset = 0;
  view.load();
}

export function applyAuditFilters(view, { eventType, actorUserId, actorDeviceId, from, to }) {
  view.auditEventType = text(eventType).trim();
  view.auditActorUserId = text(actorUserId).trim();
  view.auditActorDeviceId = text(actorDeviceId).trim();
  view.auditFrom = text(from).trim();
  view.auditTo = text(to).trim();
  view.auditOffset = 0;
  view.load();
}

export function resetAuditFilters(view) {
  view.auditSource = "all";
  view.auditEventType = "";
  view.auditActorUserId = "";
  view.auditActorDeviceId = "";
  view.auditFrom = "";
  view.auditTo = "";
  view.auditOffset = 0;
  view.load();
}

export function setAuditPage(view, delta) {
  const next = Math.max(
    0,
    Math.min(
      view.auditOffset + delta * view.auditPageSize,
      Math.max(0, view.auditTotal - 1),
    ),
  );
  if (next === view.auditOffset) return;
  view.auditOffset = next;
  view.load();
}

export async function loadAuditSection(view) {
  const workspaceId = view.activeWorkspaceId();
  const result = await listAuditEvents(workspaceId, {
    source: view.auditSource,
    eventType: view.auditEventType,
    actorUserId: view.auditActorUserId,
    actorDeviceId: view.auditActorDeviceId,
    from: windowFromDate(view.auditFrom),
    to: windowToDate(view.auditTo),
    limit: view.auditPageSize,
    offset: view.auditOffset,
  });
  view.auditEvents = result.events;
  view.auditTotal = result.totalCount;
  if (result.events.length === 0 && view.auditOffset > 0) {
    view.auditOffset = 0;
  }
  if (view.selectedId && !result.events.some((item) => item.id === view.selectedId)) {
    view.selectedId = "";
  }
}

export function auditHasRows(view) {
  return (view.auditEvents || []).length > 0;
}

// --- rendering -------------------------------------------------------------

function sourceLabel(source) {
  const key = `admin.audit.source.${source || "unknown"}`;
  return hasKey(key) ? t(key) : t("admin.audit.source.unknown");
}

// eventTypeLabel localizes the approval.* names and common task events, then
// falls back to a humanized enum so unknown types still read cleanly.
function eventTypeLabel(raw) {
  const type = text(raw);
  if (!type) return "—";
  const lower = type.toLowerCase();
  const short = lower.startsWith("task_event_type_")
    ? lower.slice("task_event_type_".length)
    : lower;
  for (const candidate of [type, lower, short]) {
    const key = `admin.audit.eventType.${candidate}`;
    if (hasKey(key)) return t(key);
  }
  return (
    humanizeEnum(`TASK_EVENT_TYPE_${short.toUpperCase()}`, "TASK_EVENT_TYPE_") || type
  );
}

function actorLabel(event) {
  const id = event.actorUserId || event.actorDeviceId || event.actorAgentId;
  if (id) return shortID(id, 8);
  return t("admin.audit.actor.system");
}

function sourceTone(source) {
  return source === "approval" ? "chip--accent" : "";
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

function labelledInput(testId, value, label, placeholder) {
  return textInput(testId, value, {
    class: "input input--sm admin-filter-input",
    placeholder,
    "aria-label": label,
  });
}

export function renderAuditFilters(view, container) {
  container.appendChild(
    el("span", { class: "admin-filter-label", text: t("admin.audit.source") }),
  );
  for (const source of SOURCES) {
    container.appendChild(
      filterChip(view, {
        testId: `audit-source-${source}`,
        active: view.auditSource === source,
        label: t(`admin.audit.source.${source}`),
        onClick: () => setAuditSource(view, source),
      }),
    );
  }

  const eventType = labelledInput(
    "audit-event-type",
    view.auditEventType,
    t("admin.audit.filter.eventType"),
    t("admin.audit.filter.eventTypePlaceholder"),
  );
  eventType.setAttribute("list", DATALIST_ID);
  const actorUser = labelledInput(
    "audit-actor-user",
    view.auditActorUserId,
    t("admin.audit.filter.actorUser"),
    t("admin.audit.filter.actorUser"),
  );
  const actorDevice = labelledInput(
    "audit-actor-device",
    view.auditActorDeviceId,
    t("admin.audit.filter.actorDevice"),
    t("admin.audit.filter.actorDevice"),
  );
  const from = dateInput("audit-from", view.auditFrom, t("admin.audit.filter.from"));
  const to = dateInput("audit-to", view.auditTo, t("admin.audit.filter.to"));

  const form = el(
    "form",
    {
      class: "admin-filter-form",
      novalidate: true,
      onSubmit: (event) => {
        event.preventDefault();
        applyAuditFilters(view, {
          eventType: eventType.value,
          actorUserId: actorUser.value,
          actorDeviceId: actorDevice.value,
          from: from.value,
          to: to.value,
        });
      },
    },
    [
      eventType,
      el("datalist", { attrs: { id: DATALIST_ID } }, KNOWN_EVENT_TYPES.map((type) =>
        el("option", { value: type }),
      )),
      actorUser,
      actorDevice,
      from,
      to,
      el("button", {
        class: "btn btn--sm",
        type: "submit",
        text: t("admin.audit.filter.apply"),
        attrs: { "data-testid": "audit-filter-apply" },
      }),
      el("button", {
        class: "btn btn--sm btn--ghost",
        type: "button",
        text: t("admin.audit.filter.reset"),
        attrs: { "data-testid": "audit-filter-reset" },
        onClick: () => resetAuditFilters(view),
      }),
    ],
  );
  container.appendChild(form);
  container.appendChild(countLine(tn("admin.audit.count", view.auditTotal)));
}

export function renderAuditList(view, rows) {
  const events = view.auditEvents || [];
  if (events.length === 0) {
    rows.appendChild(listState("empty", { title: t("admin.audit.empty") }));
    return;
  }
  for (const event of events) {
    const node = rowButton(view, "audit-row", event.id, () => view.select(event.id), [
      rowHead(event.summary || eventTypeLabel(event.eventType), [
        chip(sourceLabel(event.source), sourceTone(event.source)),
        chip(eventTypeLabel(event.eventType)),
      ]),
      rowMeta([
        formatTime(event.createdAt),
        `${t("admin.audit.actor")} ${actorLabel(event)}`,
        event.taskId ? `${t("admin.audit.task")} ${shortID(event.taskId, 8)}` : "",
        event.sessionId ? `${t("admin.audit.session")} ${shortID(event.sessionId, 8)}` : "",
        event.approvalId ? `${t("admin.audit.approval")} ${shortID(event.approvalId, 8)}` : "",
        event.resourceId ? `${t("admin.audit.resource")} ${shortID(event.resourceId, 8)}` : "",
      ]),
    ]);
    node.dataset.source = event.source;
    node.dataset.eventType = event.eventType;
    rows.appendChild(node);
  }

  if (view.auditTotal <= view.auditPageSize && view.auditOffset === 0) return;
  const pageStart = view.auditOffset + 1;
  const pageEnd = Math.min(view.auditOffset + events.length, view.auditTotal);
  rows.appendChild(
    el("div", { class: "admin-pager admin-pager--list" }, [
      el("button", {
        class: "btn btn--sm",
        type: "button",
        text: t("admin.page.prev"),
        attrs: { "data-testid": "audit-prev" },
        disabled: view.auditOffset <= 0,
        onClick: () => setAuditPage(view, -1),
      }),
      el("span", {
        class: "set-note",
        text: t("admin.page.range", {
          from: pageStart,
          to: pageEnd,
          total: view.auditTotal,
        }),
        attrs: { "data-testid": "audit-page" },
      }),
      el("button", {
        class: "btn btn--sm",
        type: "button",
        text: t("admin.page.next"),
        attrs: { "data-testid": "audit-next" },
        disabled: pageEnd >= view.auditTotal,
        onClick: () => setAuditPage(view, 1),
      }),
    ]),
  );
}

export function renderAuditDetail(view, detail) {
  detail.appendChild(el("p", { class: "set-note", text: t("admin.audit.readonlyDesc") }));
  const event = (view.auditEvents || []).find((item) => item.id === view.selectedId);
  if (!event) {
    detail.appendChild(
      detailState(t("admin.audit.selectFirst"), t("admin.audit.readonlyDesc")),
    );
    return;
  }

  detail.appendChild(
    el("div", { class: "admin-detail-head" }, [
      el("h2", {
        class: "admin-detail-title",
        text: event.summary || eventTypeLabel(event.eventType),
        attrs: { "data-testid": "audit-detail-summary" },
      }),
      chip(sourceLabel(event.source), sourceTone(event.source)),
      chip(eventTypeLabel(event.eventType)),
    ]),
  );

  detail.appendChild(
    el("div", { class: "admin-facts" }, [
      fact(t("admin.audit.id"), event.id, "audit-detail-id"),
      fact(t("admin.audit.eventType"), event.eventType, "audit-detail-type"),
      fact(
        t("admin.audit.actorType"),
        t(`admin.audit.actor.${event.actorType || "system"}`) || event.actorType,
        "audit-detail-actor-type",
      ),
      fact(t("admin.audit.actorUserId"), event.actorUserId, "audit-actor-user-id"),
      fact(t("admin.audit.actorDeviceId"), event.actorDeviceId, "audit-actor-device-id"),
      fact(t("admin.audit.actorAgentId"), event.actorAgentId, "audit-actor-agent-id"),
      fact(t("admin.audit.task"), event.taskId, "audit-task-id"),
      fact(t("admin.audit.session"), event.sessionId, "audit-session-id"),
      fact(t("admin.audit.approval"), event.approvalId, "audit-approval-id"),
      fact(t("admin.audit.resourceType"), event.resourceType, "audit-resource-type"),
      fact(t("admin.audit.resourceId"), event.resourceId, "audit-resource-id"),
      fact(t("admin.audit.created"), formatTime(event.createdAt), "audit-created"),
    ]),
  );

  detail.appendChild(
    el("h3", { class: "admin-section-title", text: t("admin.audit.payload") }),
  );
  if (!event.payloadJson) {
    detail.appendChild(
      el("p", {
        class: "set-note",
        attrs: { "data-testid": "audit-payload-empty" },
        text: t("admin.audit.payloadEmpty"),
      }),
    );
    return;
  }
  // Payload arrives redacted and bounded. It is always rendered through a text
  // node inside <pre>, so markup in the payload can never execute.
  detail.appendChild(
    el("details", { class: "admin-prompt", open: true }, [
      el("summary", { text: t("admin.audit.payloadToggle") }),
      el("pre", {
        class: "admin-prompt-body",
        text: prettyJSON(event.payloadJson),
        attrs: { "data-testid": "audit-payload" },
      }),
    ]),
  );
}
