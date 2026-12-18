// Admin catalog Phase A remainder against the real Hub and PostgreSQL.
//
// Covers the model provider/model catalog, vault secret metadata plus a
// write-only workspace secret, and generic notification channels. Every read
// and write goes through the public ConnectRPC surfaces; nothing is mocked.
//
// Safety: the specs create uniquely named rows and delete them again. The
// seeded provider/model/secret/channel are only read. The workspace-admin spec
// proves the non-system-admin boundary: workspace secrets are allowed, catalog
// writes and global secrets are rejected by the Hub with 403.
import en from "../../i18n/en.js";
import {
  HUB_URL,
  WORKSPACE_ADMIN_EMAIL,
  WORKSPACE_ADMIN_PASSWORD,
  WORKSPACE_ID,
  expect,
  login,
  loginAs,
  test,
} from "./helpers.mjs";

async function openAdmin(page) {
  await login(page);
  await expect(page.getByTestId("tab-admin")).toBeVisible();
  await page.getByTestId("tab-admin").click();
  await expect(page.getByTestId("view-admin")).toBeVisible();
  await expect(page.getByTestId("admin-body")).toBeVisible();
}

async function openSection(page, section) {
  await page.getByTestId(`admin-tab-${section}`).click();
  await expect(page.getByTestId(`admin-tab-${section}`)).toHaveAttribute("aria-selected", "true");
  await expect(page.getByTestId("admin-body")).toBeVisible();
}

function rowByText(page, testId, text) {
  return page.locator(`[data-testid="${testId}"]`, { hasText: text }).first();
}

async function sessionFor(browser, email, password) {
  const context = await browser.newContext({ baseURL: HUB_URL });
  await context.addInitScript(() => {
    try {
      window.localStorage.setItem("agentmesh.locale", "en");
    } catch {
      // Ignore opaque-origin storage failures.
    }
  });
  const page = await context.newPage();
  await loginAs(page, email, password);
  return { context, page };
}

async function rpcStatus(page, path, body, workspaceId = WORKSPACE_ID) {
  return page.evaluate(
    async ({ path, body, workspaceId }) => {
      const token = localStorage.getItem("agentmesh.web.access_token");
      const response = await fetch(path, {
        method: "POST",
        headers: {
          "Content-Type": "application/json",
          "Connect-Protocol-Version": "1",
          Accept: "application/json",
          Authorization: `Bearer ${token}`,
          "X-Workspace-Id": workspaceId,
        },
        body: JSON.stringify(body || {}),
      });
      const text = await response.text();
      let payload = {};
      if (text) {
        try {
          payload = JSON.parse(text);
        } catch {
          payload = { raw: text.slice(0, 200) };
        }
      }
      return { status: response.status, payload };
    },
    { path, body, workspaceId },
  );
}

async function deleteQuietly(page, path, body, workspaceId = WORKSPACE_ID) {
  await rpcStatus(page, path, body, workspaceId).catch(() => {});
}

test("admin catalog lists the seeded providers, models, secrets, and channels", async ({ page }) => {
  await openAdmin(page);
  await openSection(page, "models");

  await expect(page.getByTestId("model-filter-providers")).toHaveAttribute("aria-pressed", "true");
  await expect(page.getByTestId("provider-row").first()).toBeVisible();
  await expect(rowByText(page, "provider-row", "e2e-provider-")).toBeVisible();
  await expect(rowByText(page, "provider-row", "e2e-secret-provider-")).toBeVisible();

  await page.getByTestId("model-filter-models").click();
  await expect(page.getByTestId("model-filter-models")).toHaveAttribute("aria-pressed", "true");
  await expect(rowByText(page, "model-row", "E2E Model")).toBeVisible();

  await openSection(page, "secrets");
  // The seeded global secret is the only secret in the fixtures.
  await page.getByTestId("secret-filter-global").click();
  await expect(rowByText(page, "secret-row", "e2e-global-secret-")).toBeVisible();

  await openSection(page, "notifications");
  await expect(rowByText(page, "channel-row", "e2e-notify")).toBeVisible();
});

