# Admin console backend

`admin.v1.AdminService` backs the admin console (issue #123) and is mounted on
both the public and internal planes. PostgreSQL RLS is the first gate; every RPC
also re-checks the caller's role in `internal/hub/admin` before reading or
writing.

## Authorization

| Surface | Workspace member | Workspace owner/admin | System owner/admin |
| --- | --- | --- | --- |
| Roster (`ListWorkspaceMembers`) | denied | allowed | allowed |
| `ListUsers` | denied | denied | allowed |
| Devices | read | read | read |
| Agents (`GetAgent`/`ListAgents`) | read | read | read |
| `CreateAgent` / `UpdateAgent` / `DeleteAgent` | denied | allowed | allowed (workspace agents only) |
| Usage summary/records | read | read | read any workspace |
| `ListAuditEvents` (durable + legacy feed) | read | read | read only where a membership row exists |
| `ListNotificationDeliveries` (delivery history) | read | read | read only where a membership row exists |
| `ListMemories` / `SearchMemories` | read | read | read any workspace + global-only |
| `DeleteMemory` / `VerifyMemory` (workspace) | denied | allowed | allowed |
| Global memory read/write | denied | denied | allowed |

Non-system callers run in a scoped read-only or read-write transaction with the
RLS GUCs injected (`db.WithScopeReadOnlyTx` / `db.WithScopeTx`). System
owner/admins run in `db.WithSystemTx`; the queries still carry an explicit
`workspace_id = $1` predicate so a system read is tenant-filtered by the request,
not by trust. A body `workspace_id` must match the authenticated
`X-Workspace-Id` header when both are present.

## Agent management

`GetAgent` / `CreateAgent` / `UpdateAgent` / `DeleteAgent` manage
workspace-scoped agents from the admin console and `agent-cli agent ...`.
`ListAgents` remains the paginated roster (workspace + global); `GetAgent`
returns the editable projection (`model_params_json`, `memory_policy_json` and
each tool grant's `approval_policy` / `policy_rules_json`). Global agents
(`workspace_id IS NULL`) are read-only and return `NotFound` from the
workspace-scoped RPCs.

* **Authorization.** Workspace owner/admin (or system owner/admin) may write;
  members/viewers may read. Writes run in `withWorkspaceWrite` (scoped
  read-write transaction or system transaction), with PostgreSQL RLS as the
  second gate.
* **Validation.** Field checks, JSON redaction/normalization and tool-grant
  resolution live in `internal/hub/agentcfg`, shared with the builtin
  `agent_create`/`agent_update` handlers. The builtin path keeps its additional
  non-escalating subset rule; the admin path can grant any enabled tool visible
  to the workspace. `model_id` must exist and be enabled. Names are unique per
  workspace (`AlreadyExists` on conflict).
* **Defaults and tools.** `role_type` defaults to `primary`, `max_steps` to 30
  (1..200), `default_budget_usd` to `3.000000` (>= 0), tool approval policy to
  `require_approval`. `UpdateAgent` is partial for scalar fields; passing
  `replace_tools=true` replaces the full grant set (an empty list clears it).
* **Default agent.** At most one default per workspace
  (`idx_agents_default_per_workspace`): setting `is_default=true` clears the
  other default in the same transaction.
* **Deletion.** Agents referenced by `sessions` or `agent_delegations` are
  rejected with `FailedPrecondition`; `agent_tools` rows cascade on delete.
* **Audit.** Writes append `agent.created` / `agent.updated` /
  `agent.deleted` rows to `audit_events` with source `catalog` (payload carries
  field names/tool count, never prompt content).
* **Bootstrap seed.** `agent-hub bootstrap` and `agent-cli bootstrap` accept
  `--default-agent-model <model-uuid|model_code>` to idempotently seed a
  `default` primary agent when the workspace has no agent yet; an existing
  agent is reused and a bad/ambiguous model aborts the bootstrap transaction.

## Usage accounting (Phase B1)

`GetUsageSummary` aggregates existing rows. Since #141 it can also serve a
closed budget period from an immutable snapshot captured at rollover; there is
still no per-spend ledger table and no per-day snapshot beyond the bounded
`dimensions` aggregate.

* **Total spend** = `SUM(sessions.spent_usd)` for sessions created inside the
  effective window. This is the single total. A delegated child session carries
  its own spend, so `agent_delegations.spent_usd` is reported separately
  (`delegation_spent_usd`) and never added on top. The same rule applies to
  `delegation_reserved_usd` versus `reserved_usd`.
* **Message cost** = `SUM(messages.cost_usd)` where `settled_at IS NOT NULL`.
  Settlement is the cash event; streaming/unsettled messages are excluded from
  the summary but still appear in `ListUsageRecords` with their current cost.
* **Series** (`MODEL`, `DEVICE`, `DAY`, `AGENT`) come from settled messages,
  because only messages identify a model/device and only the session join
  provides the agent. `session_count` is the number of distinct sessions that
  contributed at least one settled message. Day keys are `YYYY-MM-DD` in UTC.
* **Period** defaults to the workspace's current budget period
  (`budget_period_start` … +1 month). Supplying one bound derives the other.
  `budget_usd` is `workspaces.monthly_budget_usd` (zero when unlimited), and
  `utilization = total_spent_usd / budget_usd`, clamped to `[0, 1]`.
* **Money** is returned as fixed-point USD strings with six decimals, matching
  the rest of the API. `sessions.spent_usd`/`reserved_budget_usd` are
  `NUMERIC(10,4)` / `NUMERIC(18,6)` and are widened to micro-dollars on read.
* `ListUsageRecords` unions session, message, and delegation projections. The
  record kinds share a single `created_at DESC, id DESC` ordering and paginate
  over the union; `total_count` sums the matching kind counts. Records contain
  cost/status/timestamps only — never prompts or message content.

### Usage-period snapshots (#141)

Budget rollover still overwrites `workspaces.budget_period_spent_usd`, but since
#141 it first captures the closed period into the append-only
`usage_period_snapshots` table **inside the same transaction**:

* **Capture points.** `SettleMessage` (settlement) and the streaming preflight
  both call `usage_period_snapshot_capture` after locking the workspace row and
  before replacing the accumulator. A bounded background sweeper
  (`admin.UsageSnapshotSweeper`, `AGENT_MESH_USAGE_SNAPSHOT_SWEEP_INTERVAL`,
  default `1h`, `0` disables) captures closed periods for idle workspaces that
  never rolled over; it sweeps once at startup and then periodically. The
  sweep only inserts a snapshot for the workspace's stored
  `budget_period_start`; it does not advance or reset the live period. The
  unique key `(workspace_id, period_kind, period_start, period_end)` plus
  `ON CONFLICT DO NOTHING` makes concurrent settlement/preflight/sweep
  captures idempotent.
* **Accounting boundary.** Snapshots mirror the live summary: session totals
  from `sessions.created_at` in the window, message cost from
  `messages.cost_usd` with `settled_at IS NOT NULL` **and `messages.created_at`
  in the window**, and delegation totals reported separately. A message created
  in the closed period but settled afterwards is therefore attributed to the
  created period, matching a live re-aggregation of the same window.
  `dimensions.legacy_budget_period_spent_usd` preserves the exact accumulator
  value that rollover overwrote.
* **Reads.** `ListUsageSnapshots` returns tenant-scoped snapshots
  (`period_start DESC, id DESC`, `limit`/`offset`, optional period filters).
  `GetUsageSummary` serves a closed period from its snapshot when one exists
  exactly and adds `source = "snapshot"`; the current budget period and closed
  windows without a snapshot keep using live aggregation (`source = "live"`).
* **No ledger.** Snapshots are aggregate rows, not a spend ledger. Per-day
  history beyond `dimensions` (model/device/agent/day totals, top 50 each) is
  not retained; audit/delivery tables are the only append-only event history.
  There is no admin UI for snapshots yet.

## Audit / event feed (Phase B3 + #141)

`ListAuditEvents` is a **read-only feed**. Since #141 it reads the durable
`audit_events` table for administrative mutations and keeps the legacy
`task_events` / `tool_approvals` projections so live lifecycle events appear
without a second write path.

* **Durable sources (`audit_events.source`).** `workspace` (update, archive/
  unarchive), `member` (add/update/remove), `device` (workspace grant upsert/
  remove, device revocation, enrollment token creation), `catalog` (provider/
  model upsert and delete, agent create/update/delete), `secret` (create/delete; never plaintext or
  ciphertext), `memory` (verify/unverify, soft delete), plus `notification`
  (channel create/delete; a channel test is represented by its delivery row).
  Source enum values are additive: TASK and APPROVAL keep working unchanged.
* **Legacy fallback.** Task lifecycle rows are still projected from
  `task_events` (created/updated/moved/assigned, session_*, tag_*,
  classification_*, archive/unarchive). Approvals are exactly one feed row per
  approval row (`approval.created`/`approved`/`modified_approved`/`rejected`/
  `expired`/`cancelled`). Backfilled `audit_events` rows with source
  `task`/`approval` are deliberately **not** projected a second time; they are
  the durability/backfill safety net.
* **Backfill.** Migration `00019_audit_events.sql` copies historical
  `task_events` and `tool_approvals` with `ON CONFLICT DO NOTHING` on
  `(source, source_id, event_type)` where `source_id` is present, so replay is
  idempotent. Task payloads pass through `audit_redact_jsonb()` (drops
  secret-looking keys, truncates long strings, depth-bounded) and then 4 KiB
  bounding. Approval rows copy tool name + risk only; arguments, modified
  arguments, and decision notes are never selected or stored.
* **Atomicity.** Every hooked mutation inserts its audit row in the same
  transaction as the state change, so an audit write failure rolls the mutation
  back instead of leaving an unrecorded change. Async notification delivery
  history is its own audit table and is not duplicated into `audit_events`.
* **Event time and order.** Durable rows use `occurred_at` (default `now()`);
  legacy task rows use `task_events.created_at`; approval rows use
  `COALESCE(decided_at, created_at)`. The feed orders by `created_at DESC,
  id DESC` and paginates the merged result; `total_count` is the filtered union
  count.
* **Filters.** `source` selects TASK/APPROVAL plus the durable sources above
  (empty means all), `event_type` matches exact names, `actor_user_id` /
  `actor_device_id` match the effective actor, and `from`/`to` bound event time
  (`to` exclusive).
* **Actors and resources.** Durable rows carry `actor_type` (`user`/`agent`/
  `system`), the actor ids, and `resource_type`/`resource_id`. Task events
  carry their persisted actor. For approvals the actor is the requester while
  pending/cancelled and the decision maker once decided; a device-only actor is
  reported with `actor_type=agent`.
* **Redaction / exclusions.** Task `payload_json` is re-redacted with
  `protocol.RedactJSON` on read and capped at 4 KiB (oversized payloads become
  `{"truncated":true}`). Durable payloads were already redacted and bounded by
  `internal/hub/audit`. Approval rows **never select** `arguments_snapshot`,
  `modified_arguments`, or `decision_note`; their `payload_json` is always
  empty and `summary` is tool name plus risk reason. Tickets, secrets, prompts,
  and message content are never part of the projection. Session-only lifecycle
  rows are not synthesized: a session appears only through an existing
  `task_events` row or an approval's `session_id`.
* **Tenant scope.** The feed always requires a workspace membership row, even
  for system owner/admins. A body/header mismatch is rejected before the
  membership check. Global/NULL-workspace audit rows are system-only.
* **Not yet hooked (documented gap).** A2A ticket create/status transitions,
  session-only events that never write `task_events`, and retried delivery
  workers. There is no global (cross-workspace) audit feed.

## Notification delivery history (#141)

`ListNotificationDeliveries` exposes the durable `notification_deliveries`
table. Every approval-batch dispatch and every synchronous channel test writes
one row per channel attempt.

* **Lifecycle.** `pending` before the send, `sending` immediately before the
  network call, then `delivered` / `failed` / `dead_letter` with `finished_at`.
  Identity columns are immutable (trigger-enforced); only the outcome tail is
  updated. `attempt` is `1` today, and failed rows get a `next_retry_at` hint
  for the future worker.
* **Privacy.** Rows store a masked `recipient_hint` (`channel type + name`) and
  a redacted error only. Channel config, endpoint, chat id, email address,
  token, secret, and notification body are never persisted. `http_status` and
  `error_code` are best-effort (`http_4xx`/`http_5xx`/`timeout`/`network`/...).
* **RBAC / RLS.** The owner, any workspace member, and system transactions can
  read; NULL-workspace (global) rows are system-only. Writes are system/app
  only, with no DELETE policy: application roles cannot erase history.
  Retention/purge is not implemented yet.
* **Recorder failures.** A failure to write history is logged as a redacted
  warning and never fails the delivery itself.

## Memory semantics (Phase B1)

* **Scope.** `memories.workspace_id IS NULL` rows are global and readable by any
  authenticated user; workspace rows are readable through membership. Global
  writes are system-only (`00008` RLS). `ListMemories` with an empty
  `workspace_id` is a global-only, system-admin listing; with a workspace it
  returns workspace rows plus global rows by default (`include_global`).
* **Supersession and deletion.** `superseded_by_id` is the existing
  "replaced by" link. The API does not invent a status column: `DeleteMemory`
  performs a **soft delete by setting `expires_at = clock_timestamp()`**, so the
  row, content, and trust history survive for audit while retrieval and default
  listings exclude it. `include_superseded=true` exposes superseded and expired
  rows for audit. A repeated delete returns `deleted=false`; replaying the same
  `idempotency_key` returns the original result.
* **Trust.** `VerifyMemory` flips `trust_level` between `verified` and
  `unverified` (input `agent_inferred` is rejected). It is idempotent; workspace
  calls persist an idempotency response in `hub_idempotency_keys`. Global calls
  are naturally idempotent and skip that table (no workspace scope).
* **Search.** `SearchMemories` reuses `internal/hub/memory.Retriever` on the
  same transaction, so the workspace and global predicates are pushed into the
  HNSW/`pg_trgm` candidate queries before ranking. When an embedder is
  configured (`AGENT_MESH_MEMORY_EMBEDDING_*`), the Hub embeds the query text
  server-side and fuses the vector modality with text; an embedder failure or
  timeout degrades to text-only. The response carries `search_mode`
  (`HYBRID|TEXT`) and a redacted `degraded_reason`; an optional trust-level
  filter is pushed into SQL. Results keep RRF scores and are tenant-scoped.
* **Embedding status and repair.** `MemoryProjection` exposes
  `has_embedding`, `embedding_model_code`, `embedding_status`
  (`pending|ready|failed|skipped|stale`), `embedding_error_redacted`, and
  `embedding_attempted_at`. `ReembedMemories` (workspace owner/admin or system
  owner/admin) selects active workspace rows with a missing vector,
  `failed/stale` status, or an older `embedding_model_code`, and re-embeds them
  in bounded batches (`limit` ≤100, chunks of 16). It is idempotent and never
  touches superseded/expired or cross-tenant rows. No background backfill
  worker runs yet; a client/admin action must call the RPC.

## Web console surfaces (Phase B)

The PWA admin console (`web/admin.js` plus `admin-usage.js`,
`admin-memory.js`, and `admin-a2a.js`) renders the Phase B1/B2 RPCs directly;
there is no server-side aggregation or denormalized view.

* **Usage** defaults to the workspace budget period and shows budget, session
  spend/reserved, utilization (`<progress>`), settled-message count, and the
  separately-reported delegation spend/reserved. The group-by segmented control
  drives `GetUsageSummary.group_by` (model/device/day/agent) and renders the
  series as a table; date inputs switch the window and a "Budget period" button
  clears them. The record table is `ListUsageRecords` with kind/date filters and
  `limit`/`offset` paging. It never requests or displays prompts or content.
  `ListUsageSnapshots` exists on the API but is not rendered by the PWA yet;
  historical windows are read through `GetUsageSummary` (`source=snapshot`).
* **Memory** filters by scope (workspace, or global for system admins), type,
  trust, and include-superseded; the search box calls `SearchMemories` and shows
  RRF scores until cleared. Verify/unverify and delete are confirmed, gated by
  `canEditWorkspace` (workspace) or `isSystemAdmin` (global), and the Hub
  re-checks every write. Content is stored in text nodes, never `innerHTML`.
* **Agents** lists `ListAgents` and, for workspace owner/admin (or system
  owner/admin), offers create/edit/delete dialogs backed by `GetAgent`,
  `CreateAgent`, `UpdateAgent` and `DeleteAgent`; model and builtin-tool pickers
  come from `ListModels` and `ListBuiltinCatalog`. Global agents and read-only
  roles show a read-only notice and no write controls.
* **A2A** lists `ListDelegations` with a status chip set plus parent-session /
  target-agent / date filters and paging. Selecting a row calls `GetDelegation`
  and renders the call chain, collaboration mode and depth, merge status, git
  refs, return-artifact metadata (filename/MIME/size/SHA-256), and the
  created/dispatched/completed timeline. The projection has no ticket field, so
  no JWT or `ticket_jti` can reach the DOM, and the E2E asserts it over the wire.

`internal/testhub` mounts `DelegationService` on the public plane with a nil
ticket issuer: reads work, ticket issuance stays fail-closed.

## Indexes

Usage aggregates reuse `idx_sessions_workspace_updated`,
`idx_messages_session_created`, and the partial `idx_messages_created_cost`;
memory listings reuse `idx_memories_active_scope` (active variants avoid
`OR`-ing the partial predicate) and the existing trigram/HNSW indexes. Migration
`00015_admin_audit_indexes.sql` adds `idx_task_events_ws_created` and the
matching expression index `idx_tool_approvals_ws_event_time` on
`(workspace_id, COALESCE(decided_at, created_at), id)` for the legacy
projections. #141 adds `idx_audit_events_ws_occurred`
(`workspace_id, occurred_at DESC, id DESC`), `idx_audit_events_source_source_id`,
and the partial unique dedupe index on `(source, source_id, event_type)`;
`00018` adds `(workspace_id, created_at DESC)`, `(channel_id, created_at DESC)`,
and `(status, next_retry_at)` on `notification_deliveries`. `00021` adds partial
`idx_memories_embedding_backfill (workspace_id, embedding_status)` and
`idx_memories_embedding_model_status (embedding_model_code, embedding_status)`
on active memories for re-embed selection. If usage volume ever
makes the message→session join the bottleneck, a covering
`messages (session_id, created_at)` index already exists, so the next step is a
query-plan review rather than a schema change.
