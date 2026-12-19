// Dialogs for the admin catalog: model provider, model, secret, and generic
// notification channel creation/editing, plus the destructive confirmations.
// Native <dialog> supplies focus trapping. Plaintext secrets live only in the
// dialog input, are cleared before close, and are never rendered after save.

import { el, humanizeEnum, shortID } from "./dom.js";
import { dialogHead, field, mountDialog, openDialog } from "./dialog-kit.js";
import { t } from "./i18n/index.js";
import {
  CHANNEL_TYPE_KEYS,
  PROVIDER_TYPE_KEYS,
  SECRET_TYPE_KEYS,
} from "./admin-catalog-api.js";
import { confirmAction, errorNode, foot, cancelButton, showError, submitButton, clearError } from "./admin-dialogs.js";
import { canWriteAgents } from "./admin-agents.js";
import {
  canCreateCatalog,
  canManageChannels,
  canWriteCatalog,
  canWriteGlobalSecrets,
  canWriteSecret,
  canWriteWorkspaceSecrets,
  removeChannel,
  removeModel,
  removeProvider,
  removeSecret,
  saveModel,
  saveProvider,
  saveQuickModel,
  createChannel,
  createSecretRecord,
} from "./admin-catalog.js";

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

function numberField(testId, value, extra = {}) {
  return el("input", {
    class: "input",
    type: "number",
    min: 1,
    step: 1,
    value: String(value ?? ""),
    attrs: { "data-testid": testId },
    ...extra,
  });
}

