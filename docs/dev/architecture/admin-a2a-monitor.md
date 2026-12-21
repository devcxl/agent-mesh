# Admin console: A2A delegation monitor (read-only)

Issue [#123](https://github.com/devcxl/agent-mesh/issues/123), Phase B2. This
page documents the read-only A2A delegation monitoring surface added to the
Hub for the admin console. It covers API shape, security boundary, data
projection, and the tests that prove them.

## Scope

Two read-only RPCs on the existing `a2a.v1.DelegationService`:

| RPC | Purpose |
| --- | --- |
| `ListDelegations` | One page of delegation summaries for a workspace, with status/lineage/date filters and `total_count`. |
| `GetDelegation` | One delegation summary plus return-artifact metadata and a created/dispatched/completed timeline. |

Both RPCs are mounted on the internal and public planes like the rest of
`DelegationService`; the global auth interceptor still requires a Bearer
token, and `X-Workspace-Id` must agree with the body `workspace_id`.

There are **no write RPCs** in this phase. The A2A lifecycle RPCs
(`IssueTicket`, `Heartbeat`, `RegisterReturnArtifact`, `Cancel`, `Converge`,
and the node-side `SubmitTask`/`FetchReturnArtifact`) are unchanged.

## API

### ListDelegations

Request:

| Field | Type | Notes |
| --- | --- | --- |
| `workspace_id` | string (UUID, required) | Must match the authenticated `X-Workspace-Id` scope. |
| `status` | repeated `DelegationStatus` | Empty means no status filter; unknown/unspecified values are `InvalidArgument`. |
| `parent_session_id` | optional UUID | Exact filter. |
| `target_agent_id` | optional UUID | Exact filter. |
| `target_device_id` | optional UUID | Exact filter. |
| `from` / `to` | `google.protobuf.Timestamp` | Inclusive `created_at` bounds; `from > to` is `InvalidArgument`. |
| `limit` | int32 | Default 50, clamped to 200. Negative is `InvalidArgument`. |
| `offset` | int32 | Zero-based; negative is `InvalidArgument`. |

Response: `delegations[]` (`DelegationSummary`) plus `total_count` (int64)
independent of limit/offset. Ordering is deterministic:
`created_at DESC, id DESC`.

`DelegationSummary` carries identity and lineage (`id`, `workspace_id`,
`parent_session_id`, `child_session_id`, source/target agent and device ids),
`collaboration_mode`, `delegation_depth`, `call_chain[]`, `status`,
fixed-point USD strings (`budget_limit_usd`, `spent_usd`,
`reserved_budget_usd`, 6 decimals like `SessionSummary`), `git_sync_ref`,
`git_patch_attachment_id`, `return_artifact_id`, `merge_status`, and
`dispatched_at` / `completed_at` / `deadline_at` / `created_at`.

### GetDelegation

Request: `workspace_id` (required) and `delegation_id` (required).

Response `detail`:

- `delegation`: the same `DelegationSummary` projection.
- `return_artifact`: `DelegationAttachmentRef` with `attachment_id`, `kind`
  (`git_patch`/`git_bundle`), `filename`, `mime_type`, `size_bytes`, `sha256`.
  No bytes, storage backend, URI, or attachment metadata JSON.
- `timeline[]`: `{event, at}` for `created`, `dispatched`, and `completed`;
  entries without a timestamp are omitted.

An unknown id, an id in another workspace, or a deleted/missing delegation all
surface as `NotFound`.

## Security boundary

Every read is enforced in four layers:

1. **Auth interceptor** — validates the Bearer token, then verifies that a
   user is a member of `X-Workspace-Id` (any role, including `viewer`) or that a
   device holds a grant. A body/header workspace mismatch is rejected.
2. **`resolveScope`** — rejects a body `workspace_id` that disagrees with the
   authenticated scope with `PermissionDenied`.
3. **READ ONLY scoped transaction** — `db.WithScopeReadOnlyTx` injects
   fail-closed RLS GUCs. `agent_delegations`, `attachments`, and related tables
   are `FORCE ROW LEVEL SECURITY` with `app_can_read_workspace(workspace_id)`.
4. **Explicit predicate + check** — the SQL filters `workspace_id`, and
   `GetDelegation` re-checks the row workspace before projecting.

Consequences:

- A workspace reader (`owner`, `admin`, `member`, or `viewer`) can list/get
  that workspace's delegations.
- A foreign workspace sees zero rows and gets `NotFound` for a foreign id; it
  never gets `PermissionDenied` that would confirm the id exists.
- Cross-workspace **listing** via a body/header mismatch is
  `PermissionDenied`.
- There is deliberately **no system-admin cross-workspace bypass**. A system
  admin must still be a workspace member (or use the normal RLS path).

### Ticket material

The ticket JWT is returned only by `IssueTicket`; it is not stored in
`agent_delegations`. The table stores `ticket_jti` and `ticket_expires_at`, and
those columns are **never selected** by the list/detail projection. The proto
messages for this surface have no ticket field at all, and
`RegisterReturnArtifact`/`Cancel` keep their own ticket-bearing request
messages. Tests assert both properties structurally (descriptor walk) and at
runtime (JSON never contains the issued JWT or its row-bound jti).

## Data sources

- `agent_delegations` — the delegation row.
- `attachments` — return artifact metadata only, joined by
  `return_patch_attachment_id` and the same `workspace_id`.

SQLC queries added in `sql/queries/delegation.sql`:

- `DelegationListForWorkspace`
- `DelegationCountForWorkspace`
- `DelegationGetReturnArtifact`

`GetDelegation` reuses `DelegationGet` (existing) inside the scoped read-only
transaction.

## Tests

- **DB integration** (`internal/hub/delegation/delegation_admin_test.go`,
  real PostgreSQL, no mocks): filters (status/parent/target/date),
  pagination/ordering/total count, viewer/member reads, non-member RLS
  emptiness, cross-workspace list/get denial, missing id `NotFound`,
  completed row with return artifact + call chain + timeline, structural
  no-ticket descriptor guard, and no ticket value in JSON.
- **Real binary E2E** (`tests/e2e/real/admin_a2a_list_test.go`): boots the real
  Hub, issues a real delegation over the public listener with the owner token,
  reads it via `ListDelegations`/`GetDelegation`, proves the JWT and jti are
  absent, verifies a throwaway workspace is isolated (`NotFound`), rejects a
  body/header mismatch, and cancels the delegation to prove budget release is
  visible to the monitor.

Commands:

```sh
DATABASE_URL=... go test -race -count=1 ./internal/hub/taskboard/... ./internal/hub/delegation/...
AGENT_MESH_REAL_E2E=1 DATABASE_URL=... go test -race -count=1 ./tests/e2e/real/... -v
```

## Exclusions

- No A2A monitoring UI in Web or Desktop yet.
- No admin audit-event stream; audit events for A2A reads remain future work.
- No writes, retries, or convergence controls are exposed here.
- No cross-workspace system-admin read mode.
