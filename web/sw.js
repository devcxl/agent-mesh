/* Agent Mesh light-client service worker: app-shell cache, offline fallback, Web Push.
 *
 * Registered as a module worker (see web/pwa.js) so notification fallback copy
 * comes from the same i18n catalogs as the page instead of duplicated strings.
 * The service worker has no localStorage, so its locale follows
 * navigator.languages; the page's explicit choice still drives the app shell.
 */

import { t } from "./i18n/index.js";

const CACHE = "agentmesh-shell-v12";
const SHELL = [
  "./",
  "./index.html",
  "./styles.css",
  "./app.js",
  "./admin.js",
  "./admin-api.js",
  "./admin-dialogs.js",
  "./admin-render.js",
  "./admin-agents.js",
  "./admin-agents-dialogs.js",
  "./admin-catalog.js",
  "./admin-catalog-api.js",
  "./admin-catalog-render.js",
  "./admin-catalog-dialogs.js",
  "./admin-kit.js",
  "./admin-usage.js",
  "./admin-memory.js",
  "./admin-a2a.js",
  "./admin-audit.js",
  "./admin-delivery.js",
  "./api.js",
  "./board.js",
  "./board-drag.js",
  "./board-render.js",
  "./checkpoints.js",
  "./chrome.js",
  "./commands.js",
  "./deeplink.js",
  "./dialog-kit.js",
  "./dom.js",
  "./file-dialogs.js",
  "./file-transfer.js",
  "./file-upload.js",
  "./files.js",
  "./inbox.js",
  "./mesh.js",
  "./palette.js",
  "./passkey.js",
  "./pwa.js",
  "./session.js",
  "./session-api.js",
  "./session-composer.js",
  "./session-format.js",
  "./session-history.js",
  "./sessions.js",
  "./settings.js",
  "./sse.js",
  "./tag-manager.js",
  "./task-actions.js",
  "./task-api.js",
  "./task-deps.js",
  "./task-dialogs.js",
  "./task-inspector.js",
  "./task-tags.js",
  "./theme-init.js",
  "./theme.js",
  "./views.js",
  "./i18n/index.js",
  "./i18n/en.js",
  "./i18n/zh-CN.js",
  "./manifest.webmanifest",
  "./config.json",
  "./icon.svg",
  "./fonts/archivo-latin-var.woff2",
  "./fonts/ibm-plex-mono-latin-400.woff2",
  "./fonts/ibm-plex-mono-latin-500.woff2",
];

const INDEX_URL = new URL("./index.html", self.registration.scope).href;
// Only the app shell is cached. Caching every same-origin GET would grow the
// cache without bound as users navigate deep-linked SPA routes.
const SHELL_PATHS = new Set(
  SHELL.map((entry) => new URL(entry, self.registration.scope).pathname),
);

self.addEventListener("install", (event) => {
  event.waitUntil(
    caches
      .open(CACHE)
      .then((cache) => cache.addAll(SHELL))
      .then(() => self.skipWaiting())
      .catch(() => self.skipWaiting()),
  );
});

self.addEventListener("activate", (event) => {
  event.waitUntil(
    caches
      .keys()
      .then((keys) => Promise.all(keys.filter((key) => key !== CACHE).map((key) => caches.delete(key))))
      .then(() => self.clients.claim()),
  );
});

self.addEventListener("message", (event) => {
  if (event.data && event.data.type === "SKIP_WAITING") self.skipWaiting();
});

self.addEventListener("fetch", (event) => {
  const request = event.request;
  if (request.method !== "GET") return;

  const url = new URL(request.url);
  if (url.origin !== self.location.origin) return;
  if (isApiRequest(url.pathname)) return;

  if (request.mode === "navigate") {
    // Cache deep-linked routes under index.html only; otherwise every
    // /workspace/<id>/task/<id> URL would create a permanent cache entry.
    event.respondWith(networkFirst(request, INDEX_URL, INDEX_URL));
    return;
  }

  if (!SHELL_PATHS.has(url.pathname)) {
    event.respondWith(fetch(request));
    return;
  }
  event.respondWith(networkFirst(request, null, request));
});

async function networkFirst(request, fallbackUrl, cacheKey) {
  const cache = await caches.open(CACHE);
  try {
    const response = await fetch(request);
    if (response && response.ok && cacheKey) {
      cache.put(cacheKey, response.clone());
    }
    return response;
  } catch {
    const cached = await cache.match(request);
    if (cached) return cached;
    if (fallbackUrl) {
      const index = await cache.match(INDEX_URL);
      if (index) return index;
    }
    return new Response("Offline", {
      status: 503,
      headers: { "Content-Type": "text/plain; charset=utf-8" },
    });
  }
}

function isApiRequest(pathname) {
  return (
    pathname.startsWith("/auth.v1.") ||
    pathname.startsWith("/admin.v1.") ||
    pathname.startsWith("/hub.v1.") ||
    pathname.startsWith("/task.v1.") ||
    pathname.startsWith("/tool.v1.") ||
    pathname.startsWith("/tagging.v1.") ||
    pathname.startsWith("/a2a.v1.") ||
    pathname.startsWith("/enrollment.v1.") ||
    pathname.startsWith("/v1/streams/") ||
    pathname === "/healthz" ||
    pathname.startsWith("/objects")
  );
}

