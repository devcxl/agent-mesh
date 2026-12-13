// Usage & cost section (issue #123, Phase B1). Transport, state transitions and
// rendering live together because one section owns one cohesive view model.
//
// Accounting mirrors the Hub exactly: session spend is the single total,
// settled message cost drives the series, and delegation budget is reported
// separately (never added on top). Money stays a fixed-point string end to end;
// the UI only prefixes "$" and never re-rounds it. No prompt or message content
// is ever requested here.
//
// The list pane shows the grouped series as a real table; the detail pane holds
// the budget summary and the paginated usage-record table.

import { rpc } from "./api.js";
import { el, formatTime, shortID } from "./dom.js";
import { t, tn } from "./i18n/index.js";
import { chip, countLine, detailState, listState } from "./admin-kit.js";

const PATHS = {
  summary: "/admin.v1.AdminService/GetUsageSummary",
  snapshots: "/admin.v1.AdminService/ListUsageSnapshots",
  records: "/admin.v1.AdminService/ListUsageRecords",
};

const GROUP_BY_PROTO = {
  model: "USAGE_GROUP_BY_MODEL",
  device: "USAGE_GROUP_BY_DEVICE",
  day: "USAGE_GROUP_BY_DAY",
  agent: "USAGE_GROUP_BY_AGENT",
};

const KIND_PROTO = {
  session: "USAGE_RECORD_KIND_SESSION",
  message: "USAGE_RECORD_KIND_MESSAGE",
  delegation: "USAGE_RECORD_KIND_DELEGATION",
};

const RECORD_KINDS = ["all", "session", "message", "delegation"];
const GROUPINGS = ["model", "device", "day", "agent"];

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

// dateOnly keeps the UTC calendar date of an RFC3339 timestamp. Series DAY keys
// already arrive in this shape.
export function dateOnly(value) {
  const raw = text(value);
  return raw.length >= 10 ? raw.slice(0, 10) : raw;
}

// windowFromDate converts a date input to the UTC start instant.
function windowFromDate(value) {
  const raw = text(value).trim();
  if (!raw) return "";
  return `${raw}T00:00:00.000Z`;
}

// windowToDate is exclusive: the selected end day is included in full.
function windowToDate(value) {
  const raw = text(value).trim();
  if (!raw) return "";
  const start = new Date(`${raw}T00:00:00.000Z`);
  if (Number.isNaN(start.getTime())) return "";
  start.setUTCDate(start.getUTCDate() + 1);
  return start.toISOString();
}

function normalizeSummary(raw) {
  return {
    totalSpentUsd: text(pick(raw, "totalSpentUsd", "total_spent_usd")),
    reservedUsd: text(pick(raw, "reservedUsd", "reserved_usd")),
    budgetUsd: text(pick(raw, "budgetUsd", "budget_usd")),
    budgetPeriodStart: text(pick(raw, "budgetPeriodStart", "budget_period_start")),
    periodStart: text(pick(raw, "periodStart", "period_start")),
    periodEnd: text(pick(raw, "periodEnd", "period_end")),
    generatedAt: text(pick(raw, "generatedAt", "generated_at")),
    utilization: number(raw?.utilization),
    sessionCount: number(pick(raw, "sessionCount", "session_count")),
    messageCount: number(pick(raw, "messageCount", "message_count")),
    delegationSpentUsd: text(pick(raw, "delegationSpentUsd", "delegation_spent_usd")),
    delegationReservedUsd: text(pick(raw, "delegationReservedUsd", "delegation_reserved_usd")),
    source: text(raw?.source).toLowerCase(),
    series: (Array.isArray(raw?.series) ? raw.series : []).map((point) => ({
      key: text(point.key),
      spentUsd: text(pick(point, "spentUsd", "spent_usd")),
      inputTokens: number(pick(point, "inputTokens", "input_tokens")),
      outputTokens: number(pick(point, "outputTokens", "output_tokens")),
      sessionCount: number(pick(point, "sessionCount", "session_count")),
    })),
  };
}

