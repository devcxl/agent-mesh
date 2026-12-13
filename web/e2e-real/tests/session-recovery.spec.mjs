// Transcript recovery against the real Hub: A→B→A, reconnect resubscribe, a
// successful CloseSession, a peer checkpoint restore and a late ListMessages
// page. Every assertion runs against the real PWA, real ConnectRPC and real SSE
// streams; the tests only inject network faults (offline, a blocked stream) and
// a delayed page to create the race they are about.
import en from "../../i18n/en.js";
import {
  expect,
  hubRPC,
  LATE_PAGE_CHECKPOINT_ID,
  LATE_PAGE_DROPPED_TEXT,
  LATE_PAGE_KEPT_COUNT,
  LATE_PAGE_KEPT_TEXT,
  LATE_PAGE_SESSION_ID,
  LATE_PAGE_SESSION_TITLE,
  login,
  PEER_RESTORE_CHECKPOINT_LABEL,
  PEER_RESTORE_DROPPED_TEXT,
  PEER_RESTORE_KEPT_COUNT,
  PEER_RESTORE_KEPT_TEXT,
  PEER_RESTORE_SESSION_TITLE,
  PEER_RESTORE_TOTAL_COUNT,
  RECOVERY_CLOSE_TEXT,
  RECOVERY_CLOSE_TITLE,
  RECOVERY_RECONNECT_ID,
  RECOVERY_RECONNECT_TEXT,
  RECOVERY_RECONNECT_TITLE,
  RECOVERY_SWAP_A_TITLE,
  RECOVERY_SWAP_A_TEXT,
  RECOVERY_SWAP_B_TITLE,
  RECOVERY_SWAP_B_TEXT,
  test,
  WORKSPACE_ID,
} from "./helpers.mjs";

// closeFailurePrefix is the localized copy the transcript shows when
// CloseSession fails; a successful close must never render it.
const closeFailurePrefix = en["session.close.failed"].split("{message}")[0].trim();

async function openSessions(page) {
  await page.getByTestId("tab-session").click();
  await expect(page.getByTestId("view-session")).toBeVisible();
  await expect(page.getByTestId("session-row").first()).toBeVisible();
}

async function openSessionByTitle(page, title) {
  await openSessions(page);
  const row = page.locator('[data-testid="session-row"]', { hasText: title }).first();
  await expect(row).toBeVisible();
  await row.click();
  await expect(page.getByTestId("session-title")).toHaveText(title);
}

