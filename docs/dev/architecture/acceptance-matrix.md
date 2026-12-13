# Acceptance matrix

Status as of 2026-12-14, integration release `v0.0.1-beta.9` (headless daemon
operations + delivery/audit/usage/embedding history). This page maps
every user-facing surface to the strongest layer that actually exercises it, the
command or workflow that proves it, and the last recorded result. It is the
single place to answer "is this shipped behaviour covered, and by what?".

Layer vocabulary (do not substitute a cheaper layer for a stronger claim):

| Layer | Meaning |
| --- | --- |
| unit | Package/function tests; no database, no network. |
| DB integration | Real PostgreSQL/pgvector + migrations, services linked in-process. |
| real binary | Built `agent-hub` / `agent-node` / `agent-cli` processes and real HTTP/SSE/RPC boundaries. |
| real browser | Real Chromium/Playwright against the real Hub and embedded assets. |
| packaged binary | Downloaded release artifact driven as a user would (Xvfb + xdotool). |
| manual | Requires a human, hardware, or an external account; not automated here. |

"Last result" cites either a local gate run or the GitHub Actions run that
covered the surface. Local commands were run against a disposable
`pgvector/pgvector:0.8.7-pg16` database at schema v21 (`00016` unified start,
`00018` notification deliveries, `00019` audit events, `00020` usage-period
snapshots, `00021` embedding status; `00017` is an intentional gap).

## Surfaces

### Authentication and identity