function normalizeRecord(raw) {
  if (raw?.session) {
    const item = raw.session;
    return {
      kind: "session",
      id: text(item.id),
      status: text(item.status).toLowerCase(),
      costUsd: text(pick(item, "spentUsd", "spent_usd")),
      reservedUsd: text(pick(item, "reservedUsd", "reserved_usd")),
      maxBudgetUsd: text(pick(item, "maxBudgetUsd", "max_budget_usd")),
      agentId: text(pick(item, "agentId", "agent_id")),
      deviceId: text(pick(item, "deviceId", "device_id")),
      createdAt: text(pick(item, "createdAt", "created_at")),
    };
  }
  if (raw?.message) {
    const item = raw.message;
    return {
      kind: "message",
      id: text(item.id),
      sessionId: text(pick(item, "sessionId", "session_id")),
      modelId: text(pick(item, "modelId", "model_id")),
      deviceId: text(pick(item, "deviceId", "device_id")),
      role: text(item.role),
      status: text(item.status).toLowerCase(),
      costUsd: text(pick(item, "costUsd", "cost_usd")),
      inputTokens: number(pick(item, "inputTokens", "input_tokens")),
      outputTokens: number(pick(item, "outputTokens", "output_tokens")),
      createdAt: text(pick(item, "createdAt", "created_at")),
      settledAt: text(pick(item, "settledAt", "settled_at")),
    };
  }
  if (raw?.delegation) {
    const item = raw.delegation;
    return {
      kind: "delegation",
      id: text(item.id),
      parentSessionId: text(pick(item, "parentSessionId", "parent_session_id")),
      childSessionId: text(pick(item, "childSessionId", "child_session_id")),
      status: text(item.status).toLowerCase(),
      costUsd: text(pick(item, "spentUsd", "spent_usd")),
      reservedUsd: text(pick(item, "reservedUsd", "reserved_usd")),
      budgetLimitUsd: text(pick(item, "budgetLimitUsd", "budget_limit_usd")),
      createdAt: text(pick(item, "createdAt", "created_at")),
    };
  }
  return null;
}

export async function getUsageSummary(workspaceId, { periodStart, periodEnd, groupBy, limit }) {
  const body = { workspaceId };
  if (periodStart) body.periodStart = periodStart;
  if (periodEnd) body.periodEnd = periodEnd;
  if (groupBy) body.groupBy = groupBy;
  if (Number.isInteger(limit) && limit > 0) body.limit = limit;
  const response = await rpc(PATHS.summary, body, { workspaceId });
  return normalizeSummary(response);
}

export async function listUsageRecords(
  workspaceId,
  { kind, from, to, limit = 25, offset = 0 } = {},
) {
  const body = { workspaceId, limit, offset };
  if (kind && KIND_PROTO[kind]) body.kind = KIND_PROTO[kind];
  if (from) body.from = from;
  if (to) body.to = to;
  const response = await rpc(PATHS.records, body, { workspaceId });
  return {
    records: (Array.isArray(response.records) ? response.records : [])
      .map(normalizeRecord)
      .filter(Boolean),
    totalCount: number(pick(response, "totalCount", "total_count")),
  };
}

function periodKindKey(value) {
  if (typeof value === "number") {
    return { 1: "calendar_month", 2: "budget_period" }[value] || "";
  }
  const raw = text(value).trim().toLowerCase();
  if (!raw) return "";
  if (/^\d+$/.test(raw)) return periodKindKey(Number(raw));
  const short = raw.startsWith("usage_period_kind_")
    ? raw.slice("usage_period_kind_".length)
    : raw;
  return short === "unspecified" ? "" : short;
}