function textArea(testId, value) {
  return el("textarea", {
    class: "textarea",
    rows: 4,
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

// --- model provider ------------------------------------------------------

const PROVIDER_PRESETS = {
  anthropic: { name: "Anthropic", baseUrl: "https://api.anthropic.com/v1" },
  openai_compatible: { name: "OpenAI", baseUrl: "https://api.openai.com/v1" },
  google: { name: "Google Gemini", baseUrl: "https://generativelanguage.googleapis.com/v1beta" },
  ollama: { name: "Ollama Local", baseUrl: "http://127.0.0.1:11434" },
};

// Quick setup presets: only the essentials are shown on the surface; base URL,
// model ids and prices stay overridable under Advanced.
const QUICK_MODEL_PRESETS = [
  {
    key: "deepseek",
    name: "DeepSeek",
    providerType: "openai_compatible",
    baseUrl: "https://api.deepseek.com/v1",
    models: [
      { code: "deepseek-chat", name: "DeepSeek Chat", contextWindow: 128000, maxOutputTokens: 8192, capabilitiesJson: "{}" },
      { code: "deepseek-reasoner", name: "DeepSeek Reasoner", contextWindow: 128000, maxOutputTokens: 16384, capabilitiesJson: "{}" },
    ],
  },
  {
    key: "openai",
    name: "OpenAI",
    providerType: "openai_compatible",
    baseUrl: "https://api.openai.com/v1",
    models: [
      {
        code: "gpt-4.1",
        name: "GPT-4.1",
        contextWindow: 1000000,
        maxOutputTokens: 32768,
        capabilitiesJson: '{"stream_options":true}',
        inputUsd: "2.000000",
        outputUsd: "8.000000",
      },
    ],
  },
  {
    key: "anthropic",
    name: "Anthropic",
    providerType: "anthropic",
    baseUrl: "https://api.anthropic.com/v1",
    models: [
      {
        code: "claude-sonnet-4-20250514",
        name: "Claude Sonnet 4",
        contextWindow: 200000,
        maxOutputTokens: 16384,
        capabilitiesJson: "{}",
        inputUsd: "3.000000",
        outputUsd: "15.000000",
      },
    ],
  },
  {
    key: "google",
    name: "Google Gemini",
    providerType: "google",
    baseUrl: "https://generativelanguage.googleapis.com/v1beta",
    models: [
      {
        code: "gemini-2.5-pro",
        name: "Gemini 2.5 Pro",
        contextWindow: 1000000,
        maxOutputTokens: 65536,
        capabilitiesJson: "{}",
        inputUsd: "1.250000",
        outputUsd: "10.000000",
      },
    ],
  },
  {
    key: "ollama",
    name: "Ollama (local)",
    providerType: "ollama",
    baseUrl: "http://127.0.0.1:11434",
    keyOptional: true,
    models: [
      { code: "qwen2.5-coder:32b", name: "Qwen 2.5 Coder 32B", contextWindow: 32768, maxOutputTokens: 8192, capabilitiesJson: "{}" },
    ],
  },
  {
    key: "custom",
    name: "",
    providerType: "openai_compatible",
    baseUrl: "",
    models: [],
  },
];

export function openQuickModelDialog(view) {
  const { dialog, close } = mountDialog("quick-model-dialog");

  const presetLabel = (preset) =>
    preset.key === "custom" ? t("admin.models.quick.presetCustom") : preset.name;
  const presetSelect = selectControl(
    "quick-model-provider",
    QUICK_MODEL_PRESETS.map((preset, index) =>
      option(preset.key, presetLabel(preset), index === 0),
    ),
  );
  const apiKey = el("input", {
    class: "input",
    type: "password",
    autocomplete: "new-password",
    attrs: { "data-testid": "quick-model-api-key" },
  });
  const apiKeyHint = el("p", {
    class: "set-note",
    attrs: { "data-testid": "quick-model-api-key-hint" },
    text: t("admin.models.quick.apiKeyHint"),
  });
  const modelSelect = selectControl("quick-model-select", []);
  const modelCode = textField("quick-model-code", "", {
    maxlength: 128,
    placeholder: "model-id",
  });
  const modelCodeField = field(t("admin.models.quick.modelId"), modelCode);
  const providerName = textField("quick-model-provider-name", "", { maxlength: 64 });
  const baseUrl = textField("quick-model-base-url", "", {
    maxlength: 512,
    placeholder: "https://api.example.com/v1",
  });
  const displayName = textField("quick-model-display", "", { maxlength: 128 });
  const context = numberField("quick-model-context", 128000);
  const maxOutput = numberField("quick-model-max-output", 8192);
  const priceInput = textField("quick-model-price-input", "", {
    inputmode: "decimal",
    placeholder: "0.000000",
  });
  const priceOutput = textField("quick-model-price-output", "", {
    inputmode: "decimal",
    placeholder: "0.000000",
  });
  const canConfigureAgent = canWriteAgents(view);
  const ensureAgent = checkField(
    "quick-model-agent",
    true,
    t("admin.models.quick.ensureAgent"),
  );
  const ensureAgentBox = el("div", { class: "stack-sm", hidden: !canConfigureAgent || !view.activeWorkspaceId() }, [
    ensureAgent.node,
    el("p", { class: "set-note", text: t("admin.models.quick.ensureAgentHint") }),
  ]);

  let currentPreset = QUICK_MODEL_PRESETS[0];
  let lastPresetCode = "";
  let lastPresetName = "";
  const showCustomModel = (show) => {
    modelCodeField.hidden = !show;
  };
  const applyModel = (model) => {
    if (!model) return;
    lastPresetCode = model.code || "";
    lastPresetName = model.name || model.code || "";
    modelCode.value = model.code || "";
    displayName.value = model.name || model.code || "";
    context.value = String(model.contextWindow || 128000);
    maxOutput.value = String(model.maxOutputTokens || 8192);
    priceInput.value = model.inputUsd || "";
    priceOutput.value = model.outputUsd || "";
  };
  const applyPreset = (key) => {
    currentPreset = QUICK_MODEL_PRESETS.find((item) => item.key === key) || QUICK_MODEL_PRESETS[0];
    providerName.value = currentPreset.key === "custom" ? "" : presetLabel(currentPreset);
    baseUrl.value = currentPreset.baseUrl || "";
    const modelOptions = currentPreset.models.map((model) =>
      option(model.code, model.name || model.code, false),
    );
    modelOptions.push(option("__custom__", t("admin.models.quick.customModel"), false));
    modelSelect.replaceChildren(...modelOptions);
    apiKeyHint.textContent = currentPreset.keyOptional
      ? t("admin.models.quick.keyOptional")
      : t("admin.models.quick.apiKeyHint");
    if (currentPreset.models.length > 0) {
      modelSelect.value = currentPreset.models[0].code;
      applyModel(currentPreset.models[0]);
      showCustomModel(false);
    } else {
      modelSelect.value = "__custom__";
      modelCode.value = "";
      displayName.value = "";
      context.value = "128000";
      maxOutput.value = "8192";
      priceInput.value = "";
      priceOutput.value = "";
      showCustomModel(true);
    }
  };

  presetSelect.addEventListener("change", () => applyPreset(presetSelect.value));
  modelSelect.addEventListener("change", () => {
    if (modelSelect.value === "__custom__") {
      showCustomModel(true);
      if (modelCode.value === lastPresetCode) modelCode.value = "";
      if (displayName.value === lastPresetName) displayName.value = "";
      return;
    }
    const model = currentPreset.models.find((item) => item.code === modelSelect.value);
    showCustomModel(false);
    applyModel(model);
  });
  modelCode.addEventListener("input", () => {
    if (!displayName.value.trim() || displayName.value === modelSelect.value) {
      displayName.value = modelCode.value.trim();
    }
  });

  const error = errorNode("quick-model-error");
  const submit = submitButton(t("admin.models.quick.save"), "quick-model-save");

  dialog.addEventListener("close", () => {
    apiKey.value = "";
  });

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
          const custom = modelSelect.value === "__custom__";
          const code = custom ? modelCode.value.trim() : modelSelect.value;
          if (!code) throw new Error(t("admin.models.quick.modelIdRequired"));
          const selectedModel = currentPreset.models.find((item) => item.code === code);
          await saveQuickModel(view, {
            providerType: currentPreset.providerType,
            providerName: providerName.value.trim() || presetLabel(currentPreset),
            baseUrl: baseUrl.value.trim(),
            apiKey: apiKey.value,
            keyOptional: Boolean(currentPreset.keyOptional),
            modelCode: code,
            displayName: displayName.value.trim() || selectedModel?.name || code,
            contextWindow: context.value.trim() || "128000",
            maxOutputTokens: maxOutput.value.trim() || "8192",
            capabilitiesJson: selectedModel?.capabilitiesJson || "{}",
            inputUsd: priceInput.value.trim(),
            outputUsd: priceOutput.value.trim(),
            cacheReadUsd: "0",
            cacheWriteUsd: "0",
            ensureDefaultAgent: ensureAgent.input.checked,
          });
          apiKey.value = "";
          close();
        } catch (err) {
          showError(error, err);
          submit.disabled = false;
        }
      },
    },
    [
      dialogHead(t("admin.models.quick.title"), "quick-model-close", close),
      el("div", { class: "dialog-body" }, [
        el("p", { class: "small muted", text: t("admin.models.quick.sub") }),
        field(t("admin.models.quick.provider"), presetSelect),
        field(t("admin.models.quick.apiKey"), apiKey),
        apiKeyHint,
        field(t("admin.models.quick.baseUrl"), baseUrl),
        field(t("admin.models.quick.model"), modelSelect),
        modelCodeField,
        ensureAgentBox,
        el("details", { class: "quick-model-advanced" }, [
          el("summary", { text: t("admin.models.quick.advanced") }),
          el("div", { class: "stack-sm" }, [
            field(t("admin.models.quick.providerName"), providerName),
            field(t("admin.models.quick.displayName"), displayName),
            field(t("admin.models.quick.contextWindow"), context),
            field(t("admin.models.quick.maxOutput"), maxOutput),
            field(t("admin.models.quick.priceInput"), priceInput),
            field(t("admin.models.quick.priceOutput"), priceOutput),
          ]),
        ]),
        error,
      ]),
      foot(cancelButton(close, "quick-model-cancel"), submit),
    ],
  );

  dialog.appendChild(form);
  applyPreset(QUICK_MODEL_PRESETS[0].key);
  openDialog(dialog, apiKey);
}

