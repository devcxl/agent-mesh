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
