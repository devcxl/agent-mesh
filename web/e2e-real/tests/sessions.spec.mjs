// Approvals and live-session views backed by the real Hub. The Go harness seeds
// one pending tool_approval in PostgreSQL; the browser lists and resolves it
// through ApprovalService. No Node runs, so the session view only exercises the
// real SSE endpoint's authorization and error handling.
import { expect, test } from "@playwright/test";

import { APPROVAL_TOOL_NAME, login } from "./helpers.mjs";

test("approval inbox lists and resolves a real pending approval", async ({ page }) => {
  await login(page);

  const card = page.locator(".approval-card", { hasText: APPROVAL_TOOL_NAME }).first();
  await expect(card).toBeVisible();
  await expect(card.locator(".badge-pending")).toHaveText("Pending");
  await expect(card).toContainText("web-ui-e2e");

  await card.getByRole("button", { name: "Approve", exact: true }).click();

  await expect(card).toHaveCount(0);
  await expect(page.locator("#approvals-list")).toContainText("Inbox clear");
  await expect(page.locator("#inbox-count")).toHaveText("0");
});

test("session view opens the real SSE endpoint and handles an unknown id", async ({ page }) => {
  await login(page);

  await page.click("#tab-session");
  await expect(page.locator("#view-session")).toBeVisible();
  await expect(page.locator("#session-log")).toContainText("No live session");
  await expect(page.locator("#session-status-badge")).toHaveText("Offline");

  const unknown = crypto.randomUUID();
  await page.fill("#session-id-input", unknown);
  await page.click("#session-connect");

  await expect(page.locator("#session-status-text")).toContainText("Session ");
  // The real Hub returns 404 for an unknown session; the viewer must stop and
  // report Offline rather than retrying forever.
  await expect(page.locator("#session-status-badge")).toHaveText("Offline");
});
