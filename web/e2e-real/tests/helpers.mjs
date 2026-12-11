// Shared helpers for the real-Hub Web UI E2E. Every function here talks to the
// genuine Hub the Go harness started: localStorage tokens are the real ones the
// login form stored, and hubRPC posts Connect-JSON to the same origin the app
// uses. Nothing is stubbed.
import { expect } from "@playwright/test";

export const OWNER_EMAIL = requiredEnv("OWNER_EMAIL");
export const OWNER_PASSWORD = requiredEnv("OWNER_PASSWORD");
export const WORKSPACE_ID = requiredEnv("WORKSPACE_ID");
export const TAG_ID = requiredEnv("TAG_ID");
export const TAG_NAME = requiredEnv("TAG_NAME");
export const APPROVAL_TOOL_NAME = requiredEnv("APPROVAL_TOOL_NAME");

function requiredEnv(name) {
  const value = process.env[name];
  if (!value) {
    throw new Error(`${name} is required; run this suite via tests/e2e/webui`);
  }
  return value;
}

export function uniqueTitle(prefix) {
  return `${prefix} ${crypto.randomUUID()}`;
}

// login fills the real password form and waits for the app shell.
export async function login(page) {
  await page.goto("/");
  await expect(page.locator("#login-view")).toBeVisible();
  await page.fill("#login-email", OWNER_EMAIL);
  await page.fill("#login-password", OWNER_PASSWORD);
  await page.click("#login-submit");
  await expect(page.locator("#app-view")).toBeVisible();
  await expect(page.locator("#login-view")).toBeHidden();
  await waitForWorkspaces(page);
}

// waitForWorkspaces waits until ListWorkspaces populated the header selector
// (the "All workspaces" placeholder is always option 0).
export async function waitForWorkspaces(page) {
  await expect
    .poll(async () => page.locator("#workspace-select option").count(), {
      message: "workspaces should load from the real Hub",
    })
    .toBeGreaterThan(1);
}

// openBoard signs in and opens the Board tab, then waits for real columns.
export async function openBoard(page) {
  await login(page);
  await page.click("#tab-board");
  await expect(page.locator("#view-board")).toBeVisible();
  await expect(page.locator(".board-column")).toHaveCount(5);
}

// reloadBoard reloads the page (persisting auth from localStorage) and returns
// to the Board tab.
export async function reloadBoard(page) {
  await page.reload();
  await expect(page.locator("#app-view")).toBeVisible();
  await waitForWorkspaces(page);
  await page.click("#tab-board");
  await expect(page.locator(".board-column")).toHaveCount(5);
}

// hubRPC posts Connect-JSON to the real Hub using the token the login form
// persisted. It exists because the light client's board is read-only by design,
// so task create/move must go through the real TaskBoardService.
export async function hubRPC(page, path, body) {
  return page.evaluate(
    async ({ path, body, workspaceId }) => {
      const token = localStorage.getItem("agentmesh.web.access_token");
      const response = await fetch(path, {
        method: "POST",
        headers: {
          "Content-Type": "application/json",
          "Connect-Protocol-Version": "1",
          Accept: "application/json",
          Authorization: `Bearer ${token}`,
          "X-Workspace-Id": workspaceId,
        },
        body: JSON.stringify(body || {}),
      });
      const text = await response.text();
      if (!response.ok) {
        throw new Error(`${path} -> HTTP ${response.status}: ${text.slice(0, 400)}`);
      }
      return text ? JSON.parse(text) : {};
    },
    { path, body, workspaceId: WORKSPACE_ID },
  );
}

export async function getBoard(page) {
  return hubRPC(page, "/task.v1.TaskBoardService/GetBoard", { workspaceId: WORKSPACE_ID });
}

export async function listTasks(page, body = {}) {
  return hubRPC(page, "/task.v1.TaskBoardService/ListTasks", {
    workspaceId: WORKSPACE_ID,
    pageSize: 200,
    ...body,
  });
}

export function columnByName(board, name) {
  const column = (board.columns || []).find((item) => item.name === name);
  if (!column) {
    throw new Error(`board has no ${JSON.stringify(name)} column: ${JSON.stringify(board.columns)}`);
  }
  return column;
}

export async function createTask(page, { title, columnId, tagIds = [] }) {
  const body = {
    workspaceId: WORKSPACE_ID,
    columnId,
    title,
    idempotencyKey: crypto.randomUUID(),
  };
  if (tagIds.length > 0) body.tagIds = tagIds;
  const response = await hubRPC(page, "/task.v1.TaskBoardService/CreateTask", body);
  return response.task;
}

export async function moveTask(page, { taskId, targetColumnId }) {
  return hubRPC(page, "/task.v1.TaskBoardService/MoveTask", {
    workspaceId: WORKSPACE_ID,
    taskId,
    targetColumnId,
    idempotencyKey: crypto.randomUUID(),
  });
}

export function columnLocator(page, name) {
  return page.locator(`section.board-column[aria-label="${name}"]`);
}

export function taskCard(page, title) {
  return page.locator(".task-card", { hasText: title });
}

export async function expectTaskInColumn(page, columnName, title) {
  await expect(columnLocator(page, columnName).locator(".task-card", { hasText: title })).toBeVisible();
}
