// Dialogs for workspace agents: create/edit form (with model picker and
// editable builtin tool grants) and the delete confirmation. The edit dialog
// fetches the full AgentDetail (tool policies and JSON fields) via GetAgent
// before rendering. Native <dialog> supplies focus trapping; errors stay
// inline in the dialog.

import { describeError } from "./api.js";
import { el, shortID } from "./dom.js";
import { dialogHead, field, mountDialog, openDialog } from "./dialog-kit.js";
import { t } from "./i18n/index.js";
import { getAgent } from "./admin-api.js";
import { confirmAction, errorNode, foot, cancelButton, showError, submitButton, clearError } from "./admin-dialogs.js";
import { canEditAgent, removeAgent, saveAgent } from "./admin-agents.js";

const ROLE_TYPES = ["primary", "subagent", "reviewer"];
const APPROVAL_POLICIES = ["require_approval", "auto", "rule_based", "deny"];

function option(value, text, selected) {
  return el("option", { value, text, selected: Boolean(selected) });
}

function selectControl(testId, options) {
  return el("select", { class: "select", attrs: { "data-testid": testId } }, options);
}

function textField(testId, value, extra = {}) {
  return el("input", {
    class: "input",
    type: "text",
    autocomplete: "off",
    value: value || "",
    attrs: { "data-testid": testId },
    ...extra,
  });
}

function textArea(testId, value, rows = 4) {
  return el("textarea", {
    class: "textarea",
    rows,
    spellcheck: false,
    value: value || "",
    attrs: { "data-testid": testId },
  });
}

function checkField(testId, checked, labelText) {
  const input = el("input", {
    type: "checkbox",
    checked: Boolean(checked),
    attrs: { "data-testid": testId },
  });
  const node = el("label", { class: "admin-check" }, [input, el("span", { text: labelText })]);
  return { node, input };
}

