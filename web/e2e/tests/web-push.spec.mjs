// Real-browser Web Push E2E for the PWA service worker (P1-31).
//
// These tests exercise web/sw.js in Chromium:
//   * service worker registration/activation and page control
//   * a synthetic push delivered via CDP (ServiceWorker.deliverPushMessage)
//   * notification payload mapping (title/body/tag/deep link)
//   * notification click routing (deep-link rewriting + focus/navigate/open)
//   * pushsubscriptionchange rotation logic with an injected push manager
//
// What this does NOT cover: encryption against Google/Mozilla push services or
// VAPID JWT signing. Those run in the Hub's Go httptest coverage. No external
// network, push service, or VAPID private key is used here.

import { expect, test } from "@playwright/test";
import {
  APPROVAL_ID,
  BATCH_ID,
  SESSION_ID,
  TASK_ID,
  WORKSPACE_ID,
  activeServiceWorker,
  deliverPushMessage,
  installHubMocks,
  installShowNotificationRecorder,
  readShownNotifications,
} from "./helpers.mjs";

let origin;

test.beforeEach(async ({ context, page, baseURL }) => {
  origin = new URL(baseURL).origin;
  await installHubMocks(context, origin);
  // Pin the English locale so notification fallback copy and any rendered
  // labels never depend on the host browser language.
  await page.addInitScript(() => {
    try {
      window.localStorage.setItem("agentmesh.locale", "en");
    } catch {
      // Opaque origin before navigation; the app falls back to en.
    }
  });
});

async function activateWorker(page, context) {
  await page.goto("/");
  await page.evaluate(async () => {
    await navigator.serviceWorker.ready;
  });
  return activeServiceWorker(context);
}

test.describe("service worker lifecycle", () => {
  test("registers the real sw.js and activates as the page controller", async ({ page, context }) => {
    await page.goto("/");

    await expect
      .poll(() =>
        page.evaluate(async () => {
          const ready = await navigator.serviceWorker.ready;
          return ready.active ? ready.active.state : "";
        }),
      )
      .toBe("activated");

    const registration = await page.evaluate(async () => {
      const ready = await navigator.serviceWorker.ready;
      return {
        scope: ready.scope,
        scriptURL: ready.active ? ready.active.scriptURL : "",
        controlled: navigator.serviceWorker.controller !== null,
      };
    });

    expect(registration.scriptURL).toContain("/sw.js");
    expect(registration.scope).toBe(`${origin}/`);

    await expect
      .poll(() => page.evaluate(() => navigator.serviceWorker.controller !== null))
      .toBe(true);

    const worker = await activeServiceWorker(context);
    expect(worker.url()).toContain("/sw.js");
  });

  test("grants notification permission for the test origin", async ({ page, context }) => {
    await context.grantPermissions(["notifications"], { origin });
    await page.goto("/");
    expect(await page.evaluate(() => Notification.permission)).toBe("granted");
  });
});