function normalizeSnapshot(raw) {
  if (!raw) return null;
  return {
    id: text(raw.id),
    periodKind: periodKindKey(pick(raw, "periodKind", "period_kind")),
    periodStart: text(pick(raw, "periodStart", "period_start")),
    periodEnd: text(pick(raw, "periodEnd", "period_end")),
    totalSpentUsd: text(pick(raw, "totalSpentUsd", "total_spent_usd")),
    reservedUsd: text(pick(raw, "reservedUsd", "reserved_usd")),
    settledMessageCostUsd: text(
      pick(raw, "settledMessageCostUsd", "settled_message_cost_usd"),
    ),
    delegationSpentUsd: text(pick(raw, "delegationSpentUsd", "delegation_spent_usd")),
    delegationReservedUsd: text(
      pick(raw, "delegationReservedUsd", "delegation_reserved_usd"),
    ),
    sessionCount: number(pick(raw, "sessionCount", "session_count")),
    messageCount: number(pick(raw, "messageCount", "message_count")),
    generatedAt: text(pick(raw, "generatedAt", "generated_at")),
    createdAt: text(pick(raw, "createdAt", "created_at")),
  };
}

export async function listUsageSnapshots(
  workspaceId,
  { periodStart, periodEnd, limit = 10, offset = 0 } = {},
) {
  const body = { workspaceId, limit, offset };
  if (periodStart) body.periodStart = periodStart;
  if (periodEnd) body.periodEnd = periodEnd;
  const response = await rpc(PATHS.snapshots, body, { workspaceId });
  return {
    snapshots: (Array.isArray(response.snapshots) ? response.snapshots : [])
      .map(normalizeSnapshot)
      .filter(Boolean),
    totalCount: number(pick(response, "totalCount", "total_count")),
  };
}

// --- state transitions ----------------------------------------------------

export function setUsageGroupBy(view, groupBy) {
  if (!GROUPINGS.includes(groupBy) || view.usageGroupBy === groupBy) return;
  view.usageGroupBy = groupBy;
  view.load();
}

export function setUsagePeriod(view, { start, end }) {
  view.usagePeriodStart = text(start).trim();
  view.usagePeriodEnd = text(end).trim();
  // A manual window overrides a snapshot selection; the summary goes back to
  // live aggregation unless the window exactly matches a closed snapshot.
  view.usageSnapshotPeriod = null;
  view.load();
}

export function resetUsagePeriod(view) {
  view.usagePeriodStart = "";
  view.usagePeriodEnd = "";
  view.usageSnapshotPeriod = null;
  view.load();
}

// selectUsageSnapshot loads the exact closed period behind one snapshot. The
// date inputs track it for orientation, but the exact timestamps are what make
// GetUsageSummary return source=snapshot.
export function selectUsageSnapshot(view, snapshot) {
  if (!snapshot) return;
  view.usageSnapshotPeriod = {
    start: snapshot.periodStart,
    end: snapshot.periodEnd,
  };
  view.usagePeriodStart = dateOnly(snapshot.periodStart);
  if (snapshot.periodEnd) {
    const end = new Date(snapshot.periodEnd);
    if (!Number.isNaN(end.getTime())) {
      end.setUTCMilliseconds(end.getUTCMilliseconds() - 1);
      view.usagePeriodEnd = dateOnly(end.toISOString());
    }
  }
  view.usageRecordOffset = 0;
  view.load();
}

export function clearUsageSnapshot(view) {
  view.usageSnapshotPeriod = null;
  view.usagePeriodStart = "";
  view.usagePeriodEnd = "";
  view.load();
}

export function setUsageSnapshotRange(view, { from, to }) {
  view.usageSnapshotFrom = text(from).trim();
  view.usageSnapshotTo = text(to).trim();
  view.usageSnapshotOffset = 0;
  view.load();
}

export function setUsageSnapshotPage(view, delta) {
  const pageSize = view.usageSnapshotPageSize;
  const next = Math.max(
    0,
    Math.min(
      view.usageSnapshotOffset + delta * pageSize,
      Math.max(0, view.usageSnapshotTotal - 1),
    ),
  );
  if (next === view.usageSnapshotOffset) return;
  view.usageSnapshotOffset = next;
  view.load();
}

export function setUsageRecordKind(view, kind) {
  if (!RECORD_KINDS.includes(kind) || view.usageRecordKind === kind) return;
  view.usageRecordKind = kind;
  view.usageRecordOffset = 0;
  view.usageRecordsOffset = 0;
  view.load();
}

