// Admin agent orchestration: loading agents plus their model/tool picker data
// and the validated create/update/delete mutations. Transport lives in
// admin-api.js; dialogs in admin-agents-dialogs.js and rendering in
// admin-render.js. The Hub re-checks every write, so hiding controls is only
// cosmetic.

import { t } from "./i18n/index.js";
import {
  createAgent,
  deleteAgent,
  listAgents,
  listBuiltinCatalog,
  updateAgent,
} from "./admin-api.js";
import { listModels } from "./admin-catalog-api.js";

const BUDGET_RE = /^\d{1,12}(\.\d{1,6})?$/;
const ROLE_TYPES = ["primary", "subagent", "reviewer"];
const APPROVAL_POLICIES = ["auto", "rule_based", "require_approval", "deny"];

export function canWriteAgents(view) {
  return view.isSystemAdmin() || view.canEditWorkspace(view.activeWorkspaceId());
}

export function canEditAgent(view, agent) {
  if (!agent || !canWriteAgents(view)) return false;
  const workspaceId = view.activeWorkspaceId();
  return Boolean(agent.workspaceId) && agent.workspaceId === workspaceId;
}

export async function loadAgentsSection(view, options = {}) {
  const workspaceId = options.workspaceId || view.activeWorkspaceId();
  const isCurrent =
    typeof options.isCurrent === "function"
      ? options.isCurrent
      : () => view.activeWorkspaceId() === workspaceId;
  const [result, models, tools] = await Promise.all([
    listAgents(workspaceId, { includeGlobal: true }),
    listModels({ workspaceId, includeGlobal: true }),
    listBuiltinCatalog(workspaceId).catch(() => []),
  ]);
  if (!isCurrent()) return false;
  view.agents = result.agents;
  view.models = models;
  view.builtinTools = tools;
  return true;
}

export function ensureAgentSelection(view) {
  if (
    view.selection.agents &&
    !(view.agents || []).some((item) => item.id === view.selection.agents)
  ) {
    view.selection.agents = "";
  }
}

function validateJSONObjectText(text, key) {
  const raw = String(text || "").trim();
  if (!raw) return "{}";
  let parsed;
  try {
    parsed = JSON.parse(raw);
  } catch {
    throw new Error(t(key));
  }
  if (parsed === null || typeof parsed !== "object" || Array.isArray(parsed)) {
    throw new Error(t(key));
  }
  return JSON.stringify(parsed);
}

export async function saveAgent(view, input, existing = null) {
  if (!canWriteAgents(view)) throw new Error(t("admin.workspaces.permission"));
  if (existing && !canEditAgent(view, existing)) {
    throw new Error(t("admin.agents.globalReadonly"));
  }
  const workspaceId = view.activeWorkspaceId();
  const name = String(input.name || "").trim();
  if (!name || name.length > 128) throw new Error(t("admin.agents.nameRequired"));
  const roleType = ROLE_TYPES.includes(input.roleType) ? input.roleType : "primary";
  const modelId = String(input.modelId || "").trim();
  if (!modelId) throw new Error(t("admin.agents.modelRequired"));
  const maxSteps = Number(input.maxSteps);
  if (!Number.isInteger(maxSteps) || maxSteps < 1 || maxSteps > 200) {
    throw new Error(t("admin.agents.maxStepsInvalid"));
  }
  const budgetRaw = String(input.defaultBudgetUsd || "").trim();
  if ((!budgetRaw && existing) || (budgetRaw && !BUDGET_RE.test(budgetRaw))) {
    throw new Error(t("admin.agents.budgetInvalid"));
  }
  const modelParamsJson = validateJSONObjectText(input.modelParamsJson, "admin.agents.jsonInvalid");
  const memoryPolicyJson = validateJSONObjectText(
    input.memoryPolicyJson,
    "admin.agents.jsonInvalid",
  );
  const tools = (Array.isArray(input.tools) ? input.tools : []).map((tool) => {
    const builtinKey = String(tool.builtinKey || "").trim();
    const toolId = String(tool.toolId || "").trim();
    if (!builtinKey && !toolId) throw new Error(t("admin.agents.toolRequired"));
    const approvalPolicy = APPROVAL_POLICIES.includes(tool.approvalPolicy)
      ? tool.approvalPolicy
      : "require_approval";
    return {
      toolId: builtinKey ? "" : toolId,
      builtinKey,
      approvalPolicy,
      policyRulesJson: validateJSONObjectText(
        tool.policyRulesJson,
        "admin.agents.jsonInvalid",
      ),
    };
  });
  const payload = {
    name,
    roleType,
    modelId,
    systemPrompt: String(input.systemPrompt || ""),
    modelParamsJson,
    memoryPolicyJson,
    maxSteps,
    defaultBudgetUsd: budgetRaw,
    isDefault: Boolean(input.isDefault),
    tools,
  };
  const saved = existing
    ? await updateAgent(workspaceId, existing.id, payload)
    : await createAgent(workspaceId, payload);
  view.showToast(t(existing ? "admin.agents.saved" : "admin.agents.created"));
  const applied = await loadAgentsSection(view, { workspaceId });
  if (!applied) return saved;
  if (saved?.id) view.selection.agents = saved.id;
  ensureAgentSelection(view);
  view.refresh();
  return saved;
}

export async function removeAgent(view, agent) {
  if (!canWriteAgents(view)) throw new Error(t("admin.workspaces.permission"));
  if (!canEditAgent(view, agent)) throw new Error(t("admin.agents.globalReadonly"));
  await deleteAgent(view.activeWorkspaceId(), agent.id);
  view.showToast(t("admin.agents.deleted"));
  if (view.selection.agents === agent.id) view.selection.agents = "";
  const workspaceId = view.activeWorkspaceId();
  const applied = await loadAgentsSection(view, { workspaceId });
  if (!applied) return;
  ensureAgentSelection(view);
  view.refresh();
}
