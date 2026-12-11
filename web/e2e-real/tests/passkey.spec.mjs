// Real WebAuthn against the Hub: a Chromium virtual authenticator registers a
// credential through Settings, then signs in from the login screen after a sign
// out. The server verifies real attestations/assertions; nothing about the
// ceremony is mocked on the Hub side.
import { expect, login, OWNER_EMAIL, test } from "./helpers.mjs";

async function installVirtualAuthenticator(page) {
  const client = await page.context().newCDPSession(page);
  await client.send("WebAuthn.enable");
  const { authenticatorId } = await client.send("WebAuthn.addVirtualAuthenticator", {
    options: {
      protocol: "ctap2",
      ctap2Version: "ctap2_1",
      transport: "internal",
      hasResidentKey: true,
      hasUserVerification: true,
      isUserVerified: true,
      automaticPresenceSimulation: true,
    },
  });
  return { client, authenticatorId };
}

test("registers a passkey and uses it to sign in", async ({ page }) => {
  const { client, authenticatorId } = await installVirtualAuthenticator(page);

  await login(page);
  await page.getByTestId("tab-settings").click();
  await expect(page.getByTestId("view-settings")).toBeVisible();

  await expect(page.getByTestId("passkey-status")).toHaveAttribute("data-state", "ready");
  const label = `e2e-passkey-${crypto.randomUUID().slice(0, 8)}`;
  await page.getByTestId("passkey-label").fill(label);
  await page.getByTestId("passkey-add").click();

  const row = page.locator('[data-testid="passkey-row"]', { hasText: label });
  await expect(row).toHaveCount(1, { timeout: 20_000 });
  await expect(row.getByTestId("passkey-row-label")).toHaveText(label);
  await expect(row.getByTestId("passkey-backup")).not.toBeEmpty();

  // The virtual authenticator really stored a discoverable credential.
  const credentials = await client.send("WebAuthn.getCredentials", { authenticatorId });
  expect(credentials.credentials.length).toBe(1);

  // Sign out, then authenticate with the passkey using the account email.
  await page.getByTestId("logout-button").click();
  await expect(page.getByTestId("login-view")).toBeVisible();
  await page.getByTestId("login-email").fill(OWNER_EMAIL);
  await page.getByTestId("login-passkey").click();

  await expect(page.getByTestId("app-view")).toBeVisible({ timeout: 20_000 });
  await expect(page.getByTestId("login-view")).toBeHidden();

  // The passkey list still shows the credential against the same account.
  await page.getByTestId("tab-settings").click();
  await expect(page.locator('[data-testid="passkey-row"]', { hasText: label })).toHaveCount(1);
});