const MODEL_PRESETS = [
  {
    label: "Claude Sonnet 4",
    providerType: "anthropic",
    modelCode: "claude-sonnet-4-20250514",
    displayName: "Claude Sonnet 4",
    contextWindow: 200000,
    maxOutputTokens: 16384,
    capabilitiesJson: "{}",
    inputUsd: "3.000000",
    outputUsd: "15.000000",
    cacheReadUsd: "0.300000",
    cacheWriteUsd: "3.750000",
  },
  {
    label: "GPT-4.1",
    providerType: "openai_compatible",
    modelCode: "gpt-4.1",
    displayName: "GPT-4.1",
    contextWindow: 1000000,
    maxOutputTokens: 32768,
    capabilitiesJson: '{"stream_options":true}',
    inputUsd: "2.000000",
    outputUsd: "8.000000",
    cacheReadUsd: "0.500000",
    cacheWriteUsd: "0.000000",
  },
  {
    label: "Gemini 2.5 Pro",
    providerType: "google",
    modelCode: "gemini-2.5-pro",
    displayName: "Gemini 2.5 Pro",
    contextWindow: 1000000,
    maxOutputTokens: 65536,
    capabilitiesJson: "{}",
    inputUsd: "1.250000",
    outputUsd: "10.000000",
    cacheReadUsd: "0.310000",
    cacheWriteUsd: "0.000000",
  },
  {
    label: "Ollama Qwen Coder",
    providerType: "ollama",
    modelCode: "qwen2.5-coder:32b",
    displayName: "Qwen 2.5 Coder 32B",
    contextWindow: 32768,
    maxOutputTokens: 8192,
    capabilitiesJson: "{}",
    inputUsd: "0.000000",
    outputUsd: "0.000000",
    cacheReadUsd: "0.000000",
    cacheWriteUsd: "0.000000",
  },
];

