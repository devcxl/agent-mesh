// Connect-JSON transport for the admin catalog: model providers and models
// (VaultService), secrets metadata (VaultService), and generic notification
// channels (NotificationChannelService).
//
// Every request reuses api.js rpc(), so auth refresh, 401 retry, and error
// mapping match the rest of the console. Enum values may arrive as proto names
// or, defensively, as proto numbers; the helpers below normalize both. Secret
// plaintext is only ever passed in the request body and is never cached here.

import { newIdempotencyKey, rpc } from "./api.js";

export const CATALOG_PATHS = {
  listModelProviders: "/hub.v1.VaultService/ListModelProviders",
  upsertModelProvider: "/hub.v1.VaultService/UpsertModelProvider",
  deleteModelProvider: "/hub.v1.VaultService/DeleteModelProvider",
  listModels: "/hub.v1.VaultService/ListModels",
  upsertModel: "/hub.v1.VaultService/UpsertModel",
  deleteModel: "/hub.v1.VaultService/DeleteModel",
  listSecrets: "/hub.v1.VaultService/ListSecretsMetadata",
  createSecret: "/hub.v1.VaultService/CreateSecret",
  deleteSecret: "/hub.v1.VaultService/DeleteSecret",
  listChannels: "/auth.v1.NotificationChannelService/ListNotificationChannels",
  createChannel: "/auth.v1.NotificationChannelService/CreateNotificationChannel",
  deleteChannel: "/auth.v1.NotificationChannelService/DeleteNotificationChannel",
  testChannel: "/auth.v1.NotificationChannelService/TestNotificationChannel",
};

const CATALOG_ENUM_PREFIXES = [
  "model_provider_type_",
  "secret_type_",
  "notification_channel_type_",
];

const CATALOG_NUMERIC = {
  model_provider_type: {
    1: "anthropic",
    2: "openai_compatible",
    3: "google",
    4: "ollama",
    5: "bedrock",
    6: "typesafe",
    7: "opencode",
  },
  secret_type: {
    1: "api_key",
    2: "oauth_token",
    3: "git_token",
    4: "ssh_key",
    5: "wg_preshared_key",
    6: "endpoint_token",
    7: "env_var",
  },
  notification_channel_type: {
    1: "web_push",
    2: "webhook",
    3: "ntfy",
    4: "bark",
    5: "telegram",
    6: "slack",
    7: "feishu",
    8: "wecom",
    9: "email",
  },
};

export const PROVIDER_TYPE_KEYS = [
  "anthropic",
  "openai_compatible",
  "google",
  "ollama",
  "typesafe",
  "opencode",
];

export const SECRET_TYPE_KEYS = [
  "api_key",
  "oauth_token",
  "git_token",
  "ssh_key",
  "wg_preshared_key",
  "endpoint_token",
  "env_var",
];

// Web Push is managed in Settings; the admin console creates generic channels.
export const CHANNEL_TYPE_KEYS = [
  "webhook",
  "ntfy",
  "bark",
  "telegram",
  "slack",
  "feishu",
  "wecom",
  "email",
];

const PROVIDER_TYPE_PROTO = {
  anthropic: "MODEL_PROVIDER_TYPE_ANTHROPIC",
  openai_compatible: "MODEL_PROVIDER_TYPE_OPENAI_COMPATIBLE",
  google: "MODEL_PROVIDER_TYPE_GOOGLE",
  ollama: "MODEL_PROVIDER_TYPE_OLLAMA",
  typesafe: "MODEL_PROVIDER_TYPE_TYPESAFE",
  opencode: "MODEL_PROVIDER_TYPE_OPENCODE",
};

const SECRET_TYPE_PROTO = {
  api_key: "SECRET_TYPE_API_KEY",
  oauth_token: "SECRET_TYPE_OAUTH_TOKEN",
  git_token: "SECRET_TYPE_GIT_TOKEN",
  ssh_key: "SECRET_TYPE_SSH_KEY",
  wg_preshared_key: "SECRET_TYPE_WG_PRESHARED_KEY",
  endpoint_token: "SECRET_TYPE_ENDPOINT_TOKEN",
  env_var: "SECRET_TYPE_ENV_VAR",
};

