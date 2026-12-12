// Multi-turn composer against the real Hub: text follow-up, attachment upload
// through the session composer, persistence across reloads, busy-state
// enforcement, and terminal CloseSession. No Hub RPC or SSE payload is mocked;
// the only fixtures are the seeded waiting_input/active sessions.
import en from "../../i18n/en.js";
import {
  ACTIVE_SESSION_TITLE,
  expect,
  hubRPC,
  login,
  MULTITURN_ASSISTANT_TEXT,
  MULTITURN_ATTACH_SESSION_TITLE,
  MULTITURN_CLOSE_SESSION_TITLE,
  MULTITURN_SESSION_TITLE,
  MULTITURN_SSE_SESSION_ID,
  MULTITURN_SSE_SESSION_TITLE,
  MULTITURN_USER_TEXT,
  test,
  waitForWorkspaces,
  WORKSPACE_ID,
} from "./helpers.mjs";

const PNG_BASE64 =
  "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==";

function pngFixture(name) {
  return {
    name,
    mimeType: "image/png",
    buffer: Buffer.from(PNG_BASE64, "base64"),
  };
}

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

async function reopenAfterReload(page, title) {
  await page.reload();
  await expect(page.getByTestId("app-view")).toBeVisible();
  await waitForWorkspaces(page);
  await openSessionByTitle(page, title);
}

function userMessage(page, text) {
  return page.locator('[data-testid="session-message"][data-role="user"]', { hasText: text });
}

test("seeded waiting_input session enables the composer and renders both roles", async ({ page }) => {
  await login(page);
  await openSessionByTitle(page, MULTITURN_SESSION_TITLE);

  await expect(page.getByTestId("session-status")).toHaveText(
    en["enum.session_status_waiting_input"],
  );
  await expect(page.getByTestId("composer-textarea")).toBeEnabled();
  await expect(page.getByTestId("session-log")).toContainText(MULTITURN_USER_TEXT);
  await expect(page.getByTestId("session-log")).toContainText(MULTITURN_ASSISTANT_TEXT);
  // The seeded user branch must already render on the user side.
  await expect(userMessage(page, MULTITURN_USER_TEXT)).toHaveCount(1);
});

test("a text follow-up is sent once, persists, and leaves the session waiting", async ({ page }) => {
  await login(page);
  await openSessionByTitle(page, MULTITURN_SESSION_TITLE);
  await expect(page.getByTestId("composer-textarea")).toBeEnabled();

  const text = `browser follow-up ${crypto.randomUUID().slice(0, 8)}`;
  await page.getByTestId("composer-textarea").fill(text);
  await expect(page.getByTestId("composer-send")).toBeEnabled();
  await page.getByTestId("composer-send").click();

  // Optimistic insert + SSE/RPC reconciliation must leave exactly one message.
  await expect(userMessage(page, text)).toHaveCount(1);
  await expect(page.getByTestId("composer-textarea")).toHaveValue("");
  await expect(page.getByTestId("composer-hint")).toHaveText(en["session.composer.waiting"]);
  await expect(page.getByTestId("session-status")).toHaveText(
    en["enum.session_status_waiting_input"],
  );

  await reopenAfterReload(page, MULTITURN_SESSION_TITLE);
  await expect(userMessage(page, text)).toHaveCount(1);
  await expect(page.getByTestId("session-status")).toHaveText(
    en["enum.session_status_waiting_input"],
  );

  // No node consumes the turn in this suite, so pending_turn_at stays set. The
  // reloaded client enables the composer from status alone; the Hub must reject
  // the stale send and the UI must surface that error instead of dropping it.
  await expect(page.getByTestId("composer-textarea")).toBeEnabled();
  await page.getByTestId("composer-textarea").fill("stale pending turn");
  await page.getByTestId("composer-send").click();
  await expect(page.getByTestId("composer-status")).toHaveAttribute("data-tone", "error");
  await expect(page.getByTestId("composer-status")).not.toHaveText("");
  await expect(userMessage(page, text)).toHaveCount(1);
});

