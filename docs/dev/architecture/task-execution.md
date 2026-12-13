# Task execution: unified start, capacity and the first instruction

Status: schema `00016` unifies online and offline task starts, queued dispatch
and the `waiting_input` promotion gate. Headless work discovery landed as
`HubControlService.WaitForWork` ([#140](https://github.com/devcxl/agent-mesh/issues/140)
step 2); the resident node daemon that consumes it and automatic desktop node
hand-off remain the next lane.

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

## Work discovery for a resident daemon

`HubControlService.WaitForWork` is the read-only long-poll a resident node
daemon uses instead of being started with a `--session-id`. It is internal-plane
only (the authenticated WSS tunnel proxies to the same handler) and
device-authenticated: the device comes from the request scope, never from the
body, and a user-only caller is rejected with `PermissionDenied`.

Request: `timeout_seconds` (default 30, capped at 60) and `limit` (default 1,
max 16). The server polls PostgreSQL every ~500 ms, returns as soon as work
exists, honours context cancellation, and never holds a transaction between
polls. Response: `repeated SessionWork work`, where each item carries
`session_id`, `task_id`, `workspace_id`, `worktree_id`, `worktree_path`,
`agent_id`, `model_id`, `system_prompt`, `kind`, `head_message_id`,
`execution_timeout_seconds` (300 today) and `title`.

Two work kinds, pending turns first because they are user-visible follow-ups:

| Kind | Eligibility |
| --- | --- |
| `PENDING_TURN` | `sessions.status = 'waiting_input'`, `pending_turn_at IS NOT NULL`, `sessions.device_id` equals the caller. |
| `QUEUED` | `sessions.status = 'queued'`, task not archived, `tasks.active_session_id IS NULL`, column not `done`, dependencies complete. Assigned rows require `sessions.device_id = caller`; unassigned rows are offered to any device with an `execute` grant. |

Both kinds also require the caller to have an `execute` grant in the session
workspace and a device status of `online`/`busy`. Workspace and device capacity
must have a free slot, counted exactly like `session_start_admit`: `active`,
`waiting_approval` and `paused` consume a slot; `queued` and `waiting_input` do
not. Work that cannot be started is withheld rather than returned, so a daemon
never claims and then fails on capacity.

`model_id` and `system_prompt` come from the session's agent. An empty model id
means the agent/model row is missing and the worker must fail explicitly.
`worktree_id`/`worktree_path` describe the caller-hosted worktree for the
session; `worktree_path` is only joined when the worktree's `device_id` is the
caller, so a daemon can never read another device's local path. A session with no
worktree, or one hosted by another device, returns an empty path and the worker
must fail explicitly instead of guessing.

**The RPC performs no writes and takes no claim/lease.** The daemon calls the
existing `SessionClaim` and `AcquireWorktreeLease` after receiving work; those
calls own the capacity gate and resolve concurrent daemons (`FOR UPDATE SKIP
LOCKED`/fencing), which is why discovery can stay a cheap read.

```text
WaitForWork → work item → SessionClaim(session, task) →
AcquireWorktreeLease(session, worktree) → execute → SessionTurnEnd/SessionFinish
```

## Next lane

Still open in [#140](https://github.com/devcxl/agent-mesh/issues/140):

- the resident node daemon loop that consumes `WaitForWork` and drives
  claim → lease → execute → park;
- desktop auto-follow for newly started sessions.

Until then `agent-node` is still started manually against the session returned by
`StartTaskSession`; the difference is that the session already carries its task
instruction and cannot exceed workspace/device capacity.
