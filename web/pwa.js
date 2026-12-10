// Progressive-web-app plumbing: service worker registration and Web Push.

import { newIdempotencyKey, rpc } from "./api.js";

const SW_URL = "/sw.js";
const WEB_PUSH_TYPE = "NOTIFICATION_CHANNEL_TYPE_WEB_PUSH";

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

// getPushSubscription returns the browser subscription without prompting for
// permission. Safe to call on load to render the subscribed state.
export async function getPushSubscription() {
  if (!pushSupported()) return null;
  try {
    // Never await navigator.serviceWorker.ready here: it can stay pending
    // forever when registration failed, blocking the header state refresh.
    const registration = await navigator.serviceWorker.getRegistration("/");
    if (!registration || !registration.pushManager) return null;
    return registration.pushManager.getSubscription();
  } catch {
    return null;
  }
}

export async function isWebPushSubscribed() {
  return Boolean(await getPushSubscription());
}

// webPushStatus reports both browser-level and Hub-level state for the current
// workspace so the toggle can render "Alerts" / "Alerts on" correctly.
export async function webPushStatus(options = {}) {
  if (!pushSupported()) {
    return { supported: false, subscribed: false, registered: false };
  }
  const subscription = await getPushSubscription();
  if (!subscription) {
    return { supported: true, subscribed: false, registered: false };
  }
  const channel = await findExistingChannel(options.workspaceId || "", subscription.endpoint);
  return { supported: true, subscribed: true, registered: Boolean(channel) };
}

// enableWebPush subscribes the browser and registers the subscription with the
// Hub. workspaceId === "" means an explicit all-workspaces (user-global)
// channel: the field and header are omitted rather than sent as an empty value
// that some intermediaries reject.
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

  const body = {
    channelType: WEB_PUSH_TYPE,
    name: pushChannelName(),
    configJson,
    isEnabled: true,
    idempotencyKey: newIdempotencyKey(),
  };
  if (workspaceId) body.workspaceId = workspaceId;

  const response = await rpc(
    "/auth.v1.NotificationChannelService/CreateNotificationChannel",
    body,
    rpcOptions(workspaceId),
  );

  return { channel: response.channel || null, created: true };
}

// disableWebPush deletes the matching Hub channel and unsubscribes the browser.
export async function disableWebPush(options = {}) {
  const workspaceId = options.workspaceId || "";
  const subscription = await getPushSubscription();
  const endpoint = subscription ? subscription.endpoint : "";
  let removedChannel = false;

  if (endpoint) {
    const channel = await findExistingChannel(workspaceId, endpoint);
    if (channel && channel.id) {
      // A specific-workspace channel can be found while the UI is in
      // "All workspaces" mode; delete it under its own workspace scope.
      const channelWorkspace = channel.workspaceId || workspaceId;
      await rpc(
        "/auth.v1.NotificationChannelService/DeleteNotificationChannel",
        { channelId: channel.id, idempotencyKey: newIdempotencyKey() },
        rpcOptions(channelWorkspace),
      );
      removedChannel = true;
    }
  }
  if (subscription && typeof subscription.unsubscribe === "function") {
    await subscription.unsubscribe();
  }
  return { unsubscribed: Boolean(subscription), removedChannel };
}

// sendTestWebPush delivers a Hub test notification through the saved channel.
export async function sendTestWebPush(options = {}) {
  const workspaceId = options.workspaceId || "";
  const subscription = await getPushSubscription();
  if (!subscription) {
    throw new Error("Enable alerts before sending a test notification.");
  }
  const channel = await findExistingChannel(workspaceId, subscription.endpoint);
  if (!channel || !channel.id) {
    throw new Error("No Web Push channel is registered for this browser.");
  }
  const channelWorkspace = channel.workspaceId || workspaceId;
  const response = await rpc(
    "/auth.v1.NotificationChannelService/TestNotificationChannel",
    { channelId: channel.id },
    rpcOptions(channelWorkspace),
  );
  if (!response.delivered) {
    throw new Error(response.errorMessage || "The test notification was not delivered.");
  }
  return response;
}

function rpcOptions(workspaceId) {
  return workspaceId ? { workspaceId } : {};
}

async function findExistingChannel(workspaceId, endpoint) {
  if (!endpoint) return null;
  try {
    const body = workspaceId ? { workspaceId } : {};
    const response = await rpc(
      "/auth.v1.NotificationChannelService/ListNotificationChannels",
      body,
      rpcOptions(workspaceId),
    );
    const channels = Array.isArray(response.channels) ? response.channels : [];
    for (const channel of channels) {
      if (!channel || channel.channelType !== WEB_PUSH_TYPE) continue;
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