test.describe("push delivery", () => {
  test("delivers a Hub approval payload and shows the expected notification", async ({
    page,
    context,
  }) => {
    await context.grantPermissions(["notifications"], { origin });
    const worker = await activateWorker(page, context);
    await installShowNotificationRecorder(worker);

    const payload = {
      event_type: "approval.required",
      workspace_id: WORKSPACE_ID,
      task_id: TASK_ID,
      session_id: SESSION_ID,
      approval_batch_id: BATCH_ID,
      approval_id: APPROVAL_ID,
      title: "Approval required: deploy",
      summary: "A deploy is waiting for review.",
      deep_link: `agentmesh://workspace/${WORKSPACE_ID}/task/${TASK_ID}?approval=${APPROVAL_ID}`,
      timestamp: "2026-01-01T00:00:00Z",
    };

    await deliverPushMessage(context, page, origin, JSON.stringify(payload));
    await expect.poll(async () => (await readShownNotifications(worker)).length).toBe(1);

    const [shown] = await readShownNotifications(worker);
    expect(shown.title).toBe(payload.title);
    expect(shown.options.body).toBe(payload.summary);
    expect(shown.options.tag).toBe(BATCH_ID);
    expect(shown.options.renotify).toBe(true);
    expect(shown.options.data).toEqual({
      url: payload.deep_link,
      event: "approval.required",
    });
    expect(shown.options.icon).toMatch(/\/icon\.svg$/);
    expect(shown.options.badge).toMatch(/\/icon\.svg$/);
  });

  test("accepts a minimal title/body/url payload and defaults the tag", async ({
    page,
    context,
  }) => {
    await context.grantPermissions(["notifications"], { origin });
    const worker = await activateWorker(page, context);
    await installShowNotificationRecorder(worker);

    const payload = {
      title: "Board update",
      body: "Task moved to review",
      url: `/workspace/${WORKSPACE_ID}/task/${TASK_ID}`,
    };
    await deliverPushMessage(context, page, origin, JSON.stringify(payload));
    await expect.poll(async () => (await readShownNotifications(worker)).length).toBe(1);

    const [shown] = await readShownNotifications(worker);
    expect(shown.title).toBe("Board update");
    expect(shown.options.body).toBe("Task moved to review");
    expect(shown.options.tag).toBe("agentmesh");
    expect(shown.options.data.url).toBe(payload.url);
    expect(shown.options.data.event).toBe("");
  });

  test("falls back to a plain-text summary for non-JSON push data", async ({
    page,
    context,
  }) => {
    await context.grantPermissions(["notifications"], { origin });
    const worker = await activateWorker(page, context);
    await installShowNotificationRecorder(worker);

    await deliverPushMessage(context, page, origin, "plain text push");
    await expect.poll(async () => (await readShownNotifications(worker)).length).toBe(1);

    const [shown] = await readShownNotifications(worker);
    expect(shown.title).toBe("Agent Mesh");
    expect(shown.options.body).toBe("plain text push");
    expect(shown.options.tag).toBe("agentmesh");
  });
});

