// Shared helpers for the real-Hub Web UI E2E. Every function here talks to the
// genuine Hub the Go harness started: localStorage tokens are the real ones the
// login form stored, and hubRPC posts Connect-JSON to the same origin the app
// uses. Nothing is stubbed.
//
// The suite must not depend on user-visible copy: selecting an element goes
// through its stable `data-testid`, and every page boots with the English
// locale pinned so tests are independent of the host browser language.
import { test as base, expect } from "@playwright/test";

export { expect };

// test extends the built-in page fixture: before any app script runs, pin the
// locale in localStorage. Individual specs can register a later addInitScript
// to override it (later scripts win), which is how the zh-CN test works.
export const test = base.extend({
  page: async ({ page }, use) => {
    await page.addInitScript(() => {
      try {
        window.localStorage.setItem("agentmesh.locale", "en");
      } catch {
        // Storage may be unavailable on opaque origins; the app falls back to en.
      }
    });
    await use(page);
  },
});

export const OWNER_EMAIL = requiredEnv("OWNER_EMAIL");
export const OWNER_PASSWORD = requiredEnv("OWNER_PASSWORD");
export const WORKSPACE_ID = requiredEnv("WORKSPACE_ID");
export const WORKSPACE_NAME = requiredEnv("WORKSPACE_NAME");
export const TAG_ID = requiredEnv("TAG_ID");
export const TAG_NAME = requiredEnv("TAG_NAME");
export const APPROVAL_TOOL_NAME = requiredEnv("APPROVAL_TOOL_NAME");
export const SUGGESTION_TASK_ID = requiredEnv("SUGGESTION_TASK_ID");
export const SUGGESTION_TASK_TITLE = requiredEnv("SUGGESTION_TASK_TITLE");
export const CHECKPOINT_SESSION_ID = requiredEnv("CHECKPOINT_SESSION_ID");
export const CHECKPOINT_ID = requiredEnv("CHECKPOINT_ID");
export const CHECKPOINT_TITLE = requiredEnv("CHECKPOINT_TITLE");
export const CHECKPOINT_LABEL = requiredEnv("CHECKPOINT_LABEL");
export const CHECKPOINT_BEFORE_TEXT = requiredEnv("CHECKPOINT_BEFORE_TEXT");
export const CHECKPOINT_AFTER_TEXT = requiredEnv("CHECKPOINT_AFTER_TEXT");
export const SECOND_MEMBER_EMAIL = requiredEnv("SECOND_MEMBER_EMAIL");
export const SECOND_MEMBER_PASSWORD = requiredEnv("SECOND_MEMBER_PASSWORD");
export const VIEWER_EMAIL = requiredEnv("VIEWER_EMAIL");
export const VIEWER_PASSWORD = requiredEnv("VIEWER_PASSWORD");
export const WORKSPACE_ADMIN_EMAIL = requiredEnv("WORKSPACE_ADMIN_EMAIL");
export const WORKSPACE_ADMIN_PASSWORD = requiredEnv("WORKSPACE_ADMIN_PASSWORD");
export const ACTIVE_SESSION_ID = requiredEnv("ACTIVE_SESSION_ID");
export const ACTIVE_SESSION_TITLE = requiredEnv("ACTIVE_SESSION_TITLE");
export const MULTITURN_SESSION_ID = requiredEnv("MULTITURN_SESSION_ID");
export const MULTITURN_SESSION_TITLE = requiredEnv("MULTITURN_SESSION_TITLE");
export const MULTITURN_USER_TEXT = requiredEnv("MULTITURN_USER_TEXT");
export const MULTITURN_ASSISTANT_TEXT = requiredEnv("MULTITURN_ASSISTANT_TEXT");
export const MULTITURN_ATTACH_SESSION_ID = requiredEnv("MULTITURN_ATTACH_SESSION_ID");
export const MULTITURN_ATTACH_SESSION_TITLE = requiredEnv("MULTITURN_ATTACH_SESSION_TITLE");
export const MULTITURN_CLOSE_SESSION_ID = requiredEnv("MULTITURN_CLOSE_SESSION_ID");
export const MULTITURN_CLOSE_SESSION_TITLE = requiredEnv("MULTITURN_CLOSE_SESSION_TITLE");
export const MULTITURN_SSE_SESSION_ID = requiredEnv("MULTITURN_SSE_SESSION_ID");
export const MULTITURN_SSE_SESSION_TITLE = requiredEnv("MULTITURN_SSE_SESSION_TITLE");
export const RECOVERY_SWAP_A_ID = requiredEnv("RECOVERY_SWAP_A_ID");
export const RECOVERY_SWAP_A_TITLE = requiredEnv("RECOVERY_SWAP_A_TITLE");
export const RECOVERY_SWAP_A_TEXT = requiredEnv("RECOVERY_SWAP_A_TEXT");
export const RECOVERY_SWAP_B_ID = requiredEnv("RECOVERY_SWAP_B_ID");
export const RECOVERY_SWAP_B_TITLE = requiredEnv("RECOVERY_SWAP_B_TITLE");
export const RECOVERY_SWAP_B_TEXT = requiredEnv("RECOVERY_SWAP_B_TEXT");
export const RECOVERY_RECONNECT_ID = requiredEnv("RECOVERY_RECONNECT_ID");
export const RECOVERY_RECONNECT_TITLE = requiredEnv("RECOVERY_RECONNECT_TITLE");
export const RECOVERY_RECONNECT_TEXT = requiredEnv("RECOVERY_RECONNECT_TEXT");
export const RECOVERY_CLOSE_ID = requiredEnv("RECOVERY_CLOSE_ID");
export const RECOVERY_CLOSE_TITLE = requiredEnv("RECOVERY_CLOSE_TITLE");
export const RECOVERY_CLOSE_TEXT = requiredEnv("RECOVERY_CLOSE_TEXT");
export const PEER_RESTORE_SESSION_ID = requiredEnv("PEER_RESTORE_SESSION_ID");
export const PEER_RESTORE_SESSION_TITLE = requiredEnv("PEER_RESTORE_SESSION_TITLE");
export const PEER_RESTORE_CHECKPOINT_ID = requiredEnv("PEER_RESTORE_CHECKPOINT_ID");
export const PEER_RESTORE_CHECKPOINT_LABEL = requiredEnv("PEER_RESTORE_CHECKPOINT_LABEL");
export const PEER_RESTORE_KEPT_TEXT = requiredEnv("PEER_RESTORE_KEPT_TEXT");
export const PEER_RESTORE_DROPPED_TEXT = requiredEnv("PEER_RESTORE_DROPPED_TEXT");
export const PEER_RESTORE_KEPT_COUNT = requiredEnv("PEER_RESTORE_KEPT_COUNT");
export const PEER_RESTORE_TOTAL_COUNT = requiredEnv("PEER_RESTORE_TOTAL_COUNT");
export const LATE_PAGE_SESSION_ID = requiredEnv("LATE_PAGE_SESSION_ID");
export const LATE_PAGE_SESSION_TITLE = requiredEnv("LATE_PAGE_SESSION_TITLE");
export const LATE_PAGE_CHECKPOINT_ID = requiredEnv("LATE_PAGE_CHECKPOINT_ID");
export const LATE_PAGE_KEPT_TEXT = requiredEnv("LATE_PAGE_KEPT_TEXT");
export const LATE_PAGE_DROPPED_TEXT = requiredEnv("LATE_PAGE_DROPPED_TEXT");
export const LATE_PAGE_KEPT_COUNT = requiredEnv("LATE_PAGE_KEPT_COUNT");
export const LATE_PAGE_TOTAL_COUNT = requiredEnv("LATE_PAGE_TOTAL_COUNT");
export const AGENT_ID = requiredEnv("AGENT_ID");
export const DEVICE_ID = requiredEnv("DEVICE_ID");
export const USAGE_SESSION_ID = requiredEnv("USAGE_SESSION_ID");
export const USAGE_MESSAGE_ID = requiredEnv("USAGE_MESSAGE_ID");
export const USAGE_DELEGATION_ID = requiredEnv("USAGE_DELEGATION_ID");
export const MEMORY_VERIFIED_ID = requiredEnv("MEMORY_VERIFIED_ID");
export const MEMORY_UNVERIFIED_ID = requiredEnv("MEMORY_UNVERIFIED_ID");
export const MEMORY_GLOBAL_ID = requiredEnv("MEMORY_GLOBAL_ID");
export const XSS_MEMORY_ID = requiredEnv("XSS_MEMORY_ID");
export const AUDIT_ACTOR_USER_ID = requiredEnv("AUDIT_ACTOR_USER_ID");
export const AUDIT_TASK_ID = requiredEnv("AUDIT_TASK_ID");
export const AUDIT_EVENT_ID = requiredEnv("AUDIT_EVENT_ID");
export const AUDIT_APPROVAL_ID = requiredEnv("AUDIT_APPROVAL_ID");
export const AUDIT_SESSION_ID = requiredEnv("AUDIT_SESSION_ID");
export const AUDIT_OLD_EVENT_ID = requiredEnv("AUDIT_OLD_EVENT_ID");
export const AUDIT_PAGINATION_TOTAL = requiredEnv("AUDIT_PAGINATION_TOTAL");
export const AUDIT_APPROVAL_SECRET = requiredEnv("AUDIT_APPROVAL_SECRET");
export const AUDIT_DECISION_NOTE = requiredEnv("AUDIT_DECISION_NOTE");
export const AUDIT_PAYLOAD_TOKEN = requiredEnv("AUDIT_PAYLOAD_TOKEN");
export const AUDIT_PAYLOAD_JWT = requiredEnv("AUDIT_PAYLOAD_JWT");
export const AUDIT_XSS_MARKER = requiredEnv("AUDIT_XSS_MARKER");
export const AUDIT_NOTIFICATION_EVENT_ID = requiredEnv("AUDIT_NOTIFICATION_EVENT_ID");
export const AUDIT_WORKSPACE_EVENT_ID = requiredEnv("AUDIT_WORKSPACE_EVENT_ID");
export const AUDIT_MEMBER_EVENT_ID = requiredEnv("AUDIT_MEMBER_EVENT_ID");
export const AUDIT_DEVICE_EVENT_ID = requiredEnv("AUDIT_DEVICE_EVENT_ID");
export const AUDIT_CATALOG_EVENT_ID = requiredEnv("AUDIT_CATALOG_EVENT_ID");
export const AUDIT_SECRET_EVENT_ID = requiredEnv("AUDIT_SECRET_EVENT_ID");
export const AUDIT_MEMORY_EVENT_ID = requiredEnv("AUDIT_MEMORY_EVENT_ID");
export const AUDIT_MEMORY_RESOURCE_ID = requiredEnv("AUDIT_MEMORY_RESOURCE_ID");
export const AUDIT_DURABLE_TOKEN = requiredEnv("AUDIT_DURABLE_TOKEN");
export const AUDIT_DURABLE_TOTAL = requiredEnv("AUDIT_DURABLE_TOTAL");
export const DELIVERY_CHANNEL_ID = requiredEnv("DELIVERY_CHANNEL_ID");
export const DELIVERY_DELIVERED_ID = requiredEnv("DELIVERY_DELIVERED_ID");
export const DELIVERY_FAILED_ID = requiredEnv("DELIVERY_FAILED_ID");
export const DELIVERY_DEAD_LETTER_ID = requiredEnv("DELIVERY_DEAD_LETTER_ID");
export const DELIVERY_TOTAL = requiredEnv("DELIVERY_TOTAL");
export const DELIVERY_ERROR_MARKER = requiredEnv("DELIVERY_ERROR_MARKER");
export const DELIVERY_CONFIG_URL = requiredEnv("DELIVERY_CONFIG_URL");
export const USAGE_SNAPSHOT_ID = requiredEnv("USAGE_SNAPSHOT_ID");
export const USAGE_SNAPSHOT_START = requiredEnv("USAGE_SNAPSHOT_START");
export const USAGE_SNAPSHOT_END = requiredEnv("USAGE_SNAPSHOT_END");
export const USAGE_SNAPSHOT_TOTAL = requiredEnv("USAGE_SNAPSHOT_TOTAL");
export const USAGE_SNAPSHOT_COUNT = requiredEnv("USAGE_SNAPSHOT_COUNT");
export const MEMORY_FAILED_ID = requiredEnv("MEMORY_FAILED_ID");
export const MEMORY_EMBEDDING_ERROR = requiredEnv("MEMORY_EMBEDDING_ERROR");
export const HUB_URL = requiredEnv("HUB_URL");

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
  await loginAs(page, OWNER_EMAIL, OWNER_PASSWORD);
}