export function openProviderDialog(view, existing = null) {
  const editing = Boolean(existing && existing.id);
  const { dialog, close } = mountDialog("provider-dialog");

  const activeWs = view.activeWorkspaceId();
  const initialScope = editing
    ? existing.workspaceId
      ? "workspace"
      : "global"
    : canWriteWorkspaceSecrets(view) && activeWs
      ? "workspace"
      : "global";
  const scopeOptions = [];
  if (view.isSystemAdmin() && (!editing || !existing.workspaceId)) {
    scopeOptions.push(
      option("global", t("admin.models.scopeGlobal"), initialScope === "global"),
    );
  }
  if (canCreateCatalog(view) && activeWs && (!editing || Boolean(existing.workspaceId))) {
    scopeOptions.push(
      option("workspace", t("admin.models.scopeWorkspace"), initialScope === "workspace"),
    );
  }
  const scope = selectControl("provider-scope", scopeOptions);
  if (editing || scopeOptions.length <= 1) scope.disabled = true;

  const typeOptions = PROVIDER_TYPE_KEYS.map((key) =>
    option(key, t(`enum.model_provider_type_${key}`), editing && existing.providerType === key),
  );
  if (editing && existing.providerType && !PROVIDER_TYPE_KEYS.includes(existing.providerType)) {
    typeOptions.push(
      option(
        existing.providerType,
        humanizeEnum(
          `MODEL_PROVIDER_TYPE_${existing.providerType.toUpperCase()}`,
          "MODEL_PROVIDER_TYPE_",
        ),
        true,
      ),
    );
  }
  const type = selectControl("provider-type", typeOptions);
  const initialPreset = !editing ? PROVIDER_PRESETS[type.value] : null;
  const name = textField("provider-name", editing ? existing.name : initialPreset?.name || "", {
    maxlength: 128,
  });
  const baseUrl = textField(
    "provider-base-url",
    editing ? existing.baseUrl : initialPreset?.baseUrl || "",
    {
      maxlength: 512,
      placeholder: "https://api.example.com/v1",
    },
  );
  if (!editing) {
    let lastAutoName = initialPreset?.name || "";
    let lastAutoUrl = initialPreset?.baseUrl || "";
    type.addEventListener("change", () => {
      const preset = PROVIDER_PRESETS[type.value];
      if (!preset) return;
      if (!name.value.trim() || name.value === lastAutoName) {
        name.value = preset.name;
        lastAutoName = preset.name;
      }
      if (!baseUrl.value.trim() || baseUrl.value === lastAutoUrl) {
        baseUrl.value = preset.baseUrl;
        lastAutoUrl = preset.baseUrl;
      }
    });
  }
  const endpoint = textField("provider-endpoint", editing ? existing.deviceEndpointId : "", {
    maxlength: 64,
    placeholder: "00000000-0000-0000-0000-000000000000",
  });

  const buildSecretOptions = (selectedScope, selectedId) => {
    const opts = [option("", t("admin.models.secretNone"), !selectedId)];
    const seen = new Set();
    if (selectedScope === "workspace") {
      for (const item of view.workspaceSecrets || []) {
        seen.add(item.id);
        opts.push(
          option(
            item.id,
            `${item.name} · ${t(`enum.secret_type_${item.secretType}`)} (${t("admin.models.scopeWorkspace")})`,
            selectedId === item.id,
          ),
        );
      }
    }
    for (const item of view.globalSecrets || []) {
      if (seen.has(item.id)) continue;
      seen.add(item.id);
      opts.push(
        option(
          item.id,
          `${item.name} · ${t(`enum.secret_type_${item.secretType}`)} (${t("admin.models.scopeGlobal")})`,
          selectedId === item.id,
        ),
      );
    }
    if (selectedId && !seen.has(selectedId)) {
      opts.push(
        option(
          selectedId,
          t("admin.models.secretRef", { id: shortID(selectedId, 10) }),
          true,
        ),
      );
    }
    return opts;
  };
  const secret = selectControl(
    "provider-secret",
    buildSecretOptions(scope.value || initialScope, editing ? existing.secretId : ""),
  );

  // Inline API key creator matching the chosen provider scope so admins stay in one dialog.
  let canInlineSecret = canWriteSecret(view, scope.value || initialScope);
  let inlineSecretOpen = false;
  const inlineSecretName = textField("provider-inline-secret-name", "", {
    maxlength: 128,
    placeholder: "e.g. anthropic-api-key",
  });
  const inlineSecretValue = el("input", {
    class: "input",
    type: "password",
    autocomplete: "new-password",
    attrs: { "data-testid": "provider-inline-secret-value" },
  });
  const inlineSecretBox = el("div", { class: "inline-secret-box", hidden: true }, [
    field(t("admin.secrets.create.name"), inlineSecretName),
    field(t("admin.secrets.create.plaintext"), inlineSecretValue),
  ]);
  const inlineSecretToggle = el("button", {
    class: "btn btn--xs",
    type: "button",
    text: t("admin.models.inlineSecretToggle"),
    hidden: !canInlineSecret,
    onClick: () => {
      inlineSecretOpen = !inlineSecretOpen;
      inlineSecretBox.hidden = !inlineSecretOpen;
      if (inlineSecretOpen && !inlineSecretName.value.trim()) {
        const slug = (name.value.trim() || type.value || "provider")
          .toLowerCase()
          .replace(/[^a-z0-9]+/g, "-")
          .replace(/^-|-$/g, "");
        inlineSecretName.value = `${slug}-api-key`;
      }
    },
  });
  scope.addEventListener("change", () => {
    const nextScope = scope.value || initialScope;
    const prev = secret.value;
    secret.replaceChildren(...buildSecretOptions(nextScope, prev));
    canInlineSecret = canWriteSecret(view, nextScope);
    inlineSecretToggle.hidden = !canInlineSecret;
    if (!canInlineSecret) {
      inlineSecretOpen = false;
      inlineSecretBox.hidden = true;
    }
  });
  dialog.addEventListener("close", () => {
    inlineSecretValue.value = "";
  });

  const headers = textArea("provider-headers", editing ? existing.extraHeadersJson : "{}");
  const enabled = checkField("provider-enabled", editing ? existing.isEnabled : true, t("admin.models.form.enabled"));

  const error = errorNode("provider-error");
  const submit = submitButton(
    editing ? t("admin.models.form.save") : t("admin.models.add.title"),
    "provider-save",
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
          let chosenSecretId = secret.value;
          const chosenScope = scope.value || initialScope;
          if (inlineSecretOpen && inlineSecretValue.value) {
            const createdSecret = await createSecretRecord(view, {
              scope: chosenScope,
              name: inlineSecretName.value.trim() || `${type.value}-api-key`,
              secretType: "api_key",
              plaintext: inlineSecretValue.value,
            });
            if (createdSecret?.id) chosenSecretId = createdSecret.id;
            inlineSecretValue.value = "";
          }
          await saveProvider(view, {
            id: editing ? existing.id : "",
            scope: chosenScope,
            workspaceId: editing ? existing.workspaceId : chosenScope === "global" ? "" : activeWs,
            providerType: type.value,
            name: name.value.trim(),
            baseUrl: baseUrl.value.trim(),
            deviceEndpointId: endpoint.value.trim(),
            secretId: chosenSecretId,
            extraHeadersJson: headers.value,
            isEnabled: enabled.input.checked,
          });
          close();
        } catch (err) {
          showError(error, err);
          submit.disabled = false;
        }
      },
    },
    [
      dialogHead(
        editing ? t("admin.models.edit.title") : t("admin.models.add.title"),
        "provider-close",
        close,
      ),
      el("div", { class: "dialog-body" }, [
        el("p", { class: "small muted", text: t("admin.models.create.sub") }),
        field(t("admin.models.form.scope"), scope),
        field(t("admin.models.form.type"), type),
        field(t("admin.models.form.name"), name),
        field(t("admin.models.form.baseUrl"), baseUrl),
        field(
          t("admin.models.form.secret"),
          el("div", { class: "stack-sm" }, [
            el("div", { class: "field-inline" }, [secret, inlineSecretToggle]),
            inlineSecretBox,
          ]),
        ),
        field(t("admin.models.deviceEndpoint"), endpoint),
        field(t("admin.models.form.headers"), headers),
        enabled.node,
        error,
      ]),
      foot(cancelButton(close, "provider-cancel"), submit),
    ],
  );

  dialog.appendChild(form);
  openDialog(dialog, name);
}

