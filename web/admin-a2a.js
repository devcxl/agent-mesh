// Read-only A2A delegation monitor (issue #123, Phase B2). Transport, filters,
// list and the detail drawer live in this module.
//
// The projection deliberately has no ticket field: the browser never requests
// or renders the Delegation Ticket JWT or ticket_jti. Everything here is
// read-only, matching DelegationService.ListDelegations/GetDelegation.

import { rpc } from "./api.js";
import { el, formatTime, shortID } from "./dom.js";
import { t, tn } from "./i18n/index.js";
import {
  chip,
  countLine,
  detailState,
  listState,
  rowButton,
  rowHead,
  rowMeta,
  textInput,
} from "./admin-kit.js";

const PATHS = {
  list: "/a2a.v1.DelegationService/ListDelegations",
  detail: "/a2a.v1.DelegationService/GetDelegation",
};

const STATUSES = [
  "pending",
  "dispatched",
  "running",
  "waiting_approval",
  "completed",
  "failed",
  "timed_out",
  "cancelled",
];

const STATUS_PROTO = (status) => `DELEGATION_STATUS_${status.toUpperCase()}`;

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

function enumKey(value, prefix, numeric = {}) {
  if (typeof value === "number") return numeric[value] || "";
  const raw = text(value).trim().toLowerCase();
  if (!raw) return "";
  if (/^\d+$/.test(raw)) return numeric[Number(raw)] || "";
  return raw.startsWith(prefix) ? raw.slice(prefix.length) : raw;
}

export function delegationStatusKey(value) {
  return enumKey(value, "delegation_status_", {
    1: "pending",
    2: "dispatched",
    3: "running",
    4: "waiting_approval",
    5: "completed",
    6: "failed",
    7: "timed_out",
    8: "cancelled",
  });
}

export function mergeStatusKey(value) {
  return enumKey(value, "merge_status_", {
    1: "none",
    2: "pending",
    3: "applied",
    4: "conflict",
    5: "rejected",
  });
}

export function collaborationModeKey(value) {
  return enumKey(value, "collaboration_mode_", {
    1: "delegate",
    2: "handoff",
    3: "consult",
    4: "broadcast",
  });
}

function gitArtifactKindKey(value) {
  return enumKey(value, "git_artifact_kind_", { 1: "bundle", 2: "patch" });
}

function normalizeDelegation(raw) {
  return {
    id: text(raw?.id),
    workspaceId: text(pick(raw, "workspaceId", "workspace_id")),
    parentSessionId: text(pick(raw, "parentSessionId", "parent_session_id")),
    childSessionId: text(pick(raw, "childSessionId", "child_session_id")),
    sourceAgentId: text(pick(raw, "sourceAgentId", "source_agent_id")),
    sourceDeviceId: text(pick(raw, "sourceDeviceId", "source_device_id")),
    targetAgentId: text(pick(raw, "targetAgentId", "target_agent_id")),
    targetDeviceId: text(pick(raw, "targetDeviceId", "target_device_id")),
    collaborationMode: collaborationModeKey(
      pick(raw, "collaborationMode", "collaboration_mode"),
    ),
    delegationDepth: number(pick(raw, "delegationDepth", "delegation_depth")),
    callChain: (Array.isArray(pick(raw, "callChain", "call_chain"))
      ? pick(raw, "callChain", "call_chain")
      : []
    ).map(text),
    status: delegationStatusKey(raw?.status),
    budgetLimitUsd: text(pick(raw, "budgetLimitUsd", "budget_limit_usd")),
    spentUsd: text(pick(raw, "spentUsd", "spent_usd")),
    reservedBudgetUsd: text(pick(raw, "reservedBudgetUsd", "reserved_budget_usd")),
    gitSyncRef: text(pick(raw, "gitSyncRef", "git_sync_ref")),
    gitPatchAttachmentId: text(pick(raw, "gitPatchAttachmentId", "git_patch_attachment_id")),
    returnArtifactId: text(pick(raw, "returnArtifactId", "return_artifact_id")),
    dispatchedAt: text(pick(raw, "dispatchedAt", "dispatched_at")),
    completedAt: text(pick(raw, "completedAt", "completed_at")),
    deadlineAt: text(pick(raw, "deadlineAt", "deadline_at")),
    createdAt: text(pick(raw, "createdAt", "created_at")),
    mergeStatus: mergeStatusKey(pick(raw, "mergeStatus", "merge_status")),
  };
}