// loginAs is the same real password login for any seeded account.
export async function loginAs(page, email, password) {
  await page.goto("/");
  await expect(page.getByTestId("login-view")).toBeVisible();
  await page.getByTestId("login-email").fill(email);
  await page.getByTestId("login-password").fill(password);
  await page.getByTestId("login-submit").click();
  await expect(page.getByTestId("app-view")).toBeVisible();
  await expect(page.getByTestId("login-view")).toBeHidden();
  await waitForWorkspaces(page);
}

// waitForWorkspaces waits until ListWorkspaces populated the header selector
// (the "All workspaces" placeholder is always option 0).
export async function waitForWorkspaces(page) {
  await expect
    .poll(async () => page.locator('[data-testid="workspace-select"] option').count(), {
      message: "workspaces should load from the real Hub",
    })
    .toBeGreaterThan(1);
}

// openBoard signs in and opens the Board tab, then waits for real columns.
export async function openBoard(page) {
  await login(page);
  await page.getByTestId("tab-board").click();
  await expect(page.getByTestId("view-board")).toBeVisible();
  await expect(page.locator('[data-testid="board-column"]')).toHaveCount(5);
}

// reloadBoard reloads the page (persisting auth from localStorage) and returns
// to the Board tab.
export async function reloadBoard(page) {
  await page.reload();
  await expect(page.getByTestId("app-view")).toBeVisible();
  await waitForWorkspaces(page);
  await page.getByTestId("tab-board").click();
  await expect(page.locator('[data-testid="board-column"]')).toHaveCount(5);
}

