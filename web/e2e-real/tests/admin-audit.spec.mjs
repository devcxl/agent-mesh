// Admin audit feed (issue #123, Phase B3) against the real Hub and PostgreSQL.
//
// The feed is the read-only union of task_events and tool_approvals. Assertions
// read real rows through the public ConnectRPC surface; the seeded featured task
// event carries a redactable token, a JWT and an HTML payload, and the decided
// approval carries credential-shaped arguments and a decision note. None of that
// sensitive material may reach the response body, the rendered list, or the
// payload <pre> (which must stay inert text).
import en from "../../i18n/en.js";
import {
  AUDIT_ACTOR_USER_ID,
  AUDIT_APPROVAL_ID,
  AUDIT_APPROVAL_SECRET,
  AUDIT_DECISION_NOTE,
  AUDIT_EVENT_ID,
  AUDIT_OLD_EVENT_ID,
  AUDIT_PAGINATION_TOTAL,
  AUDIT_PAYLOAD_JWT,
  AUDIT_PAYLOAD_TOKEN,
  AUDIT_SESSION_ID,
  AUDIT_TASK_ID,
  AUDIT_XSS_MARKER,
  HUB_URL,
  SECOND_MEMBER_EMAIL,
  SECOND_MEMBER_PASSWORD,
  VIEWER_EMAIL,
  VIEWER_PASSWORD,
  WORKSPACE_ID,
  expect,
  login,
  loginAs,
  test,
} from "./helpers.mjs";

const ADMIN_TAB = "tab-admin";
const AUDIT_ROWS = '[data-testid="audit-row"]';

async function openAdmin(page) {
  await login(page);
  await expect(page.getByTestId(ADMIN_TAB)).toBeVisible();
  await page.getByTestId(ADMIN_TAB).click();
  await expect(page.getByTestId("view-admin")).toBeVisible();
  await expect(page.getByTestId("admin-body")).toBeVisible();
}

