// Approvals and live-session views backed by the real Hub. The Go harness seeds
// one pending tool_approval in PostgreSQL; the browser lists and resolves it
// through ApprovalService. No Node runs, so the session view only exercises the
// real SSE endpoint's authorization and error handling.
import { APPROVAL_TOOL_NAME, expect, login, test } from "./helpers.mjs";

test("approval inbox lists and resolves a real pending approval", async ({ page }) => {
  await login(page);
  await page.getByTestId("tab-inbox").click();
  await expect(page.getByTestId("view-inbox")).toBeVisible();

  const card = page
    .locator('[data-testid="approval-card"]', { hasText: APPROVAL_TOOL_NAME })
    .first();
  await expect(card).toBeVisible();
  await expect(card.getByTestId("approval-status")).toHaveAttribute("data-status", "pending");
  await expect(card).toContainText("web-ui-e2e");

  await card.getByTestId("approval-approve").click();

  await expect(card).toHaveCount(0);
  await expect(page.getByTestId("inbox-empty")).toBeVisible();
  await expect(page.getByTestId("inbox-count")).toHaveText("0");
});

test("session view opens the real SSE endpoint and handles an unknown id", async ({ page }) => {
  await login(page);

  await page.getByTestId("tab-session").click();
  await expect(page.getByTestId("view-session")).toBeVisible();
  await expect(page.getByTestId("session-state")).toBeVisible();
  await expect(page.getByTestId("session-status")).toHaveAttribute("data-state", "disconnected");

  const unknown = crypto.randomUUID();
  await page.getByTestId("session-input").fill(unknown);
  await page.getByTestId("session-connect").click();

  await expect(page.getByTestId("session-status-text")).not.toHaveText("");
  // The real Hub returns 404 for an unknown session; the viewer must stop and
  // report Offline rather than retrying forever.
  await expect(page.getByTestId("session-status")).toHaveAttribute("data-state", "disconnected");
});
