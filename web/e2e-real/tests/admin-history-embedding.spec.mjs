// Admin history and embedding surfaces (issue #141) against the real Hub and
// PostgreSQL: durable notification delivery attempts, the expanded audit feed,
// closed usage-period snapshots, and memory embedding status/search mode with
// the bounded re-embed batch.
//
// Every assertion reads real rows through the public ConnectRPC surfaces. The
// delivery projection never carries channel config/endpoints/secrets, the audit
// payload is redacted, and the usage snapshot is an immutable row, so the live
// summary and the historical summary can be told apart.
import en from "../../i18n/en.js";
import {
  AUDIT_CATALOG_EVENT_ID,
  AUDIT_DEVICE_EVENT_ID,
  AUDIT_DURABLE_TOKEN,
  AUDIT_MEMBER_EVENT_ID,
  AUDIT_MEMORY_EVENT_ID,
  AUDIT_MEMORY_RESOURCE_ID,
  AUDIT_NOTIFICATION_EVENT_ID,
  AUDIT_SECRET_EVENT_ID,
  AUDIT_WORKSPACE_EVENT_ID,
  DELIVERY_CHANNEL_ID,
  DELIVERY_CONFIG_URL,
  DELIVERY_DEAD_LETTER_ID,
  DELIVERY_DELIVERED_ID,
  DELIVERY_ERROR_MARKER,
  DELIVERY_FAILED_ID,
  HUB_URL,
  MEMORY_EMBEDDING_ERROR,
  MEMORY_FAILED_ID,
  SECOND_MEMBER_EMAIL,
  SECOND_MEMBER_PASSWORD,
  USAGE_SNAPSHOT_COUNT,
  USAGE_SNAPSHOT_END,
  USAGE_SNAPSHOT_ID,
  USAGE_SNAPSHOT_START,
  USAGE_SNAPSHOT_TOTAL,
  VIEWER_EMAIL,
  VIEWER_PASSWORD,
  WORKSPACE_ADMIN_EMAIL,
  WORKSPACE_ADMIN_PASSWORD,
  WORKSPACE_ID,
  expect,
  login,
  loginAs,
  test,
} from "./helpers.mjs";

const ADMIN_TAB = "tab-admin";

async function openAdmin(page) {
  await login(page);
  await expect(page.getByTestId(ADMIN_TAB)).toBeVisible();
  await page.getByTestId(ADMIN_TAB).click();
  await expect(page.getByTestId("view-admin")).toBeVisible();
  await expect(page.getByTestId("admin-body")).toBeVisible();
}

async function openSection(page, section) {
  await page.getByTestId(`admin-tab-${section}`).click();
  await expect(page.getByTestId(`admin-tab-${section}`)).toHaveAttribute("aria-selected", "true");
}

function deliveryRow(page, id) {
  return page.locator(`[data-testid="delivery-row"][data-id="${id}"]`);
}

function auditRow(page, id) {
  return page.locator(`[data-testid="audit-row"][data-id="${id}"]`);
}

function memoryRow(page, id) {
  return page.locator(`[data-testid="memory-row"][data-id="${id}"]`);
}

