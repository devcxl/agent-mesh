// Admin console Phase A against the real Hub and PostgreSQL.
//
// Every assertion below reads or writes real data through the public
// ConnectRPC surfaces: workspace create/edit/archive, member upsert/remove,
// device grants, enrollment token minting plus a real JoinMesh, device
// revocation, and the read-only agent projection. No Hub response is mocked.
//
// Safety: the throwaway workspace is archived at the end of its test (also on
// failure) so later specs still see exactly one active workspace. The seeded
// second member is removed and re-added by the roster test, ending as a plain
// member. The joined device is revoked; the seeded devices are left intact.
import en from "../../i18n/en.js";
import {
  HUB_URL,
  OWNER_EMAIL,
  SECOND_MEMBER_EMAIL,
  SECOND_MEMBER_PASSWORD,
  VIEWER_EMAIL,
  VIEWER_PASSWORD,
  WORKSPACE_ID,
  WORKSPACE_NAME,
  expect,
  login,
  loginAs,
  test,
  waitForWorkspaces,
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

function rowByText(page, testId, text) {
  return page.locator(`[data-testid="${testId}"]`, { hasText: text }).first();
}

async function rpcStatus(page, path, body) {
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
    { path, body, workspaceId: WORKSPACE_ID },
  );
}

async function archiveQuietly(page, workspaceId) {
  if (!workspaceId) return;
  await page
    .evaluate(
      async ({ workspaceId }) => {
        const token = localStorage.getItem("agentmesh.web.access_token");
        await fetch("/auth.v1.AuthService/ArchiveWorkspace", {
          method: "POST",
          headers: {
            "Content-Type": "application/json",
            "Connect-Protocol-Version": "1",
            Accept: "application/json",
            Authorization: `Bearer ${token}`,
            "X-Workspace-Id": workspaceId,
          },
          body: JSON.stringify({
            workspaceId,
            archive: true,
            idempotencyKey: crypto.randomUUID(),
          }),
        });
      },
      { workspaceId },
    )
    .catch(() => {});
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

test("admin sections read real workspaces, members, devices, and agents", async ({ page }) => {
  await openAdmin(page);

  await expect(page.getByTestId("admin-tab-workspaces")).toHaveAttribute("aria-selected", "true");
  await expect(rowByText(page, "workspace-row", WORKSPACE_NAME)).toBeVisible();

  await openSection(page, "members");
  await expect(rowByText(page, "member-row", OWNER_EMAIL)).toBeVisible();
  await expect(rowByText(page, "member-row", SECOND_MEMBER_EMAIL)).toBeVisible();

  // Search round-trips to AdminService/ListWorkspaceMembers.
  await page.getByTestId("admin-search").fill(SECOND_MEMBER_EMAIL);
  await expect(page.getByTestId("member-row")).toHaveCount(1);
  await expect(rowByText(page, "member-row", SECOND_MEMBER_EMAIL)).toBeVisible();
  await page.getByTestId("admin-search").fill("");
  await expect(rowByText(page, "member-row", OWNER_EMAIL)).toBeVisible();
  await expect(rowByText(page, "member-row", SECOND_MEMBER_EMAIL)).toBeVisible();

  await openSection(page, "devices");
  const device = rowByText(page, "device-row", "e2e-granted-device");
  await expect(device).toBeVisible();
  await device.click();
  await expect(page.getByTestId("device-endpoint").filter({ hasText: "5010" })).toBeVisible();
  await expect(page.getByTestId("device-grant")).toContainText(WORKSPACE_NAME);

  await openSection(page, "agents");
  const agent = rowByText(page, "agent-row", "e2e-agent");
  await expect(agent).toBeVisible();
  await expect(agent.getByTestId("agent-tools")).toBeVisible();
  await agent.locator("summary").click();
  await expect(agent.locator(".admin-prompt-body")).toBeVisible();
});

test("workspace create, edit, archive, and restore persist through the Hub", async ({ page }) => {
  const name = `Web UI Admin ${crypto.randomUUID().slice(0, 8)}`;
  let workspaceId = "";

  await openAdmin(page);
  try {
    await page.getByTestId("admin-primary-action").click();
    await expect(page.getByTestId("workspace-create-dialog")).toBeVisible();
    await page.getByTestId("workspace-create-name").fill(name);
    await page.getByTestId("workspace-create-description").fill("created by admin.spec.mjs");
    await page.getByTestId("workspace-create-budget").fill("12.500000");
    await page.getByTestId("workspace-create-sessions").fill("3");
    await page.getByTestId("workspace-create-submit").click();
    await expect(page.getByTestId("workspace-create-dialog")).toBeHidden();

    // Creating switches to the new workspace and selects it in the console.
    await expect(page.getByTestId("workspace-name")).toHaveText(name);
    await expect(page.getByTestId("admin-workspace-name")).toHaveValue(name);
    workspaceId = await page.getByTestId("admin-workspace-id").innerText();
    expect(workspaceId).toMatch(/^[0-9a-f-]{36}$/i);

    await page.getByTestId("admin-workspace-description").fill("edited by the admin console");
    await page.getByTestId("admin-workspace-branch").fill("release");
    await page.getByTestId("admin-workspace-prompt").fill("You are a test agent.");
    await page.getByTestId("admin-workspace-budget").fill("7.250000");
    await page.getByTestId("admin-workspace-sessions").fill("4");
    await page.getByTestId("admin-workspace-save").click();
    // The form re-enables the button after the real UpdateWorkspace settles.
    await expect(page.getByTestId("admin-workspace-save")).toBeEnabled();

    // Reload the console from the Hub and reselect the row: values persisted.
    await page.getByTestId("admin-refresh").click();
    await rowByText(page, "workspace-row", name).click();
    await expect(page.getByTestId("admin-workspace-description")).toHaveValue(
      "edited by the admin console",
    );
    await expect(page.getByTestId("admin-workspace-branch")).toHaveValue("release");
    await expect(page.getByTestId("admin-workspace-prompt")).toHaveValue("You are a test agent.");
    await expect(page.getByTestId("admin-workspace-budget")).toHaveValue("7.250000");
    await expect(page.getByTestId("admin-workspace-sessions")).toHaveValue("4");

    // Invalid fixed-point USD is rejected client-side with inline copy.
    await page.getByTestId("admin-workspace-budget").fill("12.1234567");
    await page.getByTestId("admin-workspace-save").click();
    await expect(page.getByTestId("workspace-detail-error")).toContainText(
      en["admin.workspaces.budgetInvalid"],
    );
    await page.getByTestId("admin-workspace-budget").fill("7.250000");

    // Archive, then restore.
    await page.getByTestId("admin-workspace-archive").click();
    await expect(page.getByTestId("workspace-archive-dialog")).toBeVisible();
    await page.getByTestId("confirm-accept").click();
    await expect(page.getByTestId("workspace-archive-dialog")).toBeHidden();
    await expect(
      rowByText(page, "workspace-row", name).locator(".chip", {
        hasText: en["enum.workspace_status_archived"],
      }),
    ).toBeVisible();
    await expect(page.getByTestId("admin-workspace-unarchive")).toBeVisible();

    await page.getByTestId("admin-workspace-unarchive").click();
    await expect(page.getByTestId("workspace-unarchive-dialog")).toBeVisible();
    await page.getByTestId("confirm-accept").click();
    await expect(page.getByTestId("workspace-unarchive-dialog")).toBeHidden();
    await expect(page.getByTestId("admin-workspace-archive")).toBeVisible();
  } finally {
    await archiveQuietly(page, workspaceId);
  }
});

test("member role changes, removal, re-add, and last-owner guard use the real Hub", async ({
  page,
}) => {
  await openAdmin(page);
  await openSection(page, "members");
  const member = rowByText(page, "member-row", SECOND_MEMBER_EMAIL);
  await expect(member).toBeVisible();
  await member.click();

  await page.getByTestId("member-role-select").selectOption("admin");
  await page.getByTestId("member-save").click();
  await expect(member.locator(".chip")).toContainText(en["enum.workspace_role_admin"]);

  await page.getByTestId("member-remove").click();
  await expect(page.getByTestId("member-remove-dialog")).toBeVisible();
  await page.getByTestId("confirm-accept").click();
  await expect(page.getByTestId("member-remove-dialog")).toBeHidden();
  await expect(rowByText(page, "member-row", SECOND_MEMBER_EMAIL)).toHaveCount(0);

  await page.getByTestId("admin-primary-action").click();
  await expect(page.getByTestId("member-add-dialog")).toBeVisible();
  await page.getByTestId("member-add-identity").fill(SECOND_MEMBER_EMAIL);
  await page.getByTestId("member-add-role").selectOption("member");
  await page.getByTestId("member-add-submit").click();
  await expect(page.getByTestId("member-add-dialog")).toBeHidden();
  const restored = rowByText(page, "member-row", SECOND_MEMBER_EMAIL);
  await expect(restored).toBeVisible();
  await expect(restored.locator(".chip")).toContainText(en["enum.workspace_role_member"]);

  // The only owner cannot be removed; the server's FailedPrecondition surfaces.
  await rowByText(page, "member-row", OWNER_EMAIL).click();
  await page.getByTestId("member-remove").click();
  await expect(page.getByTestId("member-remove-dialog")).toBeVisible();
  await page.getByTestId("confirm-accept").click();
  await expect(page.getByTestId("confirm-error")).toContainText(en["error.server.lastOwner"]);
  await page.getByTestId("confirm-cancel").click();
  await expect(rowByText(page, "member-row", OWNER_EMAIL)).toBeVisible();
});

test("device workspace access can be updated and removed, then restored", async ({ page }) => {
  const deviceName = "e2e-granted-device";
  let deviceId = "";
  await openAdmin(page);
  await openSection(page, "devices");
  await rowByText(page, "device-row", deviceName).click();
  deviceId = (await page.getByTestId("device-id").innerText()).trim();
  expect(deviceId).toMatch(/^[0-9a-f-]{36}$/i);

  try {
    await expect(page.getByTestId("device-grant")).toContainText(
      en["enum.device_access_mode_execute"],
    );
    await page.getByTestId("device-grant-mode").selectOption("read_only");
    await page.getByTestId("device-grant-save").click();
    await expect(page.getByTestId("device-grant")).toContainText(
      en["enum.device_access_mode_read_only"],
    );

    await page.getByTestId("device-grant-mode").selectOption("execute");
    await page.getByTestId("device-grant-save").click();
    await expect(page.getByTestId("device-grant")).toContainText(
      en["enum.device_access_mode_execute"],
    );

    // Removing the grant scopes the device out of ListDevices for this workspace.
    await page.getByTestId("device-grant-remove").click();
    await expect(rowByText(page, "device-row", deviceName)).toHaveCount(0);
  } finally {
    // Restore the seeded grant so later board/session specs keep their fixture.
    if (deviceId) {
      await page
        .evaluate(
          async ({ deviceId, workspaceId }) => {
            const token = localStorage.getItem("agentmesh.web.access_token");
            await fetch("/auth.v1.AuthService/ManageDeviceWorkspace", {
              method: "POST",
              headers: {
                "Content-Type": "application/json",
                "Connect-Protocol-Version": "1",
                Accept: "application/json",
                Authorization: `Bearer ${token}`,
                "X-Workspace-Id": workspaceId,
              },
              body: JSON.stringify({
                workspaceId,
                deviceId,
                accessMode: "DEVICE_ACCESS_MODE_EXECUTE",
                action: "MEMBERSHIP_ACTION_UPSERT",
                idempotencyKey: crypto.randomUUID(),
              }),
            });
          },
          { deviceId, workspaceId: WORKSPACE_ID },
        )
        .catch(() => {});
      await page.getByTestId("admin-refresh").click();
    }
  }

  await rowByText(page, "device-row", deviceName).click();
  await expect(page.getByTestId("device-grant")).toContainText(
    en["enum.device_access_mode_execute"],
  );
});

test("enrollment token is shown once, joins a real device, and revokes it", async ({ page }) => {
  const deviceName = `Web UI Joined ${crypto.randomUUID().slice(0, 8)}`;
  await openAdmin(page);
  await openSection(page, "devices");

  await page.getByTestId("admin-primary-action").click();
  await expect(page.getByTestId("enroll-dialog")).toBeVisible();
  await page.getByTestId("enroll-role").selectOption("worker_node");
  await page.getByTestId("enroll-ttl").selectOption("900");
  await page.getByTestId("enroll-note").fill("admin.spec.mjs join");
  await page.getByTestId("enroll-submit").click();
  await expect(page.getByTestId("enroll-dialog")).toBeHidden();

  const tokenNode = page.getByTestId("admin-enroll-secret");
  await expect(tokenNode).toBeVisible();
  const token = (await tokenNode.innerText()).trim();
  expect(token.length).toBeGreaterThan(10);
  await expect(page.getByTestId("admin-enroll-join")).toContainText(token);

  // The plaintext token must never be persisted by the browser.
  const storage = await page.evaluate(() => Object.values(window.localStorage).join("\n"));
  expect(storage).not.toContain(token);

  // Leaving and reloading loses the one-time material.
  await page.reload();
  await expect(page.getByTestId("app-view")).toBeVisible();
  await waitForWorkspaces(page);
  await page.getByTestId(ADMIN_TAB).click();
  await openSection(page, "devices");
  await expect(page.getByTestId("admin-enroll-token")).toHaveCount(0);

  // Join through the real enrollment RPC with the token the UI minted.
  const joined = await page.evaluate(
    async ({ token, deviceName }) => {
      const bytes = crypto.getRandomValues(new Uint8Array(32));
      const wgPublicKey = btoa(String.fromCharCode(...bytes));
      const response = await fetch("/enrollment.v1.EnrollmentService/JoinMesh", {
        method: "POST",
        headers: {
          "Content-Type": "application/json",
          "Connect-Protocol-Version": "1",
          Accept: "application/json",
        },
        body: JSON.stringify({
          token,
          deviceFingerprint: `admin-e2e-${crypto.randomUUID()}`,
          name: deviceName,
          deviceType: "DEVICE_TYPE_SERVER_NODE",
          wgPublicKey,
          protocolVersion: "v1",
          supportedBuiltinKeys: [],
        }),
      });
      const text = await response.text();
      if (!response.ok) throw new Error(`JoinMesh ${response.status}: ${text.slice(0, 300)}`);
      return JSON.parse(text);
    },
    { token, deviceName },
  );
  expect(joined.deviceId).toMatch(/^[0-9a-f-]{36}$/i);

  await page.getByTestId("admin-refresh").click();
  const joinedRow = rowByText(page, "device-row", deviceName);
  await expect(joinedRow).toBeVisible();
  await joinedRow.click();

  await page.getByTestId("device-revoke").click();
  await expect(page.getByTestId("device-revoke-dialog")).toBeVisible();
  await page.getByTestId("confirm-accept").click();
  await expect(page.getByTestId("device-revoke-dialog")).toBeHidden();
  await expect(joinedRow).toContainText(en["enum.device_status_revoked"]);

  await page.getByTestId("device-filter-revoked").click();
  await expect(rowByText(page, "device-row", deviceName)).toBeVisible();
});

test("members and viewers never see the admin console and cannot mutate", async ({
  browser,
  page,
}) => {
  // Load the owner page once so HUB_URL/baseURL and auth init are exercised.
  await login(page);

  const member = await sessionFor(browser, SECOND_MEMBER_EMAIL, SECOND_MEMBER_PASSWORD);
  try {
    await expect(member.page.getByTestId(ADMIN_TAB)).toBeHidden();
    await expect(member.page.getByTestId("bn-admin")).toBeHidden();
    const roster = await rpcStatus(
      member.page,
      "/admin.v1.AdminService/ListWorkspaceMembers",
      { workspaceId: WORKSPACE_ID },
    );
    expect(roster.status).toBe(403);
    const update = await rpcStatus(member.page, "/auth.v1.AuthService/UpdateWorkspace", {
      workspaceId: WORKSPACE_ID,
      name: "member-should-not-rename",
      idempotencyKey: crypto.randomUUID(),
    });
    expect(update.status).toBe(403);
  } finally {
    await member.context.close();
  }

  const viewer = await sessionFor(browser, VIEWER_EMAIL, VIEWER_PASSWORD);
  try {
    await expect(viewer.page.getByTestId(ADMIN_TAB)).toBeHidden();
    await expect(viewer.page.getByTestId("bn-admin")).toBeHidden();
    const roster = await rpcStatus(
      viewer.page,
      "/admin.v1.AdminService/ListWorkspaceMembers",
      { workspaceId: WORKSPACE_ID },
    );
    expect(roster.status).toBe(403);
    const update = await rpcStatus(viewer.page, "/auth.v1.AuthService/UpdateWorkspace", {
      workspaceId: WORKSPACE_ID,
      name: "viewer-should-not-rename",
      idempotencyKey: crypto.randomUUID(),
    });
    expect(update.status).toBe(403);
    // A viewer may still read granted devices: read access is not an admin control.
    const devices = await rpcStatus(viewer.page, "/admin.v1.AdminService/ListDevices", {
      workspaceId: WORKSPACE_ID,
    });
    expect(devices.status).toBe(200);
  } finally {
    await viewer.context.close();
  }
});
