# Real-binary E2E (opt-in)

This suite proves that the **built** `agent-hub`, `agent-node`, and `agent-cli`
serve user-visible features end to end. Unlike `tests/e2e/control_plane_test.go`,
the Hub and Node are real child processes; the test does not link
`internal/testhub` or call Node internals. The only local stub is an
OpenAI-compatible model endpoint (plus its structured-output classifier mode).

Tracked by [#86](https://github.com/devcxl/agent-mesh/issues/86) and the
"P2 发布验收缺少真实执行链路" gap in
[`docs/dev/architecture/project-gap-analysis.md`](../../../docs/dev/architecture/project-gap-analysis.md).

## Coverage matrix

| Feature | Real boundary driven | Assertions |
| --- | --- | --- |
| Login / enrollment / worktree / task / session / no-tool LLM turn | CLI bootstrap + login, enrollment token, `JoinMesh`, `RegisterWorktree`, TaskBoard + HubControl RPC, real Node | Exactly one task-instruction user message persisted by `StartTaskSession` (no test-side prompt push), one assistant message, `completed` session, released lease, unchanged worktree, terminal-session restart rejected, Hub exits 0 |
| Attachments (local backend) | `StorageService` RPC, HTTP `PUT/GET` on the Hub public listener, local object directory | Presigned URL host, uploaded bytes + SHA-256, `verified` state, download bytes, idempotent confirm, list filters/total, tombstone + replay, quota reservation/release/rejection |
| Tagging policy + manual rerun | `TaggingService` RPC (`Upsert/Get/List` policy, `UpsertTag`, `ReclassifyTask`, `ListTagSuggestions`, `AcceptTagSuggestion`), TaskBoard RPC, live Hub tagging worker + classifier stub | Policy round-trip, durable queued run, idempotent replay reuses the run, classifier suggestion/confidence/run id, accepted classifier link visible on the task |
| Checkpoint create / conversation restore | `CheckpointService` + `HubControl` + `SessionFinish` RPC | Checkpoint message binding, list visibility, branch mutation to 4 messages (instruction + three pushes), restore head + active branch back to 2, safety snapshot, terminal restore rejected |
| Restore containment (default build) | Built Node local service + `restore-state` + daemon `/v1/status` | Disabled restore/complete/status endpoints return 404/405 with unchanged HEAD/refs/index/files; unresolved/corrupt `restore-state` quarantines follow (fail before model turn) and daemon (affected worktree skipped, healthy worktree executes), artifacts preserved, `/v1/status` diagnostics |
| Approval flow + continuity | Real Node tool loop, `ApprovalService` RPC, real write into the worktree | Pending `write_file` approval with batch/task binding, approved decision, Node resumes and exits 0, approved file bytes on disk, `tool_use` + `tool_result` + final assistant text persisted, approval no longer pending; modified approval executes modified path/content under updated claim fingerprint; binding mismatch does not execute; crash after side effect executes at most once (including lost state dir); legacy cutover approvals fail closed; ordinary head-move CAS aborts without stale tool_result |
| Built-in control-plane tools | Real Node discovery/`ExecuteBuiltin` + Hub builtin service | Authorized `task_update` mutates board exactly once via node tool loop; denied tool absent from catalog and unavailable without side effect; require-approval tool pauses/resumes/approves; local `read_file` coexists |
| Multi-turn follow mode (`agent-node --follow`) | One real Node process, public `AppendUserMessage` / `CloseSession`, internal `SessionTurnEnd` / `WaitForTurn`, TaskBoard + HubControl RPC | Three consecutive turns in one session (seeded prompt, appended text, appended verified PNG), `ListMessages` order with no duplicate user message, image part seen by the model stub, lease released/re-acquired between turns, node alive in `waiting_input`, unsupported-MIME and cross-workspace attachments rejected before dispatch, clean exit on close with task/board automation |
| Node setup interactive (`agent-node setup --hub ... --no-run`) | Built `agent-node` setup with piped password, public/internal Hub listeners, real DB, generated config/daemon | Login/enrollment consumed/device joined/worktree registered in DB; config/token/WG key files 0600; config contains no password/token/private key; output has no secrets; daemon started with only `--config` executes a queued task; `agent-node status` reads local UDS `/v1/status` (JSON + text) without secrets; daemon log clean |
| Node setup enrollment token + idempotent re-run | CLI-created enrollment token, `agent-node setup --enroll-token --no-run`, `agent-node doctor`, config daemon, second setup run | Non-interactive join/worktree; doctor JSON all checks non-failing and no secrets; daemon executes queued task; re-run reuses token/key (no duplicate device, unchanged `auth_token_version`), adds second worktree, doctor still passes |
| Node setup remote-style config | Real `agent-node` against fake TLS public Hub (non-allowlisted `127.0.0.2`) + fake internal RPC listener | Remote HTTP rejected; HTTPS setup writes `wg_enabled=true`, join-returned WG params, derived/overridden internal URL, public origin WSS fallback, valid key file matching JoinMesh public key; secrets absent from config/output |
| Node setup `--system --no-run` | Real `agent-node` with `--system --system-root <tmp>` against real Hub | Installs binary/config/token/key/unit under disposable root; logical system paths in config/unit; unit User/Group from `$SUDO_USER`, hardening and escaped `ReadWritePaths` with worktree; `--no-run` does not start; systemd-analyze verify when available |
| Resident node daemon (`agent-node --daemon`) | Built Node started with **no** session/worktree/workspace/model args, internal `WaitForWork` discovery, `SessionClaim` / `AcquireWorktreeLease` / `SessionTurnEnd`, public `AppendUserMessage`, TaskBoard RPC | Queued task discovered and claimed without a manual node start, persisted task instruction seen exactly once by the model stub, reply persisted, session parked in `waiting_input` with the lease released; a public follow-up discovered and run (no duplicate user message); two tasks on two worktrees run under a one-slot workspace capacity with isolated transcripts; a clean daemon restart in the idle gap runs a pending follow-up once after restart; an in-turn approval releases/re-acquires the lease, writes the approved file, and parks the session |

Each subtest creates its own task/session (and Node processes where needed), so
one slow or failing feature does not strand the shared Hub. The default
build matrix has **39** subtests: the 35 beta.10 baseline subtests plus the
four `node_setup_*` scenarios (interactive setup, enrollment-token idempotent
reuse, remote-style config generation, and `--system --no-run`).
The whole suite runs in roughly 2–3 minutes locally, dominated by the tagging
worker's 30-second poll and restart/crash scenarios.

## What the fixture does

1. Creates a disposable PostgreSQL database on the server in `DATABASE_URL`
   (the role must be allowed to `CREATE DATABASE`), runs goose migrations from
   `sql/migrations` to the current version, and provisions the
   `agent_mesh_app` `NOSUPERUSER NOBYPASSRLS` role plus the grants documented in
   [`docs/ops/self-hosting.md`](../../../docs/ops/self-hosting.md).
2. Builds `agent-hub`, `agent-node`, and `agent-cli` from the current tree into
   a temporary directory with `go build`.
3. Starts a local OpenAI-compatible HTTP stub. The stub routes by request shape:
   deterministic text for the no-tool prompt, a `write_file` tool call for the
   approval prompt, final text after a tool result, follow-up/attachment replies
   for appended turns, and structured `{"suggestions":[...]}` JSON for the
   non-streaming classifier request. `messages[].content` accepts both a plain
   string and an OpenAI multimodal array (`text` / `image_url` parts), so an
   appended attachment decodes like a real provider request.
4. Starts the real Hub on ephemeral loopback ports with throwaway JWT/KEK keys,
   local object storage, and the app role; then uses the real CLI to bootstrap
   the owner/workspace, log in, issue an enrollment token, join a device, and
   register a temporary Git worktree.
5. Registers a second temporary Git worktree on the same device so the daemon
   multi-session subtest can prove two isolated worktrees.
6. Runs the feature subtests against those real processes and one shared
   fixture.

## Run it

With a disposable database already available:

```bash
AGENT_MESH_REAL_E2E=1 \
DATABASE_URL='postgres://agent_mesh:agent_mesh@127.0.0.1:5432/agent_mesh_e2e?sslmode=disable' \
go test -race -count=1 ./tests/e2e/real/... -v -timeout 20m
```

Or start a throwaway pgvector container and run the same test:

```bash
scripts/real-e2e-local.sh
```

CI runs it from `.github/workflows/e2e-real.yml` on `workflow_dispatch`, nightly,
and pull requests labeled `e2e-real`. The default CI workflow is unchanged.

## Environment

| Variable | Purpose |
| --- | --- |
| `AGENT_MESH_REAL_E2E=1` | Required; otherwise the test skips. |
| `DATABASE_URL` | Admin connection used only to create/drop the disposable database. |
| `AGENT_MESH_REAL_E2E_ARTIFACTS` | Optional directory for Hub/Node logs on failure. |
| `AGENT_MESH_REAL_E2E_KEEP_ARTIFACTS=1` | Keep the temporary directory for debugging. |

The test never prints JWTs, enrollment/session tokens, owner passwords, or the
Vault KEK. Log tails are redacted before they are printed or copied.

## Fixture Hub switches

The real Node runs on loopback, so it cannot own the `10.66.x` WireGuard address
that device JWTs are normally bound to. The test sets:

- `AGENT_MESH_ALLOW_LOOPBACK_DEVICE_AUTH=1` — accepts device tokens from
  loopback while still enforcing token status, token version, device
  revocation, and `device_workspaces` grants. **Never enable this on a
  reachable Hub.**
- `AGENT_MESH_WG_ENABLED` remains false, so the Hub does not touch WireGuard,
  nftables, or conntrack during enrollment.
- `AGENT_MESH_STORAGE_BACKEND=local` with a temp `AGENT_MESH_STORAGE_LOCAL_DIR`
  and `AGENT_MESH_STORAGE_LOCAL_BASE_URL` pointing at the Hub's public
  loopback listener. Uploads/downloads therefore cross a real HTTP boundary.
- `AGENT_MESH_ATTACHMENT_WORKSPACE_QUOTA_BYTES=500` keeps the quota assertions
  small enough for fixtures while still exercising reservation and release.

The Node's control-plane transport enables cleartext HTTP/2 (h2c) so bidi
`StreamChat` works over the Hub's unencrypted internal plane.

## Not covered

- A real kernel WireGuard dataplane or nftables ACLs (out of scope here; the
  test only proves enrollment and the control/LLM/tool path over loopback).
- General mid-turn Node crash recovery outside the approval-resume path. The
  approval crash test covers a Node killed after an approved side effect
  (including lost state dir); an ordinary crash during a non-approval turn and
  recovery of that same turn remain tracked separately.
- Destructive worktree restore in default builds (disabled behind
  `agentmesh_restore_dev`; dev-capability subtests run only in the
  `dev-capability-restore` CI lane with `-tags agentmesh_restore_dev`).
- macOS/Windows desktop interaction and packaged Desktop artifacts.
- Rejected approval decisions, tool denial after approval, and the
  notification/web-push fan-out. The approval tests cover approve-and-resume,
  modified approval claim execution, binding mismatch, crash/cutover recovery
  and the Hub-side batch lifecycle.
- S3/R2/MinIO object storage, attachment multipart/large-file limits, and
  storage GC convergence.
