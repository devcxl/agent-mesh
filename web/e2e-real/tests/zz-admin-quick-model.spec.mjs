// One-step model setup against the real Hub and PostgreSQL.
//
// Kept in its own spec after the audit feed tests: creating and deleting catalog
// rows appends real durable audit events, which would otherwise push the seeded
// audit fixture off the first page of that earlier spec.
import { WORKSPACE_ID, expect, login, test } from "./helpers.mjs";

async function openAdminModels(page) {
  await login(page);
  await expect(page.getByTestId("tab-admin")).toBeVisible();
  await page.getByTestId("tab-admin").click();
  await expect(page.getByTestId("view-admin")).toBeVisible();
  await page.getByTestId("admin-tab-models").click();
  await expect(page.getByTestId("admin-tab-models")).toHaveAttribute("aria-selected", "true");
  await expect(page.getByTestId("admin-body")).toBeVisible();
}

function rowByText(page, testId, text) {
  return page.locator(`[data-testid="${testId}"]`, { hasText: text }).first();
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

test("quick model setup creates provider, secret, and model in one step", async ({ page }) => {
  const suffix = crypto.randomUUID().slice(0, 8);
  const modelCode = `quick-model-${suffix}`;
  const plaintext = `quick-key-${suffix}-never-rendered`;
  let providerId = "";
  let modelId = "";
  let secretId = "";

  await openAdminModels(page);
  const secretsBefore = await rpcStatus(page, "/hub.v1.VaultService/ListSecretsMetadata", {
    workspaceId: WORKSPACE_ID,
  });
  const beforeSecretIds = new Set(
    (secretsBefore.payload.secrets || []).map((item) => item.id || ""),
  );
  try {
    await page.getByTestId("model-quick-open").click();
    await expect(page.getByTestId("quick-model-dialog")).toBeVisible();
    await page.getByTestId("quick-model-provider").selectOption("custom");
    await page.getByTestId("quick-model-api-key").fill(plaintext);
    await page.getByTestId("quick-model-base-url").fill("https://example.invalid/v1");
    await page.getByTestId("quick-model-select").selectOption("__custom__");
    await page.getByTestId("quick-model-code").fill(modelCode);
    await page.getByTestId("quick-model-agent").uncheck();
    await page.getByTestId("quick-model-save").click();
    await expect(page.getByTestId("quick-model-dialog")).toBeHidden();

    // Provider and model rows exist without visiting their separate dialogs.
    await expect(rowByText(page, "provider-row", "Custom OpenAI-compatible")).toBeVisible();
    await rowByText(page, "provider-row", "Custom OpenAI-compatible").click();
    providerId = (await page.getByTestId("provider-id").innerText()).trim();
    expect(providerId).toMatch(/^[0-9a-f-]{36}$/i);

    await page.getByTestId("model-filter-models").click();
    await expect(rowByText(page, "model-row", modelCode)).toBeVisible();
    await rowByText(page, "model-row", modelCode).click();
    modelId = (await page.getByTestId("model-id").innerText()).trim();
    expect(modelId).toMatch(/^[0-9a-f-]{36}$/i);

    // The API key stays write-only and never reaches the DOM or localStorage.
    await expect(page.locator("body")).not.toContainText(plaintext);
    const storage = await page.evaluate(() => Object.values(window.localStorage).join("\n"));
    expect(storage).not.toContain(plaintext);

    const secretsAfter = await rpcStatus(page, "/hub.v1.VaultService/ListSecretsMetadata", {
      workspaceId: WORKSPACE_ID,
    });
    const created = (secretsAfter.payload.secrets || []).find(
      (item) => !beforeSecretIds.has(item.id || ""),
    );
    expect(created?.name).toContain("API Key");
    secretId = created.id;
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
    if (secretId) {
      await deleteQuietly(page, "/hub.v1.VaultService/DeleteSecret", {
        secretId,
        workspaceId: WORKSPACE_ID,
        idempotencyKey: crypto.randomUUID(),
      });
    }
  }
});
