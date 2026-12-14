# Task execution: unified start, capacity and the first instruction

Status: schema `00016` unifies online and offline task starts, queued dispatch
and the `waiting_input` promotion gate. Headless work discovery landed as
`HubControlService.WaitForWork` ([#140](https://github.com/devcxl/agent-mesh/issues/140)
step 2), and the resident multi-session `agent-node --daemon` (step 3) consumes
it: it claims queued sessions and pending follow-ups, resumes pending approval
batches across node restarts (#154), runs one turn, and parks each session back
in `waiting_input`. Automatic desktop node hand-off / auto-follow for newly
started sessions and the queued/reused-session UI remain the next lane.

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

Request: `timeout_seconds` (default 30, capped at 60), `limit` (default 1,
max 16), `exclude_session_ids` (sessions the daemon already has in flight
locally), and `exclude_worktree_ids` (worktrees whose local flock this daemon
currently holds or has recently found busy). The server polls PostgreSQL every
~500 ms, returns as soon as work exists, honours context cancellation, and never
holds a transaction between polls. Response: `repeated SessionWork work`, where each item carries
`session_id`, `task_id`, `workspace_id`, `worktree_id`, `worktree_path`,
`agent_id`, `model_id`, `system_prompt`, `kind`, `head_message_id`,
`execution_timeout_seconds` (300 today), `title`, plus
`approval_batch_id`/`approval_expected_fencing_token` for approval resumes.

Three work kinds, ordered by priority:

1. `APPROVAL_RESUME` — reattach a durable approval pause first; it already holds
   a session slot and must not be stranded behind new work.
2. `PENDING_TURN` — user-visible follow-ups on an idle `waiting_input` session.
3. `QUEUED` — queued task sessions.

| Kind | Eligibility |
| --- | --- |
| `APPROVAL_RESUME` | `sessions.status IN ('waiting_approval','active')`, assigned to the caller device, with a tool_use block on the assistant branch head tied to a `tool_approvals` row and no paired `tool_result` on the active branch (pairing uses assistant-message/block identity and branch ancestry, not a session-wide call-id set). No live waiter lease row for the same device and current approval batch, no unexpired worktree lease on the session worktree (even if held by another session), not in `exclude_session_ids` or `exclude_worktree_ids`, and the session's fencing epoch has not been permanently overtaken by the worktree epoch. Arguments are bound to the persisted block: creation requires checkpoint/tree/epoch bindings and derives/validates tool name and canonical arguments; recovery rejects mismatches. |
| `PENDING_TURN` | `sessions.status = 'waiting_input'`, `pending_turn_at IS NOT NULL`, `sessions.device_id` equals the caller. |
| `QUEUED` | `sessions.status = 'queued'`, task not archived, `tasks.active_session_id IS NULL`, column not `done`, dependencies complete. Assigned rows require `sessions.device_id = caller`; unassigned rows are offered to any device with an `execute` grant. |

All kinds also require the caller to have an `execute` grant in the session
workspace and a device status of `online`/`busy`. Workspace and device capacity
must have a free slot, counted exactly like `session_start_admit`: `active`,
`waiting_approval` and `paused` consume a slot; `queued` and `waiting_input` do
not. Work that cannot be started is withheld rather than returned, so a daemon
never claims and then fails on capacity.

### Live approval waiter vs orphaned pause

A healthy node intentionally releases its worktree lease while blocked in
`ApprovalService.Wait`. To avoid handing that session out as orphaned duplicate
work, the node refreshes a short-TTL durable waiter lease
(`approval_waiters`) through `SessionHeartbeat(approval_batch_id=...)` every
five seconds while waiting. The Hub validates that the caller is the session's
assigned executing device and that the batch still has a pending approval tied
to the current branch head, stores `device_id` and `approval_batch_id` on the
row, and discovery only treats a row as live when it matches the session's
device and current approval batch (`expires_at > clock_timestamp()`). A stale
heartbeat from an old batch can therefore never suppress a newer pause. On a
crash the refreshes stop, the row expires within seconds, and discovery offers
the session as `APPROVAL_RESUME`. Expired rows are swept in bounded batches;
waiter rows are also removed when the session parks or finishes, while a
concurrently renewed row is left intact. Repeated node-side heartbeat errors are
surfaced as structured warnings (first failure and periodically) and through the
adapter error hook. In addition, the daemon sends its local in-flight session ids
in `exclude_session_ids` and active/busy worktrees in `exclude_worktree_ids`, so
an already-active worker or locally busy checkout never receives the same work
again and other sessions/worktrees keep running with `MaxSessions > 1`. Any live
worktree lease (this session resuming or another session holding the worktree)
also suppresses the item.

If another session acquires and releases the worktree while an approval is
paused, the worktree fencing epoch advances past the stranded session's epoch.
Discovery detects this permanently stale epoch, fails the session
deterministically (`approval_execution_epoch_stale`), cancels its unexecuted
approvals, removes its waiter row, and stops offering it so other work
proceeds.

`model_id` and `system_prompt` come from the session's agent. An empty model id
means the agent/model row is missing and the worker must fail explicitly.
`worktree_id`/`worktree_path` describe the caller-hosted worktree for the
session; `worktree_path` is only joined when the worktree's `device_id` is the
caller, so a daemon can never read another device's local path. A session with no
worktree, or one hosted by another device, returns an empty path and the worker
must fail explicitly instead of guessing.

**The RPC takes no claim/lease for normal work.** The daemon calls the
existing `SessionClaim` and `AcquireWorktreeLease` after receiving work; those
calls own the capacity gate and resolve concurrent daemons (`FOR UPDATE SKIP
LOCKED`/fencing). The only write discovery may perform is the bounded
reconciliation of permanently stale approval epochs described above; all other
polling is read-only.

### Daemon claim must promote `queued → active`

`SessionClaim` runs `session_execution_claim_guarded`, the same admission gate
as an online start: it enforces workspace/device `max_concurrent_sessions` and
promotes a `queued` row to `active` in the statement that records the execution
deadline. This is required for the daemon lane — `SessionTurnEnd` only accepts
an `active` session, so an unguarded claim would leave the row `queued`,
capacity-race two daemons, and make every turn end fail. `PENDING_TURN` skips the
claim; `AcquireWorktreeLease` already promotes
`waiting_input + pending_turn → active` behind the same admission gate.

```text
WaitForWork → work item
  QUEUED:        SessionClaim(task, session) → AcquireWorktreeLease
  PENDING_TURN:  AcquireWorktreeLease
→ RunTurn(TurnInput{}) → SessionTurnEnd (park waiting_input)
                         └ failure: SessionFinish(failed|aborted)
```

## Resident node daemon

`agent-node --daemon` (`AGENT_MESH_DAEMON=1`) is device-scoped and needs no
session/worktree/workspace arguments. It holds a device-global daemon lock,
long-polls `WaitForWork` with one free local worker slot, and runs at most
`--max-sessions` workers (`AGENT_MESH_MAX_SESSIONS`, default 4, 1–64). Per work
item it:

1. takes the same per-worktree local flock as a manual node; a busy worktree
   is excluded from discovery for a short cooldown (and active workers exclude
   their worktree ids) instead of sleeping in a worker slot and re-polling the
   same checkout forever;
2. claims queued work (or skips the claim for a pending turn), retrying
   capacity/busy/expired outcomes on a later poll without terminalizing;
3. acquires the fenced Hub worktree lease with a per-worker owner id and runs
   exactly one turn in per-worker tooling rooted at `worktree_path`;
4. calls `SessionTurnEnd` on success (never `SessionFinish(completed)`), so the
   session returns to `waiting_input` and remains available for follow-ups;
5. calls `SessionFinish(failed|aborted)` on a turn failure, then always releases
   the lease, local lock, worker slot, heartbeat and tooling.

Approvals inside a turn keep working because the runtime releases the lease
while waiting and re-acquires it with a fresh epoch; the daemon uses the
post-approval fencing token for `SessionTurnEnd`. During the pause the worker
also refreshes the waiter lease and publishes lease lifecycle changes to a
synchronized guard snapshot used by local restore authorization (so a token
from before an approval pause is rejected after re-acquisition). On a clean
restart during `waiting_approval` or after a decision landed while offline, the
daemon discovers `APPROVAL_RESUME`, primes the lease guard with the session epoch
and reattaches to the same approval batch. Graceful shutdown stops discovery,
cancels workers, waits for leases/locks to release, and exits. The daemon exposes
`/v1/status` with aggregate state and a `sessions[]` list (see
`cmd/agent-node/README.md`).

## Approval pause and restart continuity guarantees

The one-shot, follow and daemon node paths share the same runtime recovery
contract:

- **Binding:** `CreateApprovalBatch` requires a checkpoint id, expected git
  tree SHA and positive expected fencing epoch for every new batch, verifies
  the checkpoint belongs to the session and its tree matches, and validates
  every item against its authoritative persisted `tool_use` block
  (session/workspace ownership, `tool_call_id`, tool name, canonical/redacted
  arguments); a batch is limited to 200 items so listing cannot silently
  truncate. Legacy rows created by older Hubs without one of these bindings
  remain readable through the recovery projection but fail closed for new
  execution (both the runtime batch selector and the Hub claim reject them).
  Every batch member must carry equal bindings; one unbound sibling cannot be
  masked by another member.
- **Revalidation after wait (ordinary path and restart recovery):** after
  re-acquiring the lease and immediately before executing approved tools, both
  the in-process wait and recovery reload the authoritative session
  snapshot/branch and durable approval batch. A moved head/branch, changed
  block payload/tool name/tool-call identity at the same block id, already
  persisted `tool_result`, non-executable session status, changed batch
  membership or checkpoint/tree/epoch/tool/argument binding aborts without
  execution. Tool results are built from the freshly loaded, revalidated
  block and approval decision, never pre-wait copies.
- **At-most-once side effects (Hub-authoritative claim):** before invoking any
  approved tool the node obtains an atomic durable claim from the Hub
  (`ClaimApprovalExecution`, schema table `approval_execution_claims`) bound to
  approval id, workspace/session/block, tool call id, tool name and canonical
  redacted-argument fingerprint, and validated against the assigned executing
  device, session status and live fencing/worktree epoch. No claim means no
  execution. After execution the node persists completion plus its bounded
  result/error to the Hub (`CompleteApprovalExecution`) before pushing the
  `tool_result`. The claim is independent of the node `state_dir`, so deleting
  or rotating the state directory cannot allow a duplicate replay. A completed
  claim is reconciled/pushed on recovery without re-executing; a duplicate
  identical claim is idempotent (`in_flight`/`completed`); a conflicting
  identity/argument claim is rejected. An in-flight claim left by a crash after
  the external side effect is ambiguous and fails closed with a deterministic
  error `tool_result` explaining how to recover (no automatic replay). Stable
  idempotency keys are still propagated to MCP servers (`_meta`) and Hub
  builtin tools where supported. A local file journal (`approval-journal/...`)
  remains available as a runtime library/test fixture (with file+directory
  fsync) but is not the authority for production node executions.
- **Read path and mixed-version compatibility:** `ListSessionApprovals` and the
  approval execution claim RPCs are device-only projections requiring an
  execute grant and the session's assigned device; ordinary workspace readers
  get no live epoch or full history. Listing is paginated
  (`page_size`/`page_token`/`next_page_token`). Ordinary non-approval turns skip
  these RPCs when the head has no dangling `tool_use`, so they keep working
  against an older Hub where the RPCs are `Unimplemented`. A dangling approval
  head or an approved tool execution against an older Hub fails closed
  deterministically without executing (claim unavailable). Rollout order is
  Hub first, then executing nodes; an old node on a new Hub continues its old
  local-journal execution behavior during the mixed window, so upgrade nodes
  before relying on state-dir-loss at-most-once. An older daemon ignores the
  unknown `APPROVAL_RESUME` work kind (safe, but it will not resume an orphaned
  approval until upgraded).

Limitations: recovery verifies the frozen tree/checkpoint and branch head, not
arbitrary external side effects; after an ambiguous in-flight claim an operator
must inspect the external effect before creating a new approval. Restoring a
checkpoint worktree depends on the live lease guard snapshot and session id, and
a stale pre-pause token is rejected.

## Next lane

Still open in [#140](https://github.com/devcxl/agent-mesh/issues/140):

- desktop supervisor auto-follow/autostart for newly created sessions;
- the queued/reused-session UI surface.

The daemon does not create worktrees or sessions; the Hub still owns start,
queueing, capacity and task/board automation.
