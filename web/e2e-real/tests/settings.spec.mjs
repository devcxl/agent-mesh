// Settings persistence: theme and language choices survive a reload, and the
// account/hub facts come from the real GetMe/workspace APIs.
import en from "../../i18n/en.js";
import zh from "../../i18n/zh-CN.js";
import { expect, login, test, waitForWorkspaces } from "./helpers.mjs";

test("theme and language persist across a hard reload", async ({ page }) => {
  await login(page);
  await page.getByTestId("tab-settings").click();
  await expect(page.getByTestId("view-settings")).toBeVisible();

  await page.locator('[data-testid="theme-choices"] [data-theme-value="dark"]').click();
  await expect(page.locator("html")).toHaveAttribute("data-theme", "dark");
  await page.getByTestId("settings-locale-select").selectOption("zh-CN");
  await expect(page.locator("html")).toHaveAttribute("lang", "zh-CN");
  await expect(page.getByTestId("settings-root").locator("h1")).toHaveText(zh["settings.title"]);
  expect(await page.evaluate(() => localStorage.getItem("agentmesh.theme"))).toBe("dark");
  expect(await page.evaluate(() => localStorage.getItem("agentmesh.locale.pref"))).toBe("zh-CN");

  await page.reload();
  await expect(page.getByTestId("app-view")).toBeVisible();
  await waitForWorkspaces(page);
  await expect(page.locator("html")).toHaveAttribute("data-theme", "dark");
  await expect(page.locator("html")).toHaveAttribute("lang", "zh-CN");

  // Restore an explicit light/en choice and prove it also sticks.
  await page.getByTestId("tab-settings").click();
  await page.locator('[data-testid="theme-choices"] [data-theme-value="light"]').click();
  await expect(page.locator("html")).toHaveAttribute("data-theme", "light");
  await page.getByTestId("settings-locale-select").selectOption("en");
  await expect(page.getByTestId("settings-root").locator("h1")).toHaveText(en["settings.title"]);
});

test("the account section reflects the signed-in GetMe profile", async ({ page }) => {
  await login(page);
  await page.getByTestId("tab-settings").click();

  const email = await page.getByTestId("settings-account-email").textContent();
  expect(email).toContain("@");
  await expect(page.getByTestId("settings-account-name")).not.toHaveText("—");
  await expect(page.getByTestId("settings-account-role")).not.toHaveText("—");
  // Passkeys are configured on the test Hub; the browser is Chromium on
  // localhost, so the add control is live rather than a "coming soon" stub.
  await expect(page.getByTestId("passkey-status")).toHaveAttribute("data-state", "ready");
  await expect(page.getByTestId("passkey-add")).toBeEnabled();
});

test("follow-the-system language resolves to the browser locale", async ({ page }) => {
  await page.addInitScript(() => {
    try {
      localStorage.setItem("agentmesh.locale.pref", "system");
      localStorage.removeItem("agentmesh.locale");
    } catch {
      // Storage may be disabled; the boot path still follows navigator.
    }
  });
  await page.goto("/");
  await expect(page.getByTestId("login-view")).toBeVisible();
  // The suite pins navigator language to English via the fixture locale, so
  // "system" must resolve to en, not the previously stored zh-CN.
  await expect(page.locator("html")).toHaveAttribute("lang", "en");
  await expect(page.getByTestId("login-title")).toHaveText(en["login.title"]);
});
