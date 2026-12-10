// ConnectRPC / auth transport for the Agent Mesh light client.
// Tokens are kept in localStorage because the Hub authenticates RPCs with a
// Bearer header (there is no cookie session endpoint). Never log token values.

const KEY_ACCESS = "agentmesh.web.access_token";
export const AUTH_REFRESH_KEY = "agentmesh.web.refresh_token";
const KEY_REFRESH = AUTH_REFRESH_KEY;
const KEY_EXPIRES = "agentmesh.web.expires_at";
const KEY_USER = "agentmesh.web.user";
const KEY_DEVICE = "agentmesh.web.device_fingerprint";

const LOGIN_PATH = "/auth.v1.AuthService/LoginLocal";
const REFRESH_PATH = "/auth.v1.AuthService/RefreshToken";
const LOGOUT_PATH = "/auth.v1.AuthService/Logout";

export class ConnectError extends Error {
  constructor(code, message, httpStatus = 0) {
    super(message || code || "request failed");
    this.name = "ConnectError";
    this.code = String(code || "unknown").toLowerCase();
    this.httpStatus = httpStatus;
  }
}

const authState = {
  accessToken: "",
  refreshToken: "",
  expiresAt: "",
  user: null,
  deviceFingerprint: "",
};

let refreshInFlight = null;
let authLostHandler = () => {};

export function setAuthLostHandler(handler) {
  authLostHandler = typeof handler === "function" ? handler : () => {};
}

export function loadStoredAuth() {
  authState.accessToken = safeGet(KEY_ACCESS) || "";
  authState.refreshToken = safeGet(KEY_REFRESH) || "";
  authState.expiresAt = safeGet(KEY_EXPIRES) || "";
  authState.user = readStoredUser();
  authState.deviceFingerprint = safeGet(KEY_DEVICE) || ensureDeviceFingerprint();
  return hasSession();
}

export function hasSession() {
  return Boolean(authState.accessToken || authState.refreshToken);
}

export function currentUser() {
  return authState.user;
}

export function getAccessToken() {
  return authState.accessToken;
}

export function saveAuth(payload) {
  if (!payload || !payload.accessToken) {
    throw new ConnectError("internal", "Login response did not include an access token.");
  }
  authState.accessToken = payload.accessToken;
  if (payload.refreshToken) {
    authState.refreshToken = payload.refreshToken;
  }
  authState.expiresAt = payload.expiresAt || authState.expiresAt;
  if (payload.user) {
    authState.user = sanitizeUser(payload.user);
  }
  safeSet(KEY_ACCESS, authState.accessToken);
  if (authState.refreshToken) safeSet(KEY_REFRESH, authState.refreshToken);
  if (authState.expiresAt) safeSet(KEY_EXPIRES, authState.expiresAt);
  if (authState.user) safeSet(KEY_USER, JSON.stringify(authState.user));
}

export function clearAuth() {
  authState.accessToken = "";
  authState.refreshToken = "";
  authState.expiresAt = "";
  authState.user = null;
  safeRemove(KEY_ACCESS);
  safeRemove(KEY_REFRESH);
  safeRemove(KEY_EXPIRES);
  safeRemove(KEY_USER);
}

export async function loginLocal(email, password) {
  const payload = {
    email: String(email || "").trim(),
    password: String(password || ""),
    deviceFingerprint: ensureDeviceFingerprint(),
  };
  const response = await request(LOGIN_PATH, payload, { auth: false });
  saveAuth(response);
  return response;
}

export function refreshAccessToken() {
  if (!refreshInFlight) {
    refreshInFlight = doRefresh().finally(() => {
      refreshInFlight = null;
    });
  }
  return refreshInFlight;
}

async function doRefresh() {
  if (!authState.refreshToken) {
    clearAuth();
    authLostHandler();
    throw new ConnectError("unauthenticated", "Your session has expired. Please sign in again.");
  }

  return withRefreshLock(async () => {
    // Another tab may have rotated the refresh token while we waited for the lock.
    const storedRefresh = safeGet(KEY_REFRESH) || "";
    const storedAccess = safeGet(KEY_ACCESS) || "";
    if (storedRefresh && storedRefresh !== authState.refreshToken) {
      authState.refreshToken = storedRefresh;
      authState.accessToken = storedAccess;
      authState.expiresAt = safeGet(KEY_EXPIRES) || "";
      authState.user = readStoredUser();
      if (authState.accessToken) {
        return { accessToken: authState.accessToken };
      }
    }

    try {
      const response = await request(
        REFRESH_PATH,
        { refreshToken: authState.refreshToken, deviceId: "" },
        { auth: false },
      );
      saveAuth(response);
      return response;
    } catch (err) {
      clearAuth();
      authLostHandler();
      throw err;
    }
  });
}

async function withRefreshLock(fn) {
  if (typeof navigator !== "undefined" && navigator.locks && navigator.locks.request) {
    return navigator.locks.request("agentmesh.refresh_token", fn);
  }
  return fn();
}