function normalizeArtifact(raw) {
  if (!raw) return null;
  return {
    attachmentId: text(pick(raw, "attachmentId", "attachment_id")),
    kind: gitArtifactKindKey(raw?.kind),
    filename: text(raw?.filename),
    mimeType: text(pick(raw, "mimeType", "mime_type")),
    sizeBytes: number(pick(raw, "sizeBytes", "size_bytes")),
    sha256: text(raw?.sha256),
  };
}

// --- transport -------------------------------------------------------------

export async function listDelegations(
  workspaceId,
  {
    status,
    parentSessionId,
    targetAgentId,
    from,
    to,
    limit = 25,
    offset = 0,
  } = {},
) {
  const body = { workspaceId, limit, offset };
  if (status) body.status = [STATUS_PROTO(status)];
  if (parentSessionId) body.parentSessionId = parentSessionId;
  if (targetAgentId) body.targetAgentId = targetAgentId;
  if (from) body.from = from;
  if (to) body.to = to;
  const response = await rpc(PATHS.list, body, { workspaceId });
  return {
    delegations: (Array.isArray(response.delegations) ? response.delegations : []).map(
      normalizeDelegation,
    ),
    totalCount: number(pick(response, "totalCount", "total_count")),
  };
}

export async function getDelegation(workspaceId, delegationId) {
  const response = await rpc(
    PATHS.detail,
    { workspaceId, delegationId },
    { workspaceId },
  );
  const detail = response.detail || {};
  return {
    delegation: normalizeDelegation(detail.delegation || {}),
    returnArtifact: normalizeArtifact(detail.returnArtifact || detail.return_artifact),
    timeline: (Array.isArray(detail.timeline) ? detail.timeline : []).map((entry) => ({
      event: text(entry.event),
      at: text(entry.at || entry.at_time),
    })),
  };
}

// --- state transitions -----------------------------------------------------

export function setDelegationStatus(view, status) {
  const next = status === "all" ? "" : status;
  if (next && !STATUSES.includes(next)) return;
  if (view.delegationStatus === next) return;
  view.delegationStatus = next;
  view.delegationOffset = 0;
  view.load();
}

export function applyDelegationFilters(view, { parentSessionId, targetAgentId, from, to }) {
  view.delegationParentId = text(parentSessionId).trim();
  view.delegationTargetId = text(targetAgentId).trim();
  view.delegationFrom = text(from).trim();
  view.delegationTo = text(to).trim();
  view.delegationOffset = 0;
  view.load();
}

export function clearDelegationFilters(view) {
  applyDelegationFilters(view, { parentSessionId: "", targetAgentId: "", from: "", to: "" });
}

export function setDelegationPage(view, delta) {
  const next = Math.max(
    0,
    Math.min(
      view.delegationOffset + delta * view.delegationPageSize,
      Math.max(0, view.delegationTotal - 1),
    ),
  );
  if (next === view.delegationOffset) return;
  view.delegationOffset = next;
  view.load();
}

function windowFromDate(value) {
  const raw = text(value).trim();
  return raw ? `${raw}T00:00:00.000Z` : "";
}

function windowToDate(value) {
  const raw = text(value).trim();
  if (!raw) return "";
  const date = new Date(`${raw}T00:00:00.000Z`);
  if (Number.isNaN(date.getTime())) return "";
  date.setUTCDate(date.getUTCDate() + 1);
  return date.toISOString();
}

export async function loadDelegationsSection(view) {
  const workspaceId = view.activeWorkspaceId();
  const result = await listDelegations(workspaceId, {
    status: view.delegationStatus,
    parentSessionId: view.delegationParentId,
    targetAgentId: view.delegationTargetId,
    from: windowFromDate(view.delegationFrom),
    to: windowToDate(view.delegationTo),
    limit: view.delegationPageSize,
    offset: view.delegationOffset,
  });
  view.delegations = result.delegations;
  view.delegationTotal = result.totalCount;
  if (result.delegations.length === 0 && view.delegationOffset > 0) {
    view.delegationOffset = 0;
  }
  if (view.selectedId && !result.delegations.some((item) => item.id === view.selectedId)) {
    view.selectedId = "";
    view.delegationDetail = null;
    view.delegationDetailError = "";
  }
}

