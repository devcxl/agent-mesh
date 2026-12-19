// Admin catalog orchestration: model providers/models, secrets metadata, and
// notification channels. The functions receive the AdminView so the view keeps
// owning selection and lifecycle, while transport lives in admin-catalog-api.js
// and rendering in admin-catalog-render.js.
//
// RBAC mirrors the Hub exactly: global catalog writes and global secrets require a
// system owner/admin; workspace catalog entries and workspace secrets require a
// workspace owner/admin; notification channels are per-user and available to any
// console user. The Hub re-checks every write, so a hidden control is only cosmetic.

import { t } from "./i18n/index.js";
import {
  createAgent,
  getAgent,
  listAgents,
  updateAgent,
} from "./admin-api.js";
import { canWriteAgents } from "./admin-agents.js";
import {
  createNotificationChannel,
  createSecret,
  deleteModel,
  deleteModelProvider,
  deleteNotificationChannel,
  deleteSecret,
  listModelProviders,
  listModels,
  listNotificationChannels,
  listSecrets,
  testNotificationChannel,
  upsertModel,
  upsertModelProvider,
} from "./admin-catalog-api.js";

const PRICE_RE = /^\d{1,12}(\.\d{1,6})?$/;

export function canCreateCatalog(view) {
  return view.isSystemAdmin() || Boolean(view.activeWorkspaceId() && view.canEditWorkspace(view.activeWorkspaceId()));
}

export function canWriteCatalog(view, item = null) {
  if (!item) return canCreateCatalog(view);
  if (!item.workspaceId) return view.isSystemAdmin();
  return (
    view.isSystemAdmin() ||
    (item.workspaceId === view.activeWorkspaceId() && view.canEditWorkspace(view.activeWorkspaceId()))
  );
}

export function canWriteGlobalSecrets(view) {
  return view.isSystemAdmin();
}

export function canWriteWorkspaceSecrets(view) {
  return view.canEditWorkspace(view.activeWorkspaceId());
}

export function canWriteSecret(view, scope) {
  return scope === "global" ? canWriteGlobalSecrets(view) : canWriteWorkspaceSecrets(view);
}

export function canManageChannels(view) {
  return view.hasAccess(view.getState().workspaceId || "");
}

