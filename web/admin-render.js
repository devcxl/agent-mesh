// Rendering for the admin console. Pure DOM builders driven by AdminView state;
// all user-controlled strings (names, emails, prompts, tool keys) go through
// text nodes, never innerHTML. Tokens are rendered exactly once from the
// in-memory enrollment result and are never written to storage.

import { clear, el, formatTime, humanizeEnum, shortID } from "./dom.js";
import { hasKey, t, tn } from "./i18n/index.js";
import {
  STATUS_TONES,
  chip,
  countLine,
  detailState,
  errorLine,
  fact,
  fieldInput,
  inlineError,
  listState,
  rowButton,
  rowHead,
  rowMeta,
  textArea,
  textInput,
} from "./admin-kit.js";
import {
  renderCatalogList,
  renderCatalogDetail,
  renderCatalogFilters,
} from "./admin-catalog-render.js";
import {
  renderUsageDetail,
  renderUsageFilters,
  renderUsageList,
  usageHasRows,
} from "./admin-usage.js";
import {
  memoryHasRows,
  renderMemoryDetail,
  renderMemoryFilters,
  renderMemoryList,
} from "./admin-memory.js";
import {
  delegationHasRows,
  renderA2ADetail,
  renderA2AFilters,
  renderA2AList,
} from "./admin-a2a.js";
import {
  auditHasRows,
  renderAuditDetail,
  renderAuditFilters,
  renderAuditList,
} from "./admin-audit.js";
import {
  deliveryHasRows,
  renderDeliveryDetail,
  renderDeliveryFilters,
  renderDeliveryList,
} from "./admin-delivery.js";
import { canCreateCatalog } from "./admin-catalog.js";
import { canEditAgent, canWriteAgents } from "./admin-agents.js";
import { confirmDeleteAgent, openAgentEditDialog } from "./admin-agents-dialogs.js";

const DEVICE_DOT = {
  online: "is-online is-live",
  offline: "is-idle",
  busy: "is-waiting is-live",
  revoked: "is-danger",
};

export function roleLabel(role) {
  if (!role) return "—";
  return humanizeEnum(`WORKSPACE_ROLE_${String(role).toUpperCase()}`, "WORKSPACE_ROLE_") || role;
}

export function systemRoleLabel(role) {
  if (!role) return "—";
  return humanizeEnum(`SYSTEM_ROLE_${String(role).toUpperCase()}`, "SYSTEM_ROLE_") || role;
}

export function workspaceStatusLabel(status) {
  if (!status) return "—";
  return (
    humanizeEnum(`WORKSPACE_STATUS_${String(status).toUpperCase()}`, "WORKSPACE_STATUS_") || status
  );
}

export function workspaceModeLabel(mode) {
  if (!mode) return "—";
  return humanizeEnum(`WORKSPACE_MODE_${String(mode).toUpperCase()}`, "WORKSPACE_MODE_") || mode;
}

export function deviceStatusLabel(status) {
  if (!status) return "—";
  return humanizeEnum(`DEVICE_STATUS_${String(status).toUpperCase()}`, "DEVICE_STATUS_") || status;
}

export function accessModeLabel(mode) {
  if (!mode) return "—";
  return (
    humanizeEnum(`DEVICE_ACCESS_MODE_${String(mode).toUpperCase()}`, "DEVICE_ACCESS_MODE_") || mode
  );
}

export function aclRoleLabel(role) {
  if (!role) return "—";
  return humanizeEnum(`ACL_ROLE_${String(role).toUpperCase()}`, "ACL_ROLE_") || role;
}

function statusChip(status) {
  return chip(workspaceStatusLabel(status), STATUS_TONES[status] || "");
}

function deviceStatusChip(status) {
  return chip(deviceStatusLabel(status), STATUS_TONES[status] || "");
}

// render paints the whole admin surface from current state.
export function render(view) {
  const { root, denied, body } = view.refs;
  if (!root) return;
  const accessible = view.identity && view.hasAccess(view.getState().workspaceId || "");
  root.hidden = false;
  if (!accessible) {
    if (denied) denied.hidden = false;
    if (body) body.hidden = true;
    return;
  }
  if (denied) denied.hidden = true;
  if (body) body.hidden = false;

  renderTabs(view);
  renderToolbar(view);
  renderList(view);
  renderDetail(view);
}

function renderTabs(view) {
  for (const button of view.refs.tabs?.querySelectorAll("[data-admin-section]") || []) {
    const active = button.dataset.adminSection === view.section;
    button.classList.toggle("is-on", active);
    button.setAttribute("aria-selected", active ? "true" : "false");
    button.tabIndex = active ? 0 : -1;
  }
}

