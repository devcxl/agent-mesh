// Internationalization proof: both catalogs are live in the browser, the
// locale switcher re-renders the shell without a page reload, and tests never
// depend on copy (they select by data-testid and compare against the catalog).
import en from "../../i18n/en.js";
import zh from "../../i18n/zh-CN.js";
import { expect, login, test } from "./helpers.mjs";

// pinLocale registers an init script after the suite-wide "en" one, so it wins.
async function pinLocale(page, locale) {
  await page.addInitScript((value) => {
    try {
      window.localStorage.setItem("agentmesh.locale", value);
    } catch {
      // Ignore storage failures; the suite-wide script already ran.
    }
  }, locale);
}

// literalPattern turns a catalog template such as "{count} 个任务" into a regex
// that matches the real rendered count.
function literalPattern(template) {
  const escaped = template.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  return new RegExp(escaped.replace("\\{count\\}", "\\d+").replace(/ /g, "\\s*"));
}

test("the locale selector re-renders static copy and persists the choice", async ({ page }) => {
  let navigations = 0;
  page.on("framenavigated", (frame) => {
    if (frame === page.mainFrame()) navigations += 1;
  });

  await page.goto("/");
  await expect(page.getByTestId("login-title")).toHaveText(en["login.title"]);

  const before = navigations;
  await page.getByTestId("login-locale-select").selectOption("zh-CN");

  await expect(page.getByTestId("login-title")).toHaveText(zh["login.title"]);
  await expect(page.getByTestId("login-submit")).toHaveText(zh["login.submit"]);
  await expect(page.getByTestId("login-note")).toHaveText(zh["login.note"]);
  expect(await page.evaluate(() => document.documentElement.lang)).toBe("zh-CN");
  expect(await page.evaluate(() => localStorage.getItem("agentmesh.locale"))).toBe("zh-CN");
  expect(await page.title()).toBe(zh["app.title.signin"]);
  // Switching locale must not reload the SPA.
  expect(navigations).toBe(before);
});

test("zh-CN localizes login, tabs, board, and empty states; en restores them", async ({
  page,
}) => {
  await pinLocale(page, "zh-CN");
  await page.goto("/");

  // Login copy comes from the zh-CN catalog, not the HTML fallback.
  await expect(page.getByTestId("login-title")).toHaveText(zh["login.title"]);
  await expect(page.getByTestId("login-email")).toBeVisible();

  await login(page);

  // Tab labels and the inbox heading are Chinese in the app shell.
  await expect(page.getByTestId("tab-board")).toContainText(zh["nav.board"]);
  await expect(page.getByTestId("tab-session")).toContainText(zh["nav.sessions"]);
  await expect(page.getByTestId("inbox-heading")).toHaveText(zh["inbox.title"]);
  await expect(page.getByTestId("refresh-button")).toHaveText(zh["action.refresh"]);

  // Board counters use the Chinese plural form.
  await page.getByTestId("tab-board").click();
  await expect(page.locator('[data-testid="board-column"]')).toHaveCount(5);
  await expect(page.getByTestId("board-task-count")).toHaveText(
    literalPattern(zh["board.stats.tasks.other"]),
  );
  await expect(page.getByTestId("board-column-count")).toHaveText(
    literalPattern(zh["board.stats.columns.other"]),
  );

  // The session viewer's empty state is Chinese too.
  await page.getByTestId("tab-session").click();
  await expect(page.getByTestId("session-state")).toContainText(zh["sessions.noSelectionTitle"]);
  await expect(page.getByTestId("session-status")).toHaveText(zh["session.badge.offline"]);

  // Hidden views are localized as well (static markers apply on switch).
  await expect(page.getByTestId("login-title")).toHaveText(zh["login.title"]);

  // Switching back to English re-renders the active view without a reload.
  await page.getByTestId("locale-select").selectOption("en");
  await expect(page.getByTestId("tab-board")).toContainText(en["nav.board"]);
  await expect(page.getByTestId("session-status")).toHaveText(en["session.badge.offline"]);
  await expect(page.getByTestId("inbox-heading")).toHaveText(en["inbox.title"]);
  expect(await page.evaluate(() => document.documentElement.lang)).toBe("en");
});
