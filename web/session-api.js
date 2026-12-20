// Public multi-turn session mutations: append a user follow-up and close an idle
// session. The Hub enforces role/validation/idempotency; the browser only sends
// blocks and a fresh idempotency key. Signed storage URLs never pass through
// here.

import { newIdempotencyKey, rpc } from "./api.js";

const APPEND_USER_MESSAGE = "/hub.v1.HubControlService/AppendUserMessage";
const CLOSE_SESSION = "/hub.v1.HubControlService/CloseSession";

// appendUserMessage sends one user turn. `blocks` is the proto-JSON shape:
// [{blockType:"BLOCK_TYPE_TEXT", content}, {blockType:"BLOCK_TYPE_ATTACHMENT", attachmentId}].
// Callers retrying the same pending turn must pass the same idempotencyKey so
// the Hub replays the committed message instead of appending a duplicate.
export function appendUserMessage({ workspaceId, sessionId, blocks, idempotencyKey }) {
  const key = String(idempotencyKey || "").trim() || newIdempotencyKey();
  return rpc(
    APPEND_USER_MESSAGE,
    {
      workspaceId,
      sessionId,
      idempotencyKey: key,
      blocks: Array.isArray(blocks) ? blocks : [],
    },
    { workspaceId },
  );
}

// closeSession terminally closes an idle session (waiting_input). abort=false
// closes as completed; abort=true closes as aborted.
export function closeSession({ workspaceId, sessionId, abort = false, reason = "" }) {
  const body = {
    workspaceId,
    sessionId,
    abort: Boolean(abort),
    idempotencyKey: newIdempotencyKey(),
  };
  if (reason) body.reason = reason;
  return rpc(CLOSE_SESSION, body, { workspaceId });
}