function renderToolbar(view) {
  const section = view.section;
  const edit = view.canEditWorkspace(view.activeWorkspaceId());
  const primary = view.refs.primary;
  if (primary) {
    primary.hidden = false;
    primary.dataset.section = section;
    if (section === "workspaces") {
      primary.textContent = t("admin.workspaces.new");
    } else if (section === "members") {
      primary.textContent = t("admin.members.add");
      primary.hidden = !edit;
    } else if (section === "devices") {
      primary.textContent = t("admin.devices.enroll");
      primary.hidden = !edit;
    } else if (section === "agents") {
      primary.textContent = t("admin.agents.new");
      primary.hidden = !canWriteAgents(view);
    } else if (section === "models") {
      if (view.modelView === "models") {
        primary.textContent = t("admin.models.addModel");
        primary.hidden = !canCreateCatalog(view);
      } else {
        primary.textContent = t("admin.models.add");
        primary.hidden = !canCreateCatalog(view);
      }
    } else if (section === "secrets") {
      primary.textContent = t("admin.secrets.add");
      primary.hidden = !view.canCreateActiveSecret();
    } else if (section === "notifications") {
      primary.textContent = t("admin.notifications.add");
      primary.hidden = !view.hasAccess(view.getState().workspaceId || "");
    } else {
      primary.hidden = true;
    }
    primary.disabled = Boolean(view.loading);
  }
  if (view.refs.search) {
    const memorySearch = section === "memory" && view.memoryScope !== "global";
    view.refs.search.hidden = section !== "members" && !memorySearch;
    if (memorySearch) {
      // Re-rendering must not clobber in-flight typing beyond the debounced
      // value the view model already holds.
      if (view.refs.search.value !== view.memoryQuery) view.refs.search.value = view.memoryQuery;
      view.refs.search.placeholder = t("admin.memory.search");
      view.refs.search.setAttribute("aria-label", t("admin.memory.search"));
    } else {
      view.refs.search.value = view.membersQuery;
      view.refs.search.placeholder = t("admin.members.search");
      view.refs.search.setAttribute("aria-label", t("admin.members.search"));
    }
  }
  renderFilters(view);
}

function renderFilters(view) {
  const container = view.refs.filters;
  if (!container) return;
  clear(container);
  if (view.section === "workspaces") {
    container.appendChild(countLine(tn("admin.workspaces.count", view.workspaces.length)));
    return;
  }
  if (view.section === "members") {
    container.appendChild(countLine(tn("admin.members.count", view.members.length)));
    return;
  }
  if (view.section === "devices") {
    for (const filter of ["all", "online", "offline", "revoked"]) {
      container.appendChild(
        el("button", {
          class: `filter-chip${view.deviceFilter === filter ? " is-on" : ""}`,
          type: "button",
          text: t(`admin.devices.filter.${filter}`),
          attrs: {
            "data-testid": `device-filter-${filter}`,
            "data-device-filter": filter,
            "aria-pressed": view.deviceFilter === filter ? "true" : "false",
          },
          onClick: () => view.setDeviceFilter(filter),
        }),
      );
    }
    container.appendChild(countLine(tn("admin.devices.count", view.devices.length)));
    return;
  }
  if (view.section === "models" || view.section === "secrets" || view.section === "notifications") {
    renderCatalogFilters(view, container);
    return;
  }
  if (view.section === "usage") {
    renderUsageFilters(view, container);
    return;
  }
  if (view.section === "memory") {
    renderMemoryFilters(view, container);
    return;
  }
  if (view.section === "a2a") {
    renderA2AFilters(view, container);
    return;
  }
  if (view.section === "audit") {
    renderAuditFilters(view, container);
    return;
  }
  if (view.section === "deliveries") {
    renderDeliveryFilters(view, container);
    return;
  }
  container.appendChild(countLine(tn("admin.agents.count", view.agents.length)));
}