test("provider and model create, update, and delete persist through the Hub", async ({ page }) => {
  const suffix = crypto.randomUUID().slice(0, 8);
  const providerName = `web-ui-provider-${suffix}`;
  const providerName2 = `${providerName}-v2`;
  const modelCode = `web-ui-model-${suffix}`;
  const modelDisplay = `Web UI Model ${suffix}`;
  const modelDisplay2 = `${modelDisplay} v2`;
  let providerId = "";
  let modelId = "";

  await openAdmin(page);
  await openSection(page, "models");
  try {
    await page.getByTestId("admin-primary-action").click();
    await expect(page.getByTestId("provider-dialog")).toBeVisible();
    await page.getByTestId("provider-type").selectOption("openai_compatible");
    await page.getByTestId("provider-name").fill(providerName);
    await page.getByTestId("provider-base-url").fill("https://example.invalid/v1");
    await page.getByTestId("provider-headers").fill('{"x-e2e":"1"}');
    await page.getByTestId("provider-save").click();
    await expect(page.getByTestId("provider-dialog")).toBeHidden();

    await rowByText(page, "provider-row", providerName).click();
    providerId = (await page.getByTestId("provider-id").innerText()).trim();
    expect(providerId).toMatch(/^[0-9a-f-]{36}$/i);
    await expect(page.getByTestId("provider-base-url-value")).toContainText(
      "https://example.invalid/v1",
    );

    // Edit through the dialog: rename and change the base URL.
    await page.getByTestId("provider-edit").click();
    await expect(page.getByTestId("provider-dialog")).toBeVisible();
    await page.getByTestId("provider-name").fill(providerName2);
    await page.getByTestId("provider-base-url").fill("https://example.invalid/v2");
    await page.getByTestId("provider-headers").fill('{"x-e2e":"2"}');
    await page.getByTestId("provider-save").click();
    await expect(page.getByTestId("provider-dialog")).toBeHidden();
    await expect(rowByText(page, "provider-row", providerName2)).toBeVisible();

    // Create a model bound to the new provider.
    await page.getByTestId("model-filter-models").click();
    await page.getByTestId("admin-primary-action").click();
    await expect(page.getByTestId("model-dialog")).toBeVisible();
    await page.getByTestId("model-provider").selectOption(providerId);
    await page.getByTestId("model-code").fill(modelCode);
    await page.getByTestId("model-display").fill(modelDisplay);
    await page.getByTestId("model-context").fill("128000");
    await page.getByTestId("model-max-output").fill("8192");
    await page.getByTestId("model-capabilities").fill('{"tools":true}');
    await page.getByTestId("model-price-input").fill("12.500000");
    await page.getByTestId("model-price-output").fill("37.250000");
    await page.getByTestId("model-price-cache-read").fill("1.250000");
    await page.getByTestId("model-price-cache-write").fill("2.500000");
    await page.getByTestId("model-save").click();
    await expect(page.getByTestId("model-dialog")).toBeHidden();

    await rowByText(page, "model-row", modelDisplay).click();
    modelId = (await page.getByTestId("model-id").innerText()).trim();
    expect(modelId).toMatch(/^[0-9a-f-]{36}$/i);
    await expect(page.getByTestId("model-pricing-value")).toContainText("12.500000");

    // Invalid fixed-point USD is rejected client-side with inline copy.
    await page.getByTestId("model-edit").click();
    await page.getByTestId("model-price-input").fill("12.1234567");
    await page.getByTestId("model-save").click();
    await expect(page.getByTestId("model-error")).toContainText(en["admin.models.priceInvalid"]);
    await page.getByTestId("model-price-input").fill("12.500000");
    await page.getByTestId("model-display").fill(modelDisplay2);
    await page.getByTestId("model-save").click();
    await expect(page.getByTestId("model-dialog")).toBeHidden();
    await expect(rowByText(page, "model-row", modelDisplay2)).toBeVisible();

    // Delete the model, then the provider.
    await rowByText(page, "model-row", modelDisplay2).click();
    await page.getByTestId("model-delete").click();
    await expect(page.getByTestId("model-delete-dialog")).toBeVisible();
    await page.getByTestId("confirm-accept").click();
    await expect(page.getByTestId("model-delete-dialog")).toBeHidden();
    await expect(rowByText(page, "model-row", modelDisplay2)).toHaveCount(0);

    await page.getByTestId("model-filter-providers").click();
    await rowByText(page, "provider-row", providerName2).click();
    await page.getByTestId("provider-delete").click();
    await expect(page.getByTestId("provider-delete-dialog")).toBeVisible();
    await page.getByTestId("confirm-accept").click();
    await expect(page.getByTestId("provider-delete-dialog")).toBeHidden();
    await expect(rowByText(page, "provider-row", providerName2)).toHaveCount(0);
  } finally {
    if (modelId) {
      await deleteQuietly(page, "/hub.v1.VaultService/DeleteModel", {
        id: modelId,
        idempotencyKey: crypto.randomUUID(),
      });
    }
    if (providerId) {
      await deleteQuietly(page, "/hub.v1.VaultService/DeleteModelProvider", {
        id: providerId,
        idempotencyKey: crypto.randomUUID(),
      });
    }
  }
});