test("an image attachment is uploaded, attached, sent, and persisted", async ({ page }) => {
  await login(page);
  await openSessionByTitle(page, MULTITURN_ATTACH_SESSION_TITLE);

  const pngName = `composer-${crypto.randomUUID().slice(0, 8)}.png`;
  await page.getByTestId("composer-file-input").setInputFiles(pngFixture(pngName));

  const chip = page.getByTestId("composer-attachment");
  await expect(chip).toHaveCount(1, { timeout: 20_000 });
  await expect(page.getByTestId("composer-attachment-name")).toHaveText(pngName);
  await expect(page.getByTestId("composer-attachment-size")).toContainText("B");

  const text = `attachment follow-up ${crypto.randomUUID().slice(0, 8)}`;
  await expect(page.getByTestId("composer-textarea")).toBeEnabled();
  await page.getByTestId("composer-textarea").fill(text);
  await page.getByTestId("composer-send").click();

  const sent = userMessage(page, text);
  await expect(sent).toHaveCount(1);
  const attachmentBlock = sent.locator('[data-testid="session-block"][data-block-type="attachment"]');
  await expect(attachmentBlock).toHaveCount(1);
  await expect(attachmentBlock).toHaveAttribute("data-filename", pngName);
  await expect(attachmentBlock).toContainText(pngName);
  await expect(attachmentBlock).toContainText("image/png");

  await reopenAfterReload(page, MULTITURN_ATTACH_SESSION_TITLE);
  const persisted = userMessage(page, text);
  await expect(persisted).toHaveCount(1);
  const persistedBlock = persisted.locator(
    '[data-testid="session-block"][data-block-type="attachment"]',
  );
  await expect(persistedBlock).toHaveAttribute("data-filename", pngName);
  await expect(persistedBlock).toContainText("image/png");
});

test("a user delta from another client renders on the user side", async ({ page }) => {
  await login(page);
  await openSessionByTitle(page, MULTITURN_SSE_SESSION_TITLE);
  await expect(page.getByTestId("composer-textarea")).toBeEnabled();
  await expect(page.getByTestId("session-status")).toHaveAttribute("data-state", "live");

  // No optimistic local append exists here: the SSE delta itself must carry
  // MESSAGE_ROLE_USER for the handler to create the right message.
  const text = `sse role follow-up ${crypto.randomUUID().slice(0, 8)}`;
  await hubRPC(page, "/hub.v1.HubControlService/AppendUserMessage", {
    workspaceId: WORKSPACE_ID,
    sessionId: MULTITURN_SSE_SESSION_ID,
    idempotencyKey: crypto.randomUUID(),
    blocks: [{ blockType: "BLOCK_TYPE_TEXT", content: text }],
  });

  const rendered = userMessage(page, text);
  await expect(rendered).toHaveCount(1);
  await expect(rendered).toHaveAttribute("data-role", "user");

  await reopenAfterReload(page, MULTITURN_SSE_SESSION_TITLE);
  await expect(userMessage(page, text)).toHaveCount(1);
});

test("closing an idle session requires confirmation and ends it", async ({ page }) => {
  await login(page);
  await openSessionByTitle(page, MULTITURN_CLOSE_SESSION_TITLE);
  await expect(page.getByTestId("composer-textarea")).toBeEnabled();
  await expect(page.getByTestId("session-close")).toBeVisible();

  page.once("dialog", (dialog) => dialog.accept());
  await page.getByTestId("session-close").click();

  await expect(page.getByTestId("session-status")).toHaveText(
    en["enum.session_status_completed"],
  );
  await expect(page.getByTestId("composer-textarea")).toBeDisabled();
  await expect(page.getByTestId("composer-hint")).toHaveText(
    en["session.composer.disabled.terminal"],
  );
  await expect(page.getByTestId("session-close")).toBeHidden();
});

test("a running session keeps the composer disabled and explains why", async ({ page }) => {
  await login(page);
  await openSessionByTitle(page, ACTIVE_SESSION_TITLE);

  await expect(page.getByTestId("session-status")).toHaveText(en["enum.session_status_active"]);
  await expect(page.getByTestId("composer-textarea")).toBeDisabled();
  await expect(page.getByTestId("composer-hint")).toHaveText(
    en["session.composer.disabled.active"],
  );
  await expect(page.getByTestId("composer-send")).toBeDisabled();
  await expect(page.getByTestId("session-close")).toBeHidden();
});