function requireCatalogWrite(view, item = null) {
  if (!canWriteCatalog(view, item)) throw new Error(t("admin.models.readonlyDesc"));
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

function validatePositiveInt(value) {
  const numeric = Number(value);
  if (!Number.isInteger(numeric) || numeric <= 0) {
    throw new Error(t("admin.models.positiveInteger"));
  }
  return numeric;
}

function validatePrice(value) {
  const raw = String(value ?? "").trim();
  if (!raw) return "0";
  if (!PRICE_RE.test(raw)) throw new Error(t("admin.models.priceInvalid"));
  return raw;
}

function toRFC3339(value) {
  const raw = String(value || "").trim();
  if (!raw) return "";
  const date = new Date(raw);
  if (Number.isNaN(date.getTime())) throw new Error(t("admin.secrets.create.expiry"));
  return date.toISOString();
}

// --- loading -------------------------------------------------------------

export async function loadCatalogSection(view) {
  const workspaceId = view.activeWorkspaceId();
  const [providers, models, agentsResult] = await Promise.all([
    listModelProviders({ workspaceId, includeGlobal: true }),
    listModels({ workspaceId, includeGlobal: true }),
    listAgents(workspaceId, { includeGlobal: true }).catch(() => ({ agents: view.agents || [] })),
  ]);
  view.providers = providers;
  view.models = models;
  view.agents = agentsResult.agents;
  const lookups = [];
  if (canWriteGlobalSecrets(view)) {
    lookups.push(
      listSecrets({ workspaceId: "" })
        .then((items) => {
          view.globalSecrets = items;
        })
        .catch(() => {
          // The provider secret picker is optional; a failed lookup must not block
          // the provider/model list, so keep any previously loaded options.
        }),
    );
  } else {
    view.globalSecrets = [];
  }
  if (canWriteWorkspaceSecrets(view) && workspaceId) {
    lookups.push(
      listSecrets({ workspaceId })
        .then((items) => {
          view.workspaceSecrets = items;
        })
        .catch(() => {}),
    );
  } else {
    view.workspaceSecrets = [];
  }
  await Promise.all(lookups);
}

export async function loadSecretsSection(view) {
  const workspaceId = view.secretScope === "global" ? "" : view.activeWorkspaceId();
  if (view.secretScope === "global" && !canWriteGlobalSecrets(view)) {
    view.secrets = [];
    return;
  }
  view.secrets = await listSecrets({ workspaceId });
}

export async function loadNotificationsSection(view) {
  view.channels = await listNotificationChannels(view.activeWorkspaceId());
}

export function ensureCatalogSelection(view) {
  if (view.section === "models") {
    const key = view.modelView === "providers" ? "providers" : "models";
    const list = view.modelView === "providers" ? view.providers : view.models;
    if (view.selection[key] && !list.some((item) => item.id === view.selection[key])) {
      view.selection[key] = "";
    }
    return;
  }
  if (view.section === "secrets") {
    if (view.selection.secrets && !view.secrets.some((item) => item.id === view.selection.secrets)) {
      view.selection.secrets = "";
    }
    return;
  }
  if (view.section === "notifications") {
    if (
      view.selection.channels &&
      !view.channels.some((item) => item.id === view.selection.channels)
    ) {
      view.selection.channels = "";
    }
  }
}

export function selectedCatalogItem(view) {
  if (view.section === "models") {
    return view.modelView === "providers"
      ? view.providers.find((item) => item.id === view.selectedId) || null
      : view.models.find((item) => item.id === view.selectedId) || null;
  }
  if (view.section === "secrets") {
    return view.secrets.find((item) => item.id === view.selectedId) || null;
  }
  if (view.section === "notifications") {
    return view.channels.find((item) => item.id === view.selectedId) || null;
  }
  return null;
}

// --- provider/model mutations -------------------------------------------

export async function saveProvider(view, input) {
  const activeWs = view.activeWorkspaceId();
  const targetWorkspaceId =
    input.scope === "global"
      ? ""
      : input.workspaceId !== undefined
        ? input.workspaceId
        : activeWs;
  requireCatalogWrite(view, { workspaceId: targetWorkspaceId });
  const name = String(input.name || "").trim();
  if (!name) throw new Error(t("admin.models.nameRequired"));
  const baseUrl = String(input.baseUrl || "").trim();
  const deviceEndpointId = String(input.deviceEndpointId || "").trim();
  if (!baseUrl && !deviceEndpointId) throw new Error(t("admin.models.baseUrlRequired"));
  const extraHeadersJson = validateJSONObjectText(
    input.extraHeadersJson,
    "admin.models.jsonInvalid",
  );
  const provider = await upsertModelProvider(activeWs, {
    id: input.id || "",
    workspaceId: targetWorkspaceId,
    name,
    providerType: input.providerType,
    baseUrl,
    deviceEndpointId,
    secretId: input.secretId || "",
    extraHeadersJson,
    isEnabled: Boolean(input.isEnabled),
  });
  view.showToast(t("admin.models.saved"));
  await loadCatalogSection(view);
  if (provider?.id) view.selection.providers = provider.id;
  ensureCatalogSelection(view);
  view.refresh();
  return provider;
}

export async function removeProvider(view, provider) {
  requireCatalogWrite(view, provider);
  await deleteModelProvider(provider.id, provider.workspaceId || "", view.activeWorkspaceId());
  view.showToast(t("admin.models.deleted"));
  if (view.selection.providers === provider.id) view.selection.providers = "";
  await loadCatalogSection(view);
  ensureCatalogSelection(view);
  view.refresh();
}

function uniqueName(base, existingNames) {
  const trimmed = String(base || "").trim() || "model";
  if (!existingNames.has(trimmed)) return trimmed;
  for (let i = 2; i < 1000; i += 1) {
    const candidate = `${trimmed} ${i}`;
    if (!existingNames.has(candidate)) return candidate;
  }
  return `${trimmed} ${Date.now()}`;
}

function normalizedBaseURL(raw) {
  return String(raw || "").trim().replace(/\/+$/, "").toLowerCase();
}

// saveQuickModel is the one-step model setup: pick a provider, paste an API
// key, choose a model, and optionally point (or create) the workspace default
// agent at it. It composes the existing catalog/secret/agent RPCs so the Hub
// keeps enforcing the same RBAC and validation as the advanced dialogs.
export async function saveQuickModel(view, input) {
  const activeWs = view.activeWorkspaceId();
  const canUseWorkspace =
    Boolean(activeWs) &&
    canWriteSecret(view, "workspace") &&
    (view.isSystemAdmin() || view.canEditWorkspace(activeWs));
  const targetWorkspaceId = canUseWorkspace ? activeWs : "";
  if (!targetWorkspaceId && !canWriteSecret(view, "global")) {
    throw new Error(t("admin.models.readonlyDesc"));
  }
  requireCatalogWrite(view, { workspaceId: targetWorkspaceId });

  const providerType = String(input.providerType || "").trim();
  const baseUrl = String(input.baseUrl || "").trim();
  if (!providerType || !baseUrl) throw new Error(t("admin.models.quick.baseUrlRequired"));
  const modelCode = String(input.modelCode || "").trim();
  if (!modelCode) throw new Error(t("admin.models.quick.modelIdRequired"));
  const providerName = uniqueName(
    input.providerName || providerType,
    new Set(
      (view.providers || [])
        .filter((item) => (item.workspaceId || "") === targetWorkspaceId)
        .map((item) => item.name),
    ),
  );
  const apiKey = String(input.apiKey || "").trim();
  const matchingProvider = (view.providers || []).find(
    (item) =>
      (item.workspaceId || "") === targetWorkspaceId &&
      item.providerType === providerType &&
      normalizedBaseURL(item.baseUrl) === normalizedBaseURL(baseUrl) &&
      canWriteCatalog(view, item),
  );
  const keyOptional = Boolean(input.keyOptional);
  if (!apiKey && !keyOptional && !matchingProvider?.secretId) {
    throw new Error(t("admin.models.quick.apiKeyRequired"));
  }

  let secretId = matchingProvider?.secretId || "";
  if (apiKey) {
    let secretName = uniqueName(
      `${input.providerName || providerType} API Key`,
      new Set(
        [...(view.workspaceSecrets || []), ...(view.globalSecrets || [])]
          .filter((item) =>
            targetWorkspaceId
              ? item.workspaceId === targetWorkspaceId
              : !item.workspaceId,
          )
          .map((item) => item.name),
      ),
    );
    const secret = await createSecret(targetWorkspaceId, {
      name: secretName,
      secretType: "api_key",
      plaintext: apiKey,
    });
    if (!secret?.id) throw new Error(t("admin.secrets.nameRequired"));
    secretId = secret.id;
  }

  let provider = matchingProvider || null;
  if (provider) {
    if (apiKey && secretId && provider.secretId !== secretId) {
      provider = await upsertModelProvider(activeWs, {
        id: provider.id,
        workspaceId: targetWorkspaceId,
        name: provider.name,
        providerType,
        baseUrl,
        secretId,
        deviceEndpointId: provider.deviceEndpointId || "",
        extraHeadersJson: provider.extraHeadersJson || "{}",
        isEnabled: true,
      });
    }
  } else {
    provider = await upsertModelProvider(activeWs, {
      workspaceId: targetWorkspaceId,
      name: providerName,
      providerType,
      baseUrl,
      secretId,
      extraHeadersJson: "{}",
      isEnabled: true,
    });
  }
  if (!provider?.id) throw new Error(t("admin.models.nameRequired"));

  const contextWindow = validatePositiveInt(input.contextWindow || 128000);
  const maxOutputTokens = validatePositiveInt(input.maxOutputTokens || 8192);
  const existingModel = (view.models || []).find(
    (item) => item.providerId === provider.id && item.modelCode === modelCode,
  );
  const model = await upsertModel(activeWs, {
    id: existingModel?.id || "",
    workspaceId: targetWorkspaceId,
    providerId: provider.id,
    modelCode,
    displayName: String(input.displayName || modelCode).trim() || modelCode,
    contextWindow,
    maxOutputTokens,
    capabilitiesJson: validateJSONObjectText(input.capabilitiesJson || "{}", "admin.models.jsonInvalid"),
    pricing: {
      inputUsd: validatePrice(input.inputUsd),
      outputUsd: validatePrice(input.outputUsd),
      cacheReadUsd: validatePrice(input.cacheReadUsd),
      cacheWriteUsd: validatePrice(input.cacheWriteUsd),
    },
    isEnabled: true,
  });
  if (!model?.id) throw new Error(t("admin.models.codeRequired"));

  let configuredAgent = null;
  const agentWorkspaceId = view.activeWorkspaceId();
  if (input.ensureDefaultAgent && agentWorkspaceId && canWriteAgents(view)) {
    const listed = await listAgents(agentWorkspaceId, { includeGlobal: false }).catch(() => null);
    if (listed) {
      const workspaceAgents = listed.agents.filter(
        (agent) => agent.workspaceId === agentWorkspaceId,
      );
      const defaultAgent = workspaceAgents.find((agent) => agent.isDefault) || null;
      if (defaultAgent) {
        const detail = await getAgent(agentWorkspaceId, defaultAgent.id);
        if (detail) {
          configuredAgent = await updateAgent(agentWorkspaceId, defaultAgent.id, {
            name: detail.name,
            roleType: detail.roleType || "primary",
            modelId: model.id,
            systemPrompt: detail.systemPrompt || "",
            modelParamsJson: detail.modelParamsJson || "{}",
            memoryPolicyJson: detail.memoryPolicyJson || "{}",
            maxSteps: detail.maxSteps || 30,
            defaultBudgetUsd: detail.defaultBudgetUsd || "3.000000",
            isDefault: true,
            tools: detail.tools || [],
          });
        }
      } else {
        const agentName = uniqueName(
          "default",
          new Set(workspaceAgents.map((agent) => agent.name)),
        );
        configuredAgent = await createAgent(agentWorkspaceId, {
          name: agentName,
          roleType: "primary",
          modelId: model.id,
          systemPrompt: "",
          modelParamsJson: "{}",
          memoryPolicyJson: "{}",
          maxSteps: 30,
          defaultBudgetUsd: "3.000000",
          isDefault: true,
          tools: [],
        });
      }
    }
  }

  view.showToast(t("admin.models.quick.saved"));
  await loadCatalogSection(view);
  view.selection.models = model.id;
  ensureCatalogSelection(view);
  view.refresh();
  return { provider, model, agent: configuredAgent };
}

export async function saveModel(view, input) {
  const providerId = String(input.providerId || "").trim();
  if (!providerId) throw new Error(t("admin.models.modelProviderRequired"));
  const matchedProvider = (view.providers || []).find((p) => p.id === providerId);
  const targetWorkspaceId = matchedProvider ? matchedProvider.workspaceId || "" : input.workspaceId || "";
  requireCatalogWrite(view, { workspaceId: targetWorkspaceId });
  const modelCode = String(input.modelCode || "").trim();
  if (!modelCode) throw new Error(t("admin.models.codeRequired"));
  const displayName = String(input.displayName || "").trim();
  if (!displayName) throw new Error(t("admin.models.displayRequired"));
  const capabilitiesJson = validateJSONObjectText(
    input.capabilitiesJson,
    "admin.models.jsonInvalid",
  );
  const model = await upsertModel(view.activeWorkspaceId(), {
    id: input.id || "",
    workspaceId: targetWorkspaceId,
    providerId,
    modelCode,
    displayName,
    contextWindow: validatePositiveInt(input.contextWindow),
    maxOutputTokens: validatePositiveInt(input.maxOutputTokens),
    capabilitiesJson,
    pricing: {
      inputUsd: validatePrice(input.inputUsd),
      outputUsd: validatePrice(input.outputUsd),
      cacheReadUsd: validatePrice(input.cacheReadUsd),
      cacheWriteUsd: validatePrice(input.cacheWriteUsd),
    },
    isEnabled: Boolean(input.isEnabled),
  });
  view.showToast(t("admin.models.modelSaved"));
  await loadCatalogSection(view);
  if (model?.id) view.selection.models = model.id;
  ensureCatalogSelection(view);
  view.refresh();
  return model;
}

export async function removeModel(view, model) {
  requireCatalogWrite(view, model);
  await deleteModel(model.id, model.workspaceId || "", view.activeWorkspaceId());
  view.showToast(t("admin.models.modelDeleted"));
  if (view.selection.models === model.id) view.selection.models = "";
  await loadCatalogSection(view);
  ensureCatalogSelection(view);
  view.refresh();
}

// --- secret mutations ----------------------------------------------------

export async function createSecretRecord(view, input) {
  const scope = input.scope === "global" ? "global" : "workspace";
  if (!canWriteSecret(view, scope)) {
    throw new Error(
      scope === "global" ? t("admin.secrets.globalOnly") : t("admin.workspaces.permission"),
    );
  }
  const name = String(input.name || "").trim();
  if (!name) throw new Error(t("admin.secrets.nameRequired"));
  const plaintext = String(input.plaintext || "");
  if (!plaintext) throw new Error(t("admin.secrets.plaintextRequired"));
  const workspaceId = scope === "global" ? "" : view.activeWorkspaceId();
  const secret = await createSecret(workspaceId, {
    name,
    secretType: input.secretType,
    plaintext,
    expiresAt: toRFC3339(input.expiresAt),
  });
  view.showToast(t("admin.secrets.created"));
  view.secretScope = scope;
  await loadSecretsSection(view);
  if (secret?.id) view.selection.secrets = secret.id;
  ensureCatalogSelection(view);
  view.refresh();
  return secret;
}

export async function removeSecret(view, secret) {
  const global = !secret.workspaceId;
  if (!canWriteSecret(view, global ? "global" : "workspace")) {
    throw new Error(t("admin.secrets.globalOnly"));
  }
  await deleteSecret(secret.id, global ? "" : secret.workspaceId);
  view.showToast(t("admin.secrets.deleted"));
  if (view.selection.secrets === secret.id) view.selection.secrets = "";
  await loadSecretsSection(view);
  ensureCatalogSelection(view);
  view.refresh();
}

// --- notification channel mutations -------------------------------------

export async function createChannel(view, input) {
  if (!canManageChannels(view)) throw new Error(t("admin.denied.desc"));
  const name = String(input.name || "").trim();
  if (!name) throw new Error(t("admin.notifications.nameRequired"));
  const configJson = validateJSONObjectText(input.configJson, "admin.notifications.configInvalid");
  const workspaceId = input.scope === "global" ? "" : view.activeWorkspaceId();
  const channel = await createNotificationChannel(workspaceId, {
    channelType: input.channelType,
    name,
    configJson,
    deviceId: String(input.deviceId || "").trim(),
    secretPlaintext: String(input.secretPlaintext || ""),
    isEnabled: Boolean(input.isEnabled),
  });
  view.showToast(t("admin.notifications.created"));
  await loadNotificationsSection(view);
  if (channel?.id) view.selection.channels = channel.id;
  ensureCatalogSelection(view);
  view.refresh();
  return channel;
}

export async function removeChannel(view, channel) {
  if (!canManageChannels(view)) throw new Error(t("admin.denied.desc"));
  await deleteNotificationChannel(channel.id, channel.workspaceId || "");
  view.showToast(t("admin.notifications.deleted"));
  if (view.selection.channels === channel.id) view.selection.channels = "";
  await loadNotificationsSection(view);
  ensureCatalogSelection(view);
  view.refresh();
}

export async function sendChannelTest(view, channel, { title, body }) {
  if (!canManageChannels(view)) throw new Error(t("admin.denied.desc"));
  const result = await testNotificationChannel(channel.id, channel.workspaceId || "", {
    title: String(title || "").trim(),
    body: String(body || "").trim(),
  });
  view.channelTest = {
    channelId: channel.id,
    delivered: result.delivered,
    error: result.errorMessage,
    at: result.testedAt,
  };
  return result;
}