| Surface | Layer(s) | Command / workflow | Last result and evidence |
| --- | --- | --- | --- |
| Local password login (`LoginLocal`) + refresh-token rotation | DB integration, real binary, real browser, packaged binary | `go test ./internal/hub/auth/...`; `tests/e2e/real`; `tests/e2e/webui`; `scripts/desktop-release-smoke.sh` | PASS 2026-12-12 local: `internal/hub/auth` ok; Web UI suite logs in and refreshes; beta.5 packaged smoke run [48822157712](https://github.com/devcxl/agent-mesh/actions/runs/48822157712) proved a `LoginLocal` DB row. |
| Desktop login form keeps typed password while the form is active (#106) | unit + real desktop UI + packaged binary | `GOWORK=off go test ./internal/desktop/views/... -run UI`; packaged smoke | PASS 2026-12-12 local: `TestUIE2ELoginFailureKeepsPassword`, `TestUIE2ELoginBoardCreateMoveTagsApprovals`; packaged smoke above types into the real form. |
| OIDC authorization-code login (discovery, JWKS, code exchange, unverified-email rejection) | unit, DB integration | `go test ./internal/hub/auth/... ./internal/hub/auth/oidcprovider/...` | PASS 2026-12-12 local (CI run [48824956722](https://github.com/devcxl/agent-mesh/actions/runs/48824956722)). **No real external IdP** is exercised; see exclusions. |
| Passkey / WebAuthn registration and login (challenge lifecycle, credential CRUD, disabled-user rejection) | unit, DB integration, real browser | `go test ./internal/hub/auth/... -run 'Passkey|WebAuthn'`; `web/e2e-real/tests/passkey.spec.mjs` | PASS 2026-12-12 local: package tests + Web E2E 65/65 (Chromium virtual authenticator registers and signs in). Desktop native passkey registration is still excluded. |
| Device enrollment, JWT device auth, revocation, workspace grants | DB integration | `go test ./internal/hub/wgrelay/...`; `tests/e2e/real` enrollment path | PASS 2026-12-12: `TestEnrollmentLifecycleAndNOBYPASSRLSIntegration`; real-binary fixture joins a device and issues an enrollment token. |
| CLI bootstrap / login / `me` / enrollment token | real binary | `tests/e2e/real` (builds `agent-cli`) | PASS 2026-12-12 local: real-binary matrix 38.4s. |
| Legacy (pre-UUID) desktop login + refresh compatibility | real binary | `tests/e2e/real` login/refresh path; production verification after deploy | PASS 2026-12-12 local. Production path is re-checked manually on each Hub upgrade (see deploy checklist). |

### Desktop (MyGo)

| Surface | Layer(s) | Command / workflow | Last result and evidence |
| --- | --- | --- | --- |
| Flight-console shell, theme, settings, command palette, sessions browser, login → board against a real Hub (#116, #107) | real desktop UI + DB integration | `AGENT_MESH_DESKTOP_UI_E2E=1 AGENT_MESH_LANG=en DATABASE_URL=... GOWORK=off go test -race ./internal/desktop/views/... -run UI -v` | PASS 2026-12-14 local: 14/14 UI tests, 66.1s (`TestUIE2ELoginBoardCreateMoveTagsApprovals` + daemon/queued/recovery/admin-history scenarios). CI run [49140836328](https://github.com/devcxl/agent-mesh/actions/runs/49140836328). |
| Task edit, manual tags, policy/reclassify, checkpoint create (daily loop) (#118) | real desktop UI + DB integration | same as above | PASS 2026-12-12 local (`TestUIE2EDailyLoopEditsTagsPolicyCheckpoint`, 1.97s). |
| Files/upload/download/delete/preview and session-history paging (#120) | real desktop UI + DB integration | same as above | PASS 2026-12-13 local (`TestUIE2EFilesAndSessionHistory`). |
| Multi-turn composer and close (`#131`): `waiting_input` composer, text follow-up, role-aware transcript, terminal close confirmation, disabled states | real desktop UI + DB integration | same as above | PASS 2026-12-13 local: `TestUIE2EMultiTurnComposerWaitingInput`, `TestUIE2EMultiTurnComposerDisabledStates` (10/10 UI tests). |
| Admin console Desktop (`#127`, `#134`, `#137`, `#139`): workspace/member/device/agent roster and writes, catalog + write-only secrets + notification channels, usage/memory/A2A, audit feed with filters and payload detail | real desktop UI + DB integration | same as above | PASS 2026-12-13 local: `TestUIE2EAdminConsole`, `TestUIE2EAdminCatalog`, `TestUIE2EAdminUsageMemoryA2A`, `TestUIE2EAdminAudit`. |
| Resident daemon supervisor + queued/reused UI (`#151`): desktop starts/observes `--daemon`, status shows aggregate sessions, offline run reports queued and reused starts honestly | real desktop UI + DB integration | same as above | PASS 2026-12-14 local: `TestUIE2EQueuedRunOfflineDevice` in the 14/14 suite. |
| Session recovery (`#142`): reopen keeps transcript, A→B→A switches cleanly, peer checkpoint restore switches branches, late page does not merge stale branch | real desktop UI + DB integration | same as above | PASS 2026-12-14 local: `TestUIE2ESessionReopenKeepsTranscript`, `TestUIE2EPeerCheckpointRestoreSwitchesBranch`. |
| Admin history + embeddings (`#153`): delivery history, durable audit sources, usage snapshots, memory embedding status/search/re-embed | real desktop UI + DB integration | same as above | PASS 2026-12-14 local: `TestUIE2EAdminHistoryEmbedding`. |
| Desktop rendering/state unit suite (shell, sidebar, session, tags graph, task graph, login buffer, i18n) | unit | `cd cmd/agent-desktop && GOWORK=off gofmt -l .`; `go build ./...`; `go vet ./...`; `go test ./...`; `go test -race ./...` | PASS 2026-12-12 local: gofmt clean, build/vet ok, all packages ok (incl. race). |
| Desktop cross-platform build (Linux, Windows, macOS) | unit (compile) | CI `go build` for `GOOS=windows` and `GOOS=darwin` (desktop module step) | PASS CI run [48885990265](https://github.com/devcxl/agent-mesh/actions/runs/48885990265). Not a runtime/visual check. |
| Packaged Linux desktop artifact: typed credentials + real Hub login (#110) | packaged binary | `gh workflow run desktop-release-smoke.yml -f version=<tag>` (downloads the release asset, verifies SHA256SUMS, Xvfb + xdotool, asserts refresh-token row) | PASS 2026-12-14 for **beta.9** run [49142411157](https://github.com/devcxl/agent-mesh/actions/runs/49142411157): `desktop_version=0.0.1-beta.9`, Hub asset `c343484a…`, `auth_refresh_tokens` row, liveness 5s. |
| MyGo desktop spike (build/vet/headless tests/launch smoke) on Linux, macOS, Windows | unit, real binary (automated only) | `.github/workflows/desktop-spike.yml` | PASS run [48740092829](https://github.com/devcxl/agent-mesh/actions/runs/48740092829) on `a750930`. Automated only; no human visual acceptance (#4). |
| Visual polish / native window behaviour on macOS and Windows | manual | — | Not automated. Tracked by #4 and #87. |

### Web PWA

| Surface | Layer(s) | Command / workflow | Last result and evidence |
| --- | --- | --- | --- |
| Flight-console shell: rail navigation across every view, context bar, live mesh rail, command palette (`⌘K`/`Ctrl+K`), 390px mobile bottom nav/sheets (#115, #117) | real browser + DB integration | `AGENT_MESH_WEB_UI_E2E=1 DATABASE_URL=... go test -count=1 ./tests/e2e/webui/... -v`; CI `.github/workflows/web-real-e2e.yml` | PASS 2026-12-14 local: Playwright 65/65, 2.6m (`shell.spec.mjs`, `i18n.spec.mjs` + all beta.9 surfaces). CI run [49140827570](https://github.com/devcxl/agent-mesh/actions/runs/49140827570). |
| Password login, wrong-password rejection, workspace discovery, board auto-select, sign-out, token refresh (#108) | real browser | `web/e2e-real/tests/login.spec.mjs` via the command above | PASS 2026-12-12 local (4 login tests). |
| Passkey registration + passkey sign-in (Chromium virtual authenticator) | real browser | `web/e2e-real/tests/passkey.spec.mjs` | PASS 2026-12-12 local. Desktop native registration remains excluded. |
| Editable board: create, edit, archive/restore, pointer + keyboard drag/drop, WIP override retry, run task (#119) | real browser + DB integration | `web/e2e-real/tests/board-edit.spec.mjs`, `board.spec.mjs` | PASS 2026-12-12 local: 9 board tests, including persistence across reload and queued-session run. |
| Tags: manual add/remove, inline create, classifier suggestion accept, tag manager create/archive, server-side filter | real browser + DB integration | `web/e2e-real/tests/board-edit.spec.mjs`, `tags.spec.mjs` | PASS 2026-12-12 local. |
| Task dependencies and WIP limit | real browser + DB integration | `board-edit.spec.mjs` | PASS 2026-12-12 local. |
| Sessions browser (`ListSessions`), status filter, load-more, live transcript/SSE, history, unknown-session 404 (#113) | real browser + DB integration | `web/e2e-real/tests/shell.spec.mjs`, `sessions.spec.mjs` | PASS 2026-12-13 local (part of 53/53). |
| Multi-turn composer (`#130`): `waiting_input` enables the composer, text follow-up sent once and persisted, image attachment upload/attach/send, role-aware user deltas, close-session confirmation, running-session disabled state | real browser + DB integration | `web/e2e-real/tests/multiturn.spec.mjs` via the Web UI command above | PASS 2026-12-13 local: 6 composer tests in the 53/53 suite. |
| Approvals inbox: list a real pending approval and resolve it | real browser + DB integration | `sessions.spec.mjs` | PASS 2026-12-12 local. |
| Files: upload (SHA-256 + signed PUT), preview, download, delete, quota persistence | real browser + DB integration | `web/e2e-real/tests/files.spec.mjs` | PASS 2026-12-12 local. |
| Checkpoints: list, restore branch, create manual checkpoint | real browser + DB integration | `web/e2e-real/tests/checkpoints.spec.mjs` | PASS 2026-12-12 local. |
| Settings: theme/language persistence, account profile, system-language resolution | real browser + DB integration | `settings.spec.mjs` | PASS 2026-12-12 local (3 tests). |
| Self-hosted fonts (Archivo + IBM Plex Mono) load with no external requests | real browser | `fonts.spec.mjs` | PASS 2026-12-12 local. |
| Service worker, push delivery, notification deep links, `pushsubscriptionchange` | real browser (mocked Hub routes) | `cd web/e2e && npm ci && npx playwright test`; CI `.github/workflows/web-push-e2e.yml` | PASS 2026-12-13 local: 14/14. CI run [48999525893](https://github.com/devcxl/agent-mesh/actions/runs/48999525893). |
| Deployed Web assets match the repo (`app.js`, `styles.css`, `i18n/*`, fonts) | manual (production asset check) | fetch `https://agent-mesh-hub.laiqiufn.com/...` and compare SHA-256/presence against the checkout | Checked during the beta.6 deploy; re-checked on the beta.7 deploy and recorded in the deploy report. |

### Hub, Node, CLI, protocol

| Surface | Layer(s) | Command / workflow | Last result and evidence |
| --- | --- | --- | --- |
| Hub health probes `/healthz`, `/readyz` (DB-backed readiness) | unit, real binary, production | `go test ./internal/hub/gateway/...`; deploy check | PASS 2026-12-12 local. Production `/healthz` + `/readyz` re-checked on deploy. |
| Task board, sessions, orchestrator, leases, approvals, storage, memory, tagging services | unit, DB integration, real binary | `go test -race -count=1 ./...`; `tests/e2e/real` | PASS 2026-12-12 local: all packages ok; real-binary matrix 7/7 subtests. |
| Schema v15 (`00015_admin_audit_indexes.sql`): `idx_task_events_ws_created` and `(workspace_id, COALESCE(decided_at, created_at), id)` expression index for the audit feed; no new tables | DB integration | `goose up`/`down-to 0`/`up`; `tests/db/check_*.sql`; admin integration suite | PASS 2026-12-13 local: v15 round-trip OK and all five `check_*.sql` files pass. |
| Admin console Phase A backend (#123): `AdminService.ListWorkspaceMembers`/`ListUsers`/`ListDevices`/`ListAgents` plus `AuthService.UpdateWorkspace`/`ArchiveWorkspace` over both planes. Owner/admin roster, system owner/admin user list, workspace-granted device and workspace+global agent reads (no PSK/token material), partial workspace update with scoped idempotency, archive blocked while non-terminal sessions exist | DB integration, real binary | `go test -race ./internal/hub/admin/...`; `AGENT_MESH_REAL_E2E=1 DATABASE_URL=... go test -race ./tests/e2e/real/... -run 'TestRealBinariesEndToEnd/admin_phase_a' -v` | PASS 2026-12-12 local: admin integration suite covers member/viewer/cross-workspace denial, filtered rosters, member-vs-system user RBAC, revoked-device filtering, foreign-device absence, endpoint/PSK absence, agent global toggle, update validation/idempotency conflict, archive/unarchive and active-session rejection. Real-binary `admin_phase_a` exercises the public listener: owner roster/devices/agents, workspace rename, throwaway archive/unarchive, body/header mismatch and foreign-member `PermissionDenied`. |
| Admin console Phase B2 A2A monitor (#123): `DelegationService.ListDelegations`/`GetDelegation` over both planes. Workspace-scoped read-only projection of delegation status, fixed-point USD budgets, call chain, source/target ids, merge status, return-artifact metadata and created/dispatched/completed timeline. Status/parent/target/date filters, `limit`/`offset` with `total_count`, `created_at DESC, id DESC` ordering. Viewer/member allowed; foreign workspace empty/`NotFound`; body/header mismatch denied; ticket JWT and `ticket_jti` are never selected or returned | DB integration, real binary | `go test -race ./internal/hub/orchestrator/... -run 'TestDelegationAdmin'`; `AGENT_MESH_REAL_E2E=1 DATABASE_URL=... go test -race ./tests/e2e/real/... -run 'TestRealBinariesEndToEnd/admin_a2a_list' -v` | PASS 2026-12-12 local: `TestDelegationAdminListAndGetIntegration` covers filters, ordering, paging, total count, viewer/member reads, non-member RLS emptiness, cross-workspace denial/`NotFound`, completed row with return artifact + call chain + timeline, and no ticket value in JSON; `TestDelegationAdminProtoHasNoTicketFields` walks the response graph structurally. Real-binary `admin_a2a_list` issues a real delegation over the public listener, lists/gets it with the owner token, asserts the JWT and jti are absent, proves throwaway-workspace isolation, rejects a body/header mismatch, then cancels and observes the released budget. Design: [`admin-a2a-monitor.md`](admin-a2a-monitor.md). |
| Session history listing for clients (`HubControlService.ListSessions` over the public HTTPS/WSS plane): workspace/task/status filters, limit/offset pagination, `created_at DESC, id DESC` ordering, tenant isolation | DB integration, real binary | `go test -race ./internal/hub/gateway/... -run ListSessions`; `tests/e2e/real` `session_listing` subtest | PASS 2026-12-13 local: owner token over the public listener sees the session's task/title/status; a foreign workspace's session is absent and cross-workspace requests are denied. Web (`shell.spec.mjs`) and Desktop (`TestUIE2EFilesAndSessionHistory`) consume the RPC. |
| Multi-turn Hub state machine (`#125`): `waiting_input` non-terminal status, `AppendUserMessage`, `SessionTurnEnd`, `WaitForTurn`, `CloseSession`; one pending follow-up (`pending_turn_at`), idempotent append, text/attachment limits, budget fail-fast, lease promotion/`awaiting_input`, reaper exclusion, terminal irreversibility | DB integration, real binary | `go test -race ./internal/hub/...`; `AGENT_MESH_REAL_E2E=1 DATABASE_URL=... go test -race ./tests/e2e/real/... -run 'TestRealBinariesEndToEnd/(multi_turn_session|multiturn_follow_node)' -v` | PASS 2026-12-13 local: real-binary `multi_turn_session` (public append, turn-end, wait, close, role-aware SSE) and `multiturn_follow_node` (3 turns + verified PNG attachment, no duplicate user message). Schema `00014` round-trip covered below. |
| Node follow-mode (`#128`): `agent-node --follow` / `--max-turns` parks in `waiting_input`, long-polls `WaitForTurn`, re-acquires the lease for the next turn, keeps local tool/approval state, and exits cleanly on close | real binary | `tests/e2e/real` `multiturn_follow_node` subtest | PASS 2026-12-13 local: one process runs seeded prompt + appended text + appended image, asserts `user/assistant` ×3 order, lease release between turns, unsupported-MIME/cross-workspace rejection, and clean exit after `CloseSession`. |
| Schema v14 (`00014_multiturn_sessions.sql`): `waiting_input` CHECK, `pending_turn_at` partial index, lease-acquire promotion, `awaiting_input`, reaper/concurrency exclusions, guarded down migration | DB integration | `goose up`/`down-to 0`/`up`; `tests/db/check_multiturn.sql` | PASS 2026-12-14 local: full chain up → 21, down-to-0 → 0, up → 21; `check_multiturn.sql` OK. |
| Unified task-session start (#140 step 1): online and offline starts share workspace → open-session → task locks; one open session per task; workspace/device `max_concurrent_sessions` enforced at the claim point for online start, queued dispatch and `waiting_input` promotion; `queued` rows stay queued when capacity is full; first user message persisted in the same tx with deterministic ids, redaction, title fallback and a 256 KiB bound; role=`USER` delta after commit | DB integration, real binary | `go test -race ./internal/hub/orchestrator/... ./internal/hub/gateway/...`; `go test -race ./tests/e2e/real/...` `no_tool` without `pushUserPrompt` | PASS 2026-12-13 local: `TestUnifiedStart*` covers max=1 backlog (one active, second after release), concurrent dispatch, new-key reuse/promotion, unique-index duplicate rejection, instruction persistence/replay/fallback/bound, child-session capacity and device capacity; gateway capacity test covers `waiting_input + pending_turn`. Real-binary `no_tool` starts the Node on the persisted task instruction (`realE2EPrompt`) and asserts exactly one user message + one assistant reply. Design: [`task-execution.md`](task-execution.md). |
| Resident node work discovery (#140 step 2): `HubControlService.WaitForWork` device-authenticated internal long-poll (default 30s / cap 60s, `limit` default 1 / max 16). Returns `PENDING_TURN` follow-ups bound to the caller and `QUEUED` task sessions with worktree path/model/system prompt/timeout; enforces execute grant, online/busy status, assigned-or-unassigned claim, dependency/archive/active-session gates and workspace/device `max_concurrent_sessions` headroom; pending turns first; no claim/lease/write; user-only callers `PermissionDenied`; public plane denied; foreign worktree paths withheld | DB integration, real binary | `go test -race ./internal/hub/gateway/... -run 'WaitForWork'`; `AGENT_MESH_REAL_E2E=1 DATABASE_URL=... go test -race ./tests/e2e/real/... -run 'TestRealBinariesEndToEnd/wait_for_work' -v` | PASS 2026-12-13 local: gateway suite covers assigned/unassigned queued work, offline/read-only/foreign devices, dependency/archive/active-session/waiting-input exclusions, workspace and device capacity, pending-turn device binding, limit/priority ordering, timeout, device-only authorization and foreign worktree path withholding; real-binary `wait_for_work` (20/20 suite, 49.2s) gets both kinds with the right path/model/timeout over the internal listener and asserts the queued row/pending turn are unmutated. |
| Resident node daemon (#140 step 3): `agent-node --daemon` / `AGENT_MESH_DAEMON` / `--max-sessions` (default 4, 1–64). Device-global daemon lock, one-time endpoint report, `WaitForWork` long-poll with a free local slot, per-worktree local flock, queued `SessionClaim` (guarded capacity admission + `queued → active`) vs pending-turn lease promotion, per-worker `lease.Guard`/engine/tooling/MCP, exactly one turn, `SessionTurnEnd` on success (never `SessionFinish(completed)`) and `SessionFinish(failed|aborted)` on failure, bounded workers, graceful drain, daemon `/v1/status` aggregate + `sessions[]`, A2A listener skipped with a warning | unit, DB integration, real binary | `go test -race ./cmd/agent-node/...`; `go test -race ./internal/hub/gateway/ -run TestSessionClaimPromotesQueuedWithCapacityGate`; `AGENT_MESH_REAL_E2E=1 DATABASE_URL=... go test -race ./tests/e2e/real/... -run 'TestRealBinariesEndToEnd/(daemon_queued_task_and_follow_up|daemon_multi_session|daemon_restart_pending_turn)' -v` | PASS 2026-12-13 local: unit suite covers config rejection (daemon+session/follow), discovery dedupe/backoff/terminal error/shutdown, max-sessions, per-worktree busy deferral, claim capacity/skip, lease rejection, turn-end success, failed/aborted finish, fresh owner/fencing per run and daemon status shape; gateway claim test proves `workspace_concurrency_reached` then promotion to `active`; real-binary daemon discovers a queued task with no node args, persists the instruction once, parks `waiting_input`, runs an appended follow-up, runs two worktrees under a one-slot capacity, runs a pending follow-up after a clean restart without duplicates, and completes an in-turn approval after releasing/re-acquiring the lease. |
| Schema v16 (`00016_unified_session_start.sql`): partial unique index `uq_sessions_open_task`, `session_start_admit`, `session_execution_claim_guarded`; existing duplicate open sessions abort the migration | DB integration | `goose -dir sql/migrations postgres "$URL" up` / `down-to 15` / `up`; orchestrator/gateway integration suites | PASS 2026-12-13 local: up → 16, down-to-15 → 15, up → 16; migration aborts on seeded duplicates; capacity/queue tests pass. |
| Schema v18–v21 (#141): `notification_deliveries`, `audit_events` + backfill, `usage_period_snapshots`, `memories.embedding_status`/error/attempted-at + indexes; `00017` is an intentional gap | migration up/down, DB integration | `goose up`/`down-to 0`/`up`; `bash tests/db/migrations/run.sh` (scenario 5) | PASS 2026-12-14 local: full chain v21 round-trip and migration scenarios (including audit backfill/redaction) passed. |
| Admin console Phase B1 backend (#123): `AdminService.GetUsageSummary`/`ListUsageRecords` (session spend totals, settled-message series by model/device/day/agent, delegation budget reported separately, fixed-point USD, date windows) and `ListMemories`/`SearchMemories`/`DeleteMemory`/`VerifyMemory` (workspace + global scope, supersession/expiry soft delete, trust verification, idempotent writes). Member/viewer read, workspace owner/admin memory writes, system owner/admin cross-workspace usage and global memory | DB integration, real binary | `go test -race ./internal/hub/admin/... ./internal/hub/memory/...`; `AGENT_MESH_REAL_E2E=1 DATABASE_URL=... go test -race ./tests/e2e/real/... -run 'TestRealBinariesEndToEnd/admin_phase_b1' -v` | PASS 2026-12-12 local: admin suite covers exact totals (`sessions` vs settled `messages` vs separate delegation), date windows/empty period, all four series, record kinds/filters/pagination, member/viewer reads, cross-workspace and foreign denial, system cross-workspace usage, memory list/search/superseded/embedding filters, tenant isolation, and delete/verify RBAC + idempotency. Real-binary `admin_phase_b1` provisions a dedicated workspace and exercises the public listener: owner summary/records, hybrid memory search, verify, soft delete, global listing, member read/write denial, and foreign `PermissionDenied`. |
| Memory query embeddings, durable status, and re-embed backfill (#141): migration `00021` adds `embedding_status` (`pending/ready/failed/skipped/stale`), redacted error, attempted-at, and active-row backfill/model indexes; extraction records ready/failed/skipped without failing extraction; `AdminService.SearchMemories` + `memory_search` embed queries server-side and fall back to text with `search_mode`/`degraded_reason`; `AdminService.ReembedMemories` re-embeds missing/failed/stale/old-model rows in bounded idempotent per-workspace batches; admin projections expose status/error/attempted-at | migration up/down, DB integration, admin RPC, real PostgreSQL with fake embedder | `go test -race -count=1 ./internal/hub/memory/... ./internal/hub/admin/... ./internal/db/...`; `bash tests/db/migrations/run.sh` | PASS 2026-12-13 local: `TestAttachEmbeddingsRecordsDurableStatus` (ready/failed/timeout/count/dimension/skipped, redacted error, extraction succeeds), `TestPersistExtractionCandidateStoresDurableEmbeddingStatus` (real DB columns), `TestSearchMemoriesQueryEmbeddingAndFallback` (HYBRID, TEXT+reason, nil embedder, tenant isolation), `TestMemoryBuiltinSearchQueryEmbeddingFallback`, `TestReembedMemoriesBatchesAndIdempotence`/`...StaleModelCodeAndLimit`/`...FailureKeepsRowEligible`/`...RBACAndTenantIsolation`; goose 21→20→21 round-trip. Real vendor embeddings and embedding cost accounting are out of scope (fake/httptest only). |
| Usage-period snapshots (#141): schema `00020` `usage_period_snapshots` (append-only, unique `(workspace_id, period_kind, period_start, period_end)`, member-read RLS, `(workspace_id, period_start DESC)` index); settlement and preflight capture the closed period inside the same transaction before resetting `budget_period_spent_usd`; bounded idle-workspace `admin.UsageSnapshotSweeper` (startup + `AGENT_MESH_USAGE_SNAPSHOT_SWEEP_INTERVAL`, default `1h`, `0` disables); `AdminService.ListUsageSnapshots` and historical `GetUsageSummary` (`source=snapshot|live`) | DB integration; migration up/down; real binary (owner reads seeded snapshot) | `go test -race -count=1 ./internal/hub/admin/... ./internal/hub/llmgw/...`; `AGENT_MESH_REAL_E2E=1 DATABASE_URL=... go test -race ./tests/e2e/real/... -run 'TestRealBinariesEndToEnd/admin_usage_snapshots'` | PASS 2026-12-13 local: `TestUsagePeriodSnapshotOnSettlementRollover` (settlement rollover, created_at boundary, delegation separate, zero/live current period, replay no duplicate), `TestLLMGWPostgresRLSAndBillingIntegration/month_rollover` (preflight capture with legacy accumulator), `TestListUsageSnapshotsHistoryRBACAndPagination` (snapshot values, idempotent capture, member/viewer reads, cross-workspace/foreign denial, ordering/pagination/filter, historical vs live source), `TestUsageSnapshotSweeperCapturesIdleWorkspaceOnce` (idle capture, current period not snapshotted, retry idempotence). |
| Admin console Phase B3 audit/event feed (#123): `AdminService.ListAuditEvents` over both planes. Read-only union of `task_events` and `tool_approvals` (one row per approval by current status: `approval.created`/`approved`/`modified_approved`/`rejected`/`expired`/`cancelled`) with source/event-type/actor/time filters, `created_at DESC, id DESC` ordering, `limit`/`offset` and `total_count`. Task payloads are re-redacted and capped at 4 KiB; approval arguments, modified arguments, and decision notes are never selected. Workspace membership required, including for system owner/admins; no audit table or notification-delivery rows | DB integration, real binary | `go test -race ./internal/hub/admin/...`; `AGENT_MESH_REAL_E2E=1 DATABASE_URL=... go test -race ./tests/e2e/real/... -run 'TestRealBinariesEndToEnd/admin_audit_events' -v` | PASS 2026-12-12 local: admin suite seeds task events + all approval statuses and covers source/event/actor/time filters, ordering, pagination and total, member/viewer reads, foreign/cross-workspace denial, system-owner non-member denial, body/header mismatch, and structural absence of arguments/modified arguments/decision notes. Real-binary `admin_audit_events` creates a real task over the public board listener, seeds a moved event and an approved approval, then asserts the merged order, filters, paging, redacted payload, and no argument/note leakage. Design: [`admin-console.md`](admin-console.md). |
| Durable audit history + admin mutation hooks (#141): `audit_events` (append-only; workspace/global rows, unique `(source, source_id, event_type)` dedupe, RLS, backfill from `task_events` + `tool_approvals`), `internal/hub/audit.RecordTx` redaction/bounding, and hooks for workspace update/archive, member upsert/remove, device grant/remove + revoke + enrollment token, catalog provider/model upsert/delete, secret create/delete, memory verify/delete, notification channel create/delete. `AdminService.ListAuditEvents` adds durable sources while keeping TASK/APPROVAL projections | DB integration, migration upgrade, real binary | `go test -race ./internal/hub/admin/... ./internal/hub/auth/... ./internal/hub/vault/... ./internal/hub/catalog/... ./internal/hub/approval/... ./internal/hub/wgrelay/...`; `bash tests/db/migrations/run.sh` (scenario 5); `AGENT_MESH_REAL_E2E=1 DATABASE_URL=... go test -race ./tests/e2e/real/... -run 'TestRealBinariesEndToEnd/admin_history'` | PASS 2026-12-13 local: `TestAdminMutationsWriteAuditHistory` (workspace/member/device/memory hooks + filters/pagination/RBAC/cross-workspace denial), `TestCatalogMutationsWriteAuditHistory`, `TestSecretMutationsWriteRedactedAudit`, `TestEnrollmentLifecycle…` (device revoke + token hooks), `TestAuditRecordDedupeReplay`; migration scenario 5 asserts both backfill counts, `api_key` redaction, and replay idempotence; real-binary `admin_history` performs workspace update, member add, device grant/remove, secret create/delete, memory verify/delete, then lists the durable sources and asserts no endpoint/plaintext leakage. |
| Durable notification delivery history (#141): `notification_deliveries` append-only attempt rows (pending→sending→delivered/failed/dead_letter, attempt/duration/HTTP/error classification, masked recipient hint, `next_retry_at`), system-threaded recorder for approval dispatch + synchronous channel test, redacted recorder-failure logging, and `AdminService.ListNotificationDeliveries` with channel/status/time filters, pagination, membership RLS, and no config/endpoint/secret/body in the response. No retry worker yet | DB integration, real binary | `go test -race ./internal/hub/approval/... ./internal/hub/admin/...`; `AGENT_MESH_REAL_E2E=1 DATABASE_URL=... go test -race ./tests/e2e/real/... -run 'TestRealBinariesEndToEnd/admin_history'` | PASS 2026-12-13 local: `TestNotificationDeliveryHistoryRecordsRedactedAttempts` (multi-channel dispatch success/failure + sync test, statuses/attempt/duration/http/redaction, no config/token persisted) and `TestListNotificationDeliveriesRBACAndRedaction` (member/viewer read, tenant isolation, filters, pagination, no config in response); real-binary `admin_history` creates a channel, tests it against an unreachable endpoint, lists the failed delivery row, and asserts no endpoint/secret in the response. |

| Admin console Web core (`#126`): workspace create/edit/archive/restore, member role changes/removal/re-add + last-owner guard, device workspace access, one-time enrollment join/revoke, workspace + system roster, RBAC-hidden console for members/viewers | real browser + real Hub/PostgreSQL | `web/e2e-real/tests/admin.spec.mjs` via the Web UI command above; CI `.github/workflows/web-real-e2e.yml` | PASS 2026-12-13 local: 6 admin tests in the 53/53 suite. |
| Admin console Web catalog/secrets/notifications (`#133`): providers/models create-update-delete, write-only workspace secret + dependent warning, notification channel create/test/delete, workspace-admin catalog read-only | real browser + real Hub/PostgreSQL | `admin-catalog.spec.mjs` | PASS 2026-12-13 local: 5 tests. |
| Admin console Web usage/memory/A2A (`#136`): budget-period summary, model/device/day/agent series, paginated records, memory list/search/verify/delete, delegation list/detail without ticket material | real browser + real Hub/PostgreSQL | `admin-usage-memory-a2a.spec.mjs` | PASS 2026-12-13 local: 4 tests; seeded totals/series, text-only memory HTML, no ticket/JWT in DOM or responses, member read-vs-write denial. |
| Admin console Web audit feed (`#138`): seeded task + approval events, source/event/actor/date filters, pagination, redacted payloads, read-only for members/viewers | real browser + real Hub/PostgreSQL | `admin-audit.spec.mjs` | PASS 2026-12-13 local: 3 tests. |
| Queued/reused run feedback (`#150`): offline run reports queued (never "started"), view-queued lands on the queued filter, card badge survives reload, reused start points at the existing session | real browser + real Hub/PostgreSQL | `board-edit.spec.mjs` in the 65/65 suite | PASS 2026-12-14 local. |
| Session recovery (`#146`): A→B→A transcripts stay separate, dropped SSE resubscribes once, peer checkpoint restore switches branches, late page never merges old branch, idle close has no failure toast | real browser + real Hub/PostgreSQL | `session-recovery.spec.mjs` | PASS 2026-12-14 local: 5 tests. |
| Admin history + embeddings (`#152`): delivery attempts/filters, durable audit sources/resource ids, usage live vs snapshot + pagination, memory embedding status/text fallback/re-embed RBAC | real browser + real Hub/PostgreSQL | `admin-history-embedding.spec.mjs` | PASS 2026-12-14 local: 6 tests. |
| Real-binary feature matrix: no-tool, attachments, tagging, manual tags, checkpoints, approvals, session listing, multi-turn API, follow node, admin Phase A/A2A/B1/audit | real binary + DB integration | `AGENT_MESH_REAL_E2E=1 DATABASE_URL=... go test -race -count=1 ./tests/e2e/real/... -v` | PASS 2026-12-14 local: `TestRealBinariesEndToEnd` 49.2s, 20/20 subtests (daemon, restart, approval, wait-for-work, admin history). CI run [49140822122](https://github.com/devcxl/agent-mesh/actions/runs/49140822122). |
| Attachments: presigned PUT/GET, verified state, idempotent confirm, tombstones, quota | real binary | `tests/e2e/real` `attachments` subtest | PASS 2026-12-12 local. |
| Tagging policy + classifier rerun + suggestion accept | real binary | `tests/e2e/real` `tagging_policy` subtest | PASS 2026-12-12 local (dominated by the 30s worker poll). |
| Manual task-tag add/remove (`TaggingService.AddTaskTag` / `RemoveTaskTag`): `source=user` link, idempotent replay, `tag_added`/`tag_removed` events, task `updated_at`, archived-tag, read-only-member and cross-workspace rejection | DB integration, real binary | `go test -race ./internal/hub/tagging/... -run 'TestAPIAddRemoveTaskTag'`; `tests/e2e/real` `manual_task_tags` subtest (public listener) | PASS 2026-12-12 local: `TestAPIAddRemoveTaskTagIntegration`, `...TenantIsolation` (incl. viewer `PermissionDenied`), `...Concurrent`; real-binary `manual_task_tags` adds over the public plane, asserts `ListTasks` (incl. tag filter), audits events, removes, and rejects foreign tag/task (`NotFound`) and non-member workspace (`PermissionDenied`). |
| Checkpoint create/restore with safety snapshot | real binary | `tests/e2e/real` `checkpoints` subtest | PASS 2026-12-12 local. |
| Approval approve-and-resume (real write into worktree) | real binary | `tests/e2e/real` `approval_flow` subtest | PASS 2026-12-12 local. |
| Multimodal attachments through LLM adapters (OpenAI/Anthropic/Gemini image+PDF, MIME/size caps) | unit | `go test ./internal/llm/chat/...` | PASS 2026-12-12 local. Uses recorded/stub payloads, not vendor APIs. |
| Attachment storage service (local backend, quota, GC) | unit, DB integration, real binary | `go test ./internal/hub/storage/...`; `tests/e2e/real` | PASS 2026-12-12 local. S3/R2/MinIO not exercised. |
| A2A delegation tickets (Ed25519, kid rotation, cross-node rejection, sandboxed task env) | unit | `go test ./internal/node/a2a/...` | PASS 2026-12-12 local. No second real node over the network. |
| WireGuard relay control plane: IPAM, nftables ruleset, UAPI/WG dump parsing, handshake fallback | unit, DB integration | `go test ./internal/hub/wgrelay/... ./internal/node/wgclient/...` | PASS 2026-12-12 local. No kernel WireGuard dataplane. |
| Windows node paths (SCM, Job Objects, AppContainer SID, named pipes) | unit (Go-level on Windows) | `.github/workflows/node-windows.yml` (`go build` + `go test` on `windows-latest`) | PASS run [48738569431](https://github.com/devcxl/agent-mesh/actions/runs/48738569431) on `83d8484`. No Windows installer or UI check. |
| Memory extraction / hybrid retrieval | unit, DB integration | `go test ./internal/hub/memory/...` | PASS 2026-12-13 local (pgvector + pg_trgm schema; durable embedding status + fake query/hybrid embedder). Real vendor embedding calls are not exercised. |

### Delivery, schema, operations

| Surface | Layer(s) | Command / workflow | Last result and evidence |
| --- | --- | --- | --- |
| Root default suite (unit + package DB integration) | unit, DB integration | `DATABASE_URL=... go test -race -count=1 ./...` | PASS 2026-12-14 local: 38 packages `ok`, 0 failures; real E2E suites skip without opt-in env. CI run [49140803908](https://github.com/devcxl/agent-mesh/actions/runs/49140803908). |
| Schema migrations v1→v21 and down-to-0 / up round-trip | DB integration | `goose -dir sql/migrations postgres "$URL" up` / `down-to 0` / `up`; `bash tests/db/migrations/run.sh`; `tests/db/check_*.sql`; CI migration upgrade tests | PASS 2026-12-14 local: up → 21, down-to-0 → 0, up → 21; `tests/db/migrations/run.sh` all scenarios passed; all five `check_*.sql` OK. |
| Release artifact build + SHA256SUMS + draft release | packaged binary (build) | `.github/workflows/release.yml` on a `v*` tag | PASS 2026-12-14 for beta.9 run [49141866192](https://github.com/devcxl/agent-mesh/actions/runs/49141866192); 16 assets incl. `SHA256SUMS`, published as Latest. beta.8 precedent: run [49000595011](https://github.com/devcxl/agent-mesh/actions/runs/49000595011). |
| Docs site build | unit (build) | `cd docs && npm ci && npm run docs:build`; CI `.github/workflows/docs.yml` | PASS 2026-12-13 local (vitepress 10.7s). CI run [48999470525](https://github.com/devcxl/agent-mesh/actions/runs/48999470525). |
| Prometheus rules | unit (validation) | `promtool check rules deploy/observability/prometheus-rules.yaml` | PASS 2026-12-12 local: 14 rules. |
| OpenTelemetry collector config | unit (validation) | `otelcol validate --config=deploy/observability/otel-collector.yaml` | PASS 2026-12-12 local (contrib 0.140.0). |
| Hub production deploy (Aliyun ECS, Cloud Assistant) | manual (production) | backup DB + binary, verify SHA-256, atomic swap, restart, probe `/healthz`/`/readyz`, `agent-cli me`, legacy login, public `ListSessions`, passkey/VAPID config, served assets | PASS 2026-12-14 for `0.0.1-beta.9`: systemd active, health/ready 200, schema 21, `waiting_input`/`pending_turn_at` and `uq_sessions_open_task` present, legacy non-UUID `LoginLocal` + `RefreshToken` 200, `ListSessions` 200, admin audit/delivery/snapshot/memory reads 200 after grants, passkey enabled (401 no-credential), VAPID public key served (87 chars), all new Web/admin JS/styles/i18n/font/index hashes match the repo, 0 error log lines. DB backup `/root/backups/agent_mesh_pre_beta9_20261213T174023Z.dump` (856 TOC entries); rollback binary `/usr/local/bin/agent-hub.bak-beta.8`. |

## Explicit exclusions

These are known gaps. They are deliberately not claimed by any automated
layer above; do not read a green matrix as covering them.

- **Real external OIDC provider.** `internal/hub/auth/oidcprovider` proves
  discovery/JWKS/code-exchange with a local provider; no Okta/Entra/Google
  tenant is exercised.
- **FCM / autopush / real push service.** `web/e2e` drives the service worker
  with injected push events; no vendor push endpoint is contacted.
- **Vendor LLM APIs.** Adapters and the real-binary E2E use local
  OpenAI-compatible stubs or recorded payloads; no paid provider call.
- **macOS/Windows native installer, signing, visual checks.** Cross-compiles
  and Go-level Windows tests only; notarization/Authenticode is #87, native
  window appearance is #4.
- **Real kernel WireGuard dataplane.** Relay IPAM/ruleset/UAPI parsing and the
  node fallback are unit/DB tested; no two-peer encrypted tunnel is built in CI.
- **Mid-turn node crash and recovery of the same turn.** The real E2E restarts a
  terminal session only; mid-turn crash recovery remains open.
- **Modified / rejected approval fan-out.** The real E2E covers approve-and-
  resume plus batch lifecycle; rejection, tool denial after approval, and
  notification fan-out are not automated.
- **S3/R2/MinIO storage and multipart/large-file limits.** Only the local
  storage backend is exercised.
- **Desktop checkpoint restore → node-local service (#84)** and **single-session
  worktree dispatch/handoff (#85)** are not wired end to end.
- **Outbound trace propagation (#88)** is not implemented; only inbound
  ConnectRPC spans exist.
- **Desktop native passkey registration.** Passkey registration/login is Web-only
  (Chromium virtual authenticator in E2E); the desktop client has no native
  WebAuthn registration UI yet.
- **Daemon operational edges ([#154](https://github.com/devcxl/agent-mesh/issues/154)).**
  No Windows live-daemon E2E (Go-level Windows tests only); approval continuity
  across a node process restart is not recoverable (in-memory batch map fails
  closed); inbound A2A is disabled in `--daemon` mode; desktop daemon/follow
  settings changes are restart-only. Headless dispatch, `WaitForWork`, the
  resident daemon, supervisor start, and queued/reused UI are covered above.
- **History/lifecycle expansion ([#155](https://github.com/devcxl/agent-mesh/issues/155)).**
  Delivery rows exist but there is no retry worker or retention/purge; audit
  covers task/approval plus mutation hooks, not A2A transitions/session-only
  events, and has no global cross-workspace feed; usage has closed-period
  snapshots but no per-day ledger/export; memory search uses fake/local
  embeddings and has no vendor embedding cost accounting or scheduled re-embed.
  External notification delivery is not exercised (senders are stubs).
- **Admin write gaps.** Agents are read-only in both consoles, and device/agent
  configuration writes beyond workspace grants, revoke, and enrollment remain
  API-only. Provider/model, secret, and notification-channel writes are exposed
  in the catalog UI.
- **Global secret binding.** Global secrets can only be minted through the Vault
  admin path; their binding to workspaces is deliberately not idempotent.

## Human-only release items

| Item | Why it stays manual |
| --- | --- |
| MyGo desktop visual acceptance on macOS/Windows (#4) | Requires physical devices, native window managers, and visual judgement. |
| macOS notarization / Windows Authenticode (#87) | Requires Apple/Windows signing identities. |
| Desktop checkpoint restore and worktree handoff (#84, #85) | Product wiring incomplete; no automated end-to-end path yet. |
| Outbound trace propagation (#88) | Feature not implemented; no assertion to make. |
| Real OIDC tenant, vendor LLM keys, FCM/autopush, real WireGuard peers | External accounts/hardware; covered by stubs or unit contracts. |
| Desktop native passkey registration | Web-only in this release; Chromium virtual-authenticator E2E covers the Web path. |

## Release record

### v0.0.1-beta.9 — headless daemon operations + history

| Field | Value |
| --- | --- |
| Tag | `v0.0.1-beta.9` (commit `390fc88`) |
| Release | <https://github.com/devcxl/agent-mesh/releases/tag/v0.0.1-beta.9> — 16 assets + `SHA256SUMS`, Latest |
| Release workflow | [49141866192](https://github.com/devcxl/agent-mesh/actions/runs/49141866192) |
| Packaged desktop smoke | [49142411157](https://github.com/devcxl/agent-mesh/actions/runs/49142411157) |
| Production | Aliyun ECS `i-bp1fmdemew955xmtbg3h`, Hub `0.0.1-beta.9`, schema 21, passkey + VAPID enabled |
| Highlights | Unified capacity-safe start + persisted first instruction; `WaitForWork`; resident multi-session `agent-node --daemon`; desktop supervisor + queued/reused UI; Web queued/reused feedback; session recovery; durable notification-delivery history, audit events/backfill/hooks, usage-period snapshots, memory embedding status/query embeddings/re-embed |
| Schema | `00016` unified start, `00018` notification deliveries, `00019` audit events, `00020` usage snapshots, `00021` embedding status (v21; `00017` intentional gap) |
| API additions | `WaitForWork`, `ListNotificationDeliveries`, `ListUsageSnapshots`, `ReembedMemories`; expanded `ListAuditEvents` durable sources |
| Known limitations | daemon edges (#154); delivery/audit/usage/embedding expansion (#155); agents read-only and some device/agent writes API-only; S3/R2/MinIO; real external OIDC/FCM/vendor LLM/kernel WireGuard; macOS/Windows manual (#4/#87); #84/#85/#88; desktop native passkey registration |
| Previous | `v0.0.1-beta.8` (16 assets + `SHA256SUMS`) |

### v0.0.1-beta.8 — multi-turn sessions + admin console

| Field | Value |
| --- | --- |
| Tag | `v0.0.1-beta.8` (commit `43077d6`) |
| Release | <https://github.com/devcxl/agent-mesh/releases/tag/v0.0.1-beta.8> — 16 assets + `SHA256SUMS`, Latest |
| Release workflow | [49000595011](https://github.com/devcxl/agent-mesh/actions/runs/49000595011) |
| Packaged desktop smoke | [49001158939](https://github.com/devcxl/agent-mesh/actions/runs/49001158939) |
| Production | Aliyun ECS `i-bp1fmdemew955xmtbg3h`, Hub `0.0.1-beta.8`, schema 15, passkey + VAPID enabled |
| Highlights | Multi-turn `waiting_input` sessions with append/turn-end/wait/close; `agent-node --follow` 3-turn + attachment loop; Web + Desktop composer/close; admin console Phase A/B in both clients (workspaces, members, devices, enrollment, catalog/secrets/notifications, usage, memory, A2A, audit) |
| Schema | `00014_multiturn_sessions.sql` (v14) and `00015_admin_audit_indexes.sql` (v15) |
| API additions | `AppendUserMessage`, `SessionTurnEnd`, `WaitForTurn`, `CloseSession`, `AdminService` (Phase A/B1/B3), `DelegationService.ListDelegations`/`GetDelegation` |
| Known limitations | headless dispatch/daemon (#140); audit/usage history + delivery (#141); embedding admin UI + scheduled re-embed + embedding cost ledger (#141 follow-up); agents read-only and some device/agent writes API-only; S3/R2/MinIO; real external OIDC/FCM/vendor LLM/kernel WireGuard; macOS/Windows manual (#4/#87); #84/#85/#88; desktop native passkey registration |
| Previous | `v0.0.1-beta.7` (16 assets + `SHA256SUMS`) |

### v0.0.1-beta.7 — frontend flight console

| Field | Value |
| --- | --- |
| Tag | `v0.0.1-beta.7` (commit `3812429`) |
| Release | <https://github.com/devcxl/agent-mesh/releases/tag/v0.0.1-beta.7> — 16 assets + `SHA256SUMS`, Latest |
| Release workflow | [48889094870](https://github.com/devcxl/agent-mesh/actions/runs/48889094870) |
| Packaged desktop smoke | [48890079180](https://github.com/devcxl/agent-mesh/actions/runs/48890079180) |
| Production | Aliyun ECS `i-bp1fmdemew955xmtbg3h`, Hub `0.0.1-beta.7`, schema 13, passkey + VAPID enabled |
| Highlights | Web + Desktop flight-console shell (rail, context bar, live mesh, command palette, light/dark, zh-CN/en); editable board with WIP/drag/tags/dependencies/run; sessions browser + history + live transcript; approvals; files; checkpoints; Web passkeys; self-hosted fonts; 390px mobile |
| API additions | `HubControlService.ListSessions` (#113); `TaggingService.AddTaskTag` / `RemoveTaskTag` (#114) |
| Known limitations | multi-turn/attachment messages (#122); admin console (#123); S3/R2/MinIO; real external OIDC/FCM/vendor LLM; macOS/Windows native install/signing/visual (#4/#87); #84/#85/#88; desktop native passkey registration |
| Previous | `v0.0.1-beta.6` (16 assets + `SHA256SUMS`; Hub `0.0.1-beta.6` deployed) |

### v0.0.1-beta.6

| Field | Value |
| --- | --- |
| Tag | `v0.0.1-beta.6` (commit `36605ad`) |
| Release | <https://github.com/devcxl/agent-mesh/releases/tag/v0.0.1-beta.6> — 16 assets + `SHA256SUMS` |
| Release workflow | [48829293529](https://github.com/devcxl/agent-mesh/actions/runs/48829293529) |
| Packaged desktop smoke | [48830429471](https://github.com/devcxl/agent-mesh/actions/runs/48830429471) |
| Production | Aliyun ECS `i-bp1fmdemew955xmtbg3h`, Hub `0.0.1-beta.6`, schema 13 |