// openFiles signs in and opens the Files view, then waits for the real list
// request to settle (the empty or loading state is replaced by rows/empty copy).
export async function openFiles(page) {
  await login(page);
  await page.getByTestId("tab-files").click();
  await expect(page.getByTestId("view-files")).toBeVisible();
  await expect(page.getByTestId("files-list")).toContainText(/./, { timeout: 15_000 });
}

// fileRow locates one attachment row by its exact filename.
export function fileRow(page, filename) {
  return page.locator('[data-testid="files-row"]', { hasText: filename });
}

// hubRPC posts Connect-JSON to the real Hub using the token the login form
// persisted. Tests use it to seed fixtures through the same public API the app
// calls, so assertions never depend on a mocked response.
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

export async function listSessions(page, body = {}) {
  return hubRPC(page, "/hub.v1.HubControlService/ListSessions", {
    workspaceId: WORKSPACE_ID,
    limit: 200,
    ...body,
  });
}

// closeSession aborts a queued (or idle) session through the real Hub so the
// board can prove a queued badge clears once the session is no longer queued.
export async function abortSession(page, { sessionId, reason = "e2e_queued_badge_clear" }) {
  return hubRPC(page, "/hub.v1.HubControlService/CloseSession", {
    workspaceId: WORKSPACE_ID,
    sessionId,
    abort: true,
    reason,
    idempotencyKey: crypto.randomUUID(),
  });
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

// columnLocator keys off the server-provided column name, which is data (not
// localized copy) and stays stable across locale changes.
export function columnLocator(page, name) {
  return page.locator(`section.board-column[aria-label="${name}"]`);
}

export function taskCard(page, title) {
  return page.locator('[data-testid="task-card"]', { hasText: title });
}

export async function expectTaskInColumn(page, columnName, title) {
  await expect(
    columnLocator(page, columnName).locator('[data-testid="task-card"]', { hasText: title }),
  ).toBeVisible();
}

// openTask selects a card by its title and waits for the inspector drawer.
export async function openTask(page, title) {
  const card = page.locator('[data-testid="task-card"]', { hasText: title }).first();
  await expect(card).toBeVisible();
  await card.click();
  await expect(page.getByTestId("task-detail")).toHaveAttribute("aria-hidden", "false");
}

// dragCardToColumn performs a real pointer drag (pointerdown/move/up). The board
// uses pointer events rather than HTML5 drag, so page.mouse exercises exactly
// the same path a user's mouse does.
export async function dragCardToColumn(page, title, columnName, position = "top") {
  const card = page.locator('[data-testid="task-card"]', { hasText: title }).first();
  await expect(card).toBeVisible();
  await card.scrollIntoViewIfNeeded();
  const body = columnLocator(page, columnName).locator(".col-body");
  const source = await card.boundingBox();
  const target = await body.boundingBox();
  if (!source || !target) throw new Error("drag source or target is not visible");

  const startX = source.x + source.width / 2;
  const startY = source.y + source.height / 2;
  const endX = target.x + target.width / 2;
  const endY = position === "bottom" ? target.y + target.height - 8 : target.y + 12;

  await page.mouse.move(startX, startY);
  await page.mouse.down();
  await page.mouse.move(startX + 8, startY + 8, { steps: 2 });
  await page.mouse.move(endX, endY, { steps: 12 });
  await page.mouse.up();
}