function streamRequests(page) {
  const seen = [];
  page.on("request", (request) => {
    if (/\/v1\/streams\/sessions\//.test(request.url())) seen.push(request.url());
  });
  return seen;
}

test("switching between sessions keeps each transcript", async ({ page }) => {
  const errors = [];
  page.on("pageerror", (error) => errors.push(String(error)));
  await login(page);

  await openSessionByTitle(page, RECOVERY_SWAP_A_TITLE);
  await expect(page.getByTestId("session-log")).toContainText(RECOVERY_SWAP_A_TEXT);
  await expect(page.locator('[data-testid="session-message"]')).toHaveCount(2);

  await openSessionByTitle(page, RECOVERY_SWAP_B_TITLE);
  await expect(page.getByTestId("session-log")).toContainText(RECOVERY_SWAP_B_TEXT);
  await expect(page.getByTestId("session-log")).not.toContainText(RECOVERY_SWAP_A_TEXT);

  // Back to A: the viewer must resubscribe from scratch rather than reuse B's
  // cursor, and A's own branch must render again.
  await openSessionByTitle(page, RECOVERY_SWAP_A_TITLE);
  await expect(page.getByTestId("session-log")).toContainText(RECOVERY_SWAP_A_TEXT);
  await expect(page.getByTestId("session-log")).not.toContainText(RECOVERY_SWAP_B_TEXT);
  await expect(page.locator('[data-testid="session-message"]')).toHaveCount(2);
  expect(errors).toEqual([]);
});

test("a dropped stream resubscribes once and recovers the transcript", async ({ page, browser }) => {
  const errors = [];
  page.on("pageerror", (error) => errors.push(String(error)));
  const requests = streamRequests(page);

  // Hold the first subscription and then abort it, which is a hard stream
  // failure (an offline tab keeps an established SSE connection open).
  let attempts = 0;
  let releaseFirst;
  const holdFirst = new Promise((resolve) => {
    releaseFirst = resolve;
  });
  await page.route(/\/v1\/streams\/sessions\//, async (route) => {
    attempts += 1;
    if (attempts === 1) {
      await holdFirst;
      return route.abort();
    }
    return route.continue();
  });

  await login(page);
  await openSessionByTitle(page, RECOVERY_RECONNECT_TITLE);
  await expect(page.getByTestId("session-log")).toContainText(RECOVERY_RECONNECT_TEXT);

  // A follow-up appended while this tab has no stream is only visible after the
  // reconnect resubscribes with a snapshot.
  const missed = `reconnect follow-up ${crypto.randomUUID().slice(0, 8)}`;
  const peer = await browser.newContext();
  const peerPage = await peer.newPage();
  await login(peerPage);
  await hubRPC(peerPage, "/hub.v1.HubControlService/AppendUserMessage", {
    workspaceId: WORKSPACE_ID,
    sessionId: RECOVERY_RECONNECT_ID,
    idempotencyKey: crypto.randomUUID(),
    blocks: [{ blockType: "BLOCK_TYPE_TEXT", content: missed }],
  });
  await peer.close();

  releaseFirst();
  await expect(page.getByTestId("session-log")).toContainText(missed, { timeout: 30_000 });
  await expect(page.getByTestId("session-status")).toHaveAttribute("data-state", "live");
  await expect(
    page.locator('[data-testid="session-message"][data-role="user"]', { hasText: missed }),
  ).toHaveCount(1);

  // Recovery resubscribes; it must not loop. After the stream is live again the
  // reconnect counter has to stop growing.
  await page.waitForTimeout(1_000);
  const settled = requests.length;
  await page.waitForTimeout(3_000);
  expect(requests.length - settled).toBeLessThanOrEqual(1);
  expect(errors).toEqual([]);
});

test("closing an idle session completes it without a failure toast", async ({ page }) => {
  const errors = [];
  page.on("pageerror", (error) => errors.push(String(error)));
  // Record every toast as it is inserted: an error toast lives for a few
  // seconds, so asserting on the live DOM can miss the very bug under test.
  await page.addInitScript(() => {
    window.__toastLog = [];
    const record = () => {
      for (const node of document.querySelectorAll('[data-testid="toast"]')) {
        const text = node.textContent || "";
        if (!window.__toastLog.includes(text)) window.__toastLog.push(text);
      }
    };
    new MutationObserver(record).observe(document, { childList: true, subtree: true });
  });
  await login(page);
  await openSessionByTitle(page, RECOVERY_CLOSE_TITLE);
  await expect(page.getByTestId("composer-textarea")).toBeEnabled();
  await expect(page.getByTestId("session-close")).toBeVisible();

  page.once("dialog", (dialog) => dialog.accept());
  await page.getByTestId("session-close").click();

  await expect(page.getByTestId("session-status")).toHaveText(en["enum.session_status_completed"]);
  await expect(page.getByTestId("composer-textarea")).toBeDisabled();
  await expect(page.getByTestId("session-close")).toBeHidden();
  // The old reload path threw inside close(), so a successful close reported a
  // false failure. No toast may have mentioned it at any point.
  const toasts = await page.evaluate(() => window.__toastLog);
  expect(toasts.filter((text) => text.includes(closeFailurePrefix))).toEqual([]);
  // The terminal transition reloads the transcript through a snapshot.
  await expect(page.getByTestId("session-log")).toContainText(RECOVERY_CLOSE_TEXT, {
    timeout: 20_000,
  });
  expect(errors).toEqual([]);
});

