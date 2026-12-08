# agent-node

The node runtime executes one Hub session turn on a device: acquire a fenced
worktree lease, stream LLM output, execute policy-approved tools, request human
approval, persist message blocks, and finish the session.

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
  `wg show <iface> latest-handshakes` only when `--wg-enabled` is set. Nodes
  that cannot observe a WireGuard handshake omit the field; it is never filled
  with a synthetic timestamp.

## Hub RPCs used

| Runtime need | Hub RPC |
| --- | --- |
| Lease acquire / renew / release | `AcquireWorktreeLease`, `RenewWorktreeLease`, `ReleaseWorktreeLease` |
| Session lifecycle | `SessionClaim`, `SessionHeartbeat`, `SessionFinish` |
| LLM streaming | `StreamChat` |
| Block persistence / replay | `PushMessageBlocks` (returns `persisted_blocks`) |
| History / recovery | `SubscribeSessionStream` snapshot + `ListMessages` pagination |
| Approval create / wait | `CreateApprovalBatch`, `GetApproval` |
| Checkpoints | `CreateCheckpoint` |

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
