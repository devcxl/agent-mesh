// Unit tests for composer retry idempotency and transcript reload decisions.
// Run with: node --test web/session-composer_test.mjs

import assert from "node:assert/strict";
import test from "node:test";

import { SessionComposer } from "./session-composer.js";

function response(status, body) {
  return {
    ok: status >= 200 && status < 300,
    status,
    statusText: status === 200 ? "OK" : "Error",
    text: async () => JSON.stringify(body || {}),
  };
}

function makeComposer(reloads) {
  const composer = Object.create(SessionComposer.prototype);
  composer.sending = false;
  composer.pendingAppend = null;
  composer.retryAppend = null;
  composer.attachments = [];
  composer.errorLine = "";
  composer.statusLine = "";
  composer.refs = { textarea: { value: "", disabled: false, focus() {} } };
  composer.transcript = {
    workspaceId: "ws-1",
    sessionId: "session-1",
    reloadTranscript() {
      reloads.count += 1;
      return true;
    },
  };
  composer.state = () => ({ enabled: true });
  composer.render = () => {};
  composer.showToast = () => {};
  composer.startPending = (text, attachments, idempotencyKey) => {
    composer.pendingAppend = {
      localId: "local-1",
      messageId: "",
      text,
      attachments: [...attachments],
      blocks: [],
      idempotencyKey,
    };
  };
  composer.rollbackPending = () => {
    composer.pendingAppend = null;
  };
  composer.reconcile = () => {
    composer.pendingAppend = null;
  };
  return composer;
}

test("retrying an ambiguous failed send reuses the same idempotency key and reloads", async () => {
  const reloads = { count: 0 };
  const composer = makeComposer(reloads);
  composer.refs.textarea.value = "hello agent";
  const bodies = [];
  let attempt = 0;
  globalThis.fetch = async (_path, init) => {
    bodies.push(JSON.parse(init.body));
    attempt += 1;
    if (attempt === 1) throw new TypeError("connection lost after submit");
    return response(200, { messageId: "msg-1", status: "SESSION_STATUS_WAITING_INPUT" });
  };

  await composer.send();
  assert.equal(reloads.count, 1, "ambiguous failure reloads transcript");
  assert.equal(composer.refs.textarea.value, "hello agent", "failed text stays for retry");

  await composer.send();
  assert.equal(bodies.length, 2);
  assert.ok(bodies[0].idempotencyKey);
  assert.equal(bodies[1].idempotencyKey, bodies[0].idempotencyKey);

  // After success, an identical new message must get a new key.
  composer.refs.textarea.value = "hello agent";
  await composer.send();
  assert.equal(bodies.length, 3);
  assert.notEqual(bodies[2].idempotencyKey, bodies[0].idempotencyKey);
});

test("definite client rejection retries with the same key without reloading", async () => {
  const reloads = { count: 0 };
  const composer = makeComposer(reloads);
  composer.refs.textarea.value = "bad turn";
  const bodies = [];
  let attempt = 0;
  globalThis.fetch = async (_path, init) => {
    bodies.push(JSON.parse(init.body));
    attempt += 1;
    if (attempt === 1) return response(400, { code: "invalid_argument", message: "bad" });
    return response(200, { messageId: "msg-2", status: "SESSION_STATUS_WAITING_INPUT" });
  };

  await composer.send();
  assert.equal(reloads.count, 0, "definite rejection does not need a reload");
  assert.equal(composer.errorLine.includes("bad"), true);

  await composer.send();
  assert.equal(bodies.length, 2);
  assert.equal(bodies[1].idempotencyKey, bodies[0].idempotencyKey);
});

test("editing the failed message assigns a new idempotency key", async () => {
  const reloads = { count: 0 };
  const composer = makeComposer(reloads);
  composer.refs.textarea.value = "first draft";
  const bodies = [];
  let attempt = 0;
  globalThis.fetch = async (_path, init) => {
    bodies.push(JSON.parse(init.body));
    attempt += 1;
    if (attempt === 1) return response(400, { code: "invalid_argument", message: "bad" });
    return response(200, { messageId: "msg-3", status: "SESSION_STATUS_WAITING_INPUT" });
  };

  await composer.send();
  composer.refs.textarea.value = "second draft";
  await composer.send();
  assert.equal(bodies.length, 2);
  assert.notEqual(bodies[0].idempotencyKey, bodies[1].idempotencyKey);
});