test("a workspace secret is write-only, then deleted with a dependent warning", async ({ page }) => {
  const suffix = crypto.randomUUID().slice(0, 8);
  const secretName = `web-ui-secret-${suffix}`;
  const plaintext = `plaintext-${suffix}-never-rendered`;
  let secretId = "";

  await openAdmin(page);
  await openSection(page, "secrets");
  await page.getByTestId("secret-filter-workspace").click();
  try {
    await page.getByTestId("admin-primary-action").click();
    await expect(page.getByTestId("secret-dialog")).toBeVisible();
    await page.getByTestId("secret-scope").selectOption("workspace");
    await page.getByTestId("secret-name").fill(secretName);
    await page.getByTestId("secret-type").selectOption("api_key");
    await page.getByTestId("secret-plaintext").fill(plaintext);
    await page.getByTestId("secret-save").click();
    await expect(page.getByTestId("secret-dialog")).toBeHidden();

    const row = rowByText(page, "secret-row", secretName);
    await expect(row).toBeVisible();

    // The write-only plaintext is gone from the DOM and never persisted.
    await expect(page.locator("body")).not.toContainText(plaintext);
    const storage = await page.evaluate(() => Object.values(window.localStorage).join("\n"));
    expect(storage).not.toContain(plaintext);

    await row.click();
    secretId = (await page.getByTestId("secret-id").innerText()).trim();
    expect(secretId).toMatch(/^[0-9a-f-]{36}$/i);
    await expect(page.getByTestId("secret-key-version")).toBeVisible();

    await page.getByTestId("secret-delete").click();
    const dialog = page.getByTestId("secret-delete-dialog");
    await expect(dialog).toBeVisible();
    await expect(dialog).toContainText("model providers");
    await expect(dialog).toContainText("notification channels");
    await page.getByTestId("confirm-accept").click();
    await expect(dialog).toBeHidden();
    await expect(rowByText(page, "secret-row", secretName)).toHaveCount(0);
  } finally {
    if (secretId) {
      await deleteQuietly(page, "/hub.v1.VaultService/DeleteSecret", {
        secretId,
        workspaceId: WORKSPACE_ID,
        idempotencyKey: crypto.randomUUID(),
      });
    }
  }
});

test("a notification channel is created, tested, and deleted", async ({ page }) => {
  const suffix = crypto.randomUUID().slice(0, 8);
  const channelName = `web-ui-channel-${suffix}`;
  let channelId = "";

  await openAdmin(page);
  await openSection(page, "notifications");
  try {
    await page.getByTestId("admin-primary-action").click();
    await expect(page.getByTestId("channel-dialog")).toBeVisible();
    await page.getByTestId("channel-scope").selectOption("workspace");
    await page.getByTestId("channel-type").selectOption("webhook");
    await page.getByTestId("channel-name").fill(channelName);
    // testhub's e2eNotifier simulates delivery and fails deterministically for
    // fail.invalid hosts, so the test proves the error path without network I/O.
    await page.getByTestId("channel-config").fill('{"url":"https://fail.invalid/hook"}');
    await page.getByTestId("channel-save").click();
    await expect(page.getByTestId("channel-dialog")).toBeHidden();

    const row = rowByText(page, "channel-row", channelName);
    await expect(row).toBeVisible();
    await row.click();
    channelId = (await page.getByTestId("channel-id").innerText()).trim();
    expect(channelId).toMatch(/^[0-9a-f-]{36}$/i);
    await expect(page.getByTestId("channel-config-value")).toContainText("fail.invalid");

    await page.getByTestId("channel-test-title").fill("Web UI E2E test");
    await page.getByTestId("channel-test-body").fill("Delivery should be rejected");
    await page.getByTestId("channel-test").click();
    const result = page.getByTestId("channel-test-result");
    await expect(result).toBeVisible();
    await expect(result).toContainText(en["admin.notifications.test.failed"]);

    await page.getByTestId("channel-delete").click();
    const dialog = page.getByTestId("channel-delete-dialog");
    await expect(dialog).toBeVisible();
    await page.getByTestId("confirm-accept").click();
    await expect(dialog).toBeHidden();
    await expect(rowByText(page, "channel-row", channelName)).toHaveCount(0);
  } finally {
    if (channelId) {
      await deleteQuietly(page, "/auth.v1.NotificationChannelService/DeleteNotificationChannel", {
        channelId,
        idempotencyKey: crypto.randomUUID(),
      });
    }
  }
});