export function openAgentDialog(view, existing = null) {
  const editing = Boolean(existing && existing.id);
  const { dialog, close } = mountDialog("agent-dialog");

  const name = textField("agent-name", editing ? existing.name : "", { maxlength: 128 });

  const roleType = selectControl(
    "agent-role",
    ROLE_TYPES.map((key) =>
      option(key, t(`admin.agents.roleType.${key}`), (editing ? existing.roleType : "primary") === key),
    ),
  );

  const modelOptions = [
    option("", t("admin.agents.selectModel"), !editing || !existing.modelId),
  ];
  for (const model of view.models || []) {
    modelOptions.push(
      option(
        model.id,
        model.displayName || model.modelCode || shortID(model.id, 10),
        editing && existing.modelId === model.id,
      ),
    );
  }
  if (
    editing &&
    existing.modelId &&
    !(view.models || []).some((model) => model.id === existing.modelId)
  ) {
    modelOptions.push(
      option(
        existing.modelId,
        existing.modelDisplayName || t("admin.agents.modelRef", { id: shortID(existing.modelId, 10) }),
        true,
      ),
    );
  }
  const model = selectControl("agent-model", modelOptions);

  const systemPrompt = textArea("agent-prompt", editing ? existing.systemPrompt : "", 5);
  const modelParams = textArea(
    "agent-model-params",
    editing ? existing.modelParamsJson || "{}" : "{}",
    3,
  );
  const memoryPolicy = textArea(
    "agent-memory-policy",
    editing ? existing.memoryPolicyJson || "{}" : "{}",
    3,
  );
  const maxSteps = el("input", {
    class: "input",
    type: "number",
    min: 1,
    max: 200,
    step: 1,
    value: String((editing && existing.maxSteps) || 30),
    attrs: { "data-testid": "agent-max-steps" },
  });
  const budget = textField(
    "agent-budget",
    editing ? existing.defaultBudgetUsd : "3.000000",
    { inputmode: "decimal", placeholder: "3.000000" },
  );
  const isDefault = checkField(
    "agent-default",
    editing ? existing.isDefault : false,
    t("admin.agents.isDefault"),
  );

  const toolList = el("div", {
    class: "admin-rows-inline",
    attrs: { "data-testid": "agent-tools-list" },
  });
  const toolRows = [];

  const makeToolRow = (grant = {}) => {
    const builtinKey = grant.builtinKey || "";
    const catalog = view.builtinTools || [];
    const toolOptions = [option("", t("admin.agents.selectTool"), !builtinKey)];
    for (const tool of catalog) {
      if (!tool.builtinKey) continue;
      const label = tool.name ? `${tool.name} (${tool.builtinKey})` : tool.builtinKey;
      toolOptions.push(option(tool.builtinKey, label, tool.builtinKey === builtinKey));
    }
    if (builtinKey && !catalog.some((tool) => tool.builtinKey === builtinKey)) {
      toolOptions.push(
        option(builtinKey, grant.name || builtinKey, true),
      );
    }
    if (!builtinKey && grant.toolId) {
      toolOptions[0] = option("", grant.name || shortID(grant.toolId, 10), true);
    }
    const toolSelect = selectControl("agent-tool-select", toolOptions);
    toolSelect.setAttribute("aria-label", t("admin.agents.tool"));

    const currentPolicy = grant.approvalPolicy || "require_approval";
    const policyOptions = APPROVAL_POLICIES.map((key) =>
      option(key, t(`admin.agents.approvalPolicy.${key}`), key === currentPolicy),
    );
    if (!APPROVAL_POLICIES.includes(currentPolicy)) {
      policyOptions.push(option(currentPolicy, currentPolicy, true));
    }
    const policySelect = selectControl("agent-tool-policy", policyOptions);
    policySelect.setAttribute("aria-label", t("admin.agents.approvalPolicyLabel"));

    const rulesInput = textField("agent-tool-rules", grant.policyRulesJson || "{}", {
      placeholder: "{}",
    });
    rulesInput.setAttribute("aria-label", t("admin.agents.policyRules"));

    const row = {
      toolSelect,
      policySelect,
      rulesInput,
      toolId: builtinKey ? "" : grant.toolId || "",
    };
    const remove = el("button", {
      class: "btn btn--sm btn--ghost",
      type: "button",
      text: t("admin.agents.removeTool"),
      attrs: { "data-testid": "agent-tool-remove" },
      onClick: () => {
        const index = toolRows.indexOf(row);
        if (index >= 0) toolRows.splice(index, 1);
        row.node.remove();
      },
    });
    row.node = el(
      "div",
      { class: "admin-grant", attrs: { "data-testid": "agent-tool-row" } },
      [toolSelect, policySelect, rulesInput, remove],
    );
    toolRows.push(row);
    toolList.appendChild(row.node);
  };

  for (const grant of editing ? existing.tools || [] : []) makeToolRow(grant);

  const addTool = el("button", {
    class: "btn btn--sm",
    type: "button",
    text: t("admin.agents.addTool"),
    attrs: { "data-testid": "agent-tool-add" },
    onClick: () => makeToolRow(),
  });

  const error = errorNode("agent-error");
  const submit = submitButton(
    editing ? t("admin.agents.save") : t("admin.agents.create.submit"),
    "agent-save",
  );

  const form = el(
    "form",
    {
      class: "dialog-form",
      novalidate: true,
      onSubmit: async (event) => {
        event.preventDefault();
        clearError(error);
        submit.disabled = true;
        try {
          await saveAgent(
            view,
            {
              name: name.value.trim(),
              roleType: roleType.value,
              modelId: model.value,
              systemPrompt: systemPrompt.value,
              modelParamsJson: modelParams.value,
              memoryPolicyJson: memoryPolicy.value,
              maxSteps: Number(maxSteps.value),
              defaultBudgetUsd: budget.value.trim(),
              isDefault: isDefault.input.checked,
              tools: toolRows.map((row) => ({
                builtinKey: row.toolSelect.value,
                toolId: row.toolSelect.value ? "" : row.toolId,
                approvalPolicy: row.policySelect.value,
                policyRulesJson: row.rulesInput.value,
              })),
            },
            editing ? existing : null,
          );
          close();
        } catch (err) {
          showError(error, err);
          submit.disabled = false;
        }
      },
    },
    [
      dialogHead(
        editing ? t("admin.agents.edit.title") : t("admin.agents.create.title"),
        "agent-close",
        close,
      ),
      el("div", { class: "dialog-body" }, [
        el("p", {
          class: "small muted",
          text: editing ? t("admin.agents.edit.sub") : t("admin.agents.create.sub"),
        }),
        field(t("admin.agents.name"), name),
        field(t("admin.agents.roleType"), roleType),
        field(t("admin.agents.model"), model),
        field(t("admin.agents.systemPrompt"), systemPrompt),
        field(t("admin.agents.modelParams"), modelParams),
        field(t("admin.agents.memoryPolicy"), memoryPolicy),
        el("p", { class: "set-note", text: t("admin.agents.jsonHint") }),
        field(t("admin.agents.maxSteps"), maxSteps),
        field(t("admin.agents.defaultBudgetUsd"), budget),
        el("p", { class: "set-note", text: t("admin.agents.budgetHint") }),
        isDefault.node,
        el("div", { class: "field" }, [
          el("span", { text: t("admin.agents.tools") }),
          toolList,
          el("div", { class: "admin-actions" }, [addTool]),
          el("p", { class: "set-note", text: t("admin.agents.toolsHint") }),
        ]),
        error,
      ]),
      foot(cancelButton(close, "agent-cancel"), submit),
    ],
  );

  dialog.appendChild(form);
  openDialog(dialog, name);
}

export async function openAgentEditDialog(view, agent) {
  if (!canEditAgent(view, agent)) {
    view.showToast(t("admin.agents.globalReadonly"), "error");
    return;
  }
  try {
    const detail = await getAgent(view.activeWorkspaceId(), agent.id);
    if (!detail) throw new Error(t("admin.agents.detailFailed"));
    openAgentDialog(view, detail);
  } catch (err) {
    view.showToast(describeError(err), "error");
  }
}

export function confirmDeleteAgent(view, agent) {
  confirmAction(view, {
    title: t("admin.agents.delete.title"),
    body: t("admin.agents.delete.body", { name: agent.name || shortID(agent.id, 10) }),
    confirmLabel: t("admin.agents.delete.confirm"),
    testId: "agent-delete-dialog",
    onConfirm: () => removeAgent(view, agent),
  });
}
