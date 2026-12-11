// Shared fixtures for the Web Push browser E2E.

import { expect } from "@playwright/test";

export const WORKSPACE_ID = "11111111-1111-4111-8111-111111111111";
export const TASK_ID = "22222222-2222-4222-8222-222222222222";
export const SESSION_ID = "33333333-3333-4333-8333-333333333333";
export const APPROVAL_ID = "44444444-4444-4444-8444-444444444444";
export const BATCH_ID = "55555555-5555-4555-8555-555555555555";

const API_PREFIXES = [
  "/auth.v1.",
  "/hub.v1.",
  "/task.v1.",
  "/tool.v1.",
  "/tagging.v1.",
  "/a2a.v1.",
  "/enrollment.v1.",
  "/v1/streams/",
  "/objects",
];

function apiResponse(pathname) {
  if (pathname.endsWith("/AuthService/ListWorkspaces")) {
    return { workspaces: [{ id: WORKSPACE_ID, name: "E2E Workspace" }] };
  }
  if (pathname.endsWith("/AuthService/RefreshToken")) {
    return { accessToken: "e2e-access", refreshToken: "e2e-refresh" };
  }
  if (pathname.endsWith("/AuthService/LoginLocal")) {
    return {
      accessToken: "e2e-access",
      refreshToken: "e2e-refresh",
      user: { id: WORKSPACE_ID, email: "e2e@example.test", displayName: "E2E" },
    };
  }
  if (pathname.endsWith("/NotificationChannelService/ListNotificationChannels")) {
    return { channels: [] };
  }
  if (pathname.endsWith("/NotificationChannelService/TestNotificationChannel")) {
    return { delivered: true };
  }
  return {};
}

// Intercepts every Hub HTTP/SSE endpoint so the suite never reaches the network.
// Static app-shell requests (and the runtime config.json) are served by
// server.mjs; anything cross-origin is refused.
export async function installHubMocks(context, appOrigin) {
  await context.route("**/*", async (route) => {
    const url = new URL(route.request().url());

    if (url.origin !== appOrigin) {
      await route.fulfill({ status: 204, body: "" });
      return;
    }

    if (API_PREFIXES.some((prefix) => url.pathname.startsWith(prefix))) {
      if (url.pathname.startsWith("/v1/streams/")) {
        await route.fulfill({
          status: 200,
          headers: { "Content-Type": "text/event-stream", "Cache-Control": "no-cache" },
          body: "",
        });
        return;
      }
      await route.fulfill({
        status: 200,
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(apiResponse(url.pathname)),
      });
      return;
    }

    await route.continue();
  });
}

// activeServiceWorker waits for the real /sw.js worker to appear and returns
// the Playwright Worker handle for evaluating inside its global scope.
export async function activeServiceWorker(context) {
  await expect
    .poll(() => context.serviceWorkers().filter((worker) => worker.url().includes("/sw.js")).length)
    .toBeGreaterThan(0);
  return context.serviceWorkers().find((worker) => worker.url().includes("/sw.js"));
}

// deliverPushMessage sends a real synthetic push through Chrome DevTools
// Protocol (ServiceWorker.deliverPushMessage), bypassing any external push
// service while still exercising the browser's push-event dispatch. The
// ServiceWorker domain is exposed on page targets in current Chromium (not the
// browser target), so the session is created from the page.
export async function deliverPushMessage(context, page, origin, data) {
  const session = await context.newCDPSession(page);
  const registrations = new Map();

  session.on("ServiceWorker.workerRegistrationUpdated", (event) => {
    for (const registration of event.registrations) {
      registrations.set(registration.registrationId, registration);
    }
  });

  await session.send("ServiceWorker.enable");
  await expect
    .poll(
      () =>
        [...registrations.values()].filter(
          (registration) => !registration.isDeleted && registration.scopeURL.startsWith(origin),
        ).length,
    )
    .toBeGreaterThan(0);

  const registration = [...registrations.values()].find(
    (candidate) => !candidate.isDeleted && candidate.scopeURL.startsWith(origin),
  );

  await session.send("ServiceWorker.deliverPushMessage", {
    origin,
    registrationId: registration.registrationId,
    data,
  });
  return registration.registrationId;
}

// installShowNotificationRecorder replaces the real notification platform call
// with an in-worker recorder. This is the documented test seam: CDP exposes no
// event for "a notification was shown", and headless Chromium cannot be
// inspected for OS notifications.
export async function installShowNotificationRecorder(worker) {
  await worker.evaluate(() => {
    self.__e2eShown = [];
    const record = async (title, options) => {
      self.__e2eShown.push({ title: String(title), options: options || {} });
    };
    const prototype = Object.getPrototypeOf(self.registration);
    if (prototype && "showNotification" in prototype) {
      prototype.showNotification = record;
    } else {
      self.registration.showNotification = record;
    }
  });
}

export async function readShownNotifications(worker) {
  return worker.evaluate(() => self.__e2eShown || []);
}
