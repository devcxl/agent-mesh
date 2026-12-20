// Unit tests for AppendUserMessage idempotency key plumbing. Run with:
//   node --test web/session-api_test.mjs

import assert from "node:assert/strict";
import test from "node:test";

import { appendUserMessage } from "./session-api.js";

function captureFetch(bodies) {
  globalThis.fetch = async (_path, init) => {
    bodies.push(JSON.parse(init.body));
    return {
      ok: true,
      status: 200,
      statusText: "OK",
      text: async () => "{}",
    };
  };
}

test("appendUserMessage sends a caller-supplied idempotency key verbatim", async () => {
  const bodies = [];
  captureFetch(bodies);
  const args = {
    workspaceId: "ws-1",
    sessionId: "session-1",
    blocks: [{ blockType: "BLOCK_TYPE_TEXT", content: "hello" }],
  };
  await appendUserMessage({ ...args, idempotencyKey: "fixed-key-123" });
  await appendUserMessage({ ...args, idempotencyKey: "fixed-key-123" });
  assert.deepEqual(
    bodies.map((body) => body.idempotencyKey),
    ["fixed-key-123", "fixed-key-123"],
  );
});

test("appendUserMessage generates a fresh key when none is supplied", async () => {
  const bodies = [];
  captureFetch(bodies);
  const args = {
    workspaceId: "ws-1",
    sessionId: "session-1",
    blocks: [{ blockType: "BLOCK_TYPE_TEXT", content: "hello" }],
  };
  await appendUserMessage(args);
  await appendUserMessage(args);
  assert.ok(bodies[0].idempotencyKey);
  assert.ok(bodies[1].idempotencyKey);
  assert.notEqual(bodies[0].idempotencyKey, bodies[1].idempotencyKey);
});