function renderList(view) {
  const rows = view.refs.rows;
  if (!rows) return;
  clear(rows);
  if (view.loading && !hasRows(view)) {
    rows.appendChild(listState("loading"));
    return;
  }
  if (view.error) {
    rows.appendChild(
      listState("error", {
        title: t("admin.error.title"),
        desc: view.error,
        action: el("button", {
          class: "btn btn--sm",
          type: "button",
          text: t("common.retry"),
          attrs: { "data-testid": "admin-retry" },
          onClick: () => view.reload(),
        }),
      }),
    );
    return;
  }
  if (view.section === "workspaces") renderWorkspaceRows(view, rows);
  else if (view.section === "members") renderMemberRows(view, rows);
  else if (view.section === "devices") renderDeviceRows(view, rows);
  else if (view.section === "models" || view.section === "secrets" || view.section === "notifications") {
    renderCatalogList(view, rows);
  } else if (view.section === "usage") renderUsageList(view, rows);
  else if (view.section === "memory") renderMemoryList(view, rows);
  else if (view.section === "a2a") renderA2AList(view, rows);
  else if (view.section === "audit") renderAuditList(view, rows);
  else if (view.section === "deliveries") renderDeliveryList(view, rows);
  else renderAgentRows(view, rows);
}

function hasRows(view) {
  if (view.section === "workspaces") return view.workspaces.length > 0;
  if (view.section === "members") return view.members.length > 0;
  if (view.section === "devices") return view.devices.length > 0;
  if (view.section === "models") {
    return view.modelView === "providers" ? view.providers.length > 0 : view.models.length > 0;
  }
  if (view.section === "secrets") return view.secrets.length > 0;
  if (view.section === "notifications") return view.channels.length > 0;
  if (view.section === "usage") return usageHasRows(view);
  if (view.section === "memory") return memoryHasRows(view);
  if (view.section === "a2a") return delegationHasRows(view);
  if (view.section === "audit") return auditHasRows(view);
  if (view.section === "deliveries") return deliveryHasRows(view);
  return view.agents.length > 0;
}

function renderWorkspaceRows(view, rows) {
  if (view.workspaces.length === 0) {
    rows.appendChild(listState("empty", { title: t("admin.workspaces.empty") }));
    return;
  }
  for (const ws of view.workspaces) {
    rows.appendChild(
      rowButton(view, "workspace-row", ws.id, () => view.select(ws.id), [
        rowHead(ws.name || shortID(ws.id, 10), [
          statusChip(ws.statusKey),
          chip(roleLabel(view.roleFor(ws.id))),
        ]),
        rowMeta([
          ws.monthlyBudgetUsd ? `${t("admin.workspaces.budget")} ${ws.monthlyBudgetUsd}` : "",
          t("admin.workspaces.sessionsCount", { count: ws.maxConcurrentSessions || 0 }),
          workspaceModeLabel(ws.modeKey),
        ]),
      ]),
    );
  }
}

function renderMemberRows(view, rows) {
  if (!view.canEditWorkspace(view.activeWorkspaceId())) {
    rows.appendChild(
      listState("permission", { title: t("admin.readonly.title"), desc: t("admin.members.permission") }),
    );
    return;
  }
  if (view.members.length === 0) {
    rows.appendChild(
      listState("empty", {
        title: view.membersQuery ? t("admin.members.noMatch") : t("admin.members.empty"),
      }),
    );
    return;
  }
  for (const member of view.members) {
    rows.appendChild(
      rowButton(view, "member-row", member.userId, () => view.select(member.userId), [
        rowHead(member.displayName || member.email || shortID(member.userId), [
          chip(roleLabel(member.role)),
        ]),
        rowMeta([member.email, formatTime(member.createdAt)]),
      ]),
    );
  }
}

function renderDeviceRows(view, rows) {
  if (view.devices.length === 0) {
    rows.appendChild(listState("empty", { title: t("admin.devices.empty") }));
    return;
  }
  for (const device of view.devices) {
    rows.appendChild(
      rowButton(view, "device-row", device.id, () => view.select(device.id), [
        el("span", { class: "admin-row-head" }, [
          el("span", {
            class: `dot ${DEVICE_DOT[device.status] || "is-idle"}`,
            attrs: { "aria-hidden": "true" },
          }),
          el("span", { class: "admin-row-name", text: device.name || shortID(device.id, 10) }),
          deviceStatusChip(device.status),
        ]),
        rowMeta([
          humanizeEnum(device.deviceType, "DEVICE_TYPE_"),
          aclRoleLabel(device.aclRole),
          formatTime(device.lastSeenAt),
        ]),
      ]),
    );
  }
}

function agentRoleLabel(role) {
  if (!role) return "—";
  const key = `admin.agents.roleType.${role}`;
  return hasKey(key) ? t(key) : humanizeEnum(role, "") || role;
}

