# Multi-turn interactive sessions

Status: implemented Hub-side foundation (phase 1) and the `agent-node --follow`
consumer (phase 2 node loop). Connect-side rendering and headless dispatch of a
pending turn remain out of scope (see the end of this document).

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
  `session_start_admit` does not count it as concurrency;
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

## Node follow mode

`agent-node --follow` is the phase 2 consumer of this contract (the default
one-shot path is unchanged):

1. The process acquires the first lease as before and runs `RunTurn`.
2. After a successful turn it calls `SessionTurnEnd` with the current fencing
   token and the assistant message id, stops the session heartbeat, releases the
   local lease guard, and calls `Guard.ResetForNextTurn`. The local epoch is
   forgotten (a `waiting_input` session has no `execution_fencing_token`, so the
   next acquire must not send an expected token), while the process and local
   worktree flock stay held.
3. It records `waiting_input` in the local status store and long-polls
   `WaitForTurn` with the last assistant message id as the cursor. Idle timeouts
   poll again; transient transport errors retry with 1s → 15s exponential
   backoff. A terminal/`closed` answer exits 0 without calling `SessionFinish`.
4. On `ready` it re-acquires the lease (new epoch), restarts the session
   heartbeat, and calls `RunTurn` with `TurnInput{}`. The runtime reloads the
   snapshot and continues from the appended head; the user message is not
   duplicated. Approval adapter state, MCP connections, and tool state live in
   the same process across turns.
5. `--max-turns=N` stops after N successful turns, leaving the session in
   `waiting_input` without a terminal transition. Turn errors, acquire failures,
   non-retryable wait errors, and context cancellation call `SessionFinish` with
   `failed`/`aborted` and exit non-zero.

The real-binary E2E (`tests/e2e/real/follow_test.go`) drives three consecutive
turns in one process: seeded prompt, public `AppendUserMessage` text, then a
verified PNG attachment that reaches the model stub as an OpenAI `image_url`
part. It asserts `ListMessages` order (`user, assistant, user, assistant, user,
assistant`) with no duplicate user message, lease release between turns, the
node staying alive in `waiting_input`, rejection of unsupported-MIME and
cross-workspace attachments before dispatch, and a clean exit after public
`CloseSession` with task/board automation.

## What phase 2 still needs

This change keeps the API and persistence and adds the node follow loop. The
following remain future work:

1. Headless dispatch of a pending turn when no node is online (the queue
   dispatcher currently only mutates the DB; it does not hand off to a device).
   The start/queue side is now capacity-safe and persists the task instruction
   (schema `00016`, see [`task-execution.md`](task-execution.md)); the resident
   daemon/work-claim RPC is the next lane
   ([#140](https://github.com/devcxl/agent-mesh/issues/140)).
2. Desktop/supervisor auto-follow wiring (`--follow` is opt-in; the desktop
   supervisor does not yet enable it automatically).
3. ~~Multi-turn approval continuity across a process restart~~ — now supported
   (#154, approval-resume hardening): a restarted one-shot/follow/daemon node
   discovers or reattaches to the durable approval batch, validates the
   persisted block/tool/arguments binding and checkpoint/tree/epoch, reloads
   the authoritative branch head before executing, and uses a Hub-authoritative
   per-approval execution claim (`approval_execution_claims`) for at-most-once
   side effects independent of the node state dir. Guarantees and caveats:
   - the assigned executing device must obtain a Hub claim before invoking the
     tool, and persist completion/result to the Hub before pushing the
     `tool_result`; no claim means no execution;
   - completed claim results are reconciled/pushed without re-execution;
     duplicate identical claims are idempotent; conflicting identity/argument
     claims are rejected; ambiguous in-flight claims fail closed with a
     deterministic error result (no automatic replay, inspect external side
     effects before a new approval);
   - a moved branch head, same-id block payload/tool-call mutation, changed
     block/batch membership or binding, non-executable session status, or
     missing checkpoint/tree/epoch binding aborts without execution in both
     ordinary waits and restart recovery;
   - deleting or rotating the node state dir no longer loses the execution
     authority (it lives on the Hub); a local file journal is only a runtime
     library/fallback fixture (Unix directory fsync; Windows dir fsync no-op),
     not the production authority;
   - claim protocol cutover (schema 00024): a claim-capable node creates
     `authorized` Hub execution-claim rows atomically with the approval batch;
     legacy/pre-cutover batches (no row) are never backfilled and fail closed
     with a deterministic non-executing tool_result (`legacy_cutover`) even
     when the node state dir is intact. Claim requires the persisted tool_use on
     the current authoritative head plus a live, unexpired matching worktree
     lease/epoch; completion reconciliation is weaker (device/claim identity and
     un-advanced epoch only, no live lease requirement), and publishes the
     authoritative stored result once after ambiguous RPC errors with bounded
     retry/readback;
   - `ListSessionApprovals` and the execution-claim RPCs are device-only,
     paginated where applicable, and ordinary non-approval turns work against
     an older Hub (`Unimplemented`); a dangling approval head or approved tool
     execution fails closed on an older Hub. Rollout is Hub first, then nodes:
     old nodes may keep executing legacy batches (no claims; new nodes later
     fail closed), but a session with claim-protocol rows rejects old-node
     `AcquireWorktreeLease` with `approval_claim_protocol_required`. Drain
     old-node sessions before upgrading nodes and do not mix old/new nodes on
     the same approval-paused session. Operators manually reconcile legacy
     approved dangling heads after inspecting external effects;
   - an old daemon skips the unknown approval-resume work kind until upgraded.
   - discovery (`WaitForWork`) may run bounded, current-device-authorized stale
     approval-epoch reconciliation (device online/busy + workspace execute grant
     + worktree ownership): it fails the stranded session, cancels only
     never-started current-head approvals, preserves completed/historical
     decisions, annotates ambiguous claims, removes its waiter row, and
     independently excludes stale epochs from offering. Rejected waiter
     heartbeats validate device/waiting status/current batch before any session
     mutation; expired waiter sweeps use a separate bounded `SKIP LOCKED`
     maintenance transaction.
4. Client rendering of `role` on deltas plus session-list labels for
   `WAITING_INPUT` (Web/Desktop lane).
