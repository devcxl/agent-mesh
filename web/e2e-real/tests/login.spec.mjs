// Real-Hub login and auth lifecycle. Every credential and token here belongs to
// the throwaway owner that the Go harness bootstrapped in PostgreSQL.
import { expect, test } from "@playwright/test";

import { login, OWNER_EMAIL, waitForWorkspaces } from "./helpers.mjs";

test("wrong password shows an error and never enters the app", async ({ page }) => {
  await page.goto("/");
  await expect(page.locator("#login-view")).toBeVisible();

  await page.fill("#login-email", OWNER_EMAIL);
  await page.fill("#login-password", "definitely-not-the-password");
  await page.click("#login-submit");

  await expect(page.locator("#login-error")).toBeVisible();
  await expect(page.locator("#login-error")).not.toHaveText("");
  await expect(page.locator("#app-view")).toBeHidden();
  await expect(page.locator("#login-view")).toBeVisible();
});

test("the real password signs in and loads the seeded workspace", async ({ page }) => {
  await login(page);

  await expect(page.locator("#user-label")).not.toHaveText("");
  // Option 0 is "All workspaces"; the seeded workspace is option 1.
  await expect(page.locator("#workspace-select option")).toHaveCount(2);
});

test("sign out returns to the login screen and stays signed out on reload", async ({ page }) => {
  await login(page);

  await page.click("#logout-btn");
  await expect(page.locator("#login-view")).toBeVisible();
  await expect(page.locator("#app-view")).toBeHidden();

  await page.reload();
  await expect(page.locator("#login-view")).toBeVisible();
  await expect(page.locator("#app-view")).toBeHidden();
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
  await expect(page.locator("#app-view")).toBeVisible();
  await waitForWorkspaces(page);

  await page.click("#tab-board");
  await expect(page.locator(".board-column")).toHaveCount(5);

  const accessToken = await page.evaluate(() =>
    localStorage.getItem("agentmesh.web.access_token"),
  );
  expect(accessToken).toBeTruthy();
  expect(accessToken).not.toBe("not-a-valid-token");
});