export async function selectDelegation(view, delegationId) {
  if (!delegationId) return;
  view.selectedId = delegationId;
  view.delegationDetail = null;
  view.delegationDetailError = "";
  view.delegationDetailLoading = true;
  const seq = ++view.delegationDetailSeq;
  view.refresh();
  try {
    const detail = await getDelegation(view.activeWorkspaceId(), delegationId);
    if (seq !== view.delegationDetailSeq) return;
    view.delegationDetail = detail;
  } catch (err) {
    if (seq !== view.delegationDetailSeq) return;
    view.delegationDetailError = err && err.message ? err.message : t("admin.a2a.detailError");
  } finally {
    if (seq === view.delegationDetailSeq) {
      view.delegationDetailLoading = false;
      view.refresh();
    }
  }
}

export function delegationHasRows(view) {
  return (view.delegations || []).length > 0;
}

// --- rendering -------------------------------------------------------------

function statusLabel(status) {
  return t(`admin.a2a.status.${status || "unspecified"}`);
}

function statusTone(status) {
  if (status === "completed") return "chip--success";
  if (status === "failed" || status === "timed_out") return "chip--danger";
  if (status === "running" || status === "dispatched") return "chip--accent";
  if (status === "waiting_approval") return "chip--warn";
  return "";
}

function mergeLabel(status) {
  return t(`admin.a2a.merge.${status || "unspecified"}`);
}

function modeLabel(mode) {
  return t(`admin.a2a.mode.${mode || "unspecified"}`);
}

