// Connect-JSON transport for the admin console (issue #123, Phase A).
//
// Every call goes through api.js rpc(), so auth refresh, 401 retry, and error
// mapping are shared with the rest of the light client. Enum values arrive as
// proto names ("WORKSPACE_ROLE_OWNER") or, defensively, proto numbers; the
// key helpers below normalize both into the stable lowercase keys the views
// localize. Token material is never cached here: CreateEnrollmentToken's
// response is returned to the caller and rendered once.

import { newIdempotencyKey, rpc } from "./api.js";

export const ADMIN_PATHS = {
  getMe: "/auth.v1.AuthService/GetMe",
  listWorkspaces: "/auth.v1.AuthService/ListWorkspaces",
  createWorkspace: "/auth.v1.AuthService/CreateWorkspace",
  updateWorkspace: "/auth.v1.AuthService/UpdateWorkspace",
  archiveWorkspace: "/auth.v1.AuthService/ArchiveWorkspace",
  manageMember: "/auth.v1.AuthService/ManageWorkspaceMember",
  manageDeviceWorkspace: "/auth.v1.AuthService/ManageDeviceWorkspace",
  listMembers: "/admin.v1.AdminService/ListWorkspaceMembers",
  listDevices: "/admin.v1.AdminService/ListDevices",
  listAgents: "/admin.v1.AdminService/ListAgents",
  getAgent: "/admin.v1.AdminService/GetAgent",
  createAgent: "/admin.v1.AdminService/CreateAgent",
  updateAgent: "/admin.v1.AdminService/UpdateAgent",
  deleteAgent: "/admin.v1.AdminService/DeleteAgent",
  listBuiltinCatalog: "/tool.v1.BuiltinToolService/ListBuiltinCatalog",
  createEnrollmentToken: "/enrollment.v1.EnrollmentService/CreateEnrollmentToken",
  revokeDevice: "/enrollment.v1.EnrollmentService/RevokeDevice",
};

const ENUM_PREFIXES = [
  "workspace_role_",
  "workspace_status_",
  "workspace_mode_",
  "device_access_mode_",
  "device_status_",
  "acl_role_",
  "system_role_",
  "user_status_",
];

// Numeric proto fallbacks keep the view correct if a proxy strips enum names.
const NUMERIC = {
  workspace_role: { 1: "owner", 2: "admin", 3: "member", 4: "viewer" },
  workspace_status: { 1: "active", 2: "archived", 3: "deleted" },
  workspace_mode: { 1: "personal", 2: "team" },
  device_access_mode: { 1: "execute", 2: "read_only" },
  device_status: { 1: "online", 2: "offline", 3: "busy", 4: "revoked" },
  acl_role: { 1: "owner_device", 2: "worker_node", 3: "mobile_client", 4: "readonly_client" },
  system_role: { 1: "owner", 2: "admin", 3: "member" },
};

export function shortEnum(value) {
  const raw = String(value === undefined || value === null ? "" : value)
    .trim()
    .toLowerCase();
  if (!raw) return "";
  for (const prefix of ENUM_PREFIXES) {
    if (raw.startsWith(prefix)) return raw.slice(prefix.length);
  }
  return raw;
}

function enumKey(value, family) {
  if (typeof value === "number") return NUMERIC[family]?.[value] || "";
  const short = shortEnum(value);
  if (!short) return "";
  if (/^\d+$/.test(short)) return NUMERIC[family]?.[Number(short)] || "";
  return short;
}

export const workspaceRoleKey = (value) => enumKey(value, "workspace_role");
export const workspaceStatusKey = (value) => enumKey(value, "workspace_status");
export const workspaceModeKey = (value) => enumKey(value, "workspace_mode");
export const deviceAccessKey = (value) => enumKey(value, "device_access_mode");
export const deviceStatusKey = (value) => enumKey(value, "device_status");
export const aclRoleKey = (value) => enumKey(value, "acl_role");
export const systemRoleKey = (value) => enumKey(value, "system_role");

export const WORKSPACE_ROLE_PROTO = {
  owner: "WORKSPACE_ROLE_OWNER",
  admin: "WORKSPACE_ROLE_ADMIN",
  member: "WORKSPACE_ROLE_MEMBER",
  viewer: "WORKSPACE_ROLE_VIEWER",
};
export const WORKSPACE_MODE_PROTO = {
  personal: "WORKSPACE_MODE_PERSONAL",
  team: "WORKSPACE_MODE_TEAM",
};
export const DEVICE_ACCESS_PROTO = {
  execute: "DEVICE_ACCESS_MODE_EXECUTE",
  read_only: "DEVICE_ACCESS_MODE_READ_ONLY",
};
export const DEVICE_STATUS_PROTO = {
  online: "DEVICE_STATUS_ONLINE",
  offline: "DEVICE_STATUS_OFFLINE",
  busy: "DEVICE_STATUS_BUSY",
  revoked: "DEVICE_STATUS_REVOKED",
};
export const ACL_ROLE_PROTO = {
  worker_node: "ACL_ROLE_WORKER_NODE",
  mobile_client: "ACL_ROLE_MOBILE_CLIENT",
  readonly_client: "ACL_ROLE_READONLY_CLIENT",
};