test.describe("notification click routing", () => {
  test("opens the /workspace/<id>/task/<id> deep link without dropping the prefix", async ({
    page,
    context,
  }) => {
    const worker = await activateWorker(page, context);
    const deepLink = `agentmesh://workspace/${WORKSPACE_ID}/task/${TASK_ID}?approval=${APPROVAL_ID}`;

    const result = await worker.evaluate(async (url) => {
      const opened = [];
      const target = await self.__agentMeshSW.handleNotificationClick(
        { data: { url }, close() {} },
        {
          matchAll: async () => [],
          openWindow: async (target) => {
            opened.push(target);
            return null;
          },
        },
      );
      return { target, opened };
    }, deepLink);

    expect(result.target).toBe(
      `${origin}/workspace/${WORKSPACE_ID}/task/${TASK_ID}?approval=${APPROVAL_ID}`,
    );
    expect(result.opened).toEqual([result.target]);
  });

  test("focuses a tab that already shows the target instead of reopening it", async ({
    page,
    context,
  }) => {
    const worker = await activateWorker(page, context);
    const deepLink = `agentmesh://workspace/${WORKSPACE_ID}/task/${TASK_ID}`;

    const events = await worker.evaluate(async (url) => {
      const log = [];
      const target = self.__agentMeshSW.toSameOrigin(url);
      await self.__agentMeshSW.handleNotificationClick(
        { data: { url }, close: () => log.push("close") },
        {
          matchAll: async () => [
            {
              url: target,
              focus: async () => log.push("focus"),
              navigate: async () => log.push("navigate"),
            },
          ],
          openWindow: async (opened) => log.push(`open:${opened}`),
        },
      );
      return log;
    }, deepLink);

    expect(events).toEqual(["close", "focus"]);
  });

  test("navigates an existing tab when its URL differs from the target", async ({
    page,
    context,
  }) => {
    const worker = await activateWorker(page, context);
    const deepLink = `agentmesh://workspace/${WORKSPACE_ID}/task/${TASK_ID}`;
    const expected = `${origin}/workspace/${WORKSPACE_ID}/task/${TASK_ID}`;

    const events = await worker.evaluate(async (url) => {
      const log = [];
      await self.__agentMeshSW.handleNotificationClick(
        { data: { url }, close: () => log.push("close") },
        {
          matchAll: async () => [
            {
              url: `${self.location.origin}/board`,
              focus: async () => log.push("focus"),
              navigate: async (target) => {
                log.push(`navigate:${target}`);
                return {};
              },
            },
          ],
          openWindow: async (opened) => log.push(`open:${opened}`),
        },
      );
      return log;
    }, deepLink);

    expect(events).toEqual(["close", "focus", `navigate:${expected}`]);
  });

  test("falls back to openWindow when existing tabs decline navigation and for cross-origin clients", async ({
    page,
    context,
  }) => {
    const worker = await activateWorker(page, context);
    const deepLink = `agentmesh://workspace/${WORKSPACE_ID}/task/${TASK_ID}`;
    const expected = `${origin}/workspace/${WORKSPACE_ID}/task/${TASK_ID}`;

    const events = await worker.evaluate(async (url) => {
      const log = [];
      await self.__agentMeshSW.handleNotificationClick(
        { data: { url }, close: () => log.push("close") },
        {
          matchAll: async () => [
            {
              // A different-origin tab must be ignored by the handler.
              url: "https://evil.example/phish",
              focus: async () => log.push("focus-evil"),
            },
            {
              url: `${self.location.origin}/board`,
              focus: async () => log.push("focus"),
              navigate: async () => null,
            },
          ],
          openWindow: async (opened) => log.push(`open:${opened}`),
        },
      );
      return log;
    }, deepLink);

    expect(events).toEqual(["close", "focus", `open:${expected}`]);
  });

  test("still opens the deep link when focusing an existing tab rejects", async ({ page, context }) => {
    const worker = await activateWorker(page, context);
    const deepLink = `agentmesh://workspace/${WORKSPACE_ID}/task/${TASK_ID}`;
    const expected = `${origin}/workspace/${WORKSPACE_ID}/task/${TASK_ID}`;

    const events = await worker.evaluate(async (url) => {
      const log = [];
      await self.__agentMeshSW.handleNotificationClick(
        { data: { url }, close: () => log.push("close") },
        {
          matchAll: async () => [
            {
              url: `${self.location.origin}/board`,
              focus: async () => {
                throw new Error("client disappeared");
              },
              navigate: async (target) => {
                log.push(`navigate:${target}`);
                return {};
              },
            },
          ],
          openWindow: async (opened) => log.push(`open:${opened}`),
        },
      );
      return log;
    }, deepLink);

    expect(events).toEqual(["close", `open:${expected}`]);
  });

  test("resolves agentmesh:// and HTTPS deep links to same-origin SPA routes", async ({
    page,
    context,
  }) => {
    const worker = await activateWorker(page, context);

    const resolved = await worker.evaluate(
      (ids) => {
        const resolve = self.__agentMeshSW.toSameOrigin;
        return {
          workspace: resolve(
            `agentmesh://workspace/${ids.workspace}/task/${ids.task}?approval=${ids.approval}`,
          ),
          workspaceSession: resolve(`agentmesh://workspace/${ids.workspace}/session/${ids.session}`),
          https: resolve(`${self.location.origin}/workspace/${ids.workspace}/task/${ids.task}`),
          relative: resolve(`/workspace/${ids.workspace}/task/${ids.task}`),
          query: resolve(`/?workspace=${ids.workspace}&task=${ids.task}`),
          sessionShorthand: resolve(`agentmesh://session/${ids.session}`),
          approvalShorthand: resolve(`agentmesh://approval/${ids.approval}`),
          external: resolve("https://evil.example/steal"),
          invalid: resolve("http://["),
        };
      },
      { workspace: WORKSPACE_ID, task: TASK_ID, session: SESSION_ID, approval: APPROVAL_ID },
    );

    expect(resolved.workspace).toBe(
      `${origin}/workspace/${WORKSPACE_ID}/task/${TASK_ID}?approval=${APPROVAL_ID}`,
    );
    expect(resolved.workspaceSession).toBe(
      `${origin}/workspace/${WORKSPACE_ID}/session/${SESSION_ID}`,
    );
    expect(resolved.https).toBe(`${origin}/workspace/${WORKSPACE_ID}/task/${TASK_ID}`);
    expect(resolved.relative).toBe(`${origin}/workspace/${WORKSPACE_ID}/task/${TASK_ID}`);
    expect(resolved.query).toBe(`${origin}/?workspace=${WORKSPACE_ID}&task=${TASK_ID}`);
    expect(resolved.sessionShorthand).toBe(`${origin}/?session=${SESSION_ID}`);
    expect(resolved.approvalShorthand).toBe(`${origin}/?approval=${APPROVAL_ID}`);
    expect(resolved.external).toBe(`${origin}/`);
    expect(resolved.invalid).toBe(`${origin}/`);
  });
});

