// Shell navigation, sessions browser, command palette, and mobile smoke against
// the real Hub. All selectors are stable data-testids; no copy is asserted
// except where the i18n suite already owns it.
import { expect, login, test, waitForWorkspaces } from "./helpers.mjs";

test("the rail reaches every view and the context bar reflects real state", async ({ page }) => {
  await login(page);

  await expect(page.getByTestId("view-board")).toBeVisible();
  await expect(page.getByTestId("connection-chip")).toBeVisible();
  await expect(page.getByTestId("theme-toggle")).toBeVisible();
  await expect(page.locator('[data-testid="workspace-switch"]')).toBeVisible();

  // Board -> Sessions -> Approvals -> Settings -> Board.
  await page.getByTestId("tab-session").click();
  await expect(page.getByTestId("view-session")).toBeVisible();
  await expect(page.getByTestId("session-status")).toBeVisible();

  await page.getByTestId("tab-files").click();
  await expect(page.getByTestId("view-files")).toBeVisible();
  await expect(page.getByTestId("files-list")).toBeVisible();

  await page.getByTestId("tab-inbox").click();
  await expect(page.getByTestId("view-inbox")).toBeVisible();
  await expect(page.getByTestId("approvals-list")).toBeVisible();

  await page.getByTestId("tab-settings").click();
  await expect(page.getByTestId("view-settings")).toBeVisible();
  await expect(page.getByTestId("settings-origin")).toHaveText(new URL(page.url()).origin);
  await expect(page.getByTestId("settings-account-email")).not.toHaveText("—");

  await page.getByTestId("tab-board").click();
  await expect(page.getByTestId("view-board")).toBeVisible();
  await expect(page.locator('[data-testid="board-column"]')).toHaveCount(5);
});

test("the sessions browser lists real sessions and opens a live transcript", async ({ page }) => {
  await login(page);
  await page.getByTestId("tab-session").click();
  await expect(page.getByTestId("view-session")).toBeVisible();

  const rows = page.getByTestId("session-row");
  await expect(rows.first()).toBeVisible();

  const seeded = rows.filter({ hasText: "Web UI E2E session" }).first();
  await expect(seeded).toBeVisible();
  await seeded.click();

  await expect(page.getByTestId("session-title")).toHaveText("Web UI E2E session");
  await expect(page.getByTestId("session-status-text")).toContainText("Session");
  // History (ListMessages) and/or the SSE snapshot must render the seeded
  // tool_use block; either path is real Hub data.
  await expect(page.getByTestId("session-log").locator('[data-testid="session-block"]').first()).toBeVisible();

  // The session detail drawer shares the inspector surface with tasks.
  await page.getByTestId("session-inspector").click();
  await expect(page.getByTestId("task-detail")).toHaveAttribute("aria-hidden", "false");
  await expect(page.getByTestId("task-detail")).toContainText("Web UI E2E session");
  await page.getByTestId("session-detail-close").click();
  await expect(page.getByTestId("task-detail")).toHaveAttribute("aria-hidden", "true");

  // Workspace switcher opens a real menu fed by ListWorkspaces.
  await page.getByTestId("workspace-switch").click();
  const menu = page.getByTestId("workspace-menu");
  await expect(menu).toBeVisible();
  await expect(menu.getByRole("menuitem")).toHaveCount(1);
  await menu.getByRole("menuitem").first().click();
  await expect(menu).toBeHidden();

  // Filters re-query the Hub and can be cleared again. Failed stays empty in
  // this workspace (the multi-turn suite legitimately completes a session).
  await page.locator('[data-session-filter="ACTIVE"]').click();
  await expect(page.getByTestId("session-row").filter({ hasText: "Web UI E2E session" })).toBeVisible();
  await page.locator('[data-session-filter="FAILED"]').click();
  await expect(page.getByTestId("session-row")).toHaveCount(0);
  await expect(page.getByTestId("sessions-empty")).toBeVisible();
  await page.locator('[data-session-filter=""]').click();
  await expect(page.getByTestId("session-row").first()).toBeVisible();
});

test("Cmd/Ctrl+K opens the palette, filters, runs, and closes", async ({ page }) => {
  await login(page);
  await page.keyboard.press("Control+K");
  await expect(page.getByTestId("palette")).toBeVisible();
  await expect(page.getByTestId("palette-input")).toBeFocused();

  await page.getByTestId("palette-input").fill("settings");
  const item = page.locator('[data-testid="palette-list"] .palette-item', { hasText: "Settings" }).first();
  await expect(item).toBeVisible();
  await page.keyboard.press("Enter");
  await expect(page.getByTestId("palette")).toBeHidden();
  await expect(page.getByTestId("view-settings")).toBeVisible();

  await page.keyboard.press("Control+K");
  await expect(page.getByTestId("palette")).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(page.getByTestId("palette")).toBeHidden();

  // Outside click closes the modal.
  await page.keyboard.press("Control+K");
  await expect(page.getByTestId("palette")).toBeVisible();
  await page.mouse.click(6, 6);
  await expect(page.getByTestId("palette")).toBeHidden();
});

test.describe("mobile viewport", () => {
  test.use({ viewport: { width: 390, height: 844 } });

  test("bottom navigation, mobile bar, and sheets work at 390px", async ({ page }) => {
    await login(page);
    await waitForWorkspaces(page);

    await expect(page.getByTestId("mobile-title")).toBeVisible();
    await expect(page.getByTestId("bottom-nav")).toBeVisible();

    await page.getByTestId("bn-session").click();
    await expect(page.getByTestId("view-session")).toBeVisible();

    await page.getByTestId("bn-files").click();
    await expect(page.getByTestId("view-files")).toBeVisible();
    await expect(page.getByTestId("files-list")).toBeVisible();

    await page.getByTestId("bn-inbox").click();
    await expect(page.getByTestId("view-inbox")).toBeVisible();
    await expect(page.getByTestId("approvals-list")).toBeVisible();

    await page.getByTestId("bn-settings").click();
    await expect(page.getByTestId("view-settings")).toBeVisible();

    // Bottom nav stays fixed and no page-level horizontal scroll is introduced.
    const overflow = await page.evaluate(
      () => document.documentElement.scrollWidth - document.documentElement.clientWidth,
    );
    expect(overflow).toBeLessThanOrEqual(1);
  });
});
