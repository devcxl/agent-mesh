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
| Interactive turn boundary | `SessionTurnEnd` (park in `waiting_input`), `WaitForTurn` (long-poll follow-ups/close) |
| LLM streaming | `StreamChat` |
| Block persistence / replay | `PushMessageBlocks` (returns `persisted_blocks`) |
| History / recovery | `SubscribeSessionStream` snapshot + `ListMessages` pagination |
| Approval create / wait | `CreateApprovalBatch`, `GetApproval` |
| Checkpoints | `CreateCheckpoint` |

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

- Follow mode covers one interactive session per process. Headless dispatch of a
  pending turn when no node is online, Desktop supervisor auto-follow wiring, and
  approval continuity across a process restart are not implemented; a node
  restart starts a fresh turn loop and cannot reconstruct an in-memory approval
  batch.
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
