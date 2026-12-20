// Unit tests for session-format helpers. Run with:
//   node --test web/session-format_test.mjs

import assert from "node:assert/strict";
import test from "node:test";

import { attachmentLink } from "./session-format.js";

test("attachmentLink accepts http(s) and single-slash same-origin paths", () => {
  assert.equal(
    attachmentLink({ downloadUrl: "https://cdn.example.com/a.png" }),
    "https://cdn.example.com/a.png",
  );
  assert.equal(attachmentLink({ url: "http://127.0.0.1:8080/objects/a" }), "http://127.0.0.1:8080/objects/a");
  assert.equal(attachmentLink({ href: "/objects/abc/file.pdf" }), "/objects/abc/file.pdf");
  assert.equal(attachmentLink(JSON.stringify({ download_url: "/objects/x" })), "/objects/x");
});

test("attachmentLink rejects protocol-relative and credential/parser tricks", () => {
  for (const candidate of [
    "//evil.example/a.png",
    "///evil.example/a.png",
    "/\\evil.example/a.png",
    "/\t/evil.example/a.png",
    "/\n/evil.example/a.png",
    " /objects/a",
    "javascript:alert(1)",
    "data:text/html,hi",
    "http:evil.example/a",
    "ftp://evil.example/a",
  ]) {
    assert.equal(attachmentLink({ url: candidate }), "", `must reject ${JSON.stringify(candidate)}`);
  }
});
