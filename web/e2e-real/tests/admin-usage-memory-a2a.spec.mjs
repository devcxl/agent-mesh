// Admin Phase B surfaces (issue #123) against the real Hub and PostgreSQL.
//
// Usage/cost summary and records, memory list/search/verify/delete (with an
// HTML-injection payload), and the read-only A2A delegation monitor. Every
// assertion reads real rows through the public ConnectRPC surfaces; the seeded
// costed session/messages/delegation and memory rows come from testhub. The
// delegation ticket JWT and ticket_jti must never appear in the DOM or in any
// DelegationService response body.
import en from "../../i18n/en.js";
import {
  AGENT_ID,
  HUB_URL,
  MEMORY_GLOBAL_ID,
  MEMORY_UNVERIFIED_ID,
  MEMORY_VERIFIED_ID,
  SECOND_MEMBER_EMAIL,
  SECOND_MEMBER_PASSWORD,
  USAGE_DELEGATION_ID,
  USAGE_MESSAGE_ID,
  USAGE_SESSION_ID,
  WORKSPACE_ID,
  XSS_MEMORY_ID,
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

function money(node) {
  return node.innerText().then((text) => text.replace(/[^0-9.]/g, ""));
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

test("usage summary, series, and records reflect the seeded costed rows", async ({ page }) => {
  await openAdmin(page);
  await openSection(page, "usage");
  await expect(page.getByTestId("usage-summary")).toBeVisible();

  // Session spend is the single total; delegation budget is informational.
  await expect(page.getByTestId("usage-spent")).toContainText("2.500000");
  await expect(page.getByTestId("usage-reserved")).toContainText("0.250000");
  await expect(page.getByTestId("usage-budget")).toContainText("10.000000");
  await expect(page.getByTestId("usage-messages")).toHaveText("2");
  await expect(page.getByTestId("usage-delegation-spent")).toContainText("0.300000");
  await expect(page.getByTestId("usage-delegation-reserved")).toContainText("0.050000");
  await expect(page.getByTestId("usage-utilization-bar")).toHaveAttribute("data-percent", "25");

  // Default grouping is model: both settled messages share the seeded model.
  await expect(page.locator('[data-testid="usage-series-row"]')).toHaveCount(1);
  await expect(page.getByTestId("usage-series-spend").first()).toContainText("2.000000");
  await expect(page.getByTestId("usage-series-tokens").first()).toHaveText("110 / 55");
  await expect(page.getByTestId("usage-series-sessions").first()).toHaveText("1");

  // Day grouping may split the two messages across UTC midnight; keys stay
  // YYYY-MM-DD and the summed spend still equals the settled message cost.
  await page.getByTestId("usage-groupby-day").click();
  await expect
    .poll(async () => {
      const keys = await page
        .locator('[data-testid="usage-series-row"]')
        .evaluateAll((rows) => rows.map((row) => row.dataset.key));
      return keys.length > 0 && keys.every((key) => /^\d{4}-\d{2}-\d{2}$/.test(key));
    })
    .toBe(true);
  await expect
    .poll(async () => {
      const nodes = await page.getByTestId("usage-series-spend").all();
      let total = 0;
      for (const node of nodes) total += Number(await money(node));
      return total;
    })
    .toBeCloseTo(2, 5);

  // Records paginate over the union of sessions, messages, and delegations.
  await expect(page.getByTestId("usage-record-row").first()).toBeVisible();
  await expect(page.getByTestId("usage-record-page")).toHaveText(/^1–\d+ of \d+$/);
  await expect(page.getByTestId("usage-record-prev")).toBeDisabled();
  await page.getByTestId("usage-record-next").click();
  await expect(page.getByTestId("usage-record-page")).toHaveText(/^1[1-9]–\d+ of \d+$/);
  await page.getByTestId("usage-record-prev").click();
  await expect(page.getByTestId("usage-record-page")).toHaveText(/^1–\d+ of \d+$/);

  // Session kind is filtered by the Hub, not client-side.
  await page.getByTestId("usage-record-kind-session").click();
  await expect(
    page.locator(`[data-testid="usage-record-row"][data-id="${USAGE_SESSION_ID}"]`),
  ).toBeVisible();
  await expect(
    page.locator(`[data-testid="usage-record-row"][data-id="${USAGE_DELEGATION_ID}"]`),
  ).toHaveCount(0);

  // Delegations are their own record kind.
  await page.getByTestId("usage-record-kind-delegation").click();
  await expect(
    page.locator(`[data-testid="usage-record-row"][data-id="${USAGE_DELEGATION_ID}"]`),
  ).toBeVisible();

  // The seeded message is the oldest, so page through until it appears.
  await page.getByTestId("usage-record-kind-message").click();
  await expect(page.getByTestId("usage-record-page")).toHaveText(/^1–\d+ of \d+$/);
  let found = false;
  for (let attempt = 0; attempt < 6 && !found; attempt += 1) {
    found =
      (await page
        .locator(`[data-testid="usage-record-row"][data-id="${USAGE_MESSAGE_ID}"]`)
        .count()) > 0;
    if (found) break;
    const next = page.getByTestId("usage-record-next");
    if (await next.isDisabled()) break;
    const before = await page.getByTestId("usage-record-page").innerText();
    await next.click();
    await expect
      .poll(() => page.getByTestId("usage-record-page").innerText())
      .not.toBe(before);
  }
  expect(found).toBe(true);
  await expect(
    page.locator(`[data-testid="usage-record-row"][data-id="${USAGE_MESSAGE_ID}"]`),
  ).toBeVisible();
});

test("memory list, search, verify/unverify, delete, and text-only content", async ({ page }) => {
  await openAdmin(page);
  await openSection(page, "memory");
  await expect(page.getByTestId("memory-row").first()).toBeVisible();

  const row = (id) => page.locator(`[data-testid="memory-row"][data-id="${id}"]`);
  await expect(row(MEMORY_VERIFIED_ID)).toBeVisible();
  await expect(row(MEMORY_UNVERIFIED_ID)).toBeVisible();
  await expect(row(XSS_MEMORY_ID)).toBeVisible();
  // Workspace scope excludes global rows by default.
  await expect(page.locator('[data-testid="memory-row"][data-workspace-id=""]')).toHaveCount(0);

  // Stored HTML is rendered verbatim as text and never parsed.
  await expect(row(XSS_MEMORY_ID)).toContainText("window.__pwned");
  expect(await page.locator('[data-testid="memory-row"] img, [data-testid="memory-row"] script').count()).toBe(0);
  expect(await page.evaluate(() => window.__pwned)).toBeUndefined();
  await row(XSS_MEMORY_ID).click();
  await expect(page.getByTestId("memory-content")).toContainText("<img");
  expect(await page.evaluate(() => window.__pwned)).toBeUndefined();

  // SearchMemories returns scored hits; clearing restores the list. Hybrid
  // retrieval can also surface other embedded rows, so assert the matching row
  // and its score rather than an exact hit count.
  await page.getByTestId("admin-search").fill("runbook");
  await expect(page.getByTestId("memory-search-clear")).toBeVisible();
  await expect(row(MEMORY_VERIFIED_ID)).toBeVisible();
  await expect(row(MEMORY_VERIFIED_ID)).toContainText(/score/);
  await page.getByTestId("memory-search-clear").click();
  await expect(page.getByTestId("memory-search-clear")).toHaveCount(0);
  // Issue #141 adds one failed-embedding fixture to the same workspace.
  await expect(page.getByTestId("memory-row")).toHaveCount(4);

  // Verify an unverified memory.
  await row(MEMORY_UNVERIFIED_ID).click();
  await page.getByTestId("memory-verify").click();
  await expect(page.getByTestId("memory-trust-dialog")).toBeVisible();
  await page.getByTestId("confirm-accept").click();
  await expect(page.getByTestId("memory-trust-dialog")).toBeHidden();
  await expect(page.getByTestId("memory-trust")).toHaveText(en["admin.memory.trust.verified"]);

  // Unverify then restore the verified runbook memory.
  await row(MEMORY_VERIFIED_ID).click();
  await page.getByTestId("memory-unverify").click();
  await expect(page.getByTestId("memory-trust-dialog")).toBeVisible();
  await page.getByTestId("confirm-accept").click();
  await expect(page.getByTestId("memory-trust-dialog")).toBeHidden();
  await expect(page.getByTestId("memory-trust")).toHaveText(en["admin.memory.trust.unverified"]);
  await page.getByTestId("memory-verify").click();
  await expect(page.getByTestId("memory-trust-dialog")).toBeVisible();
  await page.getByTestId("confirm-accept").click();
  await expect(page.getByTestId("memory-trust-dialog")).toBeHidden();
  await expect(page.getByTestId("memory-trust")).toHaveText(en["admin.memory.trust.verified"]);

  // Delete the seeded unverified memory after a confirmation.
  await row(MEMORY_UNVERIFIED_ID).click();
  await page.getByTestId("memory-delete").click();
  await expect(page.getByTestId("memory-delete-dialog")).toBeVisible();
  await page.getByTestId("confirm-accept").click();
  await expect(page.getByTestId("memory-delete-dialog")).toBeHidden();
  await expect(row(MEMORY_UNVERIFIED_ID)).toHaveCount(0);
  await expect(page.getByTestId("admin-detail")).toContainText(en["admin.memory.selectFirst"]);

  // A system admin can switch to the global-only listing.
  await page.getByTestId("memory-scope-global").click();
  await expect(row(MEMORY_GLOBAL_ID)).toBeVisible();
  await expect(page.getByTestId("memory-row")).toHaveCount(1);
  await expect(row(MEMORY_GLOBAL_ID)).toContainText("global policy");
});

test("A2A monitor lists and details the seeded delegation without ticket material", async ({
  page,
}) => {
  await openAdmin(page);

  const listResponse = page.waitForResponse(
    (response) =>
      response.url().includes("/a2a.v1.DelegationService/ListDelegations") &&
      response.request().method() === "POST",
  );
  await openSection(page, "a2a");
  const listBody = await (await listResponse).text();
  expect(listBody).not.toMatch(/ticket/i);
  expect(listBody).not.toMatch(/eyJ[A-Za-z0-9_-]{5,}\./);

  const listed = page.locator(`[data-testid="a2a-row"][data-id="${USAGE_DELEGATION_ID}"]`);
  await expect(listed).toBeVisible();
  await expect(listed).toContainText(en["admin.a2a.status.completed"]);

  const detailResponse = page.waitForResponse(
    (response) =>
      response.url().includes("/a2a.v1.DelegationService/GetDelegation") &&
      response.request().method() === "POST",
  );
  await listed.click();
  const detailBody = await (await detailResponse).text();
  expect(detailBody).not.toMatch(/ticket/i);
  expect(detailBody).not.toMatch(/eyJ[A-Za-z0-9_-]{5,}\./);

  await expect(page.getByTestId("a2a-detail-id")).toBeVisible();
  await expect(page.getByTestId("a2a-parent")).toHaveText(USAGE_SESSION_ID);
  await expect(page.getByTestId("a2a-target-agent")).toHaveText(AGENT_ID);
  await expect(page.getByTestId("a2a-mode")).toHaveText(en["admin.a2a.mode.delegate"]);
  await expect(page.getByTestId("a2a-depth")).toHaveText("1");
  await expect(page.getByTestId("a2a-merge")).toHaveText(en["admin.a2a.merge.none"]);
  await expect(page.getByTestId("a2a-budget")).toContainText("2.000000");
  await expect(page.getByTestId("a2a-spent")).toContainText("0.300000");
  await expect(page.getByTestId("a2a-reserved")).toContainText("0.050000");
  await expect(page.getByTestId("a2a-artifact-none")).toBeVisible();
  await expect(page.locator('[data-testid="a2a-timeline-entry"]').first()).toBeVisible();

  // No ticket material anywhere in the rendered console.
  const text = await page.getByTestId("view-admin").innerText();
  expect(text).not.toMatch(/ticket/i);
  expect(text).not.toMatch(/eyJ[A-Za-z0-9_-]{5,}\./);

  // Status and ID filters round-trip to the Hub.
  await page.getByTestId("a2a-status-completed").click();
  await expect(listed).toBeVisible();
  await page.getByTestId("a2a-status-failed").click();
  await expect(page.getByTestId("admin-state-empty")).toBeVisible();
  await page.getByTestId("a2a-status-all").click();
  await expect(listed).toBeVisible();

  await page.getByTestId("a2a-parent-filter").fill(USAGE_SESSION_ID);
  await page.getByTestId("a2a-filter-apply").click();
  await expect(listed).toBeVisible();
  await page.getByTestId("a2a-filter-clear").click();
  await expect(listed).toBeVisible();
});

test("members read usage, memory, and delegations but cannot mutate", async ({ browser, page }) => {
  // Load the owner page once so HUB_URL/baseURL and auth init are exercised.
  await login(page);
  const member = await sessionFor(browser, SECOND_MEMBER_EMAIL, SECOND_MEMBER_PASSWORD);
  try {
    // The console itself stays hidden for non-admins (Phase A boundary).
    await expect(member.page.getByTestId(ADMIN_TAB)).toBeHidden();

    const usage = await rpcStatus(member.page, "/admin.v1.AdminService/GetUsageSummary", {
      workspaceId: WORKSPACE_ID,
    });
    expect(usage.status).toBe(200);
    expect(Number(usage.payload.totalSpentUsd)).toBeGreaterThanOrEqual(2.5);

    const memories = await rpcStatus(member.page, "/admin.v1.AdminService/ListMemories", {
      workspaceId: WORKSPACE_ID,
      includeGlobal: false,
      limit: 50,
    });
    expect(memories.status).toBe(200);
    expect((memories.payload.memories || []).length).toBeGreaterThan(0);

    const delegations = await rpcStatus(
      member.page,
      "/a2a.v1.DelegationService/ListDelegations",
      { workspaceId: WORKSPACE_ID, limit: 50 },
    );
    expect(delegations.status).toBe(200);
    expect((delegations.payload.delegations || []).length).toBeGreaterThan(0);

    // Reads are allowed; writes and global memory are not.
    const verify = await rpcStatus(member.page, "/admin.v1.AdminService/VerifyMemory", {
      workspaceId: WORKSPACE_ID,
      memoryId: MEMORY_VERIFIED_ID,
      trustLevel: "MEMORY_TRUST_LEVEL_UNVERIFIED",
      idempotencyKey: crypto.randomUUID(),
    });
    expect(verify.status).toBe(403);

    const remove = await rpcStatus(member.page, "/admin.v1.AdminService/DeleteMemory", {
      workspaceId: WORKSPACE_ID,
      memoryId: MEMORY_VERIFIED_ID,
      idempotencyKey: crypto.randomUUID(),
    });
    expect(remove.status).toBe(403);

    const global = await rpcStatus(
      member.page,
      "/admin.v1.AdminService/ListMemories",
      { workspaceId: "", limit: 50 },
      "",
    );
    expect(global.status).toBe(403);

    // A body workspace that differs from the authenticated scope is denied.
    const foreignId = "00000000-0000-0000-0000-000000000001";
    const crossUsage = await rpcStatus(
      member.page,
      "/admin.v1.AdminService/GetUsageSummary",
      { workspaceId: foreignId },
      "",
    );
    expect(crossUsage.status).toBe(403);
    const crossMemory = await rpcStatus(
      member.page,
      "/admin.v1.AdminService/ListMemories",
      { workspaceId: foreignId, limit: 50 },
      "",
    );
    expect(crossMemory.status).toBe(403);
  } finally {
    await member.context.close();
  }
});