test.describe("pushsubscriptionchange", () => {
  test("re-subscribes with the Hub VAPID key and notifies open windows", async ({
    page,
    context,
    request,
  }) => {
    const worker = await activateWorker(page, context);
    const config = await request.get("/config.json").then((response) => response.json());
    expect(typeof config.vapidPublicKey).toBe("string");
    expect(config.vapidPublicKey.length).toBeGreaterThan(80);

    const result = await worker.evaluate(async (vapidPublicKey) => {
      const messages = [];
      let subscribeOptions = null;
      const subscription = {
        endpoint: "https://push.example.invalid/v1/e2e-subscription",
        toJSON() {
          return {
            endpoint: this.endpoint,
            keys: { p256dh: "p256dh-test", auth: "auth-test" },
          };
        },
      };

      const returned = await self.__agentMeshSW.handlePushSubscriptionChange({
        pushManager: {
          subscribe: async (options) => {
            subscribeOptions = {
              userVisibleOnly: options.userVisibleOnly,
              keyLength: options.applicationServerKey.length,
              keyPrefix: options.applicationServerKey[0],
            };
            return subscription;
          },
        },
        clients: {
          matchAll: async () => [
            { postMessage: (message) => messages.push(message) },
          ],
        },
        loadConfig: async () => ({ vapidPublicKey }),
      });

      return { returned: returned ? returned.toJSON() : null, subscribeOptions, messages };
    }, config.vapidPublicKey);

    expect(result.subscribeOptions).toEqual({
      userVisibleOnly: true,
      keyLength: 65,
      keyPrefix: 4,
    });
    expect(result.returned).toEqual({
      endpoint: "https://push.example.invalid/v1/e2e-subscription",
      keys: { p256dh: "p256dh-test", auth: "auth-test" },
    });
    expect(result.messages).toHaveLength(1);
    expect(result.messages[0].type).toBe("PUSH_SUBSCRIPTION_CHANGED");
    expect(result.messages[0].subscription.endpoint).toBe(
      "https://push.example.invalid/v1/e2e-subscription",
    );
  });

  test("does nothing when the Hub exposes no VAPID public key", async ({ page, context }) => {
    const worker = await activateWorker(page, context);
    const result = await worker.evaluate(async () => {
      let subscribed = false;
      const returned = await self.__agentMeshSW.handlePushSubscriptionChange({
        pushManager: {
          subscribe: async () => {
            subscribed = true;
            return null;
          },
        },
        clients: { matchAll: async () => [] },
        loadConfig: async () => ({ vapidPublicKey: "" }),
      });
      return { returned, subscribed };
    });

    expect(result.returned).toBeNull();
    expect(result.subscribed).toBe(false);
  });

  test("swallows subscribe/endpoint errors so the next app visit can recover", async ({
    page,
    context,
  }) => {
    const worker = await activateWorker(page, context);
    const result = await worker.evaluate(async () => {
      const returned = await self.__agentMeshSW.handlePushSubscriptionChange({
        pushManager: {
          subscribe: async () => {
            throw new Error("push service unavailable");
          },
        },
        clients: { matchAll: async () => [] },
        loadConfig: async () => ({ vapidPublicKey: "BOrValidLookingPublicKey" }),
      });
      return { returned };
    });

    expect(result.returned).toBeNull();
  });
});
