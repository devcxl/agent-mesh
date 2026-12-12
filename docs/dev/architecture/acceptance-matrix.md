# Acceptance matrix

Status as of 2026-12-12, integration release `v0.0.1-beta.7` (frontend
flight-console overhaul). This page maps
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
`pgvector/pgvector:0.8.7-pg16` database at schema v13.

## Surfaces

### Authentication and identity

| Surface | Layer(s) | Command / workflow | Last result and evidence |
| --- | --- | --- | --- |
| Local password login (`LoginLocal`) + refresh-token rotation | DB integration, real binary, real browser, packaged binary | `go test ./internal/hub/auth/...`; `tests/e2e/real`; `tests/e2e/webui`; `scripts/desktop-release-smoke.sh` | PASS 2026-12-12 local: `internal/hub/auth` ok; Web UI suite logs in and refreshes; beta.5 packaged smoke run [48822157712](https://github.com/devcxl/agent-mesh/actions/runs/48822157712) proved a `LoginLocal` DB row. |
| Desktop login form keeps typed password while the form is active (#106) | unit + real desktop UI + packaged binary | `GOWORK=off go test ./internal/desktop/views/... -run UI`; packaged smoke | PASS 2026-12-12 local: `TestUIE2ELoginFailureKeepsPassword`, `TestUIE2ELoginBoardCreateMoveTagsApprovals`; packaged smoke above types into the real form. |
| OIDC authorization-code login (discovery, JWKS, code exchange, unverified-email rejection) | unit, DB integration | `go test ./internal/hub/auth/... ./internal/hub/auth/oidcprovider/...` | PASS 2026-12-12 local (CI run [48824956722](https://github.com/devcxl/agent-mesh/actions/runs/48824956722)). **No real external IdP** is exercised; see exclusions. |
| Passkey / WebAuthn registration and login (challenge lifecycle, credential CRUD, disabled-user rejection) | unit, DB integration, real browser | `go test ./internal/hub/auth/... -run 'Passkey|WebAuthn'`; `web/e2e-real/tests/passkey.spec.mjs` | PASS 2026-12-12 local: package tests + Web E2E 29/29 (Chromium virtual authenticator registers and signs in). Desktop native passkey registration is still excluded. |
| Device enrollment, JWT device auth, revocation, workspace grants | DB integration | `go test ./internal/hub/wgrelay/...`; `tests/e2e/real` enrollment path | PASS 2026-12-12: `TestEnrollmentLifecycleAndNOBYPASSRLSIntegration`; real-binary fixture joins a device and issues an enrollment token. |
| CLI bootstrap / login / `me` / enrollment token | real binary | `tests/e2e/real` (builds `agent-cli`) | PASS 2026-12-12 local: real-binary matrix 38.4s. |
| Legacy (pre-UUID) desktop login + refresh compatibility | real binary | `tests/e2e/real` login/refresh path; production verification after deploy | PASS 2026-12-12 local. Production path is re-checked manually on each Hub upgrade (see deploy checklist). |

### Desktop (MyGo)

| Surface | Layer(s) | Command / workflow | Last result and evidence |
| --- | --- | --- | --- |
| Flight-console shell, theme, settings, command palette, sessions browser, login → board against a real Hub (#116, #107) | real desktop UI + DB integration | `AGENT_MESH_DESKTOP_UI_E2E=1 AGENT_MESH_LANG=en DATABASE_URL=... GOWORK=off go test -race ./internal/desktop/views/... -run UI -v` | PASS 2026-12-12 local: 4/4 UI tests, 8.8s (`TestUIE2ELoginBoardCreateMoveTagsApprovals`). CI run [48885990386](https://github.com/devcxl/agent-mesh/actions/runs/48885990386) on `89be8b6`. |
| Task edit, manual tags, policy/reclassify, checkpoint create (daily loop) (#118) | real desktop UI + DB integration | same as above | PASS 2026-12-12 local (`TestUIE2EDailyLoopEditsTagsPolicyCheckpoint`, 1.97s). |
| Files/upload/download/delete/preview and session-history paging (#120) | real desktop UI + DB integration | same as above | PASS 2026-12-12 local (`TestUIE2EFilesAndSessionHistory`, 3.23s). |
| Desktop rendering/state unit suite (shell, sidebar, session, tags graph, task graph, login buffer, i18n) | unit | `cd cmd/agent-desktop && GOWORK=off gofmt -l .`; `go build ./...`; `go vet ./...`; `go test ./...`; `go test -race ./...` | PASS 2026-12-12 local: gofmt clean, build/vet ok, all packages ok (incl. race). |
| Desktop cross-platform build (Linux, Windows, macOS) | unit (compile) | CI `go build` for `GOOS=windows` and `GOOS=darwin` (desktop module step) | PASS CI run [48885990265](https://github.com/devcxl/agent-mesh/actions/runs/48885990265). Not a runtime/visual check. |
| Packaged Linux desktop artifact: typed credentials + real Hub login (#110) | packaged binary | `gh workflow run desktop-release-smoke.yml -f version=<tag>` (downloads the release asset, verifies SHA256SUMS, Xvfb + xdotool, asserts refresh-token row) PASS 2026-12-12 for **beta.7** run [48890079180](https://github.com/devcxl/agent-mesh/actions/runs/48890079180): `desktop_version=0.0.1-beta.7`, Hub asset `04c3d1c9…`, `auth_refresh_tokens` row, post-login liveness 5s. beta.6 precedent: run [48830429471](https://github.com/devcxl/agent-mesh/actions/runs/48830429471). |
| MyGo desktop spike (build/vet/headless tests/launch smoke) on Linux, macOS, Windows | unit, real binary (automated only) | `.github/workflows/desktop-spike.yml` | PASS run [48740092829](https://github.com/devcxl/agent-mesh/actions/runs/48740092829) on `a750930`. Automated only; no human visual acceptance (#4). |
| Visual polish / native window behaviour on macOS and Windows | manual | — | Not automated. Tracked by #4 and #87. |

### Web PWA

| Surface | Layer(s) | Command / workflow | Last result and evidence |
| --- | --- | --- | --- |
| Flight-console shell: rail navigation across every view, context bar, live mesh rail, command palette (`⌘K`/`Ctrl+K`), 390px mobile bottom nav/sheets (#115, #117) | real browser + DB integration | `AGENT_MESH_WEB_UI_E2E=1 DATABASE_URL=... go test -count=1 ./tests/e2e/webui/... -v`; CI `.github/workflows/web-real-e2e.yml` | PASS 2026-12-12 local: Playwright 29/29, 57.7s (`shell.spec.mjs`, `i18n.spec.mjs`). CI run [48886040075](https://github.com/devcxl/agent-mesh/actions/runs/48886040075) on `89be8b6`. |
| Password login, wrong-password rejection, workspace discovery, board auto-select, sign-out, token refresh (#108) | real browser | `web/e2e-real/tests/login.spec.mjs` via the command above | PASS 2026-12-12 local (4 login tests). |
| Passkey registration + passkey sign-in (Chromium virtual authenticator) | real browser | `web/e2e-real/tests/passkey.spec.mjs` | PASS 2026-12-12 local. Desktop native registration remains excluded. |
| Editable board: create, edit, archive/restore, pointer + keyboard drag/drop, WIP override retry, run task (#119) | real browser + DB integration | `web/e2e-real/tests/board-edit.spec.mjs`, `board.spec.mjs` | PASS 2026-12-12 local: 9 board tests, including persistence across reload and queued-session run. |
| Tags: manual add/remove, inline create, classifier suggestion accept, tag manager create/archive, server-side filter | real browser + DB integration | `web/e2e-real/tests/board-edit.spec.mjs`, `tags.spec.mjs` | PASS 2026-12-12 local. |
| Task dependencies and WIP limit | real browser + DB integration | `board-edit.spec.mjs` | PASS 2026-12-12 local. |
| Sessions browser (`ListSessions`), status filter, load-more, live transcript/SSE, history, unknown-session 404 (#113) | real browser + DB integration | `web/e2e-real/tests/shell.spec.mjs`, `sessions.spec.mjs` | PASS 2026-12-12 local. |
| Approvals inbox: list a real pending approval and resolve it | real browser + DB integration | `sessions.spec.mjs` | PASS 2026-12-12 local. |
| Files: upload (SHA-256 + signed PUT), preview, download, delete, quota persistence | real browser + DB integration | `web/e2e-real/tests/files.spec.mjs` | PASS 2026-12-12 local. |
| Checkpoints: list, restore branch, create manual checkpoint | real browser + DB integration | `web/e2e-real/tests/checkpoints.spec.mjs` | PASS 2026-12-12 local. |
| Settings: theme/language persistence, account profile, system-language resolution | real browser + DB integration | `settings.spec.mjs` | PASS 2026-12-12 local (3 tests). |
| Self-hosted fonts (Archivo + IBM Plex Mono) load with no external requests | real browser | `fonts.spec.mjs` | PASS 2026-12-12 local. |
| Service worker, push delivery, notification deep links, `pushsubscriptionchange` | real browser (mocked Hub routes) | `cd web/e2e && npm ci && npx playwright test`; CI `.github/workflows/web-push-e2e.yml` | PASS 2026-12-12 local: 14/14. CI run [48886045443](https://github.com/devcxl/agent-mesh/actions/runs/48886045443) on `89be8b6`. |
| Deployed Web assets match the repo (`app.js`, `styles.css`, `i18n/*`, fonts) | manual (production asset check) | fetch `https://agent-mesh-hub.laiqiufn.com/...` and compare SHA-256/presence against the checkout | Checked during the beta.6 deploy; re-checked on the beta.7 deploy and recorded in the deploy report. |

### Hub, Node, CLI, protocol

| Surface | Layer(s) | Command / workflow | Last result and evidence |
| --- | --- | --- | --- |
| Hub health probes `/healthz`, `/readyz` (DB-backed readiness) | unit, real binary, production | `go test ./internal/hub/gateway/...`; deploy check | PASS 2026-12-12 local. Production `/healthz` + `/readyz` re-checked on deploy. |
| Task board, sessions, orchestrator, leases, approvals, storage, memory, tagging services | unit, DB integration, real binary | `go test -race -count=1 ./...`; `tests/e2e/real` | PASS 2026-12-12 local: all packages ok; real-binary matrix 7/7 subtests. |
| Admin console Phase A backend (#123): `AdminService.ListWorkspaceMembers`/`ListUsers`/`ListDevices`/`ListAgents` plus `AuthService.UpdateWorkspace`/`ArchiveWorkspace` over both planes. Owner/admin roster, system owner/admin user list, workspace-granted device and workspace+global agent reads (no PSK/token material), partial workspace update with scoped idempotency, archive blocked while non-terminal sessions exist | DB integration, real binary | `go test -race ./internal/hub/admin/...`; `AGENT_MESH_REAL_E2E=1 DATABASE_URL=... go test -race ./tests/e2e/real/... -run 'TestRealBinariesEndToEnd/admin_phase_a' -v` | PASS 2026-12-12 local: admin integration suite covers member/viewer/cross-workspace denial, filtered rosters, member-vs-system user RBAC, revoked-device filtering, foreign-device absence, endpoint/PSK absence, agent global toggle, update validation/idempotency conflict, archive/unarchive and active-session rejection. Real-binary `admin_phase_a` exercises the public listener: owner roster/devices/agents, workspace rename, throwaway archive/unarchive, body/header mismatch and foreign-member `PermissionDenied`. |
| Admin console Phase B2 A2A monitor (#123): `DelegationService.ListDelegations`/`GetDelegation` over both planes. Workspace-scoped read-only projection of delegation status, fixed-point USD budgets, call chain, source/target ids, merge status, return-artifact metadata and created/dispatched/completed timeline. Status/parent/target/date filters, `limit`/`offset` with `total_count`, `created_at DESC, id DESC` ordering. Viewer/member allowed; foreign workspace empty/`NotFound`; body/header mismatch denied; ticket JWT and `ticket_jti` are never selected or returned | DB integration, real binary | `go test -race ./internal/hub/orchestrator/... -run 'TestDelegationAdmin'`; `AGENT_MESH_REAL_E2E=1 DATABASE_URL=... go test -race ./tests/e2e/real/... -run 'TestRealBinariesEndToEnd/admin_a2a_list' -v` | PASS 2026-12-12 local: `TestDelegationAdminListAndGetIntegration` covers filters, ordering, paging, total count, viewer/member reads, non-member RLS emptiness, cross-workspace denial/`NotFound`, completed row with return artifact + call chain + timeline, and no ticket value in JSON; `TestDelegationAdminProtoHasNoTicketFields` walks the response graph structurally. Real-binary `admin_a2a_list` issues a real delegation over the public listener, lists/gets it with the owner token, asserts the JWT and jti are absent, proves throwaway-workspace isolation, rejects a body/header mismatch, then cancels and observes the released budget. Design: [`admin-a2a-monitor.md`](admin-a2a-monitor.md). |
| Session history listing for clients (`HubControlService.ListSessions` over the public HTTPS/WSS plane): workspace/task/status filters, limit/offset pagination, `created_at DESC, id DESC` ordering, tenant isolation | DB integration, real binary | `go test -race ./internal/hub/gateway/... -run ListSessions`; `tests/e2e/real` `session_listing` subtest | PASS 2026-12-12 local: owner token over the public listener sees the session's task/title/status/budget; a foreign workspace's session is absent and cross-workspace requests are denied. Web (`shell.spec.mjs`) and Desktop (`TestUIE2EFilesAndSessionHistory`) consume the RPC. |
| Admin console Phase B1 backend (#123): `AdminService.GetUsageSummary`/`ListUsageRecords` (session spend totals, settled-message series by model/device/day/agent, delegation budget reported separately, fixed-point USD, date windows) and `ListMemories`/`SearchMemories`/`DeleteMemory`/`VerifyMemory` (workspace + global scope, supersession/expiry soft delete, trust verification, idempotent writes). Member/viewer read, workspace owner/admin memory writes, system owner/admin cross-workspace usage and global memory | DB integration, real binary | `go test -race ./internal/hub/admin/... ./internal/hub/memory/...`; `AGENT_MESH_REAL_E2E=1 DATABASE_URL=... go test -race ./tests/e2e/real/... -run 'TestRealBinariesEndToEnd/admin_phase_b1' -v` | PASS 2026-12-12 local: admin suite covers exact totals (`sessions` vs settled `messages` vs separate delegation), date windows/empty period, all four series, record kinds/filters/pagination, member/viewer reads, cross-workspace and foreign denial, system cross-workspace usage, memory list/search/superseded/embedding filters, tenant isolation, and delete/verify RBAC + idempotency. Real-binary `admin_phase_b1` provisions a dedicated workspace and exercises the public listener: owner summary/records, hybrid memory search, verify, soft delete, global listing, member read/write denial, and foreign `PermissionDenied`. |
| Admin console Phase B3 audit/event feed (#123): `AdminService.ListAuditEvents` over both planes. Read-only union of `task_events` and `tool_approvals` (one row per approval by current status: `approval.created`/`approved`/`modified_approved`/`rejected`/`expired`/`cancelled`) with source/event-type/actor/time filters, `created_at DESC, id DESC` ordering, `limit`/`offset` and `total_count`. Task payloads are re-redacted and capped at 4 KiB; approval arguments, modified arguments, and decision notes are never selected. Workspace membership required, including for system owner/admins; no audit table or notification-delivery rows | DB integration, real binary | `go test -race ./internal/hub/admin/...`; `AGENT_MESH_REAL_E2E=1 DATABASE_URL=... go test -race ./tests/e2e/real/... -run 'TestRealBinariesEndToEnd/admin_audit_events' -v` | PASS 2026-12-12 local: admin suite seeds task events + all approval statuses and covers source/event/actor/time filters, ordering, pagination and total, member/viewer reads, foreign/cross-workspace denial, system-owner non-member denial, body/header mismatch, and structural absence of arguments/modified arguments/decision notes. Real-binary `admin_audit_events` creates a real task over the public board listener, seeds a moved event and an approved approval, then asserts the merged order, filters, paging, redacted payload, and no argument/note leakage. Design: [`admin-console.md`](admin-console.md). |
| Admin console Web surfaces Phase B (#123): Usage, Memory, and A2A tabs over the Phase B1/B2 RPCs. Usage shows the budget-period summary (budget/spent/reserved/utilization/session/message/delegation budget), model/device/day/agent series, and a paginated session/message/delegation record table with kind and date filters. Memory supports workspace/global scope, type/trust/supersession/query filters, hybrid scored search, and verify/unverify/delete with confirmation; content is text-only. A2A lists delegations with status/parent/target/date filters and paginates, and its read-only detail drawer shows call chain, mode/depth, merge status, git refs, return-artifact metadata and timeline. Ticket material is never rendered or requested | real browser + real Hub/PostgreSQL | `AGENT_MESH_WEB_UI_E2E=1 DATABASE_URL=... go test -count=1 ./tests/e2e/webui/... -v`; CI `.github/workflows/web-real-e2e.yml` | PASS 2026-12-12 local: Playwright 50/50 (2.2m). `admin-usage-memory-a2a.spec.mjs` (4 tests) asserts seeded totals (2.500000 spent / 0.250000 reserved / 2 settled messages / separate 0.300000 delegation spend / 25% of a 10 USD budget), model and day series sums, record kind/pagination through the real Hub, memory list/search/verify/unverify/delete, stored-HTML content rendered as text with no script execution, the global listing, the seeded delegation detail (parent/target/mode/depth/merge/budgets/timeline), status + ID filters, absence of any `ticket`/JWT string in the DOM and DelegationService response bodies, and member read-vs-write denial. |
| Real-binary feature matrix: no-tool turn, attachments, tagging, manual task tags, checkpoints, approvals, session listing (#109) | real binary + DB integration | `AGENT_MESH_REAL_E2E=1 DATABASE_URL=... go test -race -count=1 ./tests/e2e/real/... -v` | PASS 2026-12-12 local: `TestRealBinariesEndToEnd` 36.5s, 7/7 subtests including `manual_task_tags` and `session_listing`. CI run [48886034735](https://github.com/devcxl/agent-mesh/actions/runs/48886034735) on `89be8b6` (`.github/workflows/e2e-real.yml`, dispatch/nightly/labeled). |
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
| Memory extraction / hybrid retrieval | unit, DB integration | `go test ./internal/hub/memory/...` | PASS 2026-12-12 local (pgvector + pg_trgm schema). Embedding provider is not a real vendor call. |

### Delivery, schema, operations

| Surface | Layer(s) | Command / workflow | Last result and evidence |
| --- | --- | --- | --- |
| Root default suite (unit + package DB integration) | unit, DB integration | `DATABASE_URL=... go test -race -count=1 ./...` | PASS 2026-12-12 local: 36 packages `ok`, 0 failures; real E2E suites skip without opt-in env. CI run [48885990265](https://github.com/devcxl/agent-mesh/actions/runs/48885990265). |
| Schema migrations v1→v13 and down-to-0 / up round-trip | DB integration | `goose -dir sql/migrations postgres "$URL" up` / `down-to 0` / `up`; CI migration upgrade tests | PASS 2026-12-12 local: up → 13, down → 0, up → 13. CI also runs the seeded upgrade suite. |
| Release artifact build + SHA256SUMS + draft release | packaged binary (build) | `.github/workflows/release.yml` on a `v*` tag | PASS 2026-12-12 for beta.6 run [48829293529](https://github.com/devcxl/agent-mesh/actions/runs/48829293529); 16 assets incl. `SHA256SUMS`, published as a prerelease. beta.5 precedent: run [48752558883](https://github.com/devcxl/agent-mesh/actions/runs/48752558883). |
| Docs site build | unit (build) | `cd docs && npm ci && npm run docs:build`; CI `.github/workflows/docs.yml` | PASS 2026-12-12 local (vitepress 10.2s). CI run [48887688564](https://github.com/devcxl/agent-mesh/actions/runs/48887688564). |
| Prometheus rules | unit (validation) | `promtool check rules deploy/observability/prometheus-rules.yaml` | PASS 2026-12-12 local: 14 rules. |
| OpenTelemetry collector config | unit (validation) | `otelcol validate --config=deploy/observability/otel-collector.yaml` | PASS 2026-12-12 local (contrib 0.140.0). |
| Hub production deploy (Aliyun ECS, Cloud Assistant) | manual (production) | backup DB + binary, verify SHA-256, atomic swap, restart, probe `/healthz`/`/readyz`, `agent-cli me`, legacy login, public `ListSessions`, passkey/VAPID config, served assets | PASS 2026-12-12 for `0.0.1-beta.7`: systemd active, health/ready 200, schema 13, legacy non-UUID `LoginLocal` + `RefreshToken` 200, `ListSessions` 200, passkey enabled, VAPID public key served (87 chars), `app.js`/`styles.css`/`index.html`/i18n/font hashes match the repo, 0 error log lines. DB backup `/root/backups/agent_mesh_pre_beta7_20261211T223348Z.dump` (853 TOC entries); rollback binary `/usr/local/bin/agent-hub.bak-beta.6`. |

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
- **Multi-turn follow-up and attachment messages ([#122](https://github.com/devcxl/agent-mesh/issues/122)).**
  Both clients can read history and live transcripts, but cannot append a user
  message or attach a file to an existing session.
- **Admin console ([#123](https://github.com/devcxl/agent-mesh/issues/123)).**
  Phase A backend, Phase B1 usage/memory RPCs, and the Phase B2 read-only A2A
  delegation monitor (`ListDelegations`/`GetDelegation`, see
  [`admin-a2a-monitor.md`](admin-a2a-monitor.md)) are shipped and covered above
  (workspace update/archive, member roster, user list, granted-device list,
  workspace+global agent list, usage/cost summaries and records, workspace and
  global memory list/search/verify/delete, delegation reads, and the read-only
  task/approval audit feed). The Web console now exposes the Phase A core, the
  catalog, and the Phase B Usage/Memory/A2A tabs; the Desktop console still lags
  the Web surface. Remaining Phase B gaps: device/agent/provider/channel
  **writes** are not exposed. The audit feed is a read-only union of existing
  rows, so it has no notification/delivery history, no global audit table, and
  no synthesized session-only lifecycle rows. Usage
  history is not snapshotted: budget rollover still overwrites
  `budget_period_spent_usd`, so historical windows come from explicit date
  ranges, not stored monthly snapshots. Memory search uses the existing
  retriever but no real vendor embedding call is made by the admin RPC. Global
  secrets can only be minted through the Vault admin path, so their binding to
  workspaces is deliberately not idempotent.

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
