// Memory management section (issue #123, Phase B1). Transport, filters, list,
// search and the verify/delete flow live in this module.
//
// RBAC mirrors the Hub: workspace owner/admin may verify and delete workspace
// memories, system owner/admin may additionally read/write global memories.
// Members and viewers are read-only (the Hub returns PermissionDenied for every
// write). Content is untrusted text and always reaches the DOM as a text node.

import { describeError, newIdempotencyKey, rpc } from "./api.js";
import { el, formatTime } from "./dom.js";
import { t, tn } from "./i18n/index.js";
import {
  chip,
  countLine,
  detailState,
  listState,
  rowButton,
  rowHead,
  rowMeta,
} from "./admin-kit.js";
import { confirmAction } from "./admin-dialogs.js";

const PATHS = {
  list: "/admin.v1.AdminService/ListMemories",
  search: "/admin.v1.AdminService/SearchMemories",
  remove: "/admin.v1.AdminService/DeleteMemory",
  verify: "/admin.v1.AdminService/VerifyMemory",
  reembed: "/admin.v1.AdminService/ReembedMemories",
};

const NUMERIC_EMBEDDING_STATUS = {
  1: "pending",
  2: "ready",
  3: "failed",
  4: "skipped",
  5: "stale",
};

const NUMERIC_SEARCH_MODE = { 1: "hybrid", 2: "text" };