export async function logoutLocal() {
  const refreshToken = authState.refreshToken;
  if (refreshToken) {
    try {
      await request(
        LOGOUT_PATH,
        { refreshToken, revokeAllFamily: false },
        { auth: Boolean(authState.accessToken) },
      );
    } catch {
      // Best effort: local state is cleared regardless.
    }
  }
  clearAuth();
}

export async function rpc(path, body, options = {}) {
  const auth = options.auth !== false;
  const workspaceId = options.workspaceId || "";
  try {
    return await request(path, body, { auth, workspaceId });
  } catch (err) {
    if (!auth || !(err instanceof ConnectError) || err.httpStatus !== 401) {
      throw err;
    }
    if (!authState.refreshToken) {
      clearAuth();
      authLostHandler();
      throw err;
    }
    await refreshAccessToken();
    return request(path, body, { auth, workspaceId });
  }
}

async function request(path, body, options = {}) {
  const headers = {
    "Content-Type": "application/json",
    "Connect-Protocol-Version": "1",
    Accept: "application/json",
  };
  if (options.auth !== false && authState.accessToken) {
    headers.Authorization = `Bearer ${authState.accessToken}`;
  }
  if (options.workspaceId) {
    headers["X-Workspace-Id"] = options.workspaceId;
  }

  const response = await fetch(path, {
    method: "POST",
    headers,
    body: JSON.stringify(body || {}),
    credentials: "same-origin",
    cache: "no-store",
  });

  const text = await response.text();
  let payload = {};
  if (text) {
    try {
      payload = JSON.parse(text);
    } catch {
      payload = { code: "unknown", message: text.slice(0, 300) };
    }
  }

  if (!response.ok) {
    const code = payload && payload.code ? payload.code : `http_${response.status}`;
    const message = payload && payload.message ? payload.message : response.statusText;
    throw new ConnectError(code, message, response.status);
  }
  return payload || {};
}

export function newIdempotencyKey() {
  if (globalThis.crypto && typeof globalThis.crypto.randomUUID === "function") {
    return globalThis.crypto.randomUUID();
  }
  // RFC 4122 v4 fallback for browsers without crypto.randomUUID.
  const bytes = new Uint8Array(16);
  if (globalThis.crypto && typeof globalThis.crypto.getRandomValues === "function") {
    globalThis.crypto.getRandomValues(bytes);
  } else {
    for (let i = 0; i < bytes.length; i += 1) bytes[i] = Math.floor(Math.random() * 256);
  }
  bytes[6] = (bytes[6] & 0x0f) | 0x40;
  bytes[8] = (bytes[8] & 0x3f) | 0x80;
  const hex = [...bytes].map((b) => b.toString(16).padStart(2, "0"));
  return `${hex.slice(0, 4).join("")}-${hex.slice(4, 6).join("")}-${hex
    .slice(6, 8)
    .join("")}-${hex.slice(8, 10).join("")}-${hex.slice(10, 16).join("")}`;
}

export function describeError(err) {
  if (err instanceof ConnectError) {
    const labels = {
      unauthenticated: "Sign-in required or session expired.",
      permission_denied: "You do not have permission for this action.",
      not_found: "The requested item no longer exists.",
      invalid_argument: "The Hub rejected the request as invalid.",
      already_exists: "This action was already applied.",
      failed_precondition: "The Hub is not ready for this action.",
      resource_exhausted: "Rate limited. Please wait and retry.",
      unavailable: "The Hub is unavailable right now.",
      deadline_exceeded: "The request timed out.",
      aborted: "The request conflicted with another update.",
      internal: "The Hub reported an internal error.",
    };
    const friendly = labels[err.code];
    const detail = err.message ? err.message.slice(0, 300) : "";
    if (friendly) return detail ? `${friendly} ${detail}` : friendly;
    return detail || `Request failed (${err.code}).`;
  }
  if (err instanceof TypeError) {
    return "Network unreachable. Check your connection and retry.";
  }
  return err && err.message ? String(err.message).slice(0, 300) : "Unexpected error.";
}

function sanitizeUser(user) {
  return {
    id: user.id || "",
    email: user.email || "",
    displayName: user.displayName || user.display_name || "",
    systemRole: user.systemRole || user.system_role || "",
  };
}

function readStoredUser() {
  const raw = safeGet(KEY_USER);
  if (!raw) return null;
  try {
    return sanitizeUser(JSON.parse(raw));
  } catch {
    return null;
  }
}

function ensureDeviceFingerprint() {
  if (authState.deviceFingerprint) return authState.deviceFingerprint;
  const existing = safeGet(KEY_DEVICE);
  if (existing) {
    authState.deviceFingerprint = existing;
    return existing;
  }
  const generated = `web-${newIdempotencyKey()}`;
  safeSet(KEY_DEVICE, generated);
  authState.deviceFingerprint = generated;
  return generated;
}

function safeGet(key) {
  try {
    return window.localStorage.getItem(key);
  } catch {
    return null;
  }
}

function safeSet(key, value) {
  try {
    window.localStorage.setItem(key, value);
  } catch {
    // Storage can be disabled (private mode); the in-memory session still works.
  }
}

function safeRemove(key) {
  try {
    window.localStorage.removeItem(key);
  } catch {
    // Ignore.
  }
}