export function setUsageRecordRange(view, { from, to }) {
  view.usageRecordFrom = text(from).trim();
  view.usageRecordTo = text(to).trim();
  view.usageRecordOffset = 0;
  view.usageRecordsOffset = 0;
  view.load();
}

export function setUsageRecordPage(view, delta) {
  const total = view.usageRecordTotal;
  const pageSize = view.usagePageSize;
  const next = Math.max(0, Math.min(view.usageRecordOffset + delta * pageSize, Math.max(0, total - 1)));
  if (next === view.usageRecordOffset) return;
  view.usageRecordOffset = next;
  view.load();
}

export async function loadUsageSection(view, seq = view.loadSeq) {
  const workspaceId = view.activeWorkspaceId();
  // Capture the request parameters before the first await. A page or filter
  // change while these reads are in flight supersedes this result, and applying
  // it would render rows for a page other than the one the user asked for.
  const offset = view.usageRecordOffset;
  const kind = view.usageRecordKind;
  const from = windowFromDate(view.usageRecordFrom);
  const to = windowToDate(view.usageRecordTo);
  const groupBy = view.usageGroupBy;
  const snapshotPeriod = view.usageSnapshotPeriod;
  const snapshotOffset = view.usageSnapshotOffset;
  const [summary, records, snapshots] = await Promise.all([
    getUsageSummary(workspaceId, {
      periodStart: snapshotPeriod
        ? snapshotPeriod.start
        : windowFromDate(view.usagePeriodStart),
      periodEnd: snapshotPeriod ? snapshotPeriod.end : windowToDate(view.usagePeriodEnd),
      groupBy: GROUP_BY_PROTO[groupBy],
      limit: 100,
    }),
    listUsageRecords(workspaceId, {
      kind,
      from,
      to,
      limit: view.usagePageSize,
      offset,
    }),
    listUsageSnapshots(workspaceId, {
      periodStart: windowFromDate(view.usageSnapshotFrom),
      periodEnd: windowToDate(view.usageSnapshotTo),
      limit: view.usageSnapshotPageSize,
      offset: snapshotOffset,
    }),
  ]);
  if (seq !== view.loadSeq) return;
  view.usage = summary;
  view.usageRecords = records.records;
  view.usageRecordsOffset = offset;
  view.usageRecordTotal = records.totalCount;
  view.usageSnapshots = snapshots.snapshots;
  view.usageSnapshotsOffset = snapshotOffset;
  view.usageSnapshotTotal = snapshots.totalCount;
  if (records.records.length === 0 && offset > 0) {
    view.usageRecordOffset = 0;
  }
  if (snapshots.snapshots.length === 0 && snapshotOffset > 0) {
    view.usageSnapshotOffset = 0;
  }
}

export function usageHasRows(view) {
  return Boolean(view.usage && view.usage.series.length > 0);
}

// --- rendering ------------------------------------------------------------

function money(value) {
  const raw = text(value);
  return raw ? `$${raw}` : "—";
}