const MEMORY_TYPES = ["fact", "preference", "episodic", "procedural"];
const TRUST_KEYS = ["all", "verified", "unverified"];
const TRUST_PROTO = {
  verified: "MEMORY_TRUST_LEVEL_VERIFIED",
  unverified: "MEMORY_TRUST_LEVEL_UNVERIFIED",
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

// enumKey strips the proto family prefix, tolerating both names and numbers.
function enumKey(value, prefix, numeric = {}) {
  if (typeof value === "number") return numeric[value] || "";
  const raw = text(value).trim().toLowerCase();
  if (!raw) return "";
  if (/^\d+$/.test(raw)) return numeric[Number(raw)] || "";
  return raw.startsWith(prefix) ? raw.slice(prefix.length) : raw;
}

export function memoryTypeKey(value) {
  return enumKey(value, "memory_type_", {
    1: "fact",
    2: "preference",
    3: "episodic",
    4: "procedural",
  });
}

export function memoryTrustKey(value) {
  return enumKey(value, "memory_trust_level_", {
    1: "verified",
    2: "agent_inferred",
    3: "unverified",
  });
}

// embeddingStatusKey accepts the short status, the proto-like name, or the
// stored number a proxy might emit.
export function embeddingStatusKey(value) {
  if (typeof value === "number") return NUMERIC_EMBEDDING_STATUS[value] || "";
  const raw = text(value).trim().toLowerCase();
  if (!raw) return "";
  if (/^\d+$/.test(raw)) return NUMERIC_EMBEDDING_STATUS[Number(raw)] || "";
  return raw.startsWith("memory_embedding_status_")
    ? raw.slice("memory_embedding_status_".length)
    : raw;
}

export function searchModeKey(value) {
  if (typeof value === "number") return NUMERIC_SEARCH_MODE[value] || "";
  const raw = text(value).trim().toLowerCase();
  if (!raw) return "";
  if (/^\d+$/.test(raw)) return NUMERIC_SEARCH_MODE[Number(raw)] || "";
  const short = raw.startsWith("memory_search_mode_")
    ? raw.slice("memory_search_mode_".length)
    : raw;
  return short === "unspecified" ? "" : short;
}

function normalizeMemory(raw) {
  return {
    id: text(raw?.id),
    workspaceId: text(pick(raw, "workspaceId", "workspace_id")),
    memoryType: memoryTypeKey(pick(raw, "memoryType", "memory_type")),
    content: text(raw?.content),
    importance: number(raw?.importance),
    confidence: number(raw?.confidence),
    trustLevel: memoryTrustKey(pick(raw, "trustLevel", "trust_level")),
    embeddingModelCode: text(pick(raw, "embeddingModelCode", "embedding_model_code")),
    hasEmbedding: Boolean(pick(raw, "hasEmbedding", "has_embedding")),
    supersededBy: text(pick(raw, "supersededBy", "superseded_by")),
    createdAt: text(pick(raw, "createdAt", "created_at")),
    updatedAt: text(pick(raw, "updatedAt", "updated_at")),
    expiresAt: text(pick(raw, "expiresAt", "expires_at")),
    embeddingStatus: embeddingStatusKey(
      pick(raw, "embeddingStatus", "embedding_status"),
    ),
    embeddingErrorRedacted: text(
      pick(raw, "embeddingErrorRedacted", "embedding_error_redacted"),
    ),
    embeddingAttemptedAt: text(
      pick(raw, "embeddingAttemptedAt", "embedding_attempted_at"),
    ),
  };
}

// --- transport -------------------------------------------------------------

export async function listMemories(
  workspaceId,
  { memoryType, trustLevel, includeSuperseded, query, limit = 25, offset = 0 } = {},
) {
  const body = {
    workspaceId,
    includeGlobal: false,
    includeSuperseded: Boolean(includeSuperseded),
    limit,
    offset,
  };
  if (memoryType) body.memoryType = `MEMORY_TYPE_${memoryType.toUpperCase()}`;
  if (trustLevel) body.trustLevel = TRUST_PROTO[trustLevel] || "";
  if (query) body.query = query;
  const response = await rpc(PATHS.list, body, workspaceId ? { workspaceId } : undefined);
  return {
    memories: (Array.isArray(response.memories) ? response.memories : []).map(normalizeMemory),
    totalCount: number(pick(response, "totalCount", "total_count")),
  };
}

export async function searchMemories(
  workspaceId,
  { query, limit = 50, includeGlobal = false, trustLevel } = {},
) {
  const body = { workspaceId, query, limit, includeGlobal };
  if (trustLevel) body.trustLevel = TRUST_PROTO[trustLevel] || "";
  const response = await rpc(PATHS.search, body, { workspaceId });
  return {
    hits: (Array.isArray(response.memories) ? response.memories : []).map((hit) => ({
      memory: normalizeMemory(hit.memory),
      score: number(hit.score),
    })),
    searchMode: searchModeKey(pick(response, "searchMode", "search_mode")) || "text",
    degradedReason: text(pick(response, "degradedReason", "degraded_reason")),
  };
}

// reembedMemories runs one bounded re-embed batch. The Hub re-authorizes the
// caller; the UI disables the control for read-only members.
export async function reembedMemories(workspaceId, limit) {
  const body = { workspaceId };
  if (Number.isInteger(limit) && limit > 0) body.limit = limit;
  const response = await rpc(PATHS.reembed, body, { workspaceId });
  return {
    processed: number(response.processed),
    ready: number(response.ready),
    failed: number(response.failed),
    skipped: number(response.skipped),
  };
}

function idempotencyKey() {
  return newIdempotencyKey();
}

export async function verifyMemory(workspaceId, memoryId, trustLevel) {
  const body = {
    memoryId,
    trustLevel: TRUST_PROTO[trustLevel],
    idempotencyKey: idempotencyKey(),
  };
  if (workspaceId) body.workspaceId = workspaceId;
  const response = await rpc(PATHS.verify, body, workspaceId ? { workspaceId } : undefined);
  return normalizeMemory(response.memory);
}

export async function deleteMemory(workspaceId, memoryId) {
  const body = { memoryId, idempotencyKey: idempotencyKey() };
  if (workspaceId) body.workspaceId = workspaceId;
  return rpc(PATHS.remove, body, workspaceId ? { workspaceId } : undefined);
}

// --- permissions -----------------------------------------------------------

export function canReadGlobalMemory(view) {
  return view.isSystemAdmin();
}

export function canManageMemory(view, memory) {
  if (!memory) return false;
  if (!memory.workspaceId) return view.isSystemAdmin();
  return view.canEditWorkspace(view.activeWorkspaceId());
}

// Re-embedding is a workspace mutation: workspace owner/admin or a system
// owner/admin. It is never available in the global-only scope because the Hub
// requires a workspace id.
export function canReembedMemories(view) {
  const workspaceId = view.activeWorkspaceId();
  if (!workspaceId || view.memoryScope === "global") return false;
  return view.isSystemAdmin() || view.canEditWorkspace(workspaceId);
}

// --- state transitions -----------------------------------------------------

function reload(view) {
  view.load();
}

export function setMemoryScope(view, scope) {
  const next = scope === "global" ? "global" : "workspace";
  if (next === view.memoryScope) return;
  if (next === "global" && !canReadGlobalMemory(view)) return;
  view.memoryScope = next;
  view.memoryOffset = 0;
  view.memoryResults = null;
  view.memorySearched = false;
  if (next === "global") view.memoryQuery = "";
  view.selectedId = "";
  reload(view);
}

export function setMemoryType(view, memoryType) {
  if (memoryType !== "all" && !MEMORY_TYPES.includes(memoryType)) return;
  if (view.memoryType === memoryType) return;
  view.memoryType = memoryType;
  view.memoryOffset = 0;
  reload(view);
}

export function setMemoryTrust(view, trust) {
  if (!TRUST_KEYS.includes(trust) || view.memoryTrust === trust) return;
  view.memoryTrust = trust;
  view.memoryOffset = 0;
  reload(view);
}

export function toggleMemorySuperseded(view) {
  view.memorySuperseded = !view.memorySuperseded;
  view.memoryOffset = 0;
  reload(view);
}

export function setMemoryPage(view, delta) {
  const next = Math.max(
    0,
    Math.min(
      view.memoryOffset + delta * view.memoryPageSize,
      Math.max(0, view.memoryTotal - 1),
    ),
  );
  if (next === view.memoryOffset) return;
  view.memoryOffset = next;
  reload(view);
}

export function applyMemoryQuery(view, query) {
  view.memoryQuery = text(query);
  view.memoryOffset = 0;
  reload(view);
}

export function clearMemoryQuery(view) {
  view.memoryQuery = "";
  view.memoryOffset = 0;
  reload(view);
}

export async function loadMemorySection(view) {
  const globalScope = view.memoryScope === "global";
  if (globalScope && !canReadGlobalMemory(view)) {
    view.memories = [];
    view.memoryResults = null;
    view.memorySearched = false;
    view.memoryTotal = 0;
    return;
  }
  const workspaceId = globalScope ? "" : view.activeWorkspaceId();
  const query = view.memoryQuery.trim();
  if (query && !globalScope) {
    // SearchMemories requires a workspace; global-only search is out of scope.
    const result = await searchMemories(workspaceId, {
      query,
      limit: 50,
      includeGlobal: false,
      trustLevel: view.memoryTrust === "all" ? "" : view.memoryTrust,
    });
    view.memoryResults = result.hits;
    view.memories = [];
    view.memorySearched = true;
    view.memoryTotal = result.hits.length;
    view.memorySearchMode = result.searchMode;
    view.memoryDegradedReason = result.degradedReason;
  } else {
    const result = await listMemories(workspaceId, {
      memoryType: view.memoryType === "all" ? "" : view.memoryType,
      trustLevel: view.memoryTrust === "all" ? "" : view.memoryTrust,
      includeSuperseded: view.memorySuperseded,
      query,
      limit: view.memoryPageSize,
      offset: view.memoryOffset,
    });
    view.memories = result.memories;
    view.memoryResults = null;
    view.memorySearched = false;
    view.memorySearchMode = "";
    view.memoryDegradedReason = "";
    view.memoryTotal = result.totalCount;
    if (result.memories.length === 0 && view.memoryOffset > 0) {
      view.memoryOffset = 0;
    }
  }
  if (view.selectedId && !findMemory(view, view.selectedId)) view.selectedId = "";
}

// --- mutations -------------------------------------------------------------

async function runReembed(view, limit) {
  view.memoryReembedding = true;
  view.memoryReembedResult = null;
  view.memoryReembedError = "";
  view.refresh();
  try {
    const result = await reembedMemories(view.activeWorkspaceId(), limit);
    view.memoryReembedResult = { ...result, limit };
    view.showToast(t("admin.memory.reembed.done"));
    await view.load();
  } catch (err) {
    view.memoryReembedError = describeError(err);
    view.showToast(view.memoryReembedError, "error");
    view.refresh();
  } finally {
    view.memoryReembedding = false;
    if (!view.memoryReembedError) view.refresh();
  }
}

export function requestReembedMemories(view, limit) {
  if (!canReembedMemories(view)) {
    view.showToast(t("admin.memory.reembed.permission"), "error");
    return;
  }
  const batch = limit === 100 ? 100 : 50;
  confirmAction(view, {
    title: t("admin.memory.reembed.title"),
    body: t("admin.memory.reembed.body", { limit: batch }),
    confirmLabel: t("admin.memory.reembed.confirm"),
    testId: "memory-reembed-dialog",
    onConfirm: () => runReembed(view, batch),
  });
}

async function runVerify(view, memory, trusted) {
  await verifyMemory(memory.workspaceId, memory.id, trusted ? "verified" : "unverified");
  view.showToast(
    trusted ? t("admin.memory.verified") : t("admin.memory.unverified"),
  );
  await view.load();
}

export function requestVerifyMemory(view, memory, trusted) {
  if (!canManageMemory(view, memory)) {
    view.showToast(t("admin.memory.permission"), "error");
    return;
  }
  const title = trusted ? t("admin.memory.verify.title") : t("admin.memory.unverify.title");
  const body = t(trusted ? "admin.memory.verify.body" : "admin.memory.unverify.body", {
    content: excerpt(memory.content, 120),
  });
  confirmAction(view, {
    title,
    body,
    confirmLabel: t(trusted ? "admin.memory.verify.confirm" : "admin.memory.unverify.confirm"),
    danger: !trusted,
    testId: "memory-trust-dialog",
    onConfirm: () => runVerify(view, memory, trusted),
  });
}

async function runDelete(view, memory) {
  await deleteMemory(memory.workspaceId, memory.id);
  if (view.selectedId === memory.id) view.selectedId = "";
  view.showToast(t("admin.memory.deleted"));
  await view.load();
}

export function requestDeleteMemory(view, memory) {
  if (!canManageMemory(view, memory)) {
    view.showToast(t("admin.memory.permission"), "error");
    return;
  }
  confirmAction(view, {
    title: t("admin.memory.delete.title"),
    body: t("admin.memory.delete.body", { content: excerpt(memory.content, 120) }),
    confirmLabel: t("admin.memory.delete.confirm"),
    danger: true,
    testId: "memory-delete-dialog",
    onConfirm: () => runDelete(view, memory),
  });
}

// --- rendering -------------------------------------------------------------

function excerpt(content, max = 90) {
  const flat = text(content).replace(/\s+/g, " ").trim();
  return flat.length > max ? `${flat.slice(0, max)}…` : flat;
}

function typeLabel(type) {
  return t(`admin.memory.type.${type || "unknown"}`);
}

function trustLabel(trust) {
  return t(`admin.memory.trust.${trust || "unknown"}`);
}

function trustTone(trust) {
  if (trust === "verified") return "chip--success";
  if (trust === "agent_inferred") return "chip--warn";
  return "";
}

function embeddingStatusLabel(status) {
  const key = `admin.memory.embeddingStatus.${status || "unknown"}`;
  return t(key);
}

function embeddingStatusTone(status) {
  if (status === "ready") return "chip--success";
  if (status === "failed") return "chip--danger";
  if (status === "stale" || status === "pending") return "chip--warn";
  return "";
}

function searchModeLabel(mode) {
  const key = `admin.memory.searchMode.${mode || "text"}`;
  return t(key);
}

export function findMemory(view, memoryId) {
  if (view.memorySearched) {
    return (view.memoryResults || []).find((hit) => hit.memory.id === memoryId)?.memory || null;
  }
  return (view.memories || []).find((memory) => memory.id === memoryId) || null;
}

export function memoryHasRows(view) {
  return view.memorySearched
    ? (view.memoryResults || []).length > 0
    : (view.memories || []).length > 0;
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

export function renderMemoryFilters(view, container) {
  container.appendChild(
    filterChip(view, {
      testId: "memory-scope-workspace",
      active: view.memoryScope !== "global",
      label: t("admin.memory.scope.workspace"),
      onClick: () => setMemoryScope(view, "workspace"),
    }),
  );
  if (canReadGlobalMemory(view)) {
    container.appendChild(
      filterChip(view, {
        testId: "memory-scope-global",
        active: view.memoryScope === "global",
        label: t("admin.memory.scope.global"),
        onClick: () => setMemoryScope(view, "global"),
      }),
    );
  }
  container.appendChild(el("span", { class: "admin-filter-label", text: t("admin.memory.type") }));
  container.appendChild(
    filterChip(view, {
      testId: "memory-type-all",
      active: view.memoryType === "all",
      label: t("admin.memory.type.all"),
      onClick: () => setMemoryType(view, "all"),
    }),
  );
  for (const type of MEMORY_TYPES) {
    container.appendChild(
      filterChip(view, {
        testId: `memory-type-${type}`,
        active: view.memoryType === type,
        label: typeLabel(type),
        onClick: () => setMemoryType(view, type),
      }),
    );
  }
  container.appendChild(el("span", { class: "admin-filter-label", text: t("admin.memory.trust") }));
  for (const trust of TRUST_KEYS) {
    container.appendChild(
      filterChip(view, {
        testId: `memory-trust-${trust}`,
        active: view.memoryTrust === trust,
        label: t(`admin.memory.trustFilter.${trust}`),
        onClick: () => setMemoryTrust(view, trust),
      }),
    );
  }
  container.appendChild(
    filterChip(view, {
      testId: "memory-filter-superseded",
      active: view.memorySuperseded,
      label: t("admin.memory.includeSuperseded"),
      onClick: () => toggleMemorySuperseded(view),
    }),
  );
  if (view.memorySearched) {
    container.appendChild(
      el("button", {
        class: "btn btn--sm btn--ghost",
        type: "button",
        text: t("admin.memory.searchClear"),
        attrs: { "data-testid": "memory-search-clear" },
        onClick: () => {
          if (view.refs.search) view.refs.search.value = "";
          clearMemoryQuery(view);
        },
      }),
    );
  }
  container.appendChild(
    countLine(
      view.memorySearched
        ? tn("admin.memory.searchCount", view.memoryResults?.length || 0)
        : tn("admin.memory.count", view.memoryTotal),
    ),
  );
  if (view.memorySearched) {
    const mode = view.memorySearchMode || "text";
    const modeChip = chip(searchModeLabel(mode), mode === "hybrid" ? "chip--success" : "chip--warn");
    modeChip.setAttribute("data-testid", "memory-search-mode");
    modeChip.dataset.mode = mode;
    container.appendChild(
      el("span", { class: "admin-filter-label", text: t("admin.memory.searchMode") }),
    );
    container.appendChild(modeChip);
    if (mode !== "hybrid") {
      container.appendChild(
        el("span", {
          class: "set-note",
          attrs: { "data-testid": "memory-search-degraded" },
          text: view.memoryDegradedReason
            ? t("admin.memory.searchDegraded", { reason: view.memoryDegradedReason })
            : t("admin.memory.searchDegradedNoEmbedder"),
        }),
      );
    }
  }
  container.appendChild(renderReembedControls(view));
}

function renderReembedControls(view) {
  const block = el("div", { class: "admin-reembed" });
  if (!canReembedMemories(view)) return block;

  const limit = el(
    "select",
    {
      class: "select select--sm admin-filter-input",
      attrs: {
        "data-testid": "memory-reembed-limit",
        "aria-label": t("admin.memory.reembed.limit"),
      },
    },
    [50, 100].map((value) =>
      el("option", {
        value: String(value),
        text: t("admin.memory.reembed.limitValue", { count: value }),
        selected: value === (view.memoryReembedLimit || 50),
      }),
    ),
  );
  limit.addEventListener("change", () => {
    view.memoryReembedLimit = Number(limit.value) === 100 ? 100 : 50;
  });
  const button = el("button", {
    class: "btn btn--sm",
    type: "button",
    text: view.memoryReembedding
      ? t("admin.memory.reembed.running")
      : t("admin.memory.reembed"),
    attrs: { "data-testid": "memory-reembed", "aria-busy": view.memoryReembedding ? "true" : "false" },
    disabled: Boolean(view.memoryReembedding),
    onClick: () => requestReembedMemories(view, view.memoryReembedLimit || 50),
  });
  block.appendChild(limit);
  block.appendChild(button);

  if (view.memoryReembedError) {
    block.appendChild(
      el("span", {
        class: "inline-error",
        attrs: { "data-testid": "memory-reembed-error", role: "alert" },
        text: view.memoryReembedError,
      }),
    );
  } else if (view.memoryReembedResult) {
    const result = view.memoryReembedResult;
    block.appendChild(
      el("span", {
        class: "set-note",
        attrs: { "data-testid": "memory-reembed-result", role: "status" },
        text:
          result.processed === 0
            ? t("admin.memory.reembed.none")
            : t("admin.memory.reembed.result", {
                processed: result.processed,
                ready: result.ready,
                failed: result.failed,
                skipped: result.skipped,
              }),
      }),
    );
  }
  return block;
}

export function renderMemoryList(view, rows) {
  if (view.memoryScope === "global" && !canReadGlobalMemory(view)) {
    rows.appendChild(
      listState("permission", {
        title: t("admin.readonly.title"),
        desc: t("admin.memory.globalOnly"),
      }),
    );
    return;
  }
  const items = view.memorySearched
    ? (view.memoryResults || []).map((hit) => ({ ...hit.memory, score: hit.score }))
    : view.memories || [];
  if (items.length === 0) {
    rows.appendChild(
      listState("empty", {
        title: view.memorySearched
          ? t("admin.memory.searchEmpty")
          : view.memoryQuery
            ? t("admin.memory.noMatch")
            : t("admin.memory.empty"),
      }),
    );
    return;
  }
  for (const memory of items) {
    const embeddingStatus =
      memory.embeddingStatus || (memory.hasEmbedding ? "ready" : "pending");
    const chips = [
      chip(typeLabel(memory.memoryType)),
      chip(trustLabel(memory.trustLevel), trustTone(memory.trustLevel)),
      chip(embeddingStatusLabel(embeddingStatus), embeddingStatusTone(embeddingStatus)),
    ];
    if (!memory.workspaceId) chips.push(chip(t("admin.memory.global")));
    const meta = [
      memory.hasEmbedding ? t("admin.memory.embedded") : t("admin.memory.notEmbedded"),
      formatTime(memory.updatedAt || memory.createdAt),
    ];
    if (memory.score !== undefined) {
      meta.unshift(t("admin.memory.score", { score: memory.score.toFixed(3) }));
    }
    if (memory.supersededBy) meta.unshift(t("admin.memory.superseded"));
    const row = rowButton(view, "memory-row", memory.id, () => view.select(memory.id), [
      rowHead(excerpt(memory.content), chips),
      rowMeta(meta),
    ]);
    row.dataset.workspaceId = memory.workspaceId;
    row.dataset.embeddingStatus = embeddingStatus;
    rows.appendChild(row);
  }
  if (view.memorySearched) return;
  if (view.memoryTotal <= view.memoryPageSize && view.memoryOffset === 0) return;
  const pageStart = view.memoryOffset + 1;
  const pageEnd = Math.min(
    view.memoryOffset + (view.memories?.length || 0),
    view.memoryTotal,
  );
  rows.appendChild(
    el("div", { class: "admin-pager admin-pager--list" }, [
      el("button", {
        class: "btn btn--sm",
        type: "button",
        text: t("admin.page.prev"),
        attrs: { "data-testid": "memory-prev" },
        disabled: view.memoryOffset <= 0,
        onClick: () => setMemoryPage(view, -1),
      }),
      el("span", {
        class: "set-note",
        text: t("admin.page.range", { from: pageStart, to: pageEnd, total: view.memoryTotal }),
        attrs: { "data-testid": "memory-page" },
      }),
      el("button", {
        class: "btn btn--sm",
        type: "button",
        text: t("admin.page.next"),
        attrs: { "data-testid": "memory-next" },
        disabled: pageEnd >= view.memoryTotal,
        onClick: () => setMemoryPage(view, 1),
      }),
    ]),
  );
}

export function renderMemoryDetail(view, detail) {
  const memory = view.selectedId ? findMemory(view, view.selectedId) : null;
  if (!memory) {
    detail.appendChild(
      detailState(t("admin.memory.title"), t("admin.memory.selectFirst")),
    );
    return;
  }
  const manage = canManageMemory(view, memory);
  const embeddingStatus =
    memory.embeddingStatus || (memory.hasEmbedding ? "ready" : "pending");
  detail.appendChild(
    el("div", { class: "admin-detail-head" }, [
      el("h2", { class: "admin-detail-title", text: typeLabel(memory.memoryType) }),
      chip(trustLabel(memory.trustLevel), trustTone(memory.trustLevel)),
      chip(memory.workspaceId ? t("admin.memory.scope.workspace") : t("admin.memory.global")),
      chip(embeddingStatusLabel(embeddingStatus), embeddingStatusTone(embeddingStatus)),
      memory.hasEmbedding ? chip(t("admin.memory.embedded"), "chip--accent") : null,
    ]),
  );
  detail.appendChild(
    el("pre", {
      class: "admin-memory-content",
      text: memory.content,
      attrs: { "data-testid": "memory-content" },
    }),
  );
  detail.appendChild(
    el("div", { class: "admin-facts" }, [
      fact(t("admin.memory.detail.id"), memory.id, "memory-id"),
      fact(t("admin.memory.detail.type"), typeLabel(memory.memoryType)),
      fact(t("admin.memory.detail.trust"), trustLabel(memory.trustLevel), "memory-trust"),
      fact(t("admin.memory.detail.importance"), String(memory.importance), "memory-importance"),
      fact(
        t("admin.memory.detail.confidence"),
        memory.confidence.toFixed(3),
        "memory-confidence",
      ),
      fact(
        t("admin.memory.detail.embedding"),
        memory.hasEmbedding ? t("admin.memory.embedded") : t("admin.memory.notEmbedded"),
        "memory-embedding",
      ),
      fact(
        t("admin.memory.detail.embeddingStatus"),
        embeddingStatusLabel(embeddingStatus),
        "memory-embedding-status",
      ),
      fact(
        t("admin.memory.detail.embeddingModel"),
        memory.embeddingModelCode || t("admin.memory.embeddingModelNone"),
        "memory-embedding-model",
      ),
      fact(
        t("admin.memory.detail.embeddingAttempted"),
        memory.embeddingAttemptedAt ? formatTime(memory.embeddingAttemptedAt) : "—",
        "memory-embedding-attempted",
      ),
      fact(
        t("admin.memory.detail.embeddingError"),
        memory.embeddingErrorRedacted || "—",
        "memory-embedding-error",
      ),
      fact(t("admin.memory.detail.created"), formatTime(memory.createdAt)),
      fact(t("admin.memory.detail.updated"), formatTime(memory.updatedAt || memory.createdAt)),
      fact(t("admin.memory.detail.expires"), memory.expiresAt ? formatTime(memory.expiresAt) : "—"),
      fact(t("admin.memory.detail.superseded"), memory.supersededBy || "—"),
    ]),
  );

  if (!manage) {
    detail.appendChild(
      el("p", { class: "set-note", attrs: { "data-testid": "memory-readonly" }, text: t("admin.memory.permission") }),
    );
    return;
  }

  const actions = el("div", { class: "admin-actions" });
  const trusted = memory.trustLevel === "verified";
  actions.appendChild(
    el("button", {
      class: trusted ? "btn" : "btn btn--primary",
      type: "button",
      text: trusted ? t("admin.memory.unverify") : t("admin.memory.verify"),
      attrs: { "data-testid": trusted ? "memory-unverify" : "memory-verify" },
      onClick: () => requestVerifyMemory(view, memory, !trusted),
    }),
  );
  actions.appendChild(
    el("button", {
      class: "btn btn--danger-ghost",
      type: "button",
      text: t("admin.memory.delete"),
      attrs: { "data-testid": "memory-delete" },
      onClick: () => requestDeleteMemory(view, memory),
    }),
  );
  detail.appendChild(actions);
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


