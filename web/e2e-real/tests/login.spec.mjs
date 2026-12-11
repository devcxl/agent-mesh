// Real-Hub login and auth lifecycle. Every credential and token here belongs to
// the throwaway owner that the Go harness bootstrapped in PostgreSQL.
import { expect, login, OWNER_EMAIL, test, waitForWorkspaces } from "./helpers.mjs";

test("wrong password shows an error and never enters the app", async ({ page }) => {
  await page.goto("/");
  await expect(page.getByTestId("login-view")).toBeVisible();

  await page.getByTestId("login-email").fill(OWNER_EMAIL);
  await page.getByTestId("login-password").fill("definitely-not-the-password");
  await page.getByTestId("login-submit").click();

  await expect(page.getByTestId("login-error")).toBeVisible();
  await expect(page.getByTestId("login-error")).not.toHaveText("");
  await expect(page.getByTestId("app-view")).toBeHidden();
  await expect(page.getByTestId("login-view")).toBeVisible();
});

test("the real password signs in and loads the seeded workspace", async ({ page }) => {
  await login(page);

  await expect(page.getByTestId("user-label")).not.toHaveText("");
  // Option 0 is "All workspaces"; the seeded workspace is option 1.
  await expect(page.locator('[data-testid="workspace-select"] option')).toHaveCount(2);
});

test("sign out returns to the login screen and stays signed out on reload", async ({ page }) => {
  await login(page);

  // Sign out lives in Settings in the flight-console shell.
  await page.getByTestId("tab-settings").click();
  await expect(page.getByTestId("view-settings")).toBeVisible();
  await page.getByTestId("logout-button").click();
  await expect(page.getByTestId("login-view")).toBeVisible();
  await expect(page.getByTestId("app-view")).toBeHidden();

  await page.reload();
  await expect(page.getByTestId("login-view")).toBeVisible();
  await expect(page.getByTestId("app-view")).toBeHidden();
});

test("an invalid access token is refreshed on reload", async ({ page }) => {
  await login(page);
  const refreshToken = await page.evaluate(() =>
    localStorage.getItem("agentmesh.web.refresh_token"),
  );
  expect(refreshToken).toBeTruthy();

  // Simulate an expired/invalid access token while keeping the refresh token,
  // then reload: the app must transparently refresh and still reach the board.
  await page.evaluate(() =>
    localStorage.setItem("agentmesh.web.access_token", "not-a-valid-token"),
  );
  await page.reload();
  await expect(page.getByTestId("app-view")).toBeVisible();
  await waitForWorkspaces(page);

  await page.getByTestId("tab-board").click();
  await expect(page.locator('[data-testid="board-column"]')).toHaveCount(5);

  const accessToken = await page.evaluate(() =>
    localStorage.getItem("agentmesh.web.access_token"),
  );
  expect(accessToken).toBeTruthy();
  expect(accessToken).not.toBe("not-a-valid-token");
});