export const MEMBERSHIP_ACTION = {
  upsert: "MEMBERSHIP_ACTION_UPSERT",
  remove: "MEMBERSHIP_ACTION_REMOVE",
};

// loadIdentity reads GetMe and normalizes the memberships the console uses to
// decide whether to expose itself. UI visibility is advisory only: the Hub
// re-checks every mutation role.
export async function loadIdentity() {
  const response = await rpc(ADMIN_PATHS.getMe, {});
  const user = response.user || {};
  return {
    user: {
      id: user.id || "",
      email: user.email || "",
      displayName: user.displayName || user.display_name || "",
      systemRole: systemRoleKey(user.systemRole || user.system_role),
    },
    memberships: (Array.isArray(response.memberships) ? response.memberships : []).map((item) => ({
      workspaceId: item.workspaceId || item.workspace_id || "",
      userId: item.userId || item.user_id || "",
      role: workspaceRoleKey(item.role),
    })),
  };
}

export async function listWorkspaces({ includeArchived = true } = {}) {
  const all = [];
  let pageToken = "";
  for (let page = 0; page < 20; page += 1) {
    const body = { includeArchived, pageSize: 200 };
    if (pageToken) body.pageToken = pageToken;
    const response = await rpc(ADMIN_PATHS.listWorkspaces, body);
    const batch = Array.isArray(response.workspaces) ? response.workspaces : [];
    for (const workspace of batch) {
      all.push({
        ...workspace,
        statusKey: workspaceStatusKey(workspace.status),
        modeKey: workspaceModeKey(workspace.workspaceMode || workspace.workspace_mode),
      });
    }
    pageToken = response.nextPageToken || response.next_page_token || "";
    if (!pageToken) break;
  }
  return all;
}

export async function createWorkspace(input) {
  const body = {
    name: input.name,
    idempotencyKey: newIdempotencyKey(),
  };
  if (input.description) body.description = input.description;
  if (input.mode) body.workspaceMode = WORKSPACE_MODE_PROTO[input.mode] || input.mode;
  if (input.monthlyBudgetUsd) body.monthlyBudgetUsd = input.monthlyBudgetUsd;
  if (Number.isInteger(input.maxConcurrentSessions) && input.maxConcurrentSessions > 0) {
    body.maxConcurrentSessions = input.maxConcurrentSessions;
  }
  const response = await rpc(ADMIN_PATHS.createWorkspace, body);
  return response.workspace || null;
}

// updateWorkspace sends only the editable fields. Optional proto3 presence means
// an empty string clears the field, which is the intent when the user empties it.
export async function updateWorkspace(workspaceId, fields) {
  const body = { workspaceId };
  for (const key of [
    "name",
    "description",
    "repoUrl",
    "defaultBranch",
    "systemPrompt",
    "monthlyBudgetUsd",
  ]) {
    if (fields[key] !== undefined) body[key] = fields[key];
  }
  if (fields.maxConcurrentSessions !== undefined) {
    body.maxConcurrentSessions = fields.maxConcurrentSessions;
  }
  body.idempotencyKey = newIdempotencyKey();
  const response = await rpc(ADMIN_PATHS.updateWorkspace, body, { workspaceId });
  return response.workspace || null;
}

export async function archiveWorkspace(workspaceId, archive) {
  const response = await rpc(
    ADMIN_PATHS.archiveWorkspace,
    { workspaceId, archive, idempotencyKey: newIdempotencyKey() },
    { workspaceId },
  );
  return response.workspace || null;
}

export async function listMembers(workspaceId, { query = "", limit = 50, offset = 0 } = {}) {
  const response = await rpc(
    ADMIN_PATHS.listMembers,
    { workspaceId, query, limit, offset },
    { workspaceId },
  );
  return {
    members: (Array.isArray(response.members) ? response.members : []).map((item) => ({
      userId: item.userId || item.user_id || "",
      email: item.email || "",
      displayName: item.displayName || item.display_name || "",
      role: workspaceRoleKey(item.role),
      createdAt: item.createdAt || item.created_at || "",
    })),
    totalCount: Number(response.totalCount || response.total_count || 0),
  };
}

export async function manageMember(workspaceId, { userId, email, role, action }) {
  const body = {
    workspaceId,
    action: MEMBERSHIP_ACTION[action] || action,
    idempotencyKey: newIdempotencyKey(),
  };
  if (userId) body.userId = userId;
  if (email) body.email = email;
  if (role) body.role = WORKSPACE_ROLE_PROTO[role] || role;
  const response = await rpc(ADMIN_PATHS.manageMember, body, { workspaceId });
  return response;
}