function renderAgentRows(view, rows) {
  if (view.agents.length === 0) {
    rows.appendChild(listState("empty", { title: t("admin.agents.empty") }));
    return;
  }
  for (const agent of view.agents) {
    const chips = [];
    if (agent.isDefault) chips.push(chip(t("admin.agents.default"), "chip--accent"));
    if (!agent.workspaceId) chips.push(chip(t("admin.agents.global")));
    const selected = view.selectedId === agent.id;
    const node = el("div", {
      class: `admin-row${selected ? " is-active" : ""}`,
      attrs: {
        "data-testid": "agent-row",
        "data-id": agent.id,
        tabindex: "0",
      },
      onClick: (event) => {
        if (event.target.closest("details") || event.target.closest("button")) return;
        view.select(agent.id);
      },
      onKeydown: (event) => {
        if (event.target !== event.currentTarget) return;
        if (event.key !== "Enter" && event.key !== " ") return;
        event.preventDefault();
        view.select(agent.id);
      },
    });
    node.appendChild(rowHead(agent.name || shortID(agent.id, 10), chips));
    node.appendChild(
      rowMeta([
        agent.modelDisplayName || agent.modelId || "—",
        `${t("admin.agents.role")} ${agentRoleLabel(agent.roleType)}`,
        `${t("admin.agents.budget")} ${agent.defaultBudgetUsd || "—"}`,
        t("admin.agents.maxStepsValue", { count: agent.maxSteps }),
      ]),
    );
    const tools = el("div", { class: "admin-tools", attrs: { "data-testid": "agent-tools" } });
    if (agent.toolKeys.length === 0) {
      tools.appendChild(el("span", { class: "set-note", text: t("admin.agents.noTools") }));
    } else {
      for (const key of agent.toolKeys) tools.appendChild(chip(key));
    }
    node.appendChild(tools);
    node.appendChild(
      el("details", { class: "admin-prompt" }, [
        el("summary", { text: t("admin.agents.prompt") }),
        el("pre", { class: "admin-prompt-body", text: agent.systemPrompt || "—" }),
      ]),
    );
    if (canEditAgent(view, agent)) {
      node.appendChild(
        el("div", { class: "admin-actions" }, [
          el("button", {
            class: "btn btn--sm",
            type: "button",
            text: t("admin.agents.edit"),
            attrs: { "data-testid": "agent-row-edit" },
            onClick: (event) => {
              event.stopPropagation();
              openAgentEditDialog(view, agent);
            },
          }),
          el("button", {
            class: "btn btn--sm btn--danger-ghost",
            type: "button",
            text: t("admin.agents.delete"),
            attrs: { "data-testid": "agent-row-delete" },
            onClick: (event) => {
              event.stopPropagation();
              confirmDeleteAgent(view, agent);
            },
          }),
        ]),
      );
    }
    rows.appendChild(node);
  }
}

function renderAgentDetail(view, detail) {
  const agent = view.agents.find((item) => item.id === view.selectedId);
  if (!agent) {
    detail.appendChild(
      detailState(t("admin.empty.detailTitle"), t("admin.agents.selectFirst")),
    );
    return;
  }
  const editable = canEditAgent(view, agent);
  const chips = [];
  if (agent.isDefault) chips.push(chip(t("admin.agents.default"), "chip--accent"));
  if (!agent.workspaceId) chips.push(chip(t("admin.agents.global")));
  detail.appendChild(
    el("div", { class: "admin-detail-head" }, [
      el("h2", { class: "admin-detail-title", text: agent.name || shortID(agent.id, 10) }),
      ...chips,
    ]),
  );
  if (!agent.workspaceId) {
    detail.appendChild(el("p", { class: "set-note", text: t("admin.agents.globalReadonly") }));
  } else if (!canWriteAgents(view)) {
    detail.appendChild(el("p", { class: "set-note", text: t("admin.agents.permission") }));
  }
  detail.appendChild(
    el("div", { class: "admin-facts" }, [
      fact(t("admin.agents.detail.model"), agent.modelDisplayName || agent.modelId || "—"),
      fact(t("admin.agents.role"), agentRoleLabel(agent.roleType)),
      fact(t("admin.agents.detail.maxSteps"), String(agent.maxSteps || "—")),
      fact(t("admin.agents.detail.budget"), agent.defaultBudgetUsd || "—"),
      fact(t("admin.agents.detail.created"), formatTime(agent.createdAt)),
      fact(t("admin.agents.detail.updated"), formatTime(agent.updatedAt)),
      fact(t("admin.agents.detail.id"), agent.id, "agent-id"),
    ]),
  );
  detail.appendChild(
    el("h3", { class: "admin-section-title", text: t("admin.agents.detail.tools") }),
  );
  const tools = el("div", {
    class: "admin-tools",
    attrs: { "data-testid": "agent-detail-tools" },
  });
  if (!agent.toolKeys || agent.toolKeys.length === 0) {
    tools.appendChild(el("span", { class: "set-note", text: t("admin.agents.noTools") }));
  } else {
    for (const key of agent.toolKeys) tools.appendChild(chip(key));
  }
  detail.appendChild(tools);
  detail.appendChild(
    el("h3", { class: "admin-section-title", text: t("admin.agents.prompt") }),
  );
  detail.appendChild(
    el("pre", { class: "admin-prompt-body", text: agent.systemPrompt || "—" }),
  );
  if (editable) {
    detail.appendChild(
      el("div", { class: "admin-actions" }, [
        el("button", {
          class: "btn",
          type: "button",
          text: t("admin.agents.edit"),
          attrs: { "data-testid": "agent-edit" },
          onClick: () => openAgentEditDialog(view, agent),
        }),
        el("button", {
          class: "btn btn--danger-ghost",
          type: "button",
          text: t("admin.agents.delete"),
          attrs: { "data-testid": "agent-delete" },
          onClick: () => confirmDeleteAgent(view, agent),
        }),
      ]),
    );
  }
}

