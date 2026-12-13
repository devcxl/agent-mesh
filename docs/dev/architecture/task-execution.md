# Task execution: unified start, capacity and the first instruction

Status: implemented in schema `00016` for online and offline task starts, queued
dispatch and the `waiting_input` promotion gate. Headless work discovery, a
resident node daemon and automatic desktop node hand-off remain the next lane
([#140](https://github.com/devcxl/agent-mesh/issues/140)).

This note records the invariants behind `StartTaskSession` so future work does
not reintroduce duplicate sessions or capacity overruns.

## Canonical start path

`internal/hub/orchestrator/session_start.go` owns the shared primitives. The
online start (`BoardService.StartTaskSessionTx`) and the queued dispatch
(`DepsService.ClaimQueuedTaskTx`) both use them:

1. lock the workspace row (`lockWorkspaceForSessionStartTx`) — the serialization
   point for starts and dispatches in one workspace;
2. find and lock the task's single open session, if any
   (`getOpenTaskSessionForUpdateTx`);
3. lock the task row and run the dependency gate;
4. reuse the open session, or insert exactly one new row;
5. claim execution (`session_execution_claim_guarded`) and persist the first
   user message in the same transaction.

The lock order is **workspace → open session → task**. The open session is
locked before the task because `session_execution_finish` takes
session → worktree → task; locking the task first would deadlock with a node
finishing a turn.

Queued dispatch runs one transaction per workspace pass: it holds the workspace
lock, computes free slots, and claims at most that many rows. A capacity miss is
reported as a `DispatchFailure` and leaves the queued row untouched. Partial
claims are committed together and their events are published only after commit.

## One open session per task

`uq_sessions_open_task` is a partial unique index on `sessions(task_id)` for
`queued`, `active`, `waiting_approval`, `paused` and `waiting_input`. A repeated
start — including one with a new idempotency key — returns the existing row
instead of inserting a second one:

- `StartTaskSessionResponse.reused = true` and
  `existing_session_id` identify the reused row;
- a queued row is promoted in place when its target device is online and
  capacity allows; otherwise it stays queued with a `queue_reason`;
- `queued → active` and `waiting_input + pending_turn → active` both pass the
  capacity gate, so a follow-up turn cannot push a workspace/device over its
  ceiling.

## Capacity

`session_start_admit(workspace, session, device)` locks the workspace (and the
device when supplied) and counts `active`, `waiting_approval` and `paused`
sessions, excluding the session being started. `queued` and `waiting_input` are
idle and do not consume a slot.

Reasons surfaced to callers/operators:

| Reason | Meaning |
| --- | --- |
| `workspace_concurrency_reached` | `workspaces.max_concurrent_sessions` is full |
| `device_concurrency_reached` | `devices.max_concurrent_sessions` is full |

A queued row blocked by capacity is never mutated or dropped. It is claimed by a
later dispatch pass once a slot frees.

`session_create` children are the one exception: the builtin runs inside the
parent tool transaction, which already holds the parent session lock. Locking the
workspace there would invert the canonical order, so child creation stays
best-effort; a task-less child that is created `queued` is capacity-checked when
the dispatcher starts it.

## First user instruction

A task run persists exactly one user message in the same transaction as the
session:

- `messages.role = 'user'`, `status = 'completed'`, `parent_id = NULL`;
- one `message_blocks` row with `seq_index = 0`, `block_type = 'text'`;
- content is `tasks.description`, falling back to `tasks.title`, redacted with
  `protocol.DefaultRedactor` and bounded at 256 KiB;
- `sessions.head_message_id` points at it; `pending_turn_at` is **not** set
  (the initial instruction is not a follow-up);
- message/block ids are UUIDv5 values derived from the session id, so replay,
  a new idempotency key and queued dispatch are all idempotent.

After commit the Hub publishes a role=`USER` block delta on the session topic so
live clients see the instruction without refetching. The node reads the same
message through `sessions.head_message_id`, so a real Node run needs no
test-side prompt injection.

## Next lane

Still open in [#140](https://github.com/devcxl/agent-mesh/issues/140):

- a resident node daemon that discovers work instead of being started with a
  `--session-id` per process;
- a guarded internal work-claim RPC for that daemon;
- desktop auto-follow for newly started sessions.

Until then `agent-node` is still started manually against the session returned by
`StartTaskSession`; the difference is that the session already carries its task
instruction and cannot exceed workspace/device capacity.
