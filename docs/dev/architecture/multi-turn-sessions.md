# Multi-turn interactive sessions

Status: implemented Hub-side foundation (phase 1). The follow-mode node that
consumes it lives in a separate change.

An interactive session is not a one-shot job. It finishes a turn, stays
non-terminal, waits for the next user message, and runs another turn on the same
transcript. The Hub owns the state machine, leases and validation; the node only
executes turns.

## Lifecycle

```
            StartTaskSession / PushMessageBlocks (existing flow)
                                   |
                                   v
   +-------------------- queued ----------------------+
   |                                                  |
   | dispatch/acquire                                  |
   v                                                  |
 active --(SessionTurnEnd)--> waiting_input --(append + lease acquire)--> active
   |                              |
   | SessionFinish (node)         | CloseSession
   v                              v
 completed / failed / aborted / archived  (irreversible)
```

`waiting_input` is **idle**, not terminal:

- it holds no worktree lease, no `execution_fencing_token`, no
  `execution_started_at` / `execution_deadline_at`;
- `sessions.pending_turn_at` is the single "a follow-up is queued" flag;
- the reaper (`execution_lifecycle_converge`) never fails it, and
  `enforceWorkspaceSessionLimitTx` does not count it as concurrency;
- terminal statuses remain irreversible (`exec_guard_session_terminal`).
  Reopening `completed`/`failed`/`aborted`/`archived` is still forbidden.

A node re-acquires the same session between turns. `worktree_lease_acquire`
promotes `waiting_input` + `pending_turn_at IS NOT NULL` to `active` and clears
`pending_turn_at` in the same statement as the new lease/epoch. Without a pending
turn it returns `awaiting_input`, so an idle session is never re-executed by
accident.

## RPC surface

| RPC | Plane | Actor | Purpose |
| --- | --- | --- | --- |
| `AppendUserMessage` | public | workspace writer (`member`+) or `execute` device | append one user follow-up turn |
| `SessionTurnEnd` | internal | executing device (node) | release lease/epoch, park in `waiting_input` |
| `WaitForTurn` | internal | bound device, or workspace writer (debug) | long-poll for the next turn / close |
| `CloseSession` | public | workspace writer | terminally close (completed or aborted) |
| `PushMessageBlocks` | internal | device with fencing token | unchanged streaming/assistant ingest |

`BlockDeltaEvent.role` is new. Clients that predate it keep defaulting unknown
deltas to assistant; user follow-ups carry `MESSAGE_ROLE_USER` so they render on
the correct side. The HTTP SSE envelope adds `"role"` and ignores it on old
clients.

### AppendUserMessage

- `idempotency_key` is required; a replay returns the stored response with
  `deduplicated=true` and does not append a second message.
- The session must be `waiting_input`, visible to the caller's workspace, and
  must have `pending_turn_at IS NULL` (one pending follow-up at a time).
  `active`, `waiting_approval`, `queued`, `paused` and terminal statuses are
  rejected with `FailedPrecondition`.
- Only `text` and `attachment` blocks are accepted (max 32 blocks, 256 KiB per
  text block, 1 MiB of text per turn). Role is forced to `user`, status to
  `completed`, parent to the current `sessions.head_message_id`; the Hub
  generates the message id and the seq indexes.
- Attachments must exist in the same workspace, be `upload_status='verified'`,
  not tombstoned, use a provider-supported MIME type (`image/png`, `image/jpeg`,
  `image/gif`, `image/webp`, `application/pdf`), be <= 20 MiB each and the turn
  must total <= 40 MiB. The persisted block is enriched with
  `filename`/`mime_type`/`size_bytes`/`attachment_id` so clients only need the
  attachment id. The bytes are still loaded by `llmgw` at model-call time.
- Budget is a read-only fail-fast: when `spent + reserved >= max` the call
  returns `ResourceExhausted`. The turn itself is accounted by
  `message_cost_settle`; the Hub never reserves on the same session (that would
  double count).
- The append writes the message + blocks, sets `head_message_id` and
  `pending_turn_at`, and keeps `status='waiting_input'`. The status only changes
  when a node acquires the lease.

### SessionTurnEnd

- Device actor only. The session must be `active`, owned by the caller's device,
  with `expected_fencing_token` matching both `sessions.execution_fencing_token`
  and `worktrees.fencing_token`.
- Optional `turn_message_id` must equal the current head; this rejects a stale
  turn report after another turn already advanced the session.
- Releases the worktree lease, clears `execution_fencing_token`,
  `execution_deadline_at`, `execution_started_at`, `lease_owner_id` and
  `pending_turn_at`, sets `status='waiting_input'`, and publishes a
  `turn_end` status event. Task, board column and terminal fields are untouched.
- Idempotent: a replay returns the first result; a second call on
  `waiting_input` returns `transitioned=false` and `status=waiting_input`.

### WaitForTurn

- Polls the database every 500 ms for at most `timeout_seconds` (default 30,
  capped at 60); it never holds a transaction across the wait.
- `ready=true` when the session is `waiting_input` with `pending_turn_at` set and
  (when `after_message_id` is supplied) the head differs from that cursor.
- `closed=true` on terminal/archived. A node that sees `closed` exits without
  finishing anything else.
- Device callers must be the session's device (or its worktree host when the
  session has no device yet); a workspace writer may poll for debugging.

### CloseSession

- Workspace writer; `idempotency_key` required. `abort=false` closes as
  `completed`, `abort=true` as `aborted` (default reason `closed_by_user`).
- `active` and `waiting_approval` are rejected ("stop the running turn first").
  `paused` is rejected until the node resumes/aborts. `queued` is rejected unless
  `abort=true`, and even then only when no live lease/epoch exists.
- Uses the task-aware finish path, so the lease, task claim, board automation and
  `session_completed`/`session_aborted` task events behave exactly like
  `SessionFinish`. No fencing token is required from the user; the session is
  idle by construction.
- Terminal transitions still fire the post-commit completion hook, so memory
  extraction sees the final transcript.

## Attachments

| Limit | Value |
| --- | --- |
| Per attachment | 20 MiB |
| Per turn (all attachments) | 40 MiB |
| Supported image MIME | `image/png`, `image/jpeg`, `image/gif`, `image/webp` |
| Supported document MIME | `application/pdf` |

The Hub validates metadata at append time; `llmgw` re-validates the loaded bytes
before forwarding to a provider. Errors name the attachment id, never bytes.

## What phase 2 still needs

This change keeps the API and persistence, but a follow-up node must still:

1. run a follow-mode process that acquires the lease, runs `RunTurn` against the
   existing head, calls `SessionTurnEnd`, then `WaitForTurn` in a loop;
2. clear `sessions.execution_fencing_token` on every turn-end (already provided
   by `SessionTurnEnd`) so a new process can take over after a restart;
3. handle `closed` from `WaitForTurn` by exiting cleanly and flushing any
   remaining blocks;
4. headless dispatch of a pending turn when no node is online (the queue
   dispatcher currently only mutates the DB; it does not hand off to a device);
5. client rendering of `role` on deltas plus session-list labels for
   `WAITING_INPUT` (Web/Desktop lane).