function renderDetail(view) {
  const detail = view.refs.detail;
  if (!detail) return;
  clear(detail);
  if (view.section === "agents") {
    renderAgentDetail(view, detail);
    return;
  }
  if (view.section === "models" || view.section === "secrets" || view.section === "notifications") {
    renderCatalogDetail(view, detail);
    return;
  }
  if (view.section === "usage") {
    renderUsageDetail(view, detail);
    return;
  }
  if (view.section === "memory") {
    renderMemoryDetail(view, detail);
    return;
  }
  if (view.section === "a2a") {
    renderA2ADetail(view, detail);
    return;
  }
  if (view.section === "audit") {
    renderAuditDetail(view, detail);
    return;
  }
  if (view.section === "deliveries") {
    renderDeliveryDetail(view, detail);
    return;
  }
  if (view.section === "workspaces") renderWorkspaceDetail(view, detail);
  else if (view.section === "members") renderMemberDetail(view, detail);
  else renderDeviceDetail(view, detail);
}

function renderWorkspaceDetail(view, detail) {
  const ws = view.workspaces.find((item) => item.id === view.selectedId);
  if (!ws) {
    detail.appendChild(detailState(t("admin.empty.detailTitle"), t("admin.empty.detail")));
    return;
  }
  const canEdit = view.canEditWorkspace(ws.id);
  const header = el("div", { class: "admin-detail-head" }, [
    el("h2", { class: "admin-detail-title", text: ws.name || shortID(ws.id, 10) }),
    statusChip(ws.statusKey),
    chip(roleLabel(view.roleFor(ws.id))),
  ]);
  detail.appendChild(header);
  if (!canEdit) {
    detail.appendChild(el("p", { class: "set-note", text: t("admin.workspaces.permission") }));
  }
  detail.appendChild(
    el("div", { class: "admin-facts" }, [
      fact(t("admin.workspaces.detail.id"), ws.id, "admin-workspace-id"),
      fact(t("admin.workspaces.detail.owner"), shortID(ws.ownerUserId, 12)),
      fact(t("admin.workspaces.detail.created"), formatTime(ws.createdAt)),
      fact(
        t("admin.workspaces.detail.spent"),
        `${ws.budgetPeriodSpentUsd || "0.000000"} / ${ws.monthlyBudgetUsd || t("admin.workspaces.budgetUnlimited")}`,
      ),
    ]),
  );

  const error = errorLine("workspace-detail-error");
  const name = textInput("admin-workspace-name", ws.name, { maxlength: 128 });
  const description = textInput("admin-workspace-description", ws.description, { maxlength: 1000 });
  const repoUrl = textInput("admin-workspace-repo", ws.repoUrl, { maxlength: 512 });
  const defaultBranch = textInput("admin-workspace-branch", ws.defaultBranch, { maxlength: 128 });
  const systemPrompt = textArea("admin-workspace-prompt", ws.systemPrompt);
  const budget = textInput("admin-workspace-budget", ws.monthlyBudgetUsd, {
    inputmode: "decimal",
    placeholder: "100.000000",
  });
  const sessions = el("input", {
    class: "input",
    type: "number",
    min: 1,
    max: 200,
    step: 1,
    value: String(ws.maxConcurrentSessions || 0),
    attrs: { "data-testid": "admin-workspace-sessions" },
  });
  for (const control of [name, description, repoUrl, defaultBranch, systemPrompt, budget, sessions]) {
    control.disabled = !canEdit;
  }

  const save = el("button", {
    class: "btn btn--primary",
    type: "submit",
    text: t("admin.workspaces.detail.save"),
    attrs: { "data-testid": "admin-workspace-save" },
    disabled: !canEdit,
  });

  const form = el(
    "form",
    {
      class: "admin-form",
      novalidate: true,
      onSubmit: async (event) => {
        event.preventDefault();
        save.disabled = true;
        error.hidden = true;
        try {
          await view.saveWorkspace(ws.id, {
            name: name.value.trim(),
            description: description.value.trim(),
            repoUrl: repoUrl.value.trim(),
            defaultBranch: defaultBranch.value.trim(),
            systemPrompt: systemPrompt.value,
            monthlyBudgetUsd: budget.value.trim(),
            maxConcurrentSessions: Number(sessions.value || 0),
          });
        } catch (err) {
          inlineError(error, err);
        } finally {
          save.disabled = !canEdit;
        }
      },
    },
    [
      fieldInput(t("admin.workspaces.detail.name"), name),
      fieldInput(t("admin.workspaces.detail.description"), description),
      fieldInput(t("admin.workspaces.detail.repoUrl"), repoUrl),
      fieldInput(t("admin.workspaces.detail.defaultBranch"), defaultBranch),
      fieldInput(t("admin.workspaces.detail.systemPrompt"), systemPrompt),
      el("p", { class: "set-note", text: t("admin.workspaces.budgetHint") }),
      fieldInput(t("admin.workspaces.detail.budget"), budget),
      fieldInput(t("admin.workspaces.detail.maxSessions"), sessions),
      error,
      el("div", { class: "admin-actions" }, [save]),
    ],
  );
  detail.appendChild(form);

  const actions = el("div", { class: "admin-actions" });
  if (ws.statusKey !== "archived" && ws.id !== view.getState().workspaceId) {
    actions.appendChild(
      el("button", {
        class: "btn",
        type: "button",
        text: t("admin.workspaces.detail.switch"),
        attrs: { "data-testid": "admin-workspace-switch" },
        onClick: () => view.onWorkspaceChange(ws.id),
      }),
    );
  }
  if (canEdit) {
    const archived = ws.statusKey === "archived";
    actions.appendChild(
      el("button", {
        class: `btn ${archived ? "" : "btn--danger-ghost"}`,
        type: "button",
        text: archived
          ? t("admin.workspaces.detail.unarchive")
          : t("admin.workspaces.detail.archive"),
        attrs: { "data-testid": archived ? "admin-workspace-unarchive" : "admin-workspace-archive" },
        onClick: () => view.requestArchive(ws, !archived),
      }),
    );
  }
  if (actions.children.length > 0) detail.appendChild(actions);
}