// --- model ---------------------------------------------------------------

export function openModelDialog(view, existing = null) {
  const editing = Boolean(existing && existing.id);
  const { dialog, close } = mountDialog("model-dialog");

  const providerOptions = [option("", t("admin.models.noProvidersOption"), !editing)];
  for (const provider of view.providers || []) {
    if (!editing && !canWriteCatalog(view, provider)) continue;
    const scopeLabel = provider.workspaceId
      ? t("admin.models.scopeWorkspace")
      : t("admin.models.scopeGlobal");
    providerOptions.push(
      option(
        provider.id,
        `${provider.name} · ${t(`enum.model_provider_type_${provider.providerType}`)} (${scopeLabel})`,
        editing && existing.providerId === provider.id,
      ),
    );
  }
  const provider = selectControl("model-provider", providerOptions);
  const code = textField("model-code", editing ? existing.modelCode : "", { maxlength: 128 });
  const display = textField("model-display", editing ? existing.displayName : "", { maxlength: 128 });
  const context = numberField("model-context", editing ? existing.contextWindow : "");
  const maxOutput = numberField("model-max-output", editing ? existing.maxOutputTokens : "");
  const capabilities = textArea("model-capabilities", editing ? existing.capabilitiesJson : "{}");

  const price = (testId, value) =>
    el("input", {
      class: "input",
      type: "text",
      inputmode: "decimal",
      autocomplete: "off",
      placeholder: "0.000000",
      value: value || "",
      attrs: { "data-testid": testId },
    });
  const priceInput = price("model-price-input", editing ? existing.pricing.inputUsd : "");
  const priceOutput = price("model-price-output", editing ? existing.pricing.outputUsd : "");
  const priceCacheRead = price("model-price-cache-read", editing ? existing.pricing.cacheReadUsd : "");
  const priceCacheWrite = price("model-price-cache-write", editing ? existing.pricing.cacheWriteUsd : "");
  const enabled = checkField("model-enabled", editing ? existing.isEnabled : true, t("admin.models.form.enabled"));

  const error = errorNode("model-error");
  const submit = submitButton(
    editing ? t("admin.models.form.save") : t("admin.models.modelAddTitle"),
    "model-save",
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
          await saveModel(view, {
            id: editing ? existing.id : "",
            providerId: provider.value,
            modelCode: code.value.trim(),
            displayName: display.value.trim(),
            contextWindow: context.value,
            maxOutputTokens: maxOutput.value,
            capabilitiesJson: capabilities.value,
            inputUsd: priceInput.value.trim(),
            outputUsd: priceOutput.value.trim(),
            cacheReadUsd: priceCacheRead.value.trim(),
            cacheWriteUsd: priceCacheWrite.value.trim(),
            isEnabled: enabled.input.checked,
          });
          close();
        } catch (err) {
          showError(error, err);
          submit.disabled = false;
        }
      },
    },
    [
      dialogHead(
        editing ? t("admin.models.modelEditTitle") : t("admin.models.modelAddTitle"),
        "model-close",
        close,
      ),
      el("div", { class: "dialog-body" }, [
        el("p", { class: "small muted", text: t("admin.models.modelCreateSub") }),
        !editing
          ? field(
              t("admin.models.presets"),
              el(
                "div",
                { class: "preset-row" },
                MODEL_PRESETS.map((preset) =>
                  el("button", {
                    class: "btn btn--xs",
                    type: "button",
                    text: preset.label,
                    onClick: () => {
                      code.value = preset.modelCode;
                      display.value = preset.displayName;
                      context.value = String(preset.contextWindow);
                      maxOutput.value = String(preset.maxOutputTokens);
                      capabilities.value = preset.capabilitiesJson;
                      priceInput.value = preset.inputUsd;
                      priceOutput.value = preset.outputUsd;
                      priceCacheRead.value = preset.cacheReadUsd;
                      priceCacheWrite.value = preset.cacheWriteUsd;
                      const matchProvider = (view.providers || []).find(
                        (p) => p.providerType === preset.providerType,
                      );
                      if (matchProvider) provider.value = matchProvider.id;
                    },
                  }),
                ),
              ),
            )
          : null,
        field(t("admin.models.modelProvider"), provider),
        field(t("admin.models.modelCode"), code),
        field(t("admin.models.displayName"), display),
        field(t("admin.models.contextWindow"), context),
        field(t("admin.models.maxOutputTokens"), maxOutput),
        field(t("admin.models.capabilities"), capabilities),
        field(t("admin.models.priceInput"), priceInput),
        field(t("admin.models.priceOutput"), priceOutput),
        field(t("admin.models.priceCacheRead"), priceCacheRead),
        field(t("admin.models.priceCacheWrite"), priceCacheWrite),
        enabled.node,
        error,
      ]),
      foot(cancelButton(close, "model-cancel"), submit),
    ],
  );

  dialog.appendChild(form);
  openDialog(dialog, code);
}

