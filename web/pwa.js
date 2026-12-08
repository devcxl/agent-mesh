// Progressive-web-app plumbing: service worker registration and Web Push.

import { newIdempotencyKey, rpc } from "./api.js";

const SW_URL = "/sw.js";

export function pushSupported() {
  return (
    typeof window !== "undefined" &&
    "serviceWorker" in navigator &&
    "PushManager" in window &&
    "Notification" in window
  );
}

export async function registerServiceWorker() {
  if (!("serviceWorker" in navigator)) return null;
  try {
    const registration = await navigator.serviceWorker.register(SW_URL, { scope: "/" });
    return registration;
  } catch {
    // The app remains fully usable without offline caching.
    return null;
  }
}

export async function loadVAPIDPublicKey() {
  const injected = window.__AGENT_MESH_VAPID_PUBLIC_KEY__;
  if (typeof injected === "string" && injected.trim()) {
    return injected.trim();
  }
  try {
    const response = await fetch("/config.json", { cache: "no-store" });
    if (!response.ok) return "";
    const config = await response.json();
    const key = config.vapidPublicKey || config.vapid_public_key || "";
    return typeof key === "string" ? key.trim() : "";
  } catch {
    return "";
  }
}

export async function enableWebPush(options = {}) {
  if (!pushSupported()) {
    throw new Error("This browser does not support Web Push.");
  }
  if (!window.isSecureContext) {
    throw new Error("Web Push requires HTTPS (or localhost).");
  }

  const vapidKey = await loadVAPIDPublicKey();
  if (!vapidKey) {
    throw new Error(
      "Web Push is not configured on this Hub (no VAPID public key in config.json).",
    );
  }

  const permission = await Notification.requestPermission();
  if (permission !== "granted") {
    throw new Error("Notification permission was not granted.");
  }

  if (!(await registerServiceWorker())) {
    throw new Error("The service worker could not be registered.");
  }
  const registration = await navigator.serviceWorker.ready;
  if (!registration || !registration.pushManager) {
    throw new Error("Service worker push manager is unavailable.");
  }

  const applicationServerKey = urlBase64ToUint8Array(vapidKey);
  if (applicationServerKey.length !== 65 || applicationServerKey[0] !== 4) {
    throw new Error("The Hub VAPID public key is not a valid P-256 key.");
  }

  let subscription = await registration.pushManager.getSubscription();
  if (!subscription) {
    subscription = await registration.pushManager.subscribe({
      userVisibleOnly: true,
      applicationServerKey,
    });
  }

  const json = subscription.toJSON();
  const endpoint = json.endpoint || subscription.endpoint;
  const keys = json.keys || {};
  if (!endpoint || !keys.p256dh || !keys.auth) {
    throw new Error("The browser returned an incomplete push subscription.");
  }

  const workspaceId = options.workspaceId || "";
  const configJson = JSON.stringify({
    endpoint,
    keys: { p256dh: keys.p256dh, auth: keys.auth },
  });

  const existing = await findExistingChannel(workspaceId, endpoint);
  if (existing) {
    return { channel: existing, created: false };
  }

  const response = await rpc(
    "/auth.v1.NotificationChannelService/CreateNotificationChannel",
    {
      workspaceId,
      channelType: "NOTIFICATION_CHANNEL_TYPE_WEB_PUSH",
      name: pushChannelName(),
      configJson,
      isEnabled: true,
      idempotencyKey: newIdempotencyKey(),
    },
    { workspaceId },
  );

  return { channel: response.channel || null, created: true };
}

async function findExistingChannel(workspaceId, endpoint) {
  try {
    const response = await rpc(
      "/auth.v1.NotificationChannelService/ListNotificationChannels",
      { workspaceId },
      { workspaceId },
    );
    const channels = Array.isArray(response.channels) ? response.channels : [];
    for (const channel of channels) {
      if (!channel || channel.channelType !== "NOTIFICATION_CHANNEL_TYPE_WEB_PUSH") continue;
      try {
        const config = JSON.parse(channel.configJson || "{}");
        if (config.endpoint === endpoint) return channel;
      } catch {
        // Ignore malformed channel config and continue searching.
      }
    }
  } catch {
    // Listing is best-effort; creation will surface a real error if needed.
  }
  return null;
}

function pushChannelName() {
  const platform = navigator.userAgentData?.platform || navigator.platform || "Browser";
  const name = `Web Push (${platform})`;
  return name.length > 120 ? name.slice(0, 120) : name;
}

function urlBase64ToUint8Array(base64) {
  const padded = (base64 + "=".repeat((4 - (base64.length % 4)) % 4))
    .replace(/-/g, "+")
    .replace(/_/g, "/");
  const raw = window.atob(padded);
  const bytes = new Uint8Array(raw.length);
  for (let i = 0; i < raw.length; i += 1) bytes[i] = raw.charCodeAt(i);
  return bytes;
}