test("a workspace admin manages workspace scopes but cannot write the global catalog", async ({
  browser,
  page,
}) => {
  await login(page);
  const admin = await sessionFor(browser, WORKSPACE_ADMIN_EMAIL, WORKSPACE_ADMIN_PASSWORD);
  const secretName = `wsadmin-secret-${crypto.randomUUID().slice(0, 8)}`;
  const wsProviderName = `wsadmin-provider-${crypto.randomUUID().slice(0, 8)}`;
  let secretId = "";
  let wsProviderId = "";
  try {
    const adminPage = admin.page;
    await expect(adminPage.getByTestId("tab-admin")).toBeVisible();
    await adminPage.getByTestId("tab-admin").click();
    await expect(adminPage.getByTestId("admin-body")).toBeVisible();

    // Workspace admins can create workspace providers, while global providers remain read-only.
    await adminPage.getByTestId("admin-tab-models").click();
    await expect(adminPage.getByTestId("admin-primary-action")).toBeVisible();
    await rowByText(adminPage, "provider-row", "e2e-provider-").click();
    await expect(adminPage.getByText(en["admin.models.readonly"])).toBeVisible();
    await expect(adminPage.getByTestId("provider-edit")).toHaveCount(0);

    // Global writes are still rejected by the Hub with 403.
    const globalProviderWrite = await rpcStatus(
      adminPage,
      "/hub.v1.VaultService/UpsertModelProvider",
      {
        name: `wsadmin-global-provider-${crypto.randomUUID().slice(0, 8)}`,
        providerType: "MODEL_PROVIDER_TYPE_OPENAI_COMPATIBLE",
        baseUrl: "https://example.invalid",
        isEnabled: true,
        idempotencyKey: crypto.randomUUID(),
      },
    );
    expect(globalProviderWrite.status).toBe(403);

    // Workspace-scoped provider writes are allowed for a workspace admin.
    const wsProviderWrite = await rpcStatus(
      adminPage,
      "/hub.v1.VaultService/UpsertModelProvider",
      {
        workspaceId: WORKSPACE_ID,
        name: wsProviderName,
        providerType: "MODEL_PROVIDER_TYPE_OPENAI_COMPATIBLE",
        baseUrl: "https://example.invalid",
        isEnabled: true,
        idempotencyKey: crypto.randomUUID(),
      },
    );
    expect(wsProviderWrite.status).toBe(200);
    wsProviderId = wsProviderWrite.payload.provider?.id || "";

    const globalSecret = await rpcStatus(adminPage, "/hub.v1.VaultService/CreateSecret", {
      name: `wsadmin-global-${crypto.randomUUID().slice(0, 8)}`,
      secretType: "SECRET_TYPE_API_KEY",
      plaintextValue: "should-not-be-stored",
      idempotencyKey: crypto.randomUUID(),
    });
    expect(globalSecret.status).toBe(403);

    // Workspace secrets are allowed for a workspace admin.
    const created = await rpcStatus(adminPage, "/hub.v1.VaultService/CreateSecret", {
      workspaceId: WORKSPACE_ID,
      name: secretName,
      secretType: "SECRET_TYPE_API_KEY",
      plaintextValue: `wsadmin-${crypto.randomUUID()}`,
      idempotencyKey: crypto.randomUUID(),
    });
    expect(created.status).toBe(200);
    secretId = created.payload.secret?.id || "";

    await adminPage.getByTestId("admin-tab-secrets").click();
    await expect(adminPage.getByTestId("secret-filter-workspace")).toHaveAttribute(
      "aria-pressed",
      "true",
    );
    await expect(adminPage.getByTestId("admin-primary-action")).toBeVisible();
    await adminPage.getByTestId("admin-refresh").click();
    await expect(rowByText(adminPage, "secret-row", secretName)).toBeVisible();
    // Global secrets stay hidden from a non-system admin.
    await expect(adminPage.getByTestId("secret-filter-global")).toHaveCount(0);

    await adminPage.getByTestId("admin-tab-notifications").click();
    await expect(adminPage.getByTestId("admin-primary-action")).toBeVisible();
  } finally {
    if (wsProviderId) {
      await deleteQuietly(admin.page, "/hub.v1.VaultService/DeleteModelProvider", {
        id: wsProviderId,
        workspaceId: WORKSPACE_ID,
        idempotencyKey: crypto.randomUUID(),
      });
    }
    if (secretId) {
      await deleteQuietly(admin.page, "/hub.v1.VaultService/DeleteSecret", {
        secretId,
        workspaceId: WORKSPACE_ID,
        idempotencyKey: crypto.randomUUID(),
      });
    }
    await admin.context.close();
  }
});