function money(value) {
  const raw = text(value);
  return raw ? `$${raw}` : "—";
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

function dateInput(testId, value) {
  return el("input", {
    class: "input input--sm admin-filter-input",
    type: "date",
    value: value || "",
    attrs: { "data-testid": testId },
  });
}

export function renderA2AFilters(view, container) {
  container.appendChild(
    filterChip(view, {
      testId: "a2a-status-all",
      active: !view.delegationStatus,
      label: t("admin.a2a.status.all"),
      onClick: () => setDelegationStatus(view, "all"),
    }),
  );
  for (const status of STATUSES) {
    container.appendChild(
      filterChip(view, {
        testId: `a2a-status-${status}`,
        active: view.delegationStatus === status,
        label: statusLabel(status),
        onClick: () => setDelegationStatus(view, status),
      }),
    );
  }

  const parent = textInput("a2a-parent-filter", view.delegationParentId, {
    placeholder: t("admin.a2a.filter.parent"),
  });
  const target = textInput("a2a-target-filter", view.delegationTargetId, {
    placeholder: t("admin.a2a.filter.target"),
  });
  const from = dateInput("a2a-from", view.delegationFrom);
  const to = dateInput("a2a-to", view.delegationTo);
  for (const control of [parent, target, from, to]) {
    control.classList.add("admin-filter-input");
  }
  const form = el(
    "form",
    {
      class: "admin-filter-form",
      novalidate: true,
      onSubmit: (event) => {
        event.preventDefault();
        applyDelegationFilters(view, {
          parentSessionId: parent.value,
          targetAgentId: target.value,
          from: from.value,
          to: to.value,
        });
      },
    },
    [
      parent,
      target,
      from,
      to,
      el("button", {
        class: "btn btn--sm",
        type: "submit",
        text: t("admin.a2a.filter.apply"),
        attrs: { "data-testid": "a2a-filter-apply" },
      }),
      el("button", {
        class: "btn btn--sm btn--ghost",
        type: "button",
        text: t("admin.a2a.filter.clear"),
        attrs: { "data-testid": "a2a-filter-clear" },
        onClick: () => clearDelegationFilters(view),
      }),
    ],
  );
  container.appendChild(form);
  container.appendChild(countLine(tn("admin.a2a.count", view.delegationTotal)));
}

export function renderA2AList(view, rows) {
  const delegations = view.delegations || [];
  if (delegations.length === 0) {
    rows.appendChild(listState("empty", { title: t("admin.a2a.empty") }));
    return;
  }
  for (const delegation of delegations) {
    rows.appendChild(
      rowButton(view, "a2a-row", delegation.id, () => view.select(delegation.id), [
        rowHead(shortID(delegation.id, 12), [
          chip(statusLabel(delegation.status), statusTone(delegation.status)),
          chip(t("admin.a2a.depthValue", { depth: delegation.delegationDepth })),
        ]),
        rowMeta([
          `${t("admin.a2a.parent")} ${shortID(delegation.parentSessionId, 8)}`,
          delegation.childSessionId
            ? `${t("admin.a2a.child")} ${shortID(delegation.childSessionId, 8)}`
            : "",
          `${t("admin.a2a.target")} ${shortID(delegation.targetAgentId, 8)}`,
          `${t("admin.a2a.spent")} ${money(delegation.spentUsd)}`,
          formatTime(delegation.createdAt),
        ]),
      ]),
    );
  }
  if (view.delegationTotal <= view.delegationPageSize && view.delegationOffset === 0) {
    return;
  }
  const pageStart = view.delegationOffset + 1;
  const pageEnd = Math.min(
    view.delegationOffset + delegations.length,
    view.delegationTotal,
  );
  rows.appendChild(
    el("div", { class: "admin-pager admin-pager--list" }, [
      el("button", {
        class: "btn btn--sm",
        type: "button",
        text: t("admin.page.prev"),
        attrs: { "data-testid": "a2a-prev" },
        disabled: view.delegationOffset <= 0,
        onClick: () => setDelegationPage(view, -1),
      }),
      el("span", {
        class: "set-note",
        text: t("admin.page.range", { from: pageStart, to: pageEnd, total: view.delegationTotal }),
        attrs: { "data-testid": "a2a-page" },
      }),
      el("button", {
        class: "btn btn--sm",
        type: "button",
        text: t("admin.page.next"),
        attrs: { "data-testid": "a2a-next" },
        disabled: pageEnd >= view.delegationTotal,
        onClick: () => setDelegationPage(view, 1),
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

export function renderA2ADetail(view, detail) {
  detail.appendChild(
    el("p", { class: "set-note", text: t("admin.a2a.readonlyDesc") }),
  );
  if (!view.selectedId) {
    detail.appendChild(detailState(t("admin.a2a.selectFirst"), t("admin.a2a.readonlyDesc")));
    return;
  }
  if (view.delegationDetailLoading) {
    detail.appendChild(listState("loading"));
    return;
  }
  if (view.delegationDetailError) {
    detail.appendChild(
      listState("error", {
        title: t("admin.a2a.detailError"),
        desc: view.delegationDetailError,
        action: el("button", {
          class: "btn btn--sm",
          type: "button",
          text: t("common.retry"),
          attrs: { "data-testid": "a2a-detail-retry" },
          onClick: () => selectDelegation(view, view.selectedId),
        }),
      }),
    );
    return;
  }
  const payload = view.delegationDetail;
  if (!payload) return;
  const delegation = payload.delegation;
  detail.appendChild(
    el("div", { class: "admin-detail-head" }, [
      el("h2", {
        class: "admin-detail-title",
        text: shortID(delegation.id, 16),
        attrs: { "data-testid": "a2a-detail-id", title: delegation.id },
      }),
      chip(statusLabel(delegation.status), statusTone(delegation.status)),
      chip(modeLabel(delegation.collaborationMode)),
      chip(t("admin.a2a.depthValue", { depth: delegation.delegationDepth })),
    ]),
  );

  detail.appendChild(
    el("div", { class: "admin-facts" }, [
      fact(t("admin.a2a.detail.parent"), delegation.parentSessionId, "a2a-parent"),
      fact(t("admin.a2a.detail.child"), delegation.childSessionId, "a2a-child"),
      fact(t("admin.a2a.detail.sourceAgent"), delegation.sourceAgentId),
      fact(t("admin.a2a.detail.sourceDevice"), delegation.sourceDeviceId),
      fact(t("admin.a2a.detail.targetAgent"), delegation.targetAgentId, "a2a-target-agent"),
      fact(t("admin.a2a.detail.targetDevice"), delegation.targetDeviceId, "a2a-target-device"),
      fact(t("admin.a2a.detail.mode"), modeLabel(delegation.collaborationMode), "a2a-mode"),
      fact(
        t("admin.a2a.detail.depth"),
        String(delegation.delegationDepth),
        "a2a-depth",
      ),
      fact(t("admin.a2a.detail.merge"), mergeLabel(delegation.mergeStatus), "a2a-merge"),
      fact(t("admin.a2a.detail.budget"), money(delegation.budgetLimitUsd), "a2a-budget"),
      fact(t("admin.a2a.detail.spent"), money(delegation.spentUsd), "a2a-spent"),
      fact(t("admin.a2a.detail.reserved"), money(delegation.reservedBudgetUsd), "a2a-reserved"),
      fact(t("admin.a2a.detail.created"), formatTime(delegation.createdAt), "a2a-created"),
      fact(t("admin.a2a.detail.dispatched"), formatTime(delegation.dispatchedAt)),
      fact(t("admin.a2a.detail.completed"), formatTime(delegation.completedAt)),
      fact(t("admin.a2a.detail.deadline"), formatTime(delegation.deadlineAt)),
      fact(t("admin.a2a.detail.gitRef"), delegation.gitSyncRef || "", "a2a-git-ref"),
      fact(
        t("admin.a2a.detail.gitPatch"),
        delegation.gitPatchAttachmentId || "",
        "a2a-git-patch",
      ),
    ]),
  );

  detail.appendChild(
    el("h3", { class: "admin-section-title", text: t("admin.a2a.callChain") }),
  );
  if (delegation.callChain.length === 0) {
    detail.appendChild(el("p", { class: "set-note", text: t("admin.a2a.callChainEmpty") }));
  } else {
    detail.appendChild(
      el(
        "ol",
        { class: "admin-call-chain", attrs: { "data-testid": "a2a-call-chain" } },
        delegation.callChain.map((id) => el("li", { class: "mono", text: id })),
      ),
    );
  }

  detail.appendChild(
    el("h3", { class: "admin-section-title", text: t("admin.a2a.returnArtifact") }),
  );
  const artifact = payload.returnArtifact;
  if (!artifact) {
    detail.appendChild(
      el("p", { class: "set-note", attrs: { "data-testid": "a2a-artifact-none" }, text: t("admin.a2a.artifactNone") }),
    );
  } else {
    detail.appendChild(
      el("div", { class: "admin-facts" }, [
        fact(t("admin.a2a.artifact.filename"), artifact.filename, "a2a-artifact-filename"),
        fact(t("admin.a2a.artifact.mime"), artifact.mimeType, "a2a-artifact-mime"),
        fact(
          t("admin.a2a.artifact.size"),
          t("admin.a2a.artifact.sizeValue", { size: artifact.sizeBytes }),
          "a2a-artifact-size",
        ),
        fact(t("admin.a2a.artifact.sha256"), artifact.sha256, "a2a-artifact-sha256"),
        fact(t("admin.a2a.artifact.kind"), artifact.kind || ""),
        fact(t("admin.a2a.artifact.id"), artifact.attachmentId),
      ]),
    );
  }

  detail.appendChild(
    el("h3", { class: "admin-section-title", text: t("admin.a2a.timeline") }),
  );
  if (payload.timeline.length === 0) {
    detail.appendChild(el("p", { class: "set-note", text: t("admin.a2a.timelineEmpty") }));
  } else {
    const list = el("ul", { class: "admin-timeline", attrs: { "data-testid": "a2a-timeline" } });
    for (const entry of payload.timeline) {
      list.appendChild(
        el("li", { class: "admin-timeline-entry", attrs: { "data-testid": "a2a-timeline-entry" } }, [
          chip(t(`admin.a2a.event.${entry.event}`)),
          el("span", { class: "mono", text: formatTime(entry.at) }),
        ]),
      );
    }
    detail.appendChild(list);
  }
}
