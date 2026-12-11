// Passkey (WebAuthn) client: registration in Settings and account-addressed
// passwordless login. The Hub returns standard PublicKeyCredential options as
// JSON, so the browser's own parser/toJSON bridge is used instead of
// re-implementing base64url conversion.
//
// Nothing is simulated: when the platform or the Hub lacks passkey support the
// caller gets a typed error and the UI explains the limitation.

import { ConnectError, deviceFingerprint, rpc, saveAuth } from "./api.js";
import { t } from "./i18n/index.js";

const BEGIN_REGISTRATION = "/auth.v1.AuthService/BeginPasskeyRegistration";
const FINISH_REGISTRATION = "/auth.v1.AuthService/FinishPasskeyRegistration";
const BEGIN_LOGIN = "/auth.v1.AuthService/BeginPasskeyLogin";
const FINISH_LOGIN = "/auth.v1.AuthService/FinishPasskeyLogin";
const LIST_PASSKEYS = "/auth.v1.AuthService/ListPasskeys";
const DELETE_PASSKEY = "/auth.v1.AuthService/DeletePasskey";

export class PasskeyError extends Error {
  constructor(code, cause) {
    super(code);
    this.name = "PasskeyError";
    this.code = code;
    this.cause = cause;
  }
}

// passkeySupport reports whether the browser exposes the modern WebAuthn JSON
// helpers. Older Chromium/Safari builds can create credentials but cannot parse
// the Hub's JSON options, so they are treated as unsupported here.
export function passkeySupport() {
  if (typeof window === "undefined") return { supported: false, reason: "unsupported" };
  if (!window.isSecureContext) return { supported: false, reason: "insecure" };
  if (typeof window.PublicKeyCredential === "undefined") {
    return { supported: false, reason: "unsupported" };
  }
  if (
    !navigator.credentials ||
    typeof PublicKeyCredential.parseCreationOptionsFromJSON !== "function" ||
    typeof PublicKeyCredential.parseRequestOptionsFromJSON !== "function"
  ) {
    return { supported: false, reason: "unsupported" };
  }
  return { supported: true, reason: "" };
}

export async function listPasskeys() {
  const response = await rpc(LIST_PASSKEYS, {});
  return Array.isArray(response.credentials) ? response.credentials : [];
}

export async function deletePasskey(passkeyId, idempotencyKey) {
  return rpc(DELETE_PASSKEY, {
    passkeyId,
    idempotencyKey: idempotencyKey || newKey(),
  });
}

// registerPasskey runs the full creation ceremony and returns the stored
// credential metadata from the Hub.
export async function registerPasskey(label) {
  const support = passkeySupport();
  if (!support.supported) throw new PasskeyError(support.reason);

  const begin = await rpc(BEGIN_REGISTRATION, { label: String(label || "").trim() });
  let options;
  try {
    options = PublicKeyCredential.parseCreationOptionsFromJSON(
      JSON.parse(begin.optionsJson || "{}"),
    );
  } catch (err) {
    throw new PasskeyError("invalidOptions", err);
  }

  let credential;
  try {
    credential = await navigator.credentials.create({ publicKey: options });
  } catch (err) {
    throw mapNavigatorError(err);
  }
  if (!credential) throw new PasskeyError("cancelled");

  const finish = await rpc(FINISH_REGISTRATION, {
    challengeId: begin.challengeId,
    credentialJson: JSON.stringify(credential.toJSON()),
    label: String(label || "").trim(),
  });
  return finish.credential || null;
}

// loginWithPasskey authenticates the account named by email. The device
// fingerprint matches password login so the Hub can bind the session to the
// same browser identity.
export async function loginWithPasskey(email) {
  const support = passkeySupport();
  if (!support.supported) throw new PasskeyError(support.reason);

  const begin = await rpc(
    BEGIN_LOGIN,
    { email: String(email || "").trim(), deviceFingerprint: deviceFingerprint() },
    { auth: false },
  );
  let options;
  try {
    options = PublicKeyCredential.parseRequestOptionsFromJSON(
      JSON.parse(begin.optionsJson || "{}"),
    );
  } catch (err) {
    throw new PasskeyError("invalidOptions", err);
  }

  let credential;
  try {
    credential = await navigator.credentials.get({ publicKey: options });
  } catch (err) {
    throw mapNavigatorError(err);
  }
  if (!credential) throw new PasskeyError("cancelled");

  const finish = await rpc(
    FINISH_LOGIN,
    {
      challengeId: begin.challengeId,
      credentialJson: JSON.stringify(credential.toJSON()),
      deviceFingerprint: deviceFingerprint(),
    },
    { auth: false },
  );
  // Identical token persistence path as password login.
  saveAuth(finish);
  return finish;
}

// describePasskeyError turns client and Hub failures into localized copy.
export function describePasskeyError(err) {
  if (err instanceof PasskeyError) {
    const key = `passkey.error.${err.code}`;
    return t(key);
  }
  if (err instanceof ConnectError) {
    if (err.code === "failed_precondition") return t("passkey.error.serverDisabled");
    return t("passkey.error.requestFailed");
  }
  if (err instanceof TypeError) return t("error.network");
  return t("passkey.error.generic");
}

function mapNavigatorError(err) {
  const name = err && err.name ? String(err.name) : "";
  if (name === "NotAllowedError") return new PasskeyError("cancelled", err);
  if (name === "InvalidStateError") return new PasskeyError("alreadyRegistered", err);
  if (name === "SecurityError") return new PasskeyError("insecure", err);
  if (name === "NotSupportedError") return new PasskeyError("unsupported", err);
  return new PasskeyError("generic", err);
}

function newKey() {
  if (globalThis.crypto && typeof globalThis.crypto.randomUUID === "function") {
    return globalThis.crypto.randomUUID();
  }
  return `passkey-${Date.now()}-${Math.random().toString(16).slice(2)}`;
}
