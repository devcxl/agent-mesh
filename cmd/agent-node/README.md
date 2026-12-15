# agent-node

The node runtime executes Hub session turns on a device: acquire a fenced
worktree lease, stream LLM output, execute policy-approved tools, request human
approval, persist message blocks, and finish the session. By default it runs one
turn and exits; `--follow` keeps it alive for Hub-queued follow-up turns in the
same session.

## Local service (`/healthz`, `/v1/status`)

`agent-node` exposes a loopback-only service on the Unix socket / Windows named
pipe configured by `AGENT_MESH_NODE_SOCKET`:

- `GET /healthz` — unauthenticated, minimal `{"status":"ok"}`; used for
  reachability only.
- `GET /v1/status` — requires `Authorization: Bearer <token>`; the token is
  written to `<state-dir>/local-service.token` with mode `0600` (state dir
  `0700`) on startup and re-read by the desktop client.

Default/release builds expose **no destructive worktree restore endpoints**
(`/v1/worktree/restore*` returns 404 before auth/decode/disk work); destructive
restore is compiled only with `-tags agentmesh_restore_dev` for development/CI.
If `<state-dir>/restore-state` contains unresolved/corrupt records or leftover
artifacts, default single/follow nodes fail closed before lease/turn and the
daemon quarantines affected worktrees (healthy worktrees proceed), preserving
state/artifacts and exposing diagnostics in `/v1/status`.

`/v1/status` reports `node_id` (optional `AGENT_MESH_NODE_ID`), `version`,
`protocol` (plus legacy `protocol_version`), `state`, `started_at`,
`uptime_seconds`, `session_id`, `lease_session_id`, `lease_owner_id`,
`fencing_token`, `last_error`, and `wg_handshake_at`.

- `version` comes from `-ldflags "-X main.version=<v>"`, falling back to
  `debug.ReadBuildInfo`.
- `uptime_seconds` is computed from process start when the response is written.
- `wg_handshake_at` (RFC3339) is sampled every 10s from
  `wg show <iface> latest-handshakes`. Nodes that cannot observe a WireGuard
  handshake omit the field; it is never filled with a synthetic timestamp. In
  userspace mode (`--wg-enabled`) there is no OS interface for `wg show`, so
  this field stays empty — a known limitation, not a tunnel failure.

## WireGuard transport

`--wg-enabled` runs a real in-process dataplane: `wireguard-go` performs the
Noise handshake and encryption, and a gVisor netstack terminates TCP. The node
then needs no root, kernel TUN device or OS WireGuard interface, and every Hub
RPC (including streams) goes through the tunnel.

Required material (flag or env), all fail-closed when missing or invalid:

| Flag | Env | Meaning |
| --- | --- | --- |
| `--wg-enabled` | — (`AGENT_MESH_WG_ENABLED` is not read) | Enable the userspace tunnel |
| `--wg-private-key` | `AGENT_MESH_WG_PRIVATE_KEY` | This node's WireGuard private key (base64) |
| `--wg-hub-public-key` | `AGENT_MESH_WG_HUB_PUBLIC_KEY` | Hub WireGuard public key (base64) |
| `--wg-hub-endpoint` | `AGENT_MESH_WG_HUB_ENDPOINT` | Hub endpoint `host:port` (UDP 443) |
| `--wg-assigned-ip` | `AGENT_MESH_WG_ASSIGNED_IP` | Assigned mesh IPv4 (e.g. `10.66.0.2`) |
| `--wg-mesh-cidr` | `AGENT_MESH_WG_MESH_CIDR` | Default `10.66.0.0/16` |
| `--wg-interface` | `AGENT_MESH_WG_INTERFACE` | Diagnostic name only; no OS interface is created |

Behaviour:

- MTU is fixed at 1280 and only the mesh CIDR is routed through the tunnel.
- Startup is fail-closed: a missing or invalid key, or no first handshake within
  15s, aborts the node. It never silently falls back to the host network.
