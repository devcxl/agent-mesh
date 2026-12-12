// Admin catalog orchestration: model providers/models, secrets metadata, and
// notification channels. The functions receive the AdminView so the view keeps
// owning selection and lifecycle, while transport lives in admin-catalog-api.js
// and rendering in admin-catalog-render.js.
//
// RBAC mirrors the Hub exactly: catalog writes and global secrets require a
// system owner/admin; workspace secrets require a workspace owner/admin;
// notification channels are per-user and available to any console user. The
// Hub re-checks every write, so a hidden control is only cosmetic.

import { t } from "./i18n/index.js";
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

export function canWriteCatalog(view) {
  return view.isSystemAdmin();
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

function requireCatalogWrite(view) {
  if (!canWriteCatalog(view)) throw new Error(t("admin.models.readonlyDesc"));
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
  const [providers, models] = await Promise.all([listModelProviders(), listModels()]);
  view.providers = providers;
  view.models = models;
  if (canWriteCatalog(view)) {
    try {
      view.globalSecrets = await listSecrets({ workspaceId: "" });
    } catch {
      // The provider secret picker is optional; a failed lookup must not block
      // the provider/model list, so keep any previously loaded options.
    }
  } else {
    view.globalSecrets = [];
  }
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
  requireCatalogWrite(view);
  const name = String(input.name || "").trim();
  if (!name) throw new Error(t("admin.models.nameRequired"));
  const baseUrl = String(input.baseUrl || "").trim();
  const deviceEndpointId = String(input.deviceEndpointId || "").trim();
  if (!baseUrl && !deviceEndpointId) throw new Error(t("admin.models.baseUrlRequired"));
  const extraHeadersJson = validateJSONObjectText(
    input.extraHeadersJson,
    "admin.models.jsonInvalid",
  );
  const provider = await upsertModelProvider(view.activeWorkspaceId(), {
    id: input.id || "",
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
  requireCatalogWrite(view);
  await deleteModelProvider(provider.id, view.activeWorkspaceId());
  view.showToast(t("admin.models.deleted"));
  if (view.selection.providers === provider.id) view.selection.providers = "";
  await loadCatalogSection(view);
  ensureCatalogSelection(view);
  view.refresh();
}

export async function saveModel(view, input) {
  requireCatalogWrite(view);
  const providerId = String(input.providerId || "").trim();
  if (!providerId) throw new Error(t("admin.models.modelProviderRequired"));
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
  requireCatalogWrite(view);
  await deleteModel(model.id, view.activeWorkspaceId());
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