const CHANNEL_TYPE_PROTO = {
  webhook: "NOTIFICATION_CHANNEL_TYPE_WEBHOOK",
  ntfy: "NOTIFICATION_CHANNEL_TYPE_NTFY",
  bark: "NOTIFICATION_CHANNEL_TYPE_BARK",
  telegram: "NOTIFICATION_CHANNEL_TYPE_TELEGRAM",
  slack: "NOTIFICATION_CHANNEL_TYPE_SLACK",
  feishu: "NOTIFICATION_CHANNEL_TYPE_FEISHU",
  wecom: "NOTIFICATION_CHANNEL_TYPE_WECOM",
  email: "NOTIFICATION_CHANNEL_TYPE_EMAIL",
};

function catalogEnumKey(value, family) {
  if (typeof value === "number") return CATALOG_NUMERIC[family]?.[value] || "";
  let raw = String(value === undefined || value === null ? "" : value)
    .trim()
    .toLowerCase();
  if (!raw) return "";
  for (const prefix of CATALOG_ENUM_PREFIXES) {
    if (raw.startsWith(prefix)) {
      raw = raw.slice(prefix.length);
      break;
    }
  }
  if (/^\d+$/.test(raw)) return CATALOG_NUMERIC[family]?.[Number(raw)] || "";
  return raw;
}

export const providerTypeKey = (value) => catalogEnumKey(value, "model_provider_type");
export const secretTypeKey = (value) => catalogEnumKey(value, "secret_type");
export const channelTypeKey = (value) => catalogEnumKey(value, "notification_channel_type");

function normalizeProvider(provider) {
  return {
    id: provider.id || "",
    workspaceId: provider.workspaceId || provider.workspace_id || "",
    name: provider.name || "",
    providerType: providerTypeKey(provider.providerType || provider.provider_type),
    baseUrl: provider.baseUrl || provider.base_url || "",
    secretId: provider.secretId || provider.secret_id || "",
    deviceEndpointId: provider.deviceEndpointId || provider.device_endpoint_id || "",
    extraHeadersJson: provider.extraHeadersJson || provider.extra_headers_json || "{}",
    isEnabled: Boolean(provider.isEnabled ?? provider.is_enabled),
    createdAt: provider.createdAt || provider.created_at || "",
    updatedAt: provider.updatedAt || provider.updated_at || "",
  };
}

function normalizePricing(pricing) {
  const source = pricing || {};
  return {
    inputUsd: source.inputUsd ?? source.input_usd ?? "",
    outputUsd: source.outputUsd ?? source.output_usd ?? "",
    cacheReadUsd: source.cacheReadUsd ?? source.cache_read_usd ?? "",
    cacheWriteUsd: source.cacheWriteUsd ?? source.cache_write_usd ?? "",
  };
}

function normalizeModel(model) {
  return {
    id: model.id || "",
    workspaceId: model.workspaceId || model.workspace_id || "",
    providerId: model.providerId || model.provider_id || "",
    modelCode: model.modelCode || model.model_code || "",
    displayName: model.displayName || model.display_name || "",
    contextWindow: Number(model.contextWindow ?? model.context_window ?? 0),
    maxOutputTokens: Number(model.maxOutputTokens ?? model.max_output_tokens ?? 0),
    capabilitiesJson: model.capabilitiesJson || model.capabilities_json || "{}",
    pricing: normalizePricing(model.pricingPer1m || model.pricing_per_1m),
    isEnabled: Boolean(model.isEnabled ?? model.is_enabled),
    createdAt: model.createdAt || model.created_at || "",
    updatedAt: model.updatedAt || model.updated_at || "",
  };
}

function normalizeSecret(secret) {
  return {
    id: secret.id || "",
    workspaceId: secret.workspaceId || secret.workspace_id || "",
    name: secret.name || "",
    secretType: secretTypeKey(secret.secretType || secret.secret_type),
    keyVersion: secret.keyVersion || secret.key_version || "",
    aadVersion: Number(secret.aadVersion ?? secret.aad_version ?? 0),
    expiresAt: secret.expiresAt || secret.expires_at || "",
    createdAt: secret.createdAt || secret.created_at || "",
    updatedAt: secret.updatedAt || secret.updated_at || "",
  };
}