self.addEventListener("push", (event) => {
  let payload = {};
  if (event.data) {
    try {
      payload = event.data.json();
    } catch {
      payload = { summary: event.data.text() };
    }
  }

  const title = payload.title || t("sw.notification.title");
  const body = payload.summary || payload.body || t("sw.notification.body");
  const deepLink = payload.deep_link || payload.url || "./";
  const tag = payload.approval_batch_id || payload.approval_id || payload.event_type || "agentmesh";

  event.waitUntil(
    self.registration.showNotification(title, {
      body,
      tag,
      renotify: true,
      icon: new URL("./icon.svg", self.registration.scope).href,
      badge: new URL("./icon.svg", self.registration.scope).href,
      data: { url: deepLink, event: payload.event_type || "" },
    }),
  );
});

self.addEventListener("notificationclick", (event) => {
  event.waitUntil(handleNotificationClick(event.notification, self.clients));
});

// handleNotificationClick focuses an existing same-origin tab or opens the
// deep link. Kept as a named function (exposed below) so the browser E2E suite
// can drive it directly: Chromium/Playwright cannot synthesize a real
// NotificationEvent, so the only way to cover click routing is to invoke this
// handler from the service worker context.
async function handleNotificationClick(notification, clients) {
  if (notification && typeof notification.close === "function") notification.close();
  const target = toSameOrigin(notification && notification.data && notification.data.url);

  const windows = await clients.matchAll({ type: "window", includeUncontrolled: true });
  const sameOrigin = windows.filter(
    (client) => new URL(client.url).origin === self.location.origin,
  );
  for (const client of sameOrigin) {
    // Prefer the tab already showing the target; only navigate when the
    // deep link actually points somewhere else.
    const current = new URL(client.url, self.registration.scope).href;
    if (current === target) {
      try {
        await client.focus();
        return target;
      } catch {
        // The client may have closed between matchAll and focus; fall through
        // so the deep link is still delivered via openWindow below.
      }
    }
  }
  const focused = sameOrigin[0];
  if (focused) {
    try {
      await focused.focus();
      if (typeof focused.navigate === "function") {
        const navigated = await focused.navigate(target).catch(() => null);
        if (navigated) return target;
      }
    } catch {
      // Focus/navigate can reject for a client that is going away; opening a
      // new window is the safe fallback instead of dropping the click.
    }
  }
  await clients.openWindow(target);
  return target;
}

// Browsers may rotate the push subscription. Re-subscribe with the same VAPID
// key and let open tabs re-register the new endpoint with the Hub.
self.addEventListener("pushsubscriptionchange", (event) => {
  event.waitUntil(
    handlePushSubscriptionChange({
      pushManager: self.registration.pushManager,
      clients: self.clients,
      loadConfig: () => fetch("/config.json", { cache: "no-store" }).then((r) => r.json()),
    }),
  );
});

// handlePushSubscriptionChange re-subscribes with the Hub VAPID key and notifies
// open windows. Dependencies are injected so the E2E suite can cover the
// rotation path without contacting a real push service (Chromium's
// pushManager.subscribe requires network access to the browser's push
// service, which is unavailable in CI).
async function handlePushSubscriptionChange({ pushManager, clients, loadConfig }) {
  try {
    const config = await loadConfig();
    const key = (config.vapidPublicKey || config.vapid_public_key || "").trim();
    if (!key) return null;
    const subscription = await pushManager.subscribe({
      userVisibleOnly: true,
      applicationServerKey: urlBase64ToKey(key),
    });
    const all = await clients.matchAll({ type: "window", includeUncontrolled: true });
    for (const client of all) {
      client.postMessage({ type: "PUSH_SUBSCRIPTION_CHANGED", subscription: subscription.toJSON() });
    }
    return subscription;
  } catch {
    // The next app visit re-registers through the normal enable flow.
    return null;
  }
}

function urlBase64ToKey(base64) {
  const padded = (base64 + "=".repeat((4 - (base64.length % 4)) % 4))
    .replace(/-/g, "+")
    .replace(/_/g, "/");
  const raw = self.atob(padded);
  const bytes = new Uint8Array(raw.length);
  for (let i = 0; i < raw.length; i += 1) bytes[i] = raw.charCodeAt(i);
  return bytes;
}

function toSameOrigin(raw) {
  const home = new URL("./", self.registration.scope).href;
  if (!raw) return home;
  try {
    const url = new URL(raw, self.registration.scope);
    if (url.origin === self.location.origin) return url.href;
    if (url.protocol !== "agentmesh:") return home;

    const host = url.hostname;
    const parts = url.pathname.split("/").filter(Boolean);
    let path = "/";
    let search = url.searchParams;

    if (host === "workspace") {
      // agentmesh://workspace/<ws>/task/<id> maps to
      // /workspace/<ws>/task/<id>; dropping the /workspace prefix breaks the
      // SPA router.
      path = `/workspace${url.pathname || "/"}`;
    } else if (host === "approval" && parts[0]) {
      search = new URLSearchParams(url.searchParams);
      search.set("approval", parts[0]);
    } else if (host === "session" && parts[0]) {
      search = new URLSearchParams(url.searchParams);
      search.set("session", parts[0]);
    }

    const query = search.toString();
    return new URL(`${path}${query ? `?${query}` : ""}`, self.registration.scope).href;
  } catch {
    return home;
  }
}

// Test seam for web/e2e. These references expose no data or secrets; they let
// the Playwright suite invoke click/rotation handlers that CDP cannot trigger
// natively (NotificationEvent construction is unavailable in a service worker).
self.__agentMeshSW = {
  handleNotificationClick,
  handlePushSubscriptionChange,
  toSameOrigin,
};