function renderMemberDetail(view, detail) {
  if (!view.canEditWorkspace(view.activeWorkspaceId())) {
    detail.appendChild(detailState(t("admin.readonly.title"), t("admin.members.permission")));
    return;
  }
  const member = view.members.find((item) => item.userId === view.selectedId);
  if (!member) {
    detail.appendChild(detailState(t("admin.empty.detailTitle"), t("admin.members.selectFirst")));
    return;
  }
  detail.appendChild(
    el("div", { class: "admin-detail-head" }, [
      el("h2", {
        class: "admin-detail-title",
        text: member.displayName || member.email || shortID(member.userId, 10),
      }),
      chip(roleLabel(member.role)),
    ]),
  );
  detail.appendChild(
    el("div", { class: "admin-facts" }, [
      fact(t("admin.members.detail.email"), member.email),
      fact(t("admin.members.detail.displayName"), member.displayName),
      fact(t("admin.members.detail.userId"), member.userId, "admin-member-id"),
      fact(t("admin.members.detail.joined"), formatTime(member.createdAt)),
    ]),
  );

  const error = errorLine("member-detail-error");
  const role = el(
    "select",
    {
      class: "select",
      attrs: { "data-testid": "member-role-select" },
    },
    ["owner", "admin", "member", "viewer"].map((value) =>
      el("option", {
        value,
        text: t(`enum.workspace_role_${value}`),
        selected: value === member.role,
      }),
    ),
  );
  const save = el("button", {
    class: "btn btn--primary",
    type: "button",
    text: t("admin.members.detail.save"),
    attrs: { "data-testid": "member-save" },
    onClick: async () => {
      save.disabled = true;
      error.hidden = true;
      try {
        await view.updateMemberRole(member, role.value);
      } catch (err) {
        inlineError(error, err);
      } finally {
        save.disabled = false;
      }
    },
  });
  detail.appendChild(
    el("div", { class: "admin-form" }, [
      fieldInput(t("admin.members.detail.role"), role),
      error,
      el("div", { class: "admin-actions" }, [
        save,
        el("button", {
          class: "btn btn--danger-ghost",
          type: "button",
          text: t("admin.members.detail.remove"),
          attrs: { "data-testid": "member-remove" },
          onClick: () => view.requestRemoveMember(member),
        }),
      ]),
    ]),
  );
}