export async function listDevices(
  workspaceId,
  { filter = "all", limit = 50, offset = 0 } = {},
) {
  const body = { workspaceId, limit, offset };
  if (filter === "revoked") {
    body.includeRevoked = true;
    body.status = DEVICE_STATUS_PROTO.revoked;
  } else if (filter === "online" || filter === "offline") {
    body.includeRevoked = false;
    body.status = DEVICE_STATUS_PROTO[filter];
  } else {
    body.includeRevoked = true;
  }
  const response = await rpc(ADMIN_PATHS.listDevices, body, { workspaceId });
  return {
    devices: (Array.isArray(response.devices) ? response.devices : []).map(normalizeDevice),
    totalCount: Number(response.totalCount || response.total_count || 0),
  };
}

function normalizeDevice(device) {
  return {
    id: device.id || "",
    name: device.name || "",
    deviceType: device.deviceType || device.device_type || "",
    aclRole: aclRoleKey(device.aclRole || device.acl_role),
    status: deviceStatusKey(device.status),
    ownerUserId: device.ownerUserId || device.owner_user_id || "",
    lastSeenAt: device.lastSeenAt || device.last_seen_at || "",
    wgIp: device.wgIp || device.wg_ip || "",
    wgLastHandshakeAt: device.wgLastHandshakeAt || device.wg_last_handshake_at || "",
    protocolVersion: device.protocolVersion || device.protocol_version || "",
    supportedBuiltinKeys: Array.isArray(device.supportedBuiltinKeys)
      ? device.supportedBuiltinKeys
      : [],
    workspaceGrants: (Array.isArray(device.workspaceGrants)
      ? device.workspaceGrants
      : device.workspace_grants || []
    ).map((grant) => ({
      workspaceId: grant.workspaceId || grant.workspace_id || "",
      accessMode: deviceAccessKey(grant.accessMode || grant.access_mode),
    })),
    endpoints: (Array.isArray(device.endpoints) ? device.endpoints : []).map((endpoint) => ({
      serviceType: endpoint.serviceType || endpoint.service_type || "",
      protocol: endpoint.protocol || "",
      port: Number(endpoint.port || 0),
      healthStatus: endpoint.healthStatus || endpoint.health_status || "",
      lastHealthCheckAt: endpoint.lastHealthCheckAt || endpoint.last_health_check_at || "",
    })),
    createdAt: device.createdAt || device.created_at || "",
    updatedAt: device.updatedAt || device.updated_at || "",
  };
}

export async function manageDeviceWorkspace(workspaceId, deviceId, { accessMode, action }) {
  const body = {
    workspaceId,
    deviceId,
    action: MEMBERSHIP_ACTION[action] || action,
    idempotencyKey: newIdempotencyKey(),
  };
  if (accessMode) body.accessMode = DEVICE_ACCESS_PROTO[accessMode] || accessMode;
  const response = await rpc(ADMIN_PATHS.manageDeviceWorkspace, body, { workspaceId });
  return response;
}

export async function createEnrollmentToken({
  aclRole,
  workspaceIds,
  ttlSeconds,
  note,
  targetUserId,
}) {
  const body = {
    aclRole: ACL_ROLE_PROTO[aclRole] || aclRole,
    workspaceIds,
    idempotencyKey: newIdempotencyKey(),
  };
  if (Number.isInteger(ttlSeconds) && ttlSeconds > 0) body.ttlSeconds = ttlSeconds;
  if (note) body.note = note;
  if (targetUserId) body.targetUserId = targetUserId;
  return rpc(ADMIN_PATHS.createEnrollmentToken, body);
}

export async function revokeDevice(deviceId, reason) {
  return rpc(ADMIN_PATHS.revokeDevice, {
    deviceId,
    reason,
    idempotencyKey: newIdempotencyKey(),
  });
}

export async function listAgents(
  workspaceId,
  { includeGlobal = true, limit = 50, offset = 0 } = {},
) {
  const response = await rpc(
    ADMIN_PATHS.listAgents,
    { workspaceId, includeGlobal, limit, offset },
    { workspaceId },
  );
  return {
    agents: (Array.isArray(response.agents) ? response.agents : []).map((agent) => ({
      id: agent.id || "",
      workspaceId: agent.workspaceId || agent.workspace_id || "",
      name: agent.name || "",
      roleType: agent.roleType || agent.role_type || "",
      modelId: agent.modelId || agent.model_id || "",
      modelDisplayName: agent.modelDisplayName || agent.model_display_name || "",
      systemPrompt: agent.systemPrompt || agent.system_prompt || "",
      isDefault: Boolean(agent.isDefault || agent.is_default),
      maxSteps: Number(agent.maxSteps || agent.max_steps || 0),
      defaultBudgetUsd: agent.defaultBudgetUsd || agent.default_budget_usd || "",
      toolKeys: Array.isArray(agent.toolKeys) ? agent.toolKeys : agent.tool_keys || [],
      createdAt: agent.createdAt || agent.created_at || "",
      updatedAt: agent.updatedAt || agent.updated_at || "",
    })),
    totalCount: Number(response.totalCount || response.total_count || 0),
  };
}

