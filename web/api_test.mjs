// Unit tests for api.js auth refresh failure handling. Run with:
//   node --test web/api_test.mjs

import assert from "node:assert/strict";
import test from "node:test";

const store = new Map();
globalThis.window = {
  localStorage: {
    getItem: (key) => (store.has(key) ? store.get(key) : null),
    setItem: (key, value) => store.set(key, String(value)),
    removeItem: (key) => store.delete(key),
  },
};

import {
  AUTH_REFRESH_KEY,
  ConnectError,
  clearAuth,
  getAccessToken,
  hasSession,
  refreshAccessToken,
  saveAuth,
  setAuthLostHandler,
} from "./api.js";

function resetAuth() {
  store.clear();
  clearAuth();
  setAuthLostHandler(() => {});
}

function jsonResponse(status, body) {
  return {
    ok: status >= 200 && status < 300,
    status,
    statusText: status === 200 ? "OK" : "Error",
    text: async () => JSON.stringify(body || {}),
  };
}

test("network failure during refresh keeps local auth state", async () => {
  resetAuth();
  saveAuth({ accessToken: "access-1", refreshToken: "refresh-1" });
  let lost = 0;
  setAuthLostHandler(() => {
    lost += 1;
  });
  globalThis.fetch = async () => {
    throw new TypeError("network down");
  };

  await assert.rejects(() => refreshAccessToken(), TypeError);
  assert.equal(lost, 0);
  assert.equal(hasSession(), true);
  assert.equal(getAccessToken(), "access-1");
  assert.equal(store.get(AUTH_REFRESH_KEY), "refresh-1");
});

test("5xx refresh failure keeps local auth state", async () => {
  resetAuth();
  saveAuth({ accessToken: "access-1", refreshToken: "refresh-1" });
  let lost = 0;
  setAuthLostHandler(() => {
    lost += 1;
  });
  globalThis.fetch = async () => jsonResponse(500, { code: "internal", message: "boom" });

  await assert.rejects(() => refreshAccessToken(), (err) => err instanceof ConnectError && err.httpStatus === 500);
  assert.equal(lost, 0);
  assert.equal(hasSession(), true);
  assert.equal(getAccessToken(), "access-1");
  assert.equal(store.get(AUTH_REFRESH_KEY), "refresh-1");
});

test("explicit unauthenticated refresh response clears auth once", async () => {
  resetAuth();
  saveAuth({ accessToken: "access-1", refreshToken: "refresh-1" });
  let lost = 0;
  setAuthLostHandler(() => {
    lost += 1;
  });
  globalThis.fetch = async () =>
    jsonResponse(401, { code: "unauthenticated", message: "refresh token expired" });

  await assert.rejects(
    () => refreshAccessToken(),
    (err) => err instanceof ConnectError && err.code === "unauthenticated",
  );
  assert.equal(lost, 1);
  assert.equal(hasSession(), false);
  assert.equal(getAccessToken(), "");
  assert.equal(store.has(AUTH_REFRESH_KEY), false);
});

test("concurrent refresh calls share one request and one rotation", async () => {
  resetAuth();
  saveAuth({ accessToken: "access-1", refreshToken: "refresh-1" });
  let fetchCount = 0;
  let release;
  globalThis.fetch = () => {
    fetchCount += 1;
    return new Promise((resolve) => {
      release = () =>
        resolve(
          jsonResponse(200, {
            accessToken: "access-2",
            refreshToken: "refresh-2",
            expiresAt: "2099-01-01T00:00:00Z",
            user: { id: "u1" },
          }),
        );
    });
  };

  const first = refreshAccessToken();
  const second = refreshAccessToken();
  assert.equal(fetchCount, 1);
  release();
  await Promise.all([first, second]);
  assert.equal(fetchCount, 1);
  assert.equal(getAccessToken(), "access-2");
  assert.equal(store.get(AUTH_REFRESH_KEY), "refresh-2");
});