function auditRow(page, id) {
  return page.locator(`[data-testid="audit-row"][data-id="${id}"]`);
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

// utcDate returns the UTC calendar date N days ago as YYYY-MM-DD. The audit
// date inputs are interpreted as UTC day bounds by the console.
function utcDate(daysAgo) {
  const date = new Date();
  date.setUTCDate(date.getUTCDate() - daysAgo);
  return date.toISOString().slice(0, 10);
}

test("audit feed lists seeded task and approval events with redacted payloads", async ({
  page,
}) => {
  await openAdmin(page);

  const listResponse = page.waitForResponse(
    (response) =>
      response.url().includes("/admin.v1.AdminService/ListAuditEvents") &&
      response.request().method() === "POST",
  );
  await page.getByTestId("admin-tab-audit").click();
  await expect(page.getByTestId("admin-tab-audit")).toHaveAttribute("aria-selected", "true");

  const response = await listResponse;
  expect(response.status()).toBe(200);
  const body = await response.text();
  // The transport itself must not carry the sensitive task/approval fields.
  expect(body).not.toContain(AUDIT_APPROVAL_SECRET);
  expect(body).not.toContain(AUDIT_DECISION_NOTE);
  expect(body).not.toContain(AUDIT_PAYLOAD_TOKEN);
  expect(body).not.toContain(AUDIT_PAYLOAD_JWT);
  expect(body).toContain("AUDIT_EVENT_SOURCE_TASK");
  expect(body).toContain("AUDIT_EVENT_SOURCE_APPROVAL");

  // Seeded task and approval rows render with time/source/type/links.
  await expect(auditRow(page, AUDIT_EVENT_ID)).toBeVisible();
  await expect(auditRow(page, AUDIT_APPROVAL_ID)).toBeVisible();
  await expect(auditRow(page, AUDIT_EVENT_ID)).toHaveAttribute("data-source", "task");
  await expect(auditRow(page, AUDIT_APPROVAL_ID)).toHaveAttribute("data-source", "approval");
  await expect(auditRow(page, AUDIT_EVENT_ID)).toContainText(
    en["admin.audit.eventType.tag_added"],
  );
  await expect(auditRow(page, AUDIT_APPROVAL_ID)).toContainText(
    en["admin.audit.eventType.approval.rejected"],
  );
  await expect(auditRow(page, AUDIT_APPROVAL_ID)).toContainText("write_file");
  await expect(page.getByTestId("admin-count")).toContainText(/event/);

  // Task detail: payload is pretty-printed text, redacted, and never parsed.
  await auditRow(page, AUDIT_EVENT_ID).click();
  await expect(page.getByTestId("audit-detail-summary")).toHaveText("tag added");
  await expect(page.getByTestId("audit-task-id")).toHaveText(AUDIT_TASK_ID);
  const payload = page.getByTestId("audit-payload");
  await expect(payload).toBeVisible();
  const payloadText = await payload.innerText();
  expect(payloadText).toContain(AUDIT_XSS_MARKER);
  expect(payloadText).toContain("[REDACTED]");
  expect(payloadText).not.toContain(AUDIT_PAYLOAD_TOKEN);
  expect(payloadText).not.toContain(AUDIT_PAYLOAD_JWT);
  expect(await page.locator('[data-testid="view-admin"] img').count()).toBe(0);
  expect(await page.evaluate(() => window.__pwned)).toBeUndefined();

  // Approval detail: links resolve, payload is empty by design, and the
  // arguments/decision note never appear anywhere in the console.
  await auditRow(page, AUDIT_APPROVAL_ID).click();
  await expect(page.getByTestId("audit-approval-id")).toHaveText(AUDIT_APPROVAL_ID);
  await expect(page.getByTestId("audit-session-id")).toHaveText(AUDIT_SESSION_ID);
  await expect(page.getByTestId("audit-payload-empty")).toBeVisible();
  const consoleText = await page.getByTestId("view-admin").innerText();
  expect(consoleText).not.toContain(AUDIT_APPROVAL_SECRET);
  expect(consoleText).not.toContain(AUDIT_DECISION_NOTE);
  expect(consoleText).not.toMatch(/eyJ[A-Za-z0-9_-]{5,}\./);

  // Read-only: no primary action and no mutation controls in the detail pane.
  await expect(page.getByTestId("admin-primary-action")).toBeHidden();
  await expect(page.getByTestId("admin-detail").locator("button")).toHaveCount(0);
});

test("audit filters by source, event type, actor, and date, and paginates", async ({ page }) => {
  await openAdmin(page);
  await page.getByTestId("admin-tab-audit").click();
  await expect(auditRow(page, AUDIT_EVENT_ID)).toBeVisible();

  // Source chips round-trip to the Hub.
  await page.getByTestId("audit-source-approval").click();
  await expect(page.getByTestId("audit-source-approval")).toHaveAttribute(
    "aria-pressed",
    "true",
  );
  await expect(auditRow(page, AUDIT_APPROVAL_ID)).toBeVisible();
  await expect(auditRow(page, AUDIT_EVENT_ID)).toHaveCount(0);

  await page.getByTestId("audit-source-task").click();
  await expect(page.getByTestId("audit-source-task")).toHaveAttribute("aria-pressed", "true");
  await expect(auditRow(page, AUDIT_EVENT_ID)).toBeVisible();
  await expect(auditRow(page, AUDIT_APPROVAL_ID)).toHaveCount(0);

  // Event type is an exact filter (task types verbatim, approval.* dotted).
  await page.getByTestId("audit-event-type").fill("tag_added");
  await page.getByTestId("audit-filter-apply").click();
  await expect(auditRow(page, AUDIT_EVENT_ID)).toBeVisible();
  await expect(page.locator(AUDIT_ROWS)).toHaveCount(1);

  await page.getByTestId("audit-source-all").click();
  await expect(auditRow(page, AUDIT_EVENT_ID)).toBeVisible();
  await page.getByTestId("audit-event-type").fill("approval.rejected");
  await page.getByTestId("audit-filter-apply").click();
  await expect(auditRow(page, AUDIT_APPROVAL_ID)).toBeVisible();
  await expect(auditRow(page, AUDIT_EVENT_ID)).toHaveCount(0);

  await page.getByTestId("audit-filter-reset").click();
  await expect(auditRow(page, AUDIT_EVENT_ID)).toBeVisible();
  await expect(auditRow(page, AUDIT_APPROVAL_ID)).toBeVisible();

  // The dedicated actor owns exactly the twelve seeded pagination rows.
  await page.getByTestId("audit-actor-user").fill(AUDIT_ACTOR_USER_ID);
  await page.getByTestId("audit-filter-apply").click();
  await expect(page.getByTestId("admin-count")).toHaveText(`${AUDIT_PAGINATION_TOTAL} events`);
  await expect(page.getByTestId("audit-page")).toHaveText(`1–10 of ${AUDIT_PAGINATION_TOTAL}`);
  await expect(page.getByTestId("audit-prev")).toBeDisabled();
  await expect(page.locator(AUDIT_ROWS)).toHaveCount(10);
  await expect(auditRow(page, AUDIT_OLD_EVENT_ID)).toHaveCount(0);

  await page.getByTestId("audit-next").click();
  await expect(page.getByTestId("audit-page")).toHaveText(
    `11–${AUDIT_PAGINATION_TOTAL} of ${AUDIT_PAGINATION_TOTAL}`,
  );
  await expect(page.locator(AUDIT_ROWS)).toHaveCount(2);
  await expect(auditRow(page, AUDIT_OLD_EVENT_ID)).toBeVisible();
  await expect(page.getByTestId("audit-next")).toBeDisabled();

  await page.getByTestId("audit-prev").click();
  await expect(page.getByTestId("audit-page")).toHaveText(`1–10 of ${AUDIT_PAGINATION_TOTAL}`);

  // Date bounds include the recent featured rows and exclude the old ones.
  await page.getByTestId("audit-filter-reset").click();
  await expect(auditRow(page, AUDIT_EVENT_ID)).toBeVisible();
  await page.getByTestId("audit-from").fill(utcDate(1));
  await page.getByTestId("audit-to").fill(utcDate(0));
  await page.getByTestId("audit-filter-apply").click();
  await expect(auditRow(page, AUDIT_EVENT_ID)).toBeVisible();
  await expect(auditRow(page, AUDIT_APPROVAL_ID)).toBeVisible();
  await expect(auditRow(page, AUDIT_OLD_EVENT_ID)).toHaveCount(0);

  // A window with no events yields the empty state.
  await page.getByTestId("audit-from").fill(utcDate(4));
  await page.getByTestId("audit-to").fill(utcDate(3));
  await page.getByTestId("audit-filter-apply").click();
  await expect(page.getByTestId("admin-state-empty")).toBeVisible();

  await page.getByTestId("audit-filter-reset").click();
  await expect(auditRow(page, AUDIT_EVENT_ID)).toBeVisible();
});

test("workspace members and viewers can read the audit feed, and it stays read-only", async ({
  browser,
  page,
}) => {
  // Load the owner page once so HUB_URL/baseURL and auth init are exercised.
  await login(page);
  const member = await sessionFor(browser, SECOND_MEMBER_EMAIL, SECOND_MEMBER_PASSWORD);
  const viewer = await sessionFor(browser, VIEWER_EMAIL, VIEWER_PASSWORD);
  try {
    for (const session of [member, viewer]) {
      const feed = await rpcStatus(session.page, "/admin.v1.AdminService/ListAuditEvents", {
        workspaceId: WORKSPACE_ID,
        limit: 10,
      });
      expect(feed.status).toBe(200);
      expect((feed.payload.events || []).length).toBeGreaterThan(0);
      expect(Number(feed.payload.totalCount)).toBeGreaterThanOrEqual(1);
      // The same boundary holds at the transport: no arguments or notes.
      const raw = JSON.stringify(feed.payload);
      expect(raw).not.toContain(AUDIT_APPROVAL_SECRET);
      expect(raw).not.toContain(AUDIT_DECISION_NOTE);
    }

    // The console itself remains admin-only for non-admins.
    await expect(member.page.getByTestId(ADMIN_TAB)).toBeHidden();
    await expect(viewer.page.getByTestId(ADMIN_TAB)).toBeHidden();

    // A body workspace outside the authenticated membership is denied.
    const foreignId = "00000000-0000-0000-0000-000000000001";
    const cross = await rpcStatus(
      member.page,
      "/admin.v1.AdminService/ListAuditEvents",
      { workspaceId: foreignId },
      "",
    );
    expect(cross.status).toBe(403);
  } finally {
    await member.context.close();
    await viewer.context.close();
  }
});