function utilizationPercent(summary) {
  if (!summary || number(summary.budgetUsd) <= 0) return 0;
  return Math.round(Math.min(1, Math.max(0, summary.utilization)) * 100);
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

function dateInput(testId, value, onChange, label = "") {
  return el("input", {
    class: "input input--sm admin-filter-input",
    type: "date",
    value: value || "",
    attrs: label ? { "data-testid": testId, "aria-label": label } : { "data-testid": testId },
    onChange,
  });
}

export function renderUsageFilters(view, container) {
  container.appendChild(el("span", { class: "admin-filter-label", text: t("admin.usage.groupBy") }));
  for (const groupBy of GROUPINGS) {
    container.appendChild(
      filterChip(view, {
        testId: `usage-groupby-${groupBy}`,
        active: view.usageGroupBy === groupBy,
        label: t(`admin.usage.groupBy.${groupBy}`),
        onClick: () => setUsageGroupBy(view, groupBy),
      }),
    );
  }
  container.appendChild(
    el("span", { class: "admin-filter-label", text: t("admin.usage.period") }),
  );
  container.appendChild(
    dateInput(
      "usage-period-start",
      view.usagePeriodStart,
      (event) =>
        setUsagePeriod(view, {
          start: event.currentTarget.value,
          end: view.usagePeriodEnd,
        }),
      t("admin.usage.filter.from"),
    ),
  );
  container.appendChild(
    dateInput(
      "usage-period-end",
      view.usagePeriodEnd,
      (event) =>
        setUsagePeriod(view, {
          start: view.usagePeriodStart,
          end: event.currentTarget.value,
        }),
      t("admin.usage.filter.to"),
    ),
  );
  container.appendChild(
    el("button", {
      class: "btn btn--sm btn--ghost",
      type: "button",
      text: t("admin.usage.periodReset"),
      attrs: { "data-testid": "usage-period-reset" },
      onClick: () => resetUsagePeriod(view),
    }),
  );
}

function renderSeriesTable(view, rows) {
  const series = view.usage?.series || [];
  if (series.length === 0) {
    rows.appendChild(listState("empty", { title: t("admin.usage.series.empty") }));
    return;
  }
  const body = el("tbody");
  for (const point of series) {
    body.appendChild(
      el(
        "tr",
        {
          attrs: {
            "data-testid": "usage-series-row",
            "data-key": point.key,
          },
        },
        [
          el("td", { class: "mono", text: point.key || t("admin.usage.series.nullKey") }),
          el("td", {
            class: "mono",
            text: money(point.spentUsd),
            attrs: { "data-testid": "usage-series-spend" },
          }),
          el("td", {
            class: "mono",
            text: `${point.inputTokens} / ${point.outputTokens}`,
            attrs: { "data-testid": "usage-series-tokens" },
          }),
          el("td", {
            class: "mono",
            text: String(point.sessionCount),
            attrs: { "data-testid": "usage-series-sessions" },
          }),
        ],
      ),
    );
  }
  rows.appendChild(
    el("div", { class: "admin-table-wrap" }, [
      el("table", { class: "admin-table" }, [
        el("thead", {}, [
          el("tr", {}, [
            el("th", { text: t("admin.usage.series.key") }),
            el("th", { text: t("admin.usage.series.spend") }),
            el("th", { text: t("admin.usage.series.tokens") }),
            el("th", { text: t("admin.usage.series.sessions") }),
          ]),
        ]),
        body,
      ]),
    ]),
  );
  rows.appendChild(
    el("p", {
      class: "set-note",
      text: tn("admin.usage.series.count", series.length),
    }),
  );
}

export function renderUsageList(view, rows) {
  renderSeriesTable(view, rows);
}

function renderSummary(view, detail) {
  const summary = view.usage;
  if (!summary) {
    detail.appendChild(
      detailState(t("admin.usage.title"), t("admin.usage.emptyDesc")),
    );
    return;
  }
  const hasBudget = number(summary.budgetUsd) > 0;
  const percent = utilizationPercent(summary);
  const snapshotSource = summary.source === "snapshot";
  const sourceChip = chip(
    snapshotSource
      ? t("admin.usage.source.snapshot")
      : t("admin.usage.source.live"),
    snapshotSource ? "chip--accent" : "chip--success",
  );
  sourceChip.setAttribute("data-testid", "usage-source");
  detail.appendChild(
    el("div", { class: "admin-detail-head" }, [
      el("h2", { class: "admin-detail-title", text: t("admin.usage.title") }),
      sourceChip,
      chip(
        hasBudget
          ? t("admin.usage.utilizationValue", { percent })
          : t("admin.usage.unlimited"),
        hasBudget ? (percent >= 90 ? "chip--danger" : "") : "",
      ),
    ]),
  );
  detail.appendChild(
    el("p", {
      class: "set-note",
      attrs: { "data-testid": "usage-period" },
      text: t("admin.usage.periodEffective", {
        start: dateOnly(summary.periodStart),
        end: dateOnly(summary.periodEnd),
      }),
    }),
  );

  const budget = el("progress", {
    class: "admin-progress",
    max: 100,
    value: Math.min(100, percent),
    attrs: {
      "data-testid": "usage-utilization-bar",
      "data-percent": String(percent),
      "aria-label": t("admin.usage.utilization"),
    },
  });
  const summaryBlock = el(
    "section",
    { class: "admin-usage-summary", attrs: { "data-testid": "usage-summary" } },
    [
      el("div", { class: "admin-facts" }, [
        fact(t("admin.usage.budget"), hasBudget ? money(summary.budgetUsd) : t("admin.usage.unlimited"), "usage-budget"),
        fact(t("admin.usage.spent"), money(summary.totalSpentUsd), "usage-spent"),
        fact(t("admin.usage.reserved"), money(summary.reservedUsd), "usage-reserved"),
        fact(
          t("admin.usage.utilization"),
          hasBudget ? `${percent}%` : t("admin.usage.unlimited"),
          "usage-utilization",
        ),
        fact(t("admin.usage.sessions"), String(summary.sessionCount), "usage-sessions"),
        fact(t("admin.usage.messages"), String(summary.messageCount), "usage-messages"),
        fact(
          t("admin.usage.delegationSpent"),
          money(summary.delegationSpentUsd),
          "usage-delegation-spent",
        ),
        fact(
          t("admin.usage.delegationReserved"),
          money(summary.delegationReservedUsd),
          "usage-delegation-reserved",
        ),
      ]),
      budget,
      el("p", {
        class: "set-note",
        text: t("admin.usage.generated", { time: formatTime(summary.generatedAt) }),
      }),
      el("p", { class: "set-note", text: t("admin.usage.accountingNote") }),
    ],
  );
  if (view.usageSnapshotPeriod) {
    summaryBlock.appendChild(
      el("div", { class: "admin-actions" }, [
        el("button", {
          class: "btn btn--sm btn--ghost",
          type: "button",
          text: t("admin.usage.snapshot.clear"),
          attrs: { "data-testid": "usage-snapshot-clear" },
          onClick: () => clearUsageSnapshot(view),
        }),
      ]),
    );
  }
  detail.appendChild(summaryBlock);
}

function periodKindLabel(kind) {
  const key = `admin.usage.snapshot.kind.${kind || "unknown"}`;
  return t(key);
}

function renderSnapshots(view, detail) {
  detail.appendChild(
    el("h3", {
      class: "admin-section-title",
      text: t("admin.usage.snapshots"),
      attrs: { "data-testid": "usage-snapshots-title" },
    }),
  );
  detail.appendChild(el("p", { class: "set-note", text: t("admin.usage.snapshot.hint") }));

  const controls = el("div", { class: "admin-filters" }, [
    dateInput(
      "usage-snapshot-from",
      view.usageSnapshotFrom,
      (event) =>
        setUsageSnapshotRange(view, {
          from: event.currentTarget.value,
          to: view.usageSnapshotTo,
        }),
      t("admin.usage.filter.from"),
    ),
    dateInput(
      "usage-snapshot-to",
      view.usageSnapshotTo,
      (event) =>
        setUsageSnapshotRange(view, {
          from: view.usageSnapshotFrom,
          to: event.currentTarget.value,
        }),
      t("admin.usage.filter.to"),
    ),
  ]);
  detail.appendChild(controls);
  detail.appendChild(countLine(tn("admin.usage.snapshot.count", view.usageSnapshotTotal)));

  const snapshots = view.usageSnapshots || [];
  if (snapshots.length === 0) {
    detail.appendChild(listState("empty", { title: t("admin.usage.snapshot.empty") }));
    return;
  }

  const activeId = view.usageSnapshotPeriod
    ? snapshots.find(
        (snapshot) =>
          snapshot.periodStart === view.usageSnapshotPeriod.start &&
          snapshot.periodEnd === view.usageSnapshotPeriod.end,
      )?.id
    : "";
  const body = el("tbody");
  for (const snapshot of snapshots) {
    body.appendChild(
      el(
        "tr",
        {
          attrs: {
            "data-testid": "usage-snapshot-row",
            "data-id": snapshot.id,
            "data-active": snapshot.id === activeId ? "true" : "false",
          },
        },
        [
          el("td", { class: "mono", text: dateOnly(snapshot.periodStart) }),
          el("td", { class: "mono", text: dateOnly(snapshot.periodEnd) }),
          el("td", {
            class: "mono",
            text: money(snapshot.totalSpentUsd),
            attrs: { "data-testid": "usage-snapshot-total" },
          }),
          el("td", { class: "mono", text: money(snapshot.settledMessageCostUsd) }),
          el("td", { class: "mono", text: money(snapshot.delegationSpentUsd) }),
          el("td", { class: "mono", text: String(snapshot.sessionCount) }),
          el("td", { class: "mono", text: String(snapshot.messageCount) }),
          el("td", { class: "mono", text: formatTime(snapshot.generatedAt || snapshot.createdAt) }),
          el("td", {}, [
            el("button", {
              class: "btn btn--sm",
              type: "button",
              text: t("admin.usage.snapshot.load"),
              attrs: {
                "data-testid": "usage-snapshot-load",
                "aria-label": t("admin.usage.snapshot.loadAria", {
                  start: dateOnly(snapshot.periodStart),
                  end: dateOnly(snapshot.periodEnd),
                }),
              },
              onClick: () => selectUsageSnapshot(view, snapshot),
            }),
          ]),
        ],
      ),
    );
  }
  detail.appendChild(
    el("div", { class: "admin-table-wrap" }, [
      el("table", { class: "admin-table" }, [
        el("thead", {}, [
          el("tr", {}, [
            el("th", { text: t("admin.usage.snapshot.start") }),
            el("th", { text: t("admin.usage.snapshot.end") }),
            el("th", { text: t("admin.usage.snapshot.total") }),
            el("th", { text: t("admin.usage.snapshot.messageCost") }),
            el("th", { text: t("admin.usage.snapshot.delegation") }),
            el("th", { text: t("admin.usage.snapshot.sessions") }),
            el("th", { text: t("admin.usage.snapshot.messages") }),
            el("th", { text: t("admin.usage.snapshot.generated") }),
            el("th", { text: "" }),
          ]),
        ]),
        body,
      ]),
    ]),
  );
  detail.appendChild(
    el("p", {
      class: "set-note",
      text: t("admin.usage.snapshot.kindValue", {
        kind: periodKindLabel(snapshots[0]?.periodKind),
      }),
    }),
  );

  const pageOffset = Number.isFinite(view.usageSnapshotsOffset)
    ? view.usageSnapshotsOffset
    : view.usageSnapshotOffset;
  const pageStart = pageOffset + 1;
  const pageEnd = Math.min(pageOffset + snapshots.length, view.usageSnapshotTotal);
  detail.appendChild(
    el("div", { class: "admin-pager" }, [
      el("button", {
        class: "btn btn--sm",
        type: "button",
        text: t("admin.page.prev"),
        attrs: { "data-testid": "usage-snapshot-prev" },
        disabled: pageOffset <= 0,
        onClick: () => setUsageSnapshotPage(view, -1),
      }),
      el("span", {
        class: "set-note",
        text: t("admin.page.range", {
          from: pageStart,
          to: pageEnd,
          total: view.usageSnapshotTotal,
        }),
        attrs: { "data-testid": "usage-snapshot-page" },
      }),
      el("button", {
        class: "btn btn--sm",
        type: "button",
        text: t("admin.page.next"),
        attrs: { "data-testid": "usage-snapshot-next" },
        disabled: pageEnd >= view.usageSnapshotTotal,
        onClick: () => setUsageSnapshotPage(view, 1),
      }),
    ]),
  );
}

function fact(label, value, testId) {
  return el("div", { class: "admin-fact" }, [
    el("span", { class: "admin-fact-label", text: label }),
    el("span", {
      class: "admin-fact-value",
      text: value,
      attrs: testId ? { "data-testid": testId } : undefined,
    }),
  ]);
}

function renderRecords(view, detail) {
  detail.appendChild(
    el("h3", { class: "admin-section-title", text: t("admin.usage.records") }),
  );
  const controls = el("div", { class: "admin-filters" }, [
    ...RECORD_KINDS.map((kind) =>
      filterChip(view, {
        testId: `usage-record-kind-${kind}`,
        active: view.usageRecordKind === kind,
        label: t(`admin.usage.recordKind.${kind}`),
        onClick: () => setUsageRecordKind(view, kind),
      }),
    ),
  ]);
  controls.appendChild(
    dateInput(
      "usage-record-from",
      view.usageRecordFrom,
      (event) =>
        setUsageRecordRange(view, {
          from: event.currentTarget.value,
          to: view.usageRecordTo,
        }),
      t("admin.usage.filter.from"),
    ),
  );
  controls.appendChild(
    dateInput(
      "usage-record-to",
      view.usageRecordTo,
      (event) =>
        setUsageRecordRange(view, {
          from: view.usageRecordFrom,
          to: event.currentTarget.value,
        }),
      t("admin.usage.filter.to"),
    ),
  );
  detail.appendChild(controls);

  const records = view.usageRecords || [];
  detail.appendChild(countLine(tn("admin.usage.recordsCount", view.usageRecordTotal)));
  if (records.length === 0) {
    detail.appendChild(
      listState("empty", { title: t("admin.usage.records.empty") }),
    );
    return;
  }

  const body = el("tbody");
  for (const record of records) {
    body.appendChild(
      el(
        "tr",
        {
          attrs: {
            "data-testid": "usage-record-row",
            "data-kind": record.kind,
            "data-id": record.id,
          },
        },
        [
          el("td", {}, [chip(t(`admin.usage.recordKind.${record.kind}`))]),
          el("td", {
            class: "mono",
            text: shortID(record.id, 12),
            attrs: { "data-testid": "usage-record-id", title: record.id },
          }),
          el("td", {
            class: "mono",
            text: record.status || "—",
            attrs: { "data-testid": "usage-record-status" },
          }),
          el("td", {
            class: "mono",
            text: money(record.costUsd),
            attrs: { "data-testid": "usage-record-cost" },
          }),
          el("td", {
            class: "mono",
            text: formatTime(record.createdAt),
            attrs: { "data-testid": "usage-record-time" },
          }),
        ],
      ),
    );
  }
  detail.appendChild(
    el("div", { class: "admin-table-wrap" }, [
      el("table", { class: "admin-table" }, [
        el("thead", {}, [
          el("tr", {}, [
            el("th", { text: t("admin.usage.record.kind") }),
            el("th", { text: t("admin.usage.record.id") }),
            el("th", { text: t("admin.usage.record.status") }),
            el("th", { text: t("admin.usage.record.cost") }),
            el("th", { text: t("admin.usage.record.time") }),
          ]),
        ]),
        body,
      ]),
    ]),
  );

  // The pager describes the page that is actually rendered. While a request is
  // in flight the requested offset is already ahead of these rows.
  const pageOffset = Number.isFinite(view.usageRecordsOffset)
    ? view.usageRecordsOffset
    : view.usageRecordOffset;
  const pageStart = pageOffset + 1;
  const pageEnd = Math.min(
    pageOffset + records.length,
    view.usageRecordTotal,
  );
  const prev = el("button", {
    class: "btn btn--sm",
    type: "button",
    text: t("admin.page.prev"),
    attrs: { "data-testid": "usage-record-prev" },
    disabled: pageOffset <= 0,
    onClick: () => setUsageRecordPage(view, -1),
  });
  const next = el("button", {
    class: "btn btn--sm",
    type: "button",
    text: t("admin.page.next"),
    attrs: { "data-testid": "usage-record-next" },
    disabled: pageEnd >= view.usageRecordTotal,
    onClick: () => setUsageRecordPage(view, 1),
  });
  detail.appendChild(
    el("div", { class: "admin-pager" }, [
      prev,
      el("span", {
        class: "set-note",
        text: t("admin.page.range", { from: pageStart, to: pageEnd, total: view.usageRecordTotal }),
        attrs: { "data-testid": "usage-record-page" },
      }),
      next,
    ]),
  );
}

export function renderUsageDetail(view, detail) {
  renderSummary(view, detail);
  renderSnapshots(view, detail);
  renderRecords(view, detail);
}