- A hostname `--wg-hub-endpoint` is re-resolved every 30s and the live peer
  endpoint is updated in place when the address changes.
- No key material is logged; wireguard-go device logging is silenced.

Without `--wg-enabled` the node uses the host OS WireGuard interface managed by
`wg-quick` (the default production path).

## Hub RPCs used

| Runtime need | Hub RPC |
| --- | --- |
| Lease acquire / renew / release | `AcquireWorktreeLease`, `RenewWorktreeLease`, `ReleaseWorktreeLease` |
| Session lifecycle | `SessionClaim`, `SessionHeartbeat`, `SessionFinish` |
| Work discovery (daemon) | `WaitForWork` (device-authenticated long-poll for queued sessions and pending turns) |
| Interactive turn boundary | `SessionTurnEnd` (park in `waiting_input`), `WaitForTurn` (long-poll follow-ups/close) |
| LLM streaming | `StreamChat` |
| Block persistence / replay | `PushMessageBlocks` (returns `persisted_blocks`) |
| History / recovery | `SubscribeSessionStream` snapshot + `ListMessages` pagination |
| Approval create / wait / resume | `CreateApprovalBatch` (`execution_claim_protocol_version=1`), `GetApproval`, `ListSessionApprovals`, `GetApprovalExecution`, `ClaimApprovalExecution`, `CompleteApprovalExecution`; waiter heartbeat via `SessionHeartbeat(approval_batch_id=...)` |
| Built-in control-plane tools | `ListBuiltinCatalog(session_id)` (per-session/agent discovery), `ExecuteBuiltin` (Hub-authorized, idempotency key) |
| Checkpoints | `CreateCheckpoint`, `PreflightRestoreCheckpoint` (read-only preflight; conversation-only default) |

## Multi-turn follow mode (`--follow`)

Without `--follow` the node runs exactly one `RunTurn` and calls `SessionFinish`
with `completed`, so the session is terminal and a second start is rejected.

With `--follow` the process stays resident for one interactive session:

1. Run the first turn, then call `SessionTurnEnd` with the current fencing token
   and the assistant message id. The Hub releases the worktree lease, clears the
   epoch, and parks the session in `waiting_input`.
2. Stop the session heartbeat and release the local lease guard, then
   `Guard.ResetForNextTurn` drops the local epoch. The process and the local
   worktree flock stay held, so a second node for the same worktree still fails.
3. Long-poll `WaitForTurn`. An idle timeout is not an error; transient transport
   errors retry with bounded exponential backoff (1s → 15s), and a terminal
   session exits 0 without calling `SessionFinish`.
4. On a queued follow-up (`AppendUserMessage`), re-acquire the lease (new
   epoch), restart the heartbeat, and run the next turn against the existing
   head. `TurnInput{}` continues the transcript, so an appended user message is
   not duplicated.

`--max-turns=N` ends the loop after N successful turns while leaving the session
in `waiting_input` (no terminal transition). `AGENT_MESH_FOLLOW` and
`AGENT_MESH_MAX_TURNS` provide the same settings without flags.

Failure handling: a turn error, a lease-acquire failure, a non-retryable
`WaitForTurn` error, or context cancellation calls `SessionFinish` with `failed`
(or `aborted` when the context was cancelled) and exits non-zero. In-process
approval bookkeeping, MCP connections, and tool state survive across turns.

## Resident multi-session daemon (`--daemon`)

`--daemon` (or `AGENT_MESH_DAEMON=1`) turns the node into a device-scoped
worker that needs **no preconfigured session**. It is a separate mode: combining
it with `--session-id` or `--follow` is rejected. `--workspace-id`,
`--worktree-id` and `--worktree-dir` are not required; when `--worktree-id` is
present it is ignored with a warning, and a daemon-scoped socket/token file is
used (`agent-node-daemon.sock`, `local-service-daemon.token`). With
`--device-id`/`AGENT_MESH_DEVICE_ID` the lock/token/default socket are
device-scoped (`locks/daemon-<scope>.lock`, `local-service-daemon-<scope>.token`,
shared layout in `internal/nodelocal`); stale PID lock/token/socket files are
recovered safely without stealing a live socket. `--max-sessions`
(`AGENT_MESH_MAX_SESSIONS`, default 4, 1–64) bounds local workers.

