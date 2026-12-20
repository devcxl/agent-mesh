// Unit tests for admin workspace-switch stale-response guards. Run with:
//   node --test web/admin_test.mjs

import assert from "node:assert/strict";
import test from "node:test";

globalThis.document = {
  getElementById: () => null,
  querySelectorAll: () => [],
};

import { AdminView } from "./admin.js";

function jsonResponse(body) {
  return {
    ok: true,
    status: 200,
    statusText: "OK",
    text: async () => JSON.stringify(body || {}),
  };
}

function waitFor(condition) {
  return new Promise((resolve, reject) => {
    const deadline = Date.now() + 1000;
    const tick = () => {
      if (condition()) {
        resolve();
        return;
      }
      if (Date.now() > deadline) {
        reject(new Error("timed out waiting for fetch"));
        return;
      }
      setTimeout(tick, 0);
    };
    tick();
  });
}

function makeView() {
  const view = new AdminView({ getState: () => ({ workspaceId: "ws-1" }) });
  view.identity = {
    user: { id: "user-1", systemRole: "owner" },
    memberships: [
      { workspaceId: "ws-1", role: "owner" },
      { workspaceId: "ws-2", role: "owner" },
    ],
  };
  view.workspaceId = "ws-1";
  return view;
}

test("old workspace members response cannot overwrite the new workspace", async () => {
  const view = makeView();
  view.section = "members";
  view.selection.members = "old-user";
  const pending = new Map();
  globalThis.fetch = (_path, init) => {
    const body = JSON.parse(init.body || "{}");
    const workspaceId = init.headers["X-Workspace-Id"] || body.workspaceId;
    return new Promise((resolve) => pending.set(workspaceId, resolve));
  };

  const first = view.load();
  await waitFor(() => pending.has("ws-1"));
  view.setWorkspace("ws-2");
  assert.equal(view.members.length, 0);
  assert.equal(view.selection.members, "");

  const second = view.load();
  await waitFor(() => pending.has("ws-2"));
  pending.get("ws-2")(jsonResponse({ members: [{ userId: "user-2", role: "WORKSPACE_ROLE_MEMBER" }] }));
  await second;
  assert.deepEqual(view.members.map((m) => m.userId), ["user-2"]);

  pending.get("ws-1")(jsonResponse({ members: [{ userId: "stale-1", role: "WORKSPACE_ROLE_MEMBER" }] }));
  await first;
  assert.deepEqual(view.members.map((m) => m.userId), ["user-2"]);
});

test("old workspace devices response cannot overwrite the new workspace", async () => {
  const view = makeView();
  view.section = "devices";
  const pending = new Map();
  globalThis.fetch = (_path, init) => {
    const body = JSON.parse(init.body || "{}");
    const workspaceId = init.headers["X-Workspace-Id"] || body.workspaceId;
    return new Promise((resolve) => pending.set(workspaceId, resolve));
  };

  const first = view.load();
  await waitFor(() => pending.has("ws-1"));
  view.setWorkspace("ws-2");
  assert.equal(view.devices.length, 0);

  const second = view.load();
  await waitFor(() => pending.has("ws-2"));
  pending.get("ws-2")(jsonResponse({ devices: [{ id: "dev-2", name: "Device 2" }] }));
  await second;
  assert.deepEqual(view.devices.map((d) => d.id), ["dev-2"]);

  pending.get("ws-1")(jsonResponse({ devices: [{ id: "dev-stale", name: "Old Device" }] }));
  await first;
  assert.deepEqual(view.devices.map((d) => d.id), ["dev-2"]);
});

test("old workspace agents response cannot overwrite the new workspace", async () => {
  const view = makeView();
  view.section = "agents";
  const pendingAgent = new Map();
  globalThis.fetch = (path, init) => {
    if (path.includes("ListAgents")) {
      const body = JSON.parse(init.body || "{}");
      const workspaceId = init.headers["X-Workspace-Id"] || body.workspaceId;
      return new Promise((resolve) => pendingAgent.set(workspaceId, resolve));
    }
    if (path.includes("ListModels")) return Promise.resolve(jsonResponse({ models: [] }));
    if (path.includes("ListBuiltinCatalog")) return Promise.resolve(jsonResponse({ tools: [] }));
    return Promise.resolve(jsonResponse({}));
  };

  const first = view.load();
  await waitFor(() => pendingAgent.has("ws-1"));
  view.setWorkspace("ws-2");
  assert.equal(view.agents.length, 0);

  const second = view.load();
  await waitFor(() => pendingAgent.has("ws-2"));
  pendingAgent.get("ws-2")(jsonResponse({ agents: [{ id: "agent-2", workspaceId: "ws-2", name: "New" }] }));
  await second;
  assert.deepEqual(view.agents.map((a) => a.id), ["agent-2"]);

  pendingAgent.get("ws-1")(jsonResponse({ agents: [{ id: "agent-stale", workspaceId: "ws-1", name: "Old" }] }));
  await first;
  assert.deepEqual(view.agents.map((a) => a.id), ["agent-2"]);
});