function normalizeAgentToolGrant(grant) {
  const raw = grant || {};
  return {
    toolId: raw.toolId || raw.tool_id || "",
    builtinKey: raw.builtinKey || raw.builtin_key || "",
    name: raw.name || "",
    approvalPolicy: raw.approvalPolicy || raw.approval_policy || "require_approval",
    policyRulesJson:
      raw.policyRulesJson || raw.policy_rules_json || raw.policyRules || raw.policy_rules || "{}",
  };
}

export function normalizeAgentDetail(agent) {
  const raw = agent || {};
  return {
    id: raw.id || "",
    workspaceId: raw.workspaceId || raw.workspace_id || "",
    name: raw.name || "",
    roleType: raw.roleType || raw.role_type || "",
    modelId: raw.modelId || raw.model_id || "",
    modelDisplayName: raw.modelDisplayName || raw.model_display_name || "",
    systemPrompt: raw.systemPrompt || raw.system_prompt || "",
    modelParamsJson: raw.modelParamsJson || raw.model_params_json || "{}",
    memoryPolicyJson: raw.memoryPolicyJson || raw.memory_policy_json || "{}",
    maxSteps: Number(raw.maxSteps ?? raw.max_steps ?? 0),
    defaultBudgetUsd: raw.defaultBudgetUsd || raw.default_budget_usd || "",
    isDefault: Boolean(raw.isDefault ?? raw.is_default),
    tools: (Array.isArray(raw.tools) ? raw.tools : []).map(normalizeAgentToolGrant),
    createdAt: raw.createdAt || raw.created_at || "",
    updatedAt: raw.updatedAt || raw.updated_at || "",
  };
}

function agentToolGrantInput(tool) {
  const body = {
    approvalPolicy: tool.approvalPolicy || "require_approval",
    policyRulesJson: tool.policyRulesJson || "{}",
  };
  if (tool.builtinKey) body.builtinKey = tool.builtinKey;
  else if (tool.toolId) body.toolId = tool.toolId;
  return body;
}

function agentWriteBody(input) {
  return {
    name: input.name,
    roleType: input.roleType,
    modelId: input.modelId,
    systemPrompt: input.systemPrompt || "",
    modelParamsJson: input.modelParamsJson || "{}",
    memoryPolicyJson: input.memoryPolicyJson || "{}",
    maxSteps: input.maxSteps,
    defaultBudgetUsd: input.defaultBudgetUsd || "",
    isDefault: Boolean(input.isDefault),
    tools: (Array.isArray(input.tools) ? input.tools : []).map(agentToolGrantInput),
  };
}

export async function getAgent(workspaceId, agentId) {
  const response = await rpc(
    ADMIN_PATHS.getAgent,
    { workspaceId, agentId },
    { workspaceId },
  );
  return response.agent ? normalizeAgentDetail(response.agent) : null;
}

export async function createAgent(workspaceId, input) {
  const body = { workspaceId, ...agentWriteBody(input) };
  const response = await rpc(ADMIN_PATHS.createAgent, body, { workspaceId });
  return response.agent ? normalizeAgentDetail(response.agent) : null;
}

export async function updateAgent(workspaceId, agentId, input) {
  const body = {
    workspaceId,
    agentId,
    ...agentWriteBody(input),
    replaceTools: true,
  };
  const response = await rpc(ADMIN_PATHS.updateAgent, body, { workspaceId });
  return response.agent ? normalizeAgentDetail(response.agent) : null;
}

export async function deleteAgent(workspaceId, agentId) {
  const response = await rpc(
    ADMIN_PATHS.deleteAgent,
    { workspaceId, agentId },
    { workspaceId },
  );
  return Boolean(response.deleted);
}

export async function listBuiltinCatalog(workspaceId) {
  const response = await rpc(
    ADMIN_PATHS.listBuiltinCatalog,
    { workspaceId },
    { workspaceId },
  );
  return (Array.isArray(response.tools) ? response.tools : []).map((tool) => ({
    id: tool.id || "",
    builtinKey: tool.builtinKey || tool.builtin_key || "",
    name: tool.name || "",
    description: tool.description || "",
    isEnabled: Boolean(tool.isEnabled ?? tool.is_enabled),
    approvalPolicy: tool.approvalPolicy || tool.approval_policy || "",
  }));
}