Discovery loop:

1. Hold `<state-dir>/locks/daemon.lock` so two daemons never share one
   device/state dir. Report the device endpoints once at startup.
2. Long-poll `WaitForWork` (30s, limit 1) with a free local worker slot. Idle
   timeouts poll again; transient errors retry with bounded exponential backoff
   (1s → 15s); non-retryable/auth errors exit the daemon.
3. An in-flight session id is not started twice. Work items are never hoarded:
   the slot is reserved before polling and released when the worker exits.

Per work item (one turn):

1. Acquire the same per-worktree local lock as a manual node
   (`<state-dir>/locks/<worktree-id>.lock`). A busy worktree defers the item
   without failing the session.
2. `QUEUED` work calls `SessionClaim`; the Hub's guarded claim enforces
   workspace/device capacity and promotes the row to `active`. `PENDING_TURN`
   skips the claim. A capacity/busy/expired claim or lease rejection is retried
   by a later poll; it is never terminalized.
3. Acquire the Hub worktree lease with a per-worker `lease.Guard` (owner id
   includes the session) and run **exactly one** `RunTurn(TurnInput{})`. The head
   already carries the persisted task instruction or the appended follow-up, so
   no prompt is injected by the node.
4. On success call `SessionTurnEnd` with the (possibly re-acquired) fencing token
   and assistant message id, which releases the Hub lease and parks the session
   in `waiting_input`. **`SessionFinish(completed)` is never called in daemon
   mode**, so the conversation stays open for later follow-ups.
5. On a turn failure call `SessionFinish(failed)` (or `aborted` when the turn
   context was cancelled). Always release the lease/local lock/slot and close
   the per-worker tooling.

Local tools, policy, Git trees and MCP servers are built per worker for the
work item's `worktree_path`, so two sessions on different worktrees never share
a path confinement. MCP servers without an explicit `worktree_dir` inherit the
worker's worktree. Inbound A2A (`--a2a-listen`) is disabled in daemon mode
because it needs a single-session process; a warning is logged and the setting
is ignored.

`/v1/status` keeps the same `/healthz` + bearer-token contract but returns an
aggregate daemon shape: `state` (`discovering`/`running`/`draining`/`stopped`),
`max_sessions`, `active_sessions`, `last_error`, and a `sessions[]` list with
`session_id`, `workspace_id`, `worktree_id`, `kind`, `state`, `started_at` and
`last_error`. Recently finished sessions are retained (bounded) with their final
local state (`parked`, `failed`, `aborted`, `retry`, `skipped`).

## Windows AppContainer sandbox (#42)

Sandboxed tool execution (`bash` and shell-like tools) goes through
`sandbox.Launcher`. On Windows the node launches the child inside an
**AppContainer** profile instead of inheriting the node's full token:

- profile/token: `CreateAppContainerProfile` + `CreateAppContainerToken`
  (`kernelbase!CreateAppContainerToken`, falling back to
  `advapi32!CreateRestrictedToken`);
- launch: `STARTUPINFOEX` with
  `PROC_THREAD_ATTRIBUTE_SECURITY_CAPABILITIES` (via `UpdateProcThreadAttribute`)
  and `CreateProcessAsUser` (`CreateProcess` if the privilege is unavailable);