// --- secret --------------------------------------------------------------

export function openSecretDialog(view) {
  const { dialog, close } = mountDialog("secret-dialog");

  const scopeOptions = [];
  if (canWriteGlobalSecrets(view)) {
    scopeOptions.push(option("global", t("admin.secrets.filter.global"), view.secretScope === "global"));
  }
  scopeOptions.push(
    option("workspace", t("admin.secrets.filter.workspace"), view.secretScope !== "global"),
  );
  const scope = selectControl("secret-scope", scopeOptions);
  const name = textField("secret-name", "", { maxlength: 128 });
  const type = selectControl(
    "secret-type",
    SECRET_TYPE_KEYS.map((key) => option(key, t(`enum.secret_type_${key}`))),
  );
  const plaintext = el("input", {
    class: "input",
    type: "password",
    autocomplete: "new-password",
    attrs: { "data-testid": "secret-plaintext" },
  });
  const expiry = el("input", {
    class: "input",
    type: "datetime-local",
    attrs: { "data-testid": "secret-expiry" },
  });

  const error = errorNode("secret-error");
  const submit = submitButton(t("admin.secrets.create.submit"), "secret-save");

  dialog.addEventListener("close", () => {
    plaintext.value = "";
  });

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
          await createSecretRecord(view, {
            scope: scope.value,
            name: name.value.trim(),
            secretType: type.value,
            plaintext: plaintext.value,
            expiresAt: expiry.value,
          });
          // The write-only plaintext never lingers in the DOM after success.
          plaintext.value = "";
          close();
        } catch (err) {
          showError(error, err);
          submit.disabled = false;
        }
      },
    },
    [
      dialogHead(t("admin.secrets.create.title"), "secret-close", close),
      el("div", { class: "dialog-body" }, [
        el("p", { class: "small muted", text: t("admin.secrets.create.sub") }),
        field(t("admin.secrets.create.scope"), scope),
        field(t("admin.secrets.create.name"), name),
        field(t("admin.secrets.create.type"), type),
        field(t("admin.secrets.create.plaintext"), plaintext),
        el("p", { class: "set-note", text: t("admin.secrets.create.plaintextHint") }),
        field(t("admin.secrets.create.expiry"), expiry),
        error,
      ]),
      foot(cancelButton(close, "secret-cancel"), submit),
    ],
  );

  dialog.appendChild(form);
  openDialog(dialog, name);
}