function normalizeChannel(channel) {
  return {
    id: channel.id || "",
    userId: channel.userId || channel.user_id || "",
    workspaceId: channel.workspaceId || channel.workspace_id || "",
    deviceId: channel.deviceId || channel.device_id || "",
    channelType: channelTypeKey(channel.channelType || channel.channel_type),
    name: channel.name || "",
    configJson: channel.configJson || channel.config_json || "{}",
    secretId: channel.secretId || channel.secret_id || "",
    isEnabled: Boolean(channel.isEnabled ?? channel.is_enabled),
    createdAt: channel.createdAt || channel.created_at || "",
    updatedAt: channel.updatedAt || channel.updated_at || "",
  };
}

async function paginate(path, body, listKey, pageTokenKey, nextTokenKey, normalize) {
  const all = [];
  let pageToken = "";
  for (let page = 0; page < 20; page += 1) {
    const request = { ...body, pageSize: 200 };
    if (pageToken) request.pageToken = pageToken;
    const response = await rpc(path, request, { workspaceId: body.workspaceId || "" });
    const batch = Array.isArray(response[listKey]) ? response[listKey] : [];
    for (const item of batch) all.push(normalize(item));
    pageToken = response[pageTokenKey] || response[nextTokenKey] || "";
    if (!pageToken) break;
  }
  return all;
}

export async function listModelProviders({
  workspaceId = "",
  includeGlobal = true,
  enabledOnly = false,
} = {}) {
  const body = { enabledOnly, includeGlobal };
  if (workspaceId) body.workspaceId = workspaceId;
  return paginate(
    CATALOG_PATHS.listModelProviders,
    body,
    "providers",
    "pageToken",
    "nextPageToken",
    normalizeProvider,
  );
}

export async function upsertModelProvider(workspaceId, input) {
  const targetWorkspaceId = input.workspaceId ?? "";
  const body = {
    name: input.name,
    providerType: PROVIDER_TYPE_PROTO[input.providerType] || input.providerType,
    baseUrl: input.baseUrl || "",
    secretId: input.secretId || "",
    deviceEndpointId: input.deviceEndpointId || "",
    extraHeadersJson: input.extraHeadersJson || "{}",
    isEnabled: Boolean(input.isEnabled),
    idempotencyKey: newIdempotencyKey(),
  };
  if (targetWorkspaceId) body.workspaceId = targetWorkspaceId;
  if (input.id) body.id = input.id;
  const response = await rpc(CATALOG_PATHS.upsertModelProvider, body, { workspaceId });
  return response.provider ? normalizeProvider(response.provider) : null;
}

export async function deleteModelProvider(id, targetWorkspaceId, headerWorkspaceId = targetWorkspaceId) {
  const body = { id, idempotencyKey: newIdempotencyKey() };
  if (targetWorkspaceId) body.workspaceId = targetWorkspaceId;
  return rpc(CATALOG_PATHS.deleteModelProvider, body, { workspaceId: headerWorkspaceId || "" });
}

export async function listModels({
  workspaceId = "",
  includeGlobal = true,
  providerId = "",
  enabledOnly = false,
} = {}) {
  const body = { providerId, enabledOnly, includeGlobal };
  if (workspaceId) body.workspaceId = workspaceId;
  return paginate(
    CATALOG_PATHS.listModels,
    body,
    "models",
    "pageToken",
    "nextPageToken",
    normalizeModel,
  );
}

export async function upsertModel(workspaceId, input) {
  const targetWorkspaceId = input.workspaceId ?? "";
  const body = {
    providerId: input.providerId,
    modelCode: input.modelCode,
    displayName: input.displayName,
    contextWindow: input.contextWindow,
    maxOutputTokens: input.maxOutputTokens,
    capabilitiesJson: input.capabilitiesJson || "{}",
    pricingPer1m: {
      inputUsd: input.pricing?.inputUsd || "0",
      outputUsd: input.pricing?.outputUsd || "0",
      cacheReadUsd: input.pricing?.cacheReadUsd || "0",
      cacheWriteUsd: input.pricing?.cacheWriteUsd || "0",
    },
    isEnabled: Boolean(input.isEnabled),
    idempotencyKey: newIdempotencyKey(),
  };
  if (targetWorkspaceId) body.workspaceId = targetWorkspaceId;
  if (input.id) body.id = input.id;
  const response = await rpc(CATALOG_PATHS.upsertModel, body, { workspaceId });
  return response.model ? normalizeModel(response.model) : null;
}