function renderDeviceDetail(view, detail) {
  if (view.enrollment) detail.appendChild(renderEnrollmentPanel(view));

  const device = view.devices.find((item) => item.id === view.selectedId);
  if (!device) {
    detail.appendChild(detailState(t("admin.empty.detailTitle"), t("admin.devices.selectFirst")));
    return;
  }
  detail.appendChild(
    el("div", { class: "admin-detail-head" }, [
      el("h2", { class: "admin-detail-title", text: device.name || shortID(device.id, 10) }),
      deviceStatusChip(device.status),
      chip(aclRoleLabel(device.aclRole)),
    ]),
  );

  detail.appendChild(
    el("div", { class: "admin-facts" }, [
      fact(t("admin.devices.detail.type"), humanizeEnum(device.deviceType, "DEVICE_TYPE_")),
      fact(t("admin.devices.detail.owner"), shortID(device.ownerUserId, 12)),
      fact(t("admin.devices.detail.lastSeen"), formatTime(device.lastSeenAt)),
      fact(t("admin.devices.detail.handshake"), formatTime(device.wgLastHandshakeAt)),
      fact(t("admin.devices.detail.wgIp"), device.wgIp, "device-wg-ip"),
      fact(t("admin.devices.detail.protocol"), device.protocolVersion),
      fact(t("admin.devices.detail.created"), formatTime(device.createdAt)),
      fact(t("admin.devices.detail.id"), device.id, "device-id"),
    ]),
  );

  detail.appendChild(el("h3", { class: "admin-section-title", text: t("admin.devices.detail.grants") }));
  if (device.workspaceGrants.length === 0) {
    detail.appendChild(el("p", { class: "set-note", text: t("admin.devices.detail.noGrants") }));
  } else {
    const grants = el("div", { class: "admin-rows-inline" });
    for (const grant of device.workspaceGrants) {
      grants.appendChild(
        el("div", { class: "admin-grant", attrs: { "data-testid": "device-grant" } }, [
          el("span", {
            class: "admin-grant-ws",
            text: view.workspaceName(grant.workspaceId) || shortID(grant.workspaceId, 10),
          }),
          chip(accessModeLabel(grant.accessMode)),
        ]),
      );
    }
    detail.appendChild(grants);
  }

  detail.appendChild(
    el("h3", { class: "admin-section-title", text: t("admin.devices.detail.endpoints") }),
  );
  if (device.endpoints.length === 0) {
    detail.appendChild(el("p", { class: "set-note", text: t("admin.devices.detail.noEndpoints") }));
  } else {
    for (const endpoint of device.endpoints) {
      detail.appendChild(
        el("div", { class: "admin-endpoint", attrs: { "data-testid": "device-endpoint" } }, [
          el("span", { class: "admin-endpoint-service", text: endpoint.serviceType || "—" }),
          el("span", { class: "mono", text: `${endpoint.protocol || "—"}:${endpoint.port || "—"}` }),
          chip(endpoint.healthStatus || "—"),
        ]),
      );
    }
  }

  detail.appendChild(renderDeviceAccess(view, device));
  detail.appendChild(renderDeviceActions(view, device));
}

