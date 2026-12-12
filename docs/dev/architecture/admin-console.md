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
| Devices/agents | read | read | read |
| Usage summary/records | read | read | read any workspace |
| `ListMemories` / `SearchMemories` | read | read | read any workspace + global-only |
| `DeleteMemory` / `VerifyMemory` (workspace) | denied | allowed | allowed |
| Global memory read/write | denied | denied | allowed |

Non-system callers run in a scoped read-only or read-write transaction with the
RLS GUCs injected (`db.WithScopeReadOnlyTx` / `db.WithScopeTx`). System
owner/admins run in `db.WithSystemTx`; the queries still carry an explicit
`workspace_id = $1` predicate so a system read is tenant-filtered by the request,
not by trust. A body `workspace_id` must match the authenticated
`X-Workspace-Id` header when both are present.

## Usage accounting (Phase B1)

`GetUsageSummary` aggregates existing rows; no ledger table and no historical
monthly snapshots are introduced.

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

Budget rollover still overwrites `workspaces.budget_period_spent_usd`; the
console does not reconstruct prior periods from that column. Explicit
`period_start`/`period_end` remain the way to look at older windows.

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
  HNSW/`pg_trgm` candidate queries before ranking. The admin request carries no
  embedding, so the text modality drives fusion; an optional trust-level filter
  is pushed into SQL. Results keep RRF scores and are tenant-scoped.

## Indexes

No migration is added. Usage aggregates reuse `idx_sessions_workspace_updated`,
`idx_messages_session_created`, and the partial `idx_messages_created_cost`;
memory listings reuse `idx_memories_active_scope` (active variants avoid
`OR`-ing the partial predicate) and the existing trigram/HNSW indexes. If usage
volume ever makes the message→session join the bottleneck, a covering
`messages (session_id, created_at)` index already exists, so the next step is a
query-plan review rather than a schema change.