// --- notification channel -----------------------------------------------

export function openChannelDialog(view) {
  const { dialog, close } = mountDialog("channel-dialog");

  const scope = selectControl("channel-scope", [
    option("workspace", t("admin.notifications.create.scopeWorkspace"), true),
    option("global", t("admin.notifications.create.scopeGlobal")),
  ]);
  const type = selectControl(
    "channel-type",
    CHANNEL_TYPE_KEYS.map((key) => option(key, t(`enum.notification_channel_type_${key}`))),
  );
  const name = textField("channel-name", "", { maxlength: 128 });
  const config = textArea("channel-config", '{\n  "url": "https://example.com/hook"\n}');
  const secret = el("input", {
    class: "input",
    type: "password",
    autocomplete: "new-password",
    attrs: { "data-testid": "channel-secret" },
  });
  const device = textField("channel-device", "", {
    maxlength: 64,
    placeholder: "00000000-0000-0000-0000-000000000000",
  });
  const enabled = checkField("channel-enabled", true, t("admin.notifications.create.enabled"));

  const error = errorNode("channel-error");
  const submit = submitButton(t("admin.notifications.create.submit"), "channel-save");

  dialog.addEventListener("close", () => {
    secret.value = "";
  });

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
          await createChannel(view, {
            scope: scope.value,
            channelType: type.value,
            name: name.value.trim(),
            configJson: config.value,
            deviceId: device.value.trim(),
            secretPlaintext: secret.value,
            isEnabled: enabled.input.checked,
          });
          secret.value = "";
          close();
        } catch (err) {
          showError(error, err);
          submit.disabled = false;
        }
      },
    },
    [
      dialogHead(t("admin.notifications.create.title"), "channel-close", close),
      el("div", { class: "dialog-body" }, [
        el("p", { class: "small muted", text: t("admin.notifications.create.sub") }),
        field(t("admin.notifications.create.scope"), scope),
        field(t("admin.notifications.create.type"), type),
        field(t("admin.notifications.create.name"), name),
        field(t("admin.notifications.create.config"), config),
        el("p", { class: "set-note", text: t("admin.notifications.create.configHint") }),
        field(t("admin.notifications.create.secret"), secret),
        el("p", { class: "set-note", text: t("admin.notifications.create.secretHint") }),
        field(t("admin.notifications.create.device"), device),
        enabled.node,
        error,
      ]),
      foot(cancelButton(close, "channel-cancel"), submit),
    ],
  );

  dialog.appendChild(form);
  openDialog(dialog, name);
}