async function rpcStatus(page, path, body, headerWorkspaceId = WORKSPACE_ID) {
  return page.evaluate(
    async ({ path, body, workspaceId }) => {
      const token = localStorage.getItem("agentmesh.web.access_token");
      const headers = {
        "Content-Type": "application/json",
        "Connect-Protocol-Version": "1",
        Accept: "application/json",
        Authorization: `Bearer ${token}`,
      };
      if (workspaceId) headers["X-Workspace-Id"] = workspaceId;
      const response = await fetch(path, {
        method: "POST",
        headers,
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
    { path, body, workspaceId: headerWorkspaceId },
  );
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

function utcDate(value) {
  return new Date(value).toISOString().slice(0, 10);
}

test("delivery history lists durable attempts, filters, paginates, and hides config", async ({
  page,
}) => {
  await openAdmin(page);

  const listResponse = page.waitForResponse(
    (response) =>
      response.url().includes("/admin.v1.AdminService/ListNotificationDeliveries") &&
      response.request().method() === "POST",
  );
  await openSection(page, "deliveries");
  const response = await listResponse;
  expect(response.status()).toBe(200);
  const body = await response.text();
  // The transport projection must never carry channel config or endpoints.
  expect(body).not.toContain(DELIVERY_CONFIG_URL);
  expect(body).not.toContain("fail.invalid");
  expect(body).not.toMatch(/sk-[A-Za-z0-9]{10,}/);

  // Featured rows from the seeds: delivered, failed, and a deleted channel.
  await expect(deliveryRow(page, DELIVERY_DELIVERED_ID)).toBeVisible();
  await expect(deliveryRow(page, DELIVERY_FAILED_ID)).toBeVisible();
  await expect(deliveryRow(page, DELIVERY_DEAD_LETTER_ID)).toBeVisible();
  await expect(
    deliveryRow(page, DELIVERY_DELIVERED_ID).locator('[data-testid="delivery-status"]'),
  ).toHaveText(en["admin.deliveries.status.delivered"]);
  await expect(
    deliveryRow(page, DELIVERY_FAILED_ID).locator('[data-testid="delivery-status"]'),
  ).toHaveText(en["admin.deliveries.status.failed"]);
  await expect(
    deliveryRow(page, DELIVERY_DEAD_LETTER_ID).locator('[data-testid="delivery-status"]'),
  ).toHaveText(en["admin.deliveries.status.dead_letter"]);
  await expect(deliveryRow(page, DELIVERY_DEAD_LETTER_ID)).toContainText("e2e-deleted-channel");
  await expect(page.getByTestId("admin-count")).toContainText(/deliver/);

  // Failed attempt detail: redacted error + HTTP status, never config.
  await deliveryRow(page, DELIVERY_FAILED_ID).click();
  await expect(page.getByTestId("delivery-detail-error")).toHaveText(DELIVERY_ERROR_MARKER);
  await expect(page.getByTestId("delivery-detail-http")).toHaveText("502");
  await expect(page.getByTestId("delivery-detail-attempt")).toHaveText("2");
  await expect(page.getByTestId("delivery-detail-recipient")).toContainText("e2e-notify");
  const detailText = await page.getByTestId("admin-detail").innerText();
  expect(detailText).not.toContain(DELIVERY_CONFIG_URL);
  expect(detailText).not.toMatch(/sk-[A-Za-z0-9]{10,}/);

  // Channel filter: the seeded channel owns 14 rows, so it paginates.
  const channelSelect = page.getByTestId("delivery-channel");
  await channelSelect.selectOption(DELIVERY_CHANNEL_ID);
  await expect(page.getByTestId("delivery-page")).toHaveText(/^1–10 of \d+$/);
  await expect(page.getByTestId("delivery-prev")).toBeDisabled();
  await page.getByTestId("delivery-next").click();
  await expect(page.getByTestId("delivery-page")).toHaveText(/^11–\d+ of \d+$/);
  await page.getByTestId("delivery-prev").click();
  await expect(page.getByTestId("delivery-page")).toHaveText(/^1–10 of \d+$/);

  // Status filter is enforced by the Hub. Keep the channel selected so another
  // spec's failed delivery on a different channel cannot change the total.
  await page.getByTestId("delivery-status-failed").click();
  await expect(page.getByTestId("delivery-status-failed")).toHaveAttribute("aria-pressed", "true");
  await expect(deliveryRow(page, DELIVERY_FAILED_ID)).toBeVisible();
  await expect(deliveryRow(page, DELIVERY_DELIVERED_ID)).toHaveCount(0);
  await expect(page.getByTestId("admin-count")).toHaveText("1 delivery");

  await page.getByTestId("delivery-status-all").click();
  await expect(deliveryRow(page, DELIVERY_DELIVERED_ID)).toBeVisible();

  // Date window: the recent rows stay, the 30-day-old pagination rows do not.
  await channelSelect.selectOption("");
  await page.getByTestId("delivery-from").fill(utcDate(new Date()));
  await page.getByTestId("delivery-to").fill(utcDate(new Date()));
  await page.getByTestId("delivery-filter-apply").click();
  await expect(deliveryRow(page, DELIVERY_DELIVERED_ID)).toBeVisible();
  await expect(deliveryRow(page, DELIVERY_FAILED_ID)).toBeVisible();
  await expect(page.getByTestId("delivery-page")).toHaveCount(0);

  await page.getByTestId("delivery-filter-reset").click();
  await expect(deliveryRow(page, DELIVERY_DELIVERED_ID)).toBeVisible();
});

test("a real channel test send creates a durable delivered notification", async ({ page }) => {
  await openAdmin(page);
  await openSection(page, "notifications");
  await page.getByTestId("channel-row").filter({ hasText: "e2e-notify" }).first().click();
  await expect(page.getByTestId("channel-id")).toBeVisible();

  await page.getByTestId("channel-test-title").fill("Web UI history test");
  await page.getByTestId("channel-test-body").fill("Delivery history must record this send");
  const sent = page.waitForResponse(
    (response) =>
      response.url().includes("/auth.v1.NotificationChannelService/TestNotificationChannel") &&
      response.request().method() === "POST",
  );
  await page.getByTestId("channel-test").click();
  await expect(page.getByTestId("channel-test-result")).toContainText(
    en["admin.notifications.test.delivered"],
  );
  expect((await sent).status()).toBe(200);

  await openSection(page, "deliveries");
  const delivered = page.locator(
    '[data-testid="delivery-row"][data-event-type="notification.test"][data-status="delivered"]',
  );
  await expect(delivered.first()).toBeVisible();
  await delivered.first().click();
  await expect(page.getByTestId("delivery-detail-event")).toHaveText("notification.test");
  await expect(page.getByTestId("delivery-detail-status")).toHaveText(
    en["admin.deliveries.status.delivered"],
  );
});

test("audit feed exposes durable sources, resource ids, and redacted payloads", async ({ page }) => {
  await openAdmin(page);
  await openSection(page, "audit");

  for (const source of [
    "notification",
    "workspace",
    "member",
    "device",
    "catalog",
    "secret",
    "memory",
    "task",
    "approval",
  ]) {
    await expect(page.getByTestId(`audit-source-${source}`)).toBeVisible();
  }

  // One seeded durable event per source; the memory row is the featured detail.
  const seeded = [
    ["notification", AUDIT_NOTIFICATION_EVENT_ID],
    ["workspace", AUDIT_WORKSPACE_EVENT_ID],
    ["member", AUDIT_MEMBER_EVENT_ID],
    ["device", AUDIT_DEVICE_EVENT_ID],
    ["catalog", AUDIT_CATALOG_EVENT_ID],
    ["secret", AUDIT_SECRET_EVENT_ID],
    ["memory", AUDIT_MEMORY_EVENT_ID],
  ];
  for (const [source, id] of seeded) {
    await page.getByTestId(`audit-source-${source}`).click();
    await expect(page.getByTestId(`audit-source-${source}`)).toHaveAttribute(
      "aria-pressed",
      "true",
    );
    const row = auditRow(page, id);
    await expect(row).toBeVisible();
    await expect(row).toHaveAttribute("data-source", source);
    // Every visible row belongs to the selected source.
    const sources = await page
      .locator('[data-testid="audit-row"]')
      .evaluateAll((rows) => [...new Set(rows.map((row) => row.dataset.source))]);
    expect(sources).toEqual([source]);
  }

  // Detail: resource identity is present and the payload is redacted text.
  await auditRow(page, AUDIT_MEMORY_EVENT_ID).click();
  await expect(page.getByTestId("audit-resource-type")).toHaveText("memory");
  await expect(page.getByTestId("audit-resource-id")).toHaveText(AUDIT_MEMORY_RESOURCE_ID);
  const payload = page.getByTestId("audit-payload");
  await expect(payload).toBeVisible();
  const payloadText = await payload.innerText();
  expect(payloadText).toContain("[REDACTED]");
  expect(payloadText).not.toContain(AUDIT_DURABLE_TOKEN);
  expect(await page.getByTestId("view-admin").innerText()).not.toContain(AUDIT_DURABLE_TOKEN);

  // Exact event-type filter reaches the Hub and only returns that type.
  await page.getByTestId("audit-event-type").fill("memory.verified");
  await page.getByTestId("audit-filter-apply").click();
  await expect(auditRow(page, AUDIT_MEMORY_EVENT_ID)).toBeVisible();
  const types = await page
    .locator('[data-testid="audit-row"]')
    .evaluateAll((rows) => [...new Set(rows.map((row) => row.dataset.eventType))]);
  expect(types).toEqual(["memory.verified"]);

  await page.getByTestId("audit-filter-reset").click();
  await expect(page.getByTestId("audit-source-all")).toHaveAttribute("aria-pressed", "true");
});

test("usage shows live source, snapshots, and a historical snapshot summary", async ({ page }) => {
  await openAdmin(page);
  await openSection(page, "usage");

  await expect(page.getByTestId("usage-source")).toHaveText(en["admin.usage.source.live"]);
  await expect(page.getByTestId("usage-snapshots-title")).toBeVisible();
  await expect(page.getByTestId("usage-snapshot-page")).toHaveText(
    new RegExp(`^1–10 of ${USAGE_SNAPSHOT_COUNT}$`),
  );

  // Pagination over the closed-period snapshots.
  await page.getByTestId("usage-snapshot-next").click();
  await expect(page.getByTestId("usage-snapshot-page")).toHaveText(
    new RegExp(`^11–${USAGE_SNAPSHOT_COUNT} of ${USAGE_SNAPSHOT_COUNT}$`),
  );
  await page.getByTestId("usage-snapshot-prev").click();
  await expect(page.getByTestId("usage-snapshot-page")).toHaveText(
    new RegExp(`^1–10 of ${USAGE_SNAPSHOT_COUNT}$`),
  );

  const featured = page.locator(
    `[data-testid="usage-snapshot-row"][data-id="${USAGE_SNAPSHOT_ID}"]`,
  );
  await expect(featured).toBeVisible();
  await expect(featured.getByTestId("usage-snapshot-total")).toHaveText(`$${USAGE_SNAPSHOT_TOTAL}`);

  await featured.getByTestId("usage-snapshot-load").click();
  await expect(page.getByTestId("usage-source")).toHaveText(en["admin.usage.source.snapshot"]);
  await expect(page.getByTestId("usage-spent")).toHaveText(`$${USAGE_SNAPSHOT_TOTAL}`);
  await expect(page.getByTestId("usage-period")).toContainText(
    utcDate(USAGE_SNAPSHOT_START),
  );
  await expect(page.getByTestId("usage-snapshot-clear")).toBeVisible();

  // The current period remains live after leaving the snapshot.
  await page.getByTestId("usage-snapshot-clear").click();
  await expect(page.getByTestId("usage-source")).toHaveText(en["admin.usage.source.live"]);
  await expect(page.getByTestId("usage-snapshot-clear")).toHaveCount(0);
  expect(utcDate(USAGE_SNAPSHOT_END) >= utcDate(USAGE_SNAPSHOT_START)).toBe(true);
});

test("memory embedding status, search mode fallback, and re-embed batch", async ({ page }) => {
  await openAdmin(page);
  await openSection(page, "memory");
  await expect(page.getByTestId("memory-row").first()).toBeVisible();

  // Hybrid search is the default while the embedder is healthy.
  await page.getByTestId("admin-search").fill("runbook");
  await expect(page.getByTestId("memory-search-mode")).toBeVisible();
  await expect(page.getByTestId("memory-search-mode")).toHaveAttribute("data-mode", "hybrid");
  await expect(page.getByTestId("memory-search-mode")).toHaveText(
    en["admin.memory.searchMode.hybrid"],
  );
  await expect(page.getByTestId("memory-search-degraded")).toHaveCount(0);

  // A simulated provider outage degrades to text and says so.
  await page.getByTestId("admin-search").fill("force_embedding_failure runbook");
  await expect(page.getByTestId("memory-search-mode")).toHaveAttribute("data-mode", "text");
  await expect(page.getByTestId("memory-search-mode")).toHaveText(
    en["admin.memory.searchMode.text"],
  );
  await expect(page.getByTestId("memory-search-degraded")).toBeVisible();
  await page.getByTestId("memory-search-clear").click();

  // The failed-embedding fixture exposes its durable status and redacted error.
  const failed = memoryRow(page, MEMORY_FAILED_ID);
  await expect(failed).toBeVisible();
  await failed.click();
  await expect(page.getByTestId("memory-embedding-status")).toHaveText(
    en["admin.memory.embeddingStatus.failed"],
  );
  await expect(page.getByTestId("memory-embedding-error")).toHaveText(MEMORY_EMBEDDING_ERROR);
  await expect(page.getByTestId("memory-embedding-model")).toHaveText(
    en["admin.memory.embeddingModelNone"],
  );
  // The redacted reason is shown verbatim; no raw provider secret is present.
  expect(await page.getByTestId("admin-detail").innerText()).not.toMatch(/sk-[A-Za-z0-9]{10,}/);

  // Re-embed is a confirmed, bounded batch and refreshes the status.
  await expect(page.getByTestId("memory-reembed")).toBeVisible();
  await page.getByTestId("memory-reembed-limit").selectOption("50");
  await page.getByTestId("memory-reembed").click();
  await expect(page.getByTestId("memory-reembed-dialog")).toBeVisible();
  const reembedResponse = page.waitForResponse(
    (response) =>
      response.url().includes("/admin.v1.AdminService/ReembedMemories") &&
      response.request().method() === "POST",
  );
  await page.getByTestId("confirm-accept").click();
  const reembed = await reembedResponse;
  expect(reembed.status()).toBe(200);
  const reembedBody = await reembed.json();
  expect(Number(reembedBody.processed)).toBeGreaterThanOrEqual(1);
  expect(Number(reembedBody.ready)).toBeGreaterThanOrEqual(1);
  await expect(page.getByTestId("memory-reembed-result")).toContainText(/Processed \d+/);

  await expect
    .poll(async () => memoryRow(page, MEMORY_FAILED_ID).getAttribute("data-embedding-status"))
    .toBe("ready");
  await expect(page.getByTestId("memory-embedding-status")).toHaveText(
    en["admin.memory.embeddingStatus.ready"],
  );
});

test("workspace admins can re-embed; members and viewers are denied by the Hub", async ({
  browser,
  page,
}) => {
  await login(page);
  const admin = await sessionFor(browser, WORKSPACE_ADMIN_EMAIL, WORKSPACE_ADMIN_PASSWORD);
  const member = await sessionFor(browser, SECOND_MEMBER_EMAIL, SECOND_MEMBER_PASSWORD);
  const viewer = await sessionFor(browser, VIEWER_EMAIL, VIEWER_PASSWORD);
  try {
    const adminPage = admin.page;
    await expect(adminPage.getByTestId(ADMIN_TAB)).toBeVisible();
    await adminPage.getByTestId(ADMIN_TAB).click();
    await expect(adminPage.getByTestId("admin-body")).toBeVisible();
    await openSection(adminPage, "memory");
    await expect(adminPage.getByTestId("memory-reembed")).toBeVisible();

    for (const session of [member, viewer]) {
      await expect(session.page.getByTestId(ADMIN_TAB)).toBeHidden();
      const denied = await rpcStatus(
        session.page,
        "/admin.v1.AdminService/ReembedMemories",
        { workspaceId: WORKSPACE_ID, limit: 50 },
      );
      expect(denied.status).toBe(403);
    }
  } finally {
    await admin.context.close();
    await member.context.close();
    await viewer.context.close();
  }
});