- containment: the child is assigned to the existing kill-on-close Job Object;
- access: `icacls` grants the AppContainer SID modify access to the worktree and
  temp directory (read/execute to the executable's directory), with **no network
  capabilities**.

Configuration:

| Env / flag | Values | Default | Meaning |
| --- | --- | --- | --- |
| `AGENT_MESH_WINDOWS_APPCONTAINER` / `--windows-appcontainer` | `auto`, `require`, `off` | `auto` | `auto` uses AppContainer when available; `require` refuses to launch without it; `off` keeps the legacy Job Object + approval behavior. |
| `AGENT_MESH_WINDOWS_APPCONTAINER_FALLBACK` / `--windows-appcontainer-fallback` | bool | `false` | Allow **non-high-risk** sandboxed tools to fall back to the Job Object runner when AppContainer cannot be applied. High-risk tools never fall back. |

Fail-closed behavior: if AppContainer or token creation fails and the tool is
high-risk, the launch is refused and the existing typed
`require_approval` decision is surfaced (it is never silently downgraded to the
node's full token). Startup logs report `appcontainer`, `job_objects`, `mode`
and the downgrade reason without command contents.

Linux/macOS are unchanged: `toolhost/local` still uses bubblewrap / Seatbelt.

Windows runtime E2E (a real high-risk tool attempting to write outside its ACL
scope) still runs on a Windows host; Linux CI only cross-compiles and vets the
syscall path.

Remaining Windows runtime caveats:

- `CreateAppContainerProfile` requires a user profile/session; in a
  non-interactive service context it may fail. The node then treats AppContainer
  as unavailable and fails closed for high-risk tools. Set
  `AGENT_MESH_WINDOWS_APPCONTAINER=off` to explicitly keep the legacy Job Object
  behavior (high-risk tools still require approval).
- `icacls` grants persist on the worktree/temp paths for the AppContainer SID;
  they are reused across invocations and are not revoked when the turn ends.

## Previously closed gaps

- **Approval decisions**: `approvalAdapter.Wait` polls `ApprovalService.GetApproval`
  with exponential backoff (2s → 15s) and returns the actual
  approved / modified-approved / rejected decision. The old
  `ErrApprovalDecisionUnavailable` placeholder is gone.
- **Persisted block ids**: `PushMessageBlocksResponse.persisted_blocks` now carries
  `block_id`, `message_id`, `seq_index`, `is_final` and `tool_call_id`. The block
  sink adapter maps `tool_call_id -> block_id`, and `CreateApprovalBatch` uses the
  real `message_blocks.id` rather than a synthesised UUID.
- **History pagination**: when the SSE snapshot is empty/insufficient, the history
  adapter walks older pages through `HubControlService.ListMessages`, bounded to
  `maxHistoryMessages` (400) in memory and never leaving the active branch.
- **Lease release**: `lease.Guard.Release` calls `ReleaseWorktreeLease`, which
  clears the Hub lease only on a matching session + fencing token. Waking from an
  approval pause no longer waits for TTL expiry.

## Remaining limitations

- Approval continuity across a process restart is not implemented; a restarted
  node starts a fresh turn and cannot reconstruct an in-memory approval batch.
- The daemon executes one turn per work item and then re-polls. Desktop
  supervisor auto-follow/autostart wiring for newly created sessions and the
  queued/reused-session UI remain the next lane; the daemon itself does not
  create worktrees or sessions.
- Inbound A2A delegation is disabled in daemon mode (run a single-session node
  for it).
- `ListMessages` traverses the active branch by message id server-side
  (`head_message_id -> parent_id`, stopping before
  `compacted_up_to_message_id`). Very long sessions do an O(branch) id walk per
  page; content loading is still bounded by `limit` (max 200).
- `ApprovalService.GetApproval` requires a workspace (explicit `workspace_id` or
  a workspace-bound token). Cross-workspace inbox aggregation remains on
  `ListPendingApprovals`.
- The approval adapter keeps `batch_id -> approval_ids` in memory. If the node
  process restarts between `CreateApprovalBatch` and `Wait`, decisions cannot be
  reconstructed from `ListPendingApprovals`; the turn fails closed instead of
  guessing.
- `PushMessageBlocks` persists block rows synchronously so ids are available, but
  the throttled Flusher still performs the accumulated streaming upsert. A crash
  between a non-final delta and the next flush can leave the latest accumulated
  fragment rather than every delta; final blocks are always written in full.
- Block `is_final`/`status` in `ListMessages` are derived from the parent message
  status (there is no per-block status column).