export async function deleteModel(id, targetWorkspaceId, headerWorkspaceId = targetWorkspaceId) {
  const body = { id, idempotencyKey: newIdempotencyKey() };
  if (targetWorkspaceId) body.workspaceId = targetWorkspaceId;
  return rpc(CATALOG_PATHS.deleteModel, body, { workspaceId: headerWorkspaceId || "" });
}

// listSecrets asks for one scope: a workspace when workspaceId is set, or the
// global catalog when it is empty. Global reads require a system admin; the Hub
// enforces that and the console hides the filter otherwise.
export async function listSecrets({ workspaceId = "" } = {}) {
  const body = {};
  if (workspaceId) body.workspaceId = workspaceId;
  const response = await rpc(CATALOG_PATHS.listSecrets, body, { workspaceId });
  return (Array.isArray(response.secrets) ? response.secrets : []).map(normalizeSecret);
}

export async function createSecret(workspaceId, input) {
  const body = {
    name: input.name,
    secretType: SECRET_TYPE_PROTO[input.secretType] || input.secretType,
    plaintextValue: input.plaintext,
    idempotencyKey: newIdempotencyKey(),
  };
  if (workspaceId) body.workspaceId = workspaceId;
  if (input.expiresAt) body.expiresAt = input.expiresAt;
  const response = await rpc(CATALOG_PATHS.createSecret, body, { workspaceId });
  return response.secret ? normalizeSecret(response.secret) : null;
}

export async function deleteSecret(secretId, workspaceId) {
  const body = { secretId, idempotencyKey: newIdempotencyKey() };
  if (workspaceId) body.workspaceId = workspaceId;
  return rpc(CATALOG_PATHS.deleteSecret, body, { workspaceId });
}

// Notification channels are per user. RLS only exposes global channels when no
// workspace header is set, and only the scoped workspace otherwise, so list
// both planes and merge by id.
export async function listNotificationChannels(workspaceId = "") {
  const requests = [rpc(CATALOG_PATHS.listChannels, {})];
  if (workspaceId) {
    requests.push(
      rpc(CATALOG_PATHS.listChannels, { workspaceId }, { workspaceId }),
    );
  }
  const responses = await Promise.all(requests);
  const seen = new Set();
  const channels = [];
  for (const response of responses) {
    const batch = Array.isArray(response.channels) ? response.channels : [];
    for (const raw of batch) {
      const channel = normalizeChannel(raw);
      if (seen.has(channel.id)) continue;
      seen.add(channel.id);
      channels.push(channel);
    }
  }
  return channels;
}

export async function createNotificationChannel(workspaceId, input) {
  const body = {
    channelType: CHANNEL_TYPE_PROTO[input.channelType] || input.channelType,
    name: input.name,
    configJson: input.configJson || "{}",
    isEnabled: Boolean(input.isEnabled),
    idempotencyKey: newIdempotencyKey(),
  };
  if (workspaceId) body.workspaceId = workspaceId;
  if (input.deviceId) body.deviceId = input.deviceId;
  if (input.secretPlaintext) body.secretPlaintext = input.secretPlaintext;
  if (input.secretId) body.secretId = input.secretId;
  const response = await rpc(CATALOG_PATHS.createChannel, body, { workspaceId });
  return response.channel ? normalizeChannel(response.channel) : null;
}

export async function deleteNotificationChannel(channelId, workspaceId = "") {
  return rpc(
    CATALOG_PATHS.deleteChannel,
    { channelId, idempotencyKey: newIdempotencyKey() },
    { workspaceId: workspaceId || "" },
  );
}

export async function testNotificationChannel(channelId, workspaceId, { title = "", body = "" } = {}) {
  const response = await rpc(
    CATALOG_PATHS.testChannel,
    { channelId, title, body },
    { workspaceId: workspaceId || "" },
  );
  return {
    delivered: Boolean(response.delivered),
    errorMessage: response.errorMessage || response.error_message || "",
    testedAt: response.testedAt || response.tested_at || "",
  };
}
