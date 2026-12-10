/* Agent Mesh light-client service worker: app-shell cache, offline fallback, Web Push. */

const CACHE = "agentmesh-shell-v2";
const SHELL = [
  "./",
  "./index.html",
  "./styles.css",
  "./app.js",
  "./api.js",
  "./board.js",
  "./deeplink.js",
  "./dom.js",
  "./inbox.js",
  "./pwa.js",
  "./session.js",
  "./sse.js",
  "./manifest.webmanifest",
  "./config.json",
  "./icon.svg",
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

  const title = payload.title || "Agent Mesh";
  const body = payload.summary || payload.body || "A workspace event needs attention.";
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
  event.notification.close();
  const target = toSameOrigin(event.notification.data && event.notification.data.url);

  event.waitUntil(
    (async () => {
      const windows = await self.clients.matchAll({ type: "window", includeUncontrolled: true });
      const sameOrigin = windows.filter(
        (client) => new URL(client.url).origin === self.location.origin,
      );
      for (const client of sameOrigin) {
        // Prefer the tab already showing the target; only navigate when the
        // deep link actually points somewhere else.
        const current = new URL(client.url, self.registration.scope).href;
        if (current === target) {
          await client.focus();
          return;
        }
      }
      const focused = sameOrigin[0];
      if (focused) {
        await focused.focus();
        if (typeof focused.navigate === "function") {
          const navigated = await focused.navigate(target).catch(() => null);
          if (navigated) return;
        }
      }
      await self.clients.openWindow(target);
    })(),
  );
});

// Browsers may rotate the push subscription. Re-subscribe with the same VAPID
// key and let open tabs re-register the new endpoint with the Hub.
self.addEventListener("pushsubscriptionchange", (event) => {
  event.waitUntil(
    (async () => {
      try {
        const config = await fetch("/config.json", { cache: "no-store" }).then((r) => r.json());
        const key = (config.vapidPublicKey || config.vapid_public_key || "").trim();
        if (!key) return;
        const subscription = await self.registration.pushManager.subscribe({
          userVisibleOnly: true,
          applicationServerKey: urlBase64ToKey(key),
        });
        const clients = await self.clients.matchAll({ type: "window", includeUncontrolled: true });
        for (const client of clients) {
          client.postMessage({ type: "PUSH_SUBSCRIPTION_CHANGED", subscription: subscription.toJSON() });
        }
      } catch {
        // The next app visit re-registers through the normal enable flow.
      }
    })(),
  );
});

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
