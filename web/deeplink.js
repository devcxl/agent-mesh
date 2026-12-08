// Deep-link parsing for agentmesh:// and HTTPS routes, plus workspace persistence.

import { isUUID } from "./dom.js";

const KEY_WORKSPACE = "agentmesh.web.workspace";

export function parseDeepLink(raw, baseOrigin = window.location.origin) {
  let url;
  try {
    url = new URL(raw, baseOrigin);
  } catch {
    return emptyLink();
  }

  const fromAgentMesh = url.protocol === "agentmesh:";
  let segments = fromAgentMesh
    ? [url.hostname, ...url.pathname.split("/").filter(Boolean)]
    : url.pathname.split("/").filter(Boolean);

  const link = emptyLink();
  link.fromAgentMesh = fromAgentMesh;

  // agentmesh://session/<id> and agentmesh://approval/<id> shorthand.
  if (fromAgentMesh && url.hostname === "session" && segments[1]) {
    segments = ["workspace", "", "session", segments[1]];
  }
  if (fromAgentMesh && url.hostname === "approval" && segments[1]) {
    segments = ["workspace", "", "approval", segments[1]];
  }

  if (segments[0] === "workspace") {
    if (isUUID(segments[1])) link.workspaceId = segments[1];
    const taskIndex = segments.indexOf("task");
    if (taskIndex >= 0 && isUUID(segments[taskIndex + 1])) {
      link.taskId = segments[taskIndex + 1];
    }
    const sessionIndex = segments.indexOf("session");
    if (sessionIndex >= 0 && isUUID(segments[sessionIndex + 1])) {
      link.sessionId = segments[sessionIndex + 1];
    }
    const approvalIndex = segments.indexOf("approval");
    if (approvalIndex >= 0 && isUUID(segments[approvalIndex + 1])) {
      link.approvalId = segments[approvalIndex + 1];
    }
  }

  const param = (...keys) => {
    for (const key of keys) {
      const value = url.searchParams.get(key);
      if (value) return value;
    }
    return "";
  };

  if (!link.workspaceId) {
    const value = param("workspace", "workspace_id", "ws");
    if (isUUID(value)) link.workspaceId = value;
  }
  if (!link.taskId) {
    const value = param("task", "task_id");
    if (isUUID(value)) link.taskId = value;
  }
  if (!link.approvalId) {
    const value = param("approval", "approval_id");
    if (isUUID(value)) link.approvalId = value;
  }
  if (!link.sessionId) {
    const value = param("session", "session_id");
    if (isUUID(value)) link.sessionId = value;
  }

  link.hasTarget = Boolean(
    link.workspaceId || link.taskId || link.approvalId || link.sessionId,
  );
  return link;
}

export function rewriteDeepLink(link) {
  let path = "/";
  if (link.workspaceId) {
    if (link.sessionId) {
      path = sessionPath(link.workspaceId, link.sessionId);
    } else if (link.taskId) {
      path = `/workspace/${link.workspaceId}/task/${link.taskId}`;
    } else {
      path = `/workspace/${link.workspaceId}`;
    }
  }
  if (link.approvalId) {
    path += `${path.includes("?") ? "&" : "?"}approval=${link.approvalId}`;
  }
  window.history.replaceState({}, "", path);
}

export function sessionPath(workspaceId, sessionId) {
  return `/workspace/${encodeURIComponent(workspaceId)}/session/${encodeURIComponent(
    sessionId,
  )}`;
}

export function readStoredWorkspace() {
  try {
    const value = window.localStorage.getItem(KEY_WORKSPACE) || "";
    return isUUID(value) ? value : "";
  } catch {
    return "";
  }
}

export function storeWorkspace(value) {
  try {
    if (value) window.localStorage.setItem(KEY_WORKSPACE, value);
    else window.localStorage.removeItem(KEY_WORKSPACE);
  } catch {
    // Ignore storage failures.
  }
}

function emptyLink() {
  return {
    fromAgentMesh: false,
    workspaceId: "",
    taskId: "",
    approvalId: "",
    sessionId: "",
    hasTarget: false,
  };
}