// --- destructive confirmations ------------------------------------------

export function confirmDeleteProvider(view, provider) {
  confirmAction(view, {
    title: t("admin.models.delete.title"),
    body: t("admin.models.delete.body", { name: provider.name }),
    confirmLabel: t("admin.models.delete.confirm"),
    testId: "provider-delete-dialog",
    onConfirm: () => removeProvider(view, provider),
  });
}

export function confirmDeleteModel(view, model) {
  confirmAction(view, {
    title: t("admin.models.modelDelete.title"),
    body: t("admin.models.modelDelete.body", { name: model.displayName || model.modelCode }),
    confirmLabel: t("admin.models.modelDelete.confirm"),
    testId: "model-delete-dialog",
    onConfirm: () => removeModel(view, model),
  });
}

export function confirmDeleteSecret(view, secret) {
  confirmAction(view, {
    title: t("admin.secrets.delete.title"),
    body: t("admin.secrets.delete.body", { name: secret.name }),
    confirmLabel: t("admin.secrets.delete.confirm"),
    testId: "secret-delete-dialog",
    onConfirm: () => removeSecret(view, secret),
  });
}

export function confirmDeleteChannel(view, channel) {
  confirmAction(view, {
    title: t("admin.notifications.delete.title"),
    body: t("admin.notifications.delete.body", { name: channel.name }),
    confirmLabel: t("admin.notifications.delete.confirm"),
    testId: "channel-delete-dialog",
    onConfirm: () => removeChannel(view, channel),
  });
}