function renderDeviceAccess(view, device) {
  const block = el("div", { class: "admin-access" });
  block.appendChild(el("h3", { class: "admin-section-title", text: t("admin.devices.access.title") }));
  const workspaceId = view.activeWorkspaceId();
  const grant = device.workspaceGrants.find((item) => item.workspaceId === workspaceId);
  const canManage = view.canManageDevice(device);
  if (device.status === "revoked") {
    block.appendChild(el("p", { class: "set-note", text: t("admin.devices.access.revoked") }));
    return block;
  }
  if (!canManage) {
    block.appendChild(el("p", { class: "set-note", text: t("admin.devices.access.noPermission") }));
    return block;
  }
  if (!view.canEditWorkspace(workspaceId)) {
    block.appendChild(el("p", { class: "set-note", text: t("admin.workspaces.permission") }));
    return block;
  }
  block.appendChild(
    el("p", {
      class: "set-note",
      text: grant ? t("admin.devices.access.current", { mode: accessModeLabel(grant.accessMode) }) : t("admin.devices.access.none"),
    }),
  );
  const mode = el(
    "select",
    { class: "select", attrs: { "data-testid": "device-grant-mode" } },
    [
      ["execute", t("admin.devices.access.execute")],
      ["read_only", t("admin.devices.access.readOnly")],
    ].map(([value, text]) =>
      el("option", { value, text, selected: value === (grant?.accessMode || "execute") }),
    ),
  );
  const error = errorLine("device-grant-error");
  const grantButton = el("button", {
    class: "btn btn--primary",
    type: "button",
    text: grant ? t("admin.devices.access.update") : t("admin.devices.access.grant"),
    attrs: { "data-testid": "device-grant-save" },
    onClick: async () => {
      grantButton.disabled = true;
      error.hidden = true;
      try {
        await view.grantDevice(device, mode.value);
      } catch (err) {
        inlineError(error, err);
      } finally {
        grantButton.disabled = false;
      }
    },
  });
  const actions = el("div", { class: "admin-actions" }, [mode, grantButton]);
  if (grant) {
    actions.appendChild(
      el("button", {
        class: "btn btn--danger-ghost",
        type: "button",
        text: t("admin.devices.access.remove"),
        attrs: { "data-testid": "device-grant-remove" },
        onClick: async (event) => {
          const button = event.currentTarget;
          button.disabled = true;
          error.hidden = true;
          try {
            await view.removeDeviceGrant(device);
          } catch (err) {
            inlineError(error, err);
            button.disabled = false;
          }
        },
      }),
    );
  }
  block.appendChild(actions);
  block.appendChild(error);
  return block;
}

function renderDeviceActions(view, device) {
  const actions = el("div", { class: "admin-actions" });
  if (device.status !== "revoked") {
    actions.appendChild(
      el("button", {
        class: "btn btn--danger",
        type: "button",
        text: t("admin.devices.revoke"),
        attrs: { "data-testid": "device-revoke" },
        onClick: () => view.requestRevokeDevice(device),
      }),
    );
  }
  return actions;
}

function renderEnrollmentPanel(view) {
  const enrollment = view.enrollment;
  const panel = el("section", {
    class: "admin-token",
    attrs: { "data-testid": "admin-enroll-token" },
  });
  panel.appendChild(
    el("div", { class: "admin-token-head" }, [
      el("h3", { text: t("admin.devices.token.title") }),
      chip(t("admin.devices.token.once"), "chip--warn"),
    ]),
  );
  panel.appendChild(el("p", { class: "admin-token-warning", text: t("admin.devices.token.warning") }));

  const token = el("code", {
    class: "admin-token-value",
    text: enrollment.plaintextToken,
    attrs: { "data-testid": "admin-enroll-secret" },
  });
  panel.appendChild(
    el("div", { class: "admin-token-field" }, [
      el("span", { class: "admin-fact-label", text: t("admin.devices.token.token") }),
      token,
      el("button", {
        class: "btn btn--sm",
        type: "button",
        text: t("admin.copy"),
        attrs: { "data-testid": "admin-enroll-copy-token" },
        onClick: () => view.copy(enrollment.plaintextToken),
      }),
    ]),
  );

  const command = el("code", {
    class: "admin-token-value",
    text: enrollment.joinCommand,
    attrs: { "data-testid": "admin-enroll-join" },
  });
  panel.appendChild(
    el("div", { class: "admin-token-field" }, [
      el("span", { class: "admin-fact-label", text: t("admin.devices.token.command") }),
      command,
      el("button", {
        class: "btn btn--sm",
        type: "button",
        text: t("admin.copy"),
        attrs: { "data-testid": "admin-enroll-copy-command" },
        onClick: () => view.copy(enrollment.joinCommand),
      }),
    ]),
  );

  panel.appendChild(
    el("p", {
      class: "set-note",
      text: t("admin.devices.token.expires", { time: formatTime(enrollment.expiresAt) }),
    }),
  );
  panel.appendChild(
    el("div", { class: "admin-actions" }, [
      el("button", {
        class: "btn btn--sm btn--ghost",
        type: "button",
        text: t("admin.devices.token.dismiss"),
        attrs: { "data-testid": "admin-enroll-dismiss" },
        onClick: () => view.dismissEnrollment(),
      }),
    ]),
  );
  return panel;
}
