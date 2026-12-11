// Real CheckpointService: the Go harness seeds an active session with a
// two-message branch and one checkpoint. Restoring switches the branch in
// PostgreSQL and the transcript reloads from the restored head; creating a new
// checkpoint through the UI persists another real row.
import {
  CHECKPOINT_AFTER_TEXT,
  CHECKPOINT_BEFORE_TEXT,
  CHECKPOINT_LABEL,
  CHECKPOINT_TITLE,
  expect,
  login,
  test,
} from "./helpers.mjs";

test("restores and creates session checkpoints from the inspector", async ({ page }) => {
  await login(page);
  await page.getByTestId("tab-session").click();
  await expect(page.getByTestId("view-session")).toBeVisible();

  const sessionRow = page.locator('[data-testid="session-row"]', { hasText: CHECKPOINT_TITLE });
  await expect(sessionRow).toHaveCount(1, { timeout: 15_000 });
  await sessionRow.click();

  const log = page.getByTestId("session-log");
  await expect(log).toContainText(CHECKPOINT_BEFORE_TEXT, { timeout: 20_000 });
  await expect(log).toContainText(CHECKPOINT_AFTER_TEXT);

  await page.getByTestId("session-inspector").click();
  const inspector = page.getByTestId("task-detail");
  await expect(inspector).toHaveAttribute("aria-hidden", "false");

  const checkpointRow = inspector.locator('[data-testid="checkpoint-row"]', {
    hasText: CHECKPOINT_LABEL,
  });
  await expect(checkpointRow).toHaveCount(1, { timeout: 15_000 });

  // Restore through the confirmation dialog and wait for the SSE snapshot to
  // show only the checkpoint's branch.
  await checkpointRow.getByTestId("checkpoint-restore").click();
  const restore = page.getByTestId("checkpoint-restore-dialog");
  await expect(restore).toBeVisible();
  await restore.getByTestId("checkpoint-restore-confirm").click();
  await expect(log).not.toContainText(CHECKPOINT_AFTER_TEXT, { timeout: 20_000 });
  await expect(log).toContainText(CHECKPOINT_BEFORE_TEXT);

  // Restoring created a safety snapshot in PostgreSQL.
  await expect(inspector.locator('[data-testid="checkpoint-row"]')).toHaveCount(2, {
    timeout: 15_000,
  });
  await expect(inspector.locator('[data-testid="checkpoint-safety"]')).toHaveCount(1);

  // Create a checkpoint on the restored head and prove it is listed.
  const createdLabel = `post-restore-${crypto.randomUUID().slice(0, 8)}`;
  await inspector.getByTestId("checkpoint-label").fill(createdLabel);
  await inspector.getByTestId("checkpoint-create").click();
  const createdRow = inspector.locator('[data-testid="checkpoint-row"]', { hasText: createdLabel });
  await expect(createdRow).toHaveCount(1, { timeout: 15_000 });
  await expect(inspector.locator('[data-testid="checkpoint-row"]')).toHaveCount(3);
});