test("a peer checkpoint restore replaces the branch in every client", async ({ page, browser }) => {
  const errors = [];
  page.on("pageerror", (error) => errors.push(String(error)));
  await login(page);
  await openSessionByTitle(page, PEER_RESTORE_SESSION_TITLE);
  const log = page.getByTestId("session-log");
  await expect(log).toContainText(PEER_RESTORE_DROPPED_TEXT);
  await expect(page.locator('[data-testid="session-message"]')).toHaveCount(
    Number(PEER_RESTORE_TOTAL_COUNT),
  );

  // A second client restores the checkpoint through the real inspector. The
  // first client only learns about it from the checkpoint_restored event.
  const peer = await browser.newContext();
  const peerPage = await peer.newPage();
  await login(peerPage);
  await openSessionByTitle(peerPage, PEER_RESTORE_SESSION_TITLE);
  await peerPage.getByTestId("session-inspector").click();
  const inspector = peerPage.getByTestId("task-detail");
  await expect(inspector).toHaveAttribute("aria-hidden", "false");
  const checkpointRow = inspector.locator('[data-testid="checkpoint-row"]', {
    hasText: PEER_RESTORE_CHECKPOINT_LABEL,
  });
  await expect(checkpointRow).toHaveCount(1);
  await checkpointRow.getByTestId("checkpoint-restore").click();
  const dialog = peerPage.getByTestId("checkpoint-restore-dialog");
  await expect(dialog).toBeVisible();
  await dialog.getByTestId("checkpoint-restore-confirm").click();
  await expect(log).not.toContainText(PEER_RESTORE_DROPPED_TEXT, { timeout: 20_000 });
  await peer.close();

  // The restored branch replaces the old one: only the kept prefix remains.
  await expect(log).toContainText(PEER_RESTORE_KEPT_TEXT);
  await expect(page.locator('[data-testid="session-message"]')).toHaveCount(
    Number(PEER_RESTORE_KEPT_COUNT),
  );
  expect(errors).toEqual([]);
});

test("a page fetched before a restore never merges the old branch", async ({ page }) => {
  const errors = [];
  page.on("pageerror", (error) => errors.push(String(error)));

  // Hold every session stream request: the transcript then renders only the
  // initial ListMessages page (the newest 50 messages) and keeps a page cursor
  // that is not the branch head.
  let blockStream = true;
  await page.route(/\/v1\/streams\/sessions\//, (route) => {
    if (blockStream) return route.abort();
    return route.continue();
  });

  // Answer the next ListMessages call from the server, then hold the response
  // until the restore has been applied: the page rows are computed against the
  // pre-restore branch even though they arrive afterwards.
  let releasePage;
  const pageHeld = new Promise((resolve) => {
    releasePage = resolve;
  });
  let holdNext = false;
  await page.route("**/hub.v1.HubControlService/ListMessages", async (route) => {
    if (!holdNext) return route.continue();
    holdNext = false;
    const response = await route.fetch();
    await pageHeld;
    await route.fulfill({ response });
  });

  await login(page);
  await openSessionByTitle(page, LATE_PAGE_SESSION_TITLE);
  const log = page.getByTestId("session-log");
  await expect(page.getByTestId("session-load-older")).toBeVisible({ timeout: 20_000 });

  holdNext = true;
  await page.getByTestId("session-load-older").click();
  // Wait until the held request really reached the Hub.
  await expect
    .poll(() => holdNext, { message: "the older page request should be in flight" })
    .toBe(false);

  await hubRPC(page, "/hub.v1.CheckpointService/RestoreCheckpoint", {
    workspaceId: WORKSPACE_ID,
    sessionId: LATE_PAGE_SESSION_ID,
    checkpointId: LATE_PAGE_CHECKPOINT_ID,
    createSafetySnapshot: true,
    idempotencyKey: crypto.randomUUID(),
  });

  // Let the stalled stream reconnect; the reconnect resubscribes with a
  // snapshot of the restored branch.
  blockStream = false;
  await expect(log).toContainText(LATE_PAGE_KEPT_TEXT, { timeout: 30_000 });
  await expect(page.locator('[data-testid="session-message"]')).toHaveCount(
    Number(LATE_PAGE_KEPT_COUNT),
  );

  // Deliver the page that was computed before the restore. It must be dropped:
  // its anchor message is no longer part of the restored branch.
  releasePage();
  await page.waitForTimeout(1_000);
  await expect(log).not.toContainText(LATE_PAGE_DROPPED_TEXT);
  await expect(page.locator('[data-testid="session-message"]')).toHaveCount(
    Number(LATE_PAGE_KEPT_COUNT),
  );
  expect(errors).toEqual([]);
});
