# agent-desktop (MyGo)

Phase 1 of [#18](https://github.com/devcxl/agent-mesh/issues/18): the native
desktop shell for Agent Mesh, built with
[MyGo](https://github.com/egoist/mygo) v0.11.1 native UI (`ui` package, no
webview). Phase 2 added the kanban board
([board section](#what-phase-2-ships-board-18)); this lane adds the live
session transcript and the approval workspace
([session/approval section](#what-phase-2b-ships-sessions--approvals-18)). Phase 3
adds the tag suggestion/vocabulary surface and the task graph/review UI
([phase-3 section](#what-phase-3-ships-tags--task-graph-20-22)).

This directory is an **independent Go module**. It is deliberately not part of
the repository's `go.work`: the root module never imports MyGo, and the desktop
module builds on its own toolchain (Go 1.27.4). Always pass `GOWORK=off`.

## What phase 1 ships

- Login (`LoginLocal`) with token persistence in the OS credential store and
  transparent refresh-on-401 (single-flight, shared by all RPCs and SSE).
- Workspace list/switch, logout, single-instance lock, `agentmesh://` deep-link
  parsing and window focus.
- Tray icon with pending-approval count placeholder and desktop notifications
  when new approvals appear.
- Hub clients: generated ConnectRPC clients for auth, task board and approvals,
  plus SSE clients for
  `GET /v1/streams/sessions/{id}` and
  `GET /v1/streams/workspaces/{id}/board` with `Authorization` and
  `Last-Event-ID` resume.
- Local `agent-node` supervisor: health/status polling over UDS (Linux/macOS)
  or a named pipe (Windows) with the node's 0600 Bearer token file. Phase 1
  reports node state; it does **not** auto-start the node (documented below).
- Read-only offline cache (`modernc.org/sqlite`, pure Go): boards, tasks,
  approvals and per-session SSE cursors, with a versioned schema
  (`PRAGMA user_version = 1`).
- Board / Session / Approvals panels. Board and approvals show live data, or the
  cached snapshot with an explicit “offline read-only” banner.
- Headless `ui.Tester` smoke tests for the login and shell views.

## What phase 2 ships (board, #18)

- **Kanban board** in `internal/desktop/views/board*.go`: virtualized
  `ui.List` per column, typed MyGo drag/drop (`Element.Drag`, `ui.Drop`,
  `ui.DragOver`). Cards can be dragged across columns or within a column
  (drop on a card inserts before it, drop on column space appends).
- **Optimistic moves** in `internal/desktop/kanban`: `BeginMove` applies the
  drop immediately, `CommitMove` settles it on the Hub reply/SSE delta, and
  `RollbackMove` restores the exact pre-drag order and position when the RPC
  fails. Positions are computed as exact NUMERIC(20,10) midpoints
  (`hubclient.PositionBetween`/`PositionAfter`, 10 fractional digits, step
  1000), matching the Hub's own ordering contract.
- **WIP limits**: the column badge shows `count/limit` and turns red at the
  limit. A human drag into a full column is hard-blocked with a typed
  `kanban.WIPError`; the board asks for explicit confirmation before retrying
  with `wip_override_confirmed`.
- **SSE reconciliation**: the existing `StreamBoard` handler feeds
  `task.upserted` and `task.moved` deltas (typed protojson and legacy
  `{type,data}` shapes) into the kanban state, deduplicated by event id, so
  server truth settles an in-flight drag.
- **Card detail drawer**: description, tags (with source), parent/children
  (client-side from loaded tasks), review note, event timeline
  (`ListTaskEvents`, paged) and actions: Run with Agent (confirmation), Open
  Session, Archive (confirmation), and a per-column move selector.
- **Toolbar**: tag filter chips, “未打标” filter, clear filters, refresh, and a
  quick-create dialog (`CreateTask`).
- **Hub write APIs** in `hubclient/board_actions.go`: `MoveTask`,
  `StartTaskSession`, `ArchiveTask`, `ListTaskEvents`, `CreateTask`; richer
  `BoardTask`/`BoardColumn` fields (position, description, assignee, worktree,
  parent, preferred device, review note, tag links, updated_at, WIP limit).
- **Honest run outcomes**: `StartTaskSession` now surfaces the Hub's
  `queued`/`queue_reason`/`queued_session_id` and `reused`/`existing_session_id`.
  An offline routed device produces “Queued for a worker” (with the reason) and
  a warning “● Queued” card badge mapped from one `ListSessions(status=queued)`
  call per board refresh (never per card); a repeat start says “Reusing existing
  session …” and opens it instead of claiming a new start. The badge clears
  once the session is active/finished.
- **Read-only mode**: offline or cache-backed boards disable drag, writes and
  the create dialog, with an explicit banner.

## What phase 2b ships (sessions + approvals, #18)

### Session transcript

- **Typed session stream** in `hubclient/session.go`: `StreamSessionEvents`
  wraps `StreamSession` and decodes snapshots, block deltas, status changes,
  approval signals and reconnect hints into a `SessionEvent` union. It accepts
  both the gateway's legacy snake_case JSON (`{"type":"block_delta",…}`) and
  proto JSON (camelCase or `block_delta`/`blockDelta` oneof), normalizes
  `BLOCK_TYPE_*` to `text`/`thinking`/`tool_use`/`tool_result`/`attachment`,
  and exposes `message_id`, `seq_index`, `block_type`, `content_delta`,
  `payload_json`, `tool_call_id`, `is_final` and `status`. The
  `Last-Event-ID` cursor is carried on every typed event, persisted to the
  offline cache, and reused on reconnect. Reconnect uses exponential backoff
  capped at `StreamConfig.ReconnectMax` (10 s by default).
- **Block assembler** (`internal/desktop/sessions`, pure): keyed by
  `(message_id, seq_index)`; stable ordering by `seq_index`; per-block
  `streaming`/`completed` status; replay dedupe by monotonic SSE cursor;
  thinking payloads keep `provider`, `signature` and `thought_signature` for
  multi-turn replay; message status follows the snapshot/status events.
- **Tool diffs**: `tool_result` payloads are scanned for a unified diff
  (`diff`, `patch`, `unified_diff`, …) or an old/new pair (`old_string`/
  `new_string`, `old`/`new`, nested under `result`/`output`). Unified diffs are
  split into the two texts MyGo's `ui/editor.DiffView` expects.
- **UI**: virtualized `ui.List` of blocks (text via `markdown.Stream`,
  collapsible thinking with a “签名已保留” badge, tool-use/result cards with
  status chips and an inline `editor.DiffView`, attachments), status header,
  streaming/unread/reconnect indicators, pause/resume follow-end, approval
  jump buttons, and a checkpoint restore bar.
- **Checkpoint restore**: two-step confirmation (warning → final irreversible
  confirmation) with the node fencing token when reported, an optional safety
  snapshot, and a stable idempotency key. The Hub has **no list-checkpoint
  RPC**, so the panel accepts a checkpoint ID and also offers checkpoint IDs
  carried by pending approvals.

### Approval workspace

- **Inbox model** (`internal/desktop/approvals`, pure): filter by workspace,
  session and status; selection that survives refresh; pending count;
  modified-argument validation (must be one JSON object); decision mapping
  (`approved` / `modified_approved` / `rejected`); deterministic idempotency
  keys; optimistic removal with rollback.
- **Decisions** (`app/approval_actions.go`): approve, modify-and-approve (JSON
  editor with live validation) and reject (reason required). Offline or
  cache-backed inboxes are read-only. Failed calls roll the item back and put
  the item back under its old position; successful calls update the tray count
  through the existing `OnPendingApprovals` hook and refresh the session when
  the Hub reports `batch_woken`.
- **Cards** (`views/approval_view.go`): tool name, status/risk badges,
  session link, task link resolved from the board's `active_session_id`,
  checkpoint/batch hints, redacted arguments JSON (`protocol.RedactJSON`),
  pending badge and refresh. A deep link
  `agentmesh://approval/<id>?workspace=<id>` (or
  `agentmesh://workspace/<id>/approval/<id>`) selects the item.

## What phase 3 ships (tags + task graph, #20 #22)

### Tag suggestions and vocabulary (#20)

- **Clients** in `hubclient/tagging.go`: `ListTagSuggestions` (paged),
  `AcceptTagSuggestion`, `DismissTagSuggestion`, `ListTags` (archived
  optional), `UpsertTag` and `ArchiveTag` over
  `taggingv1connect.TaggingService`. `PermissionDenied` is wrapped in
  `hubclient.ErrPermissionDenied`; `IsOfflineError` classifies network/timeout
  failures for banners.
- **Suggestion inbox** (`views/tags.go`): task title, tag chip, confidence and
  classifier reason. Accept applies the tag; dismiss is offered only for
  suggestions carrying a `tag_id` (proposed-name suggestions render an “新标签”
  hint and no dismiss control because the Hub rejects that dismissal).
- **Vocabulary manager**: lists tags including archived ones, live text filter
  over name/description, inline create/edit form (name, description,
  `#RRGGBB` color, parent tag picker) and archive/restore per tag.
- **App actions** (`app/tag_actions.go`): bounded contexts, idempotency keys,
  optimistic removal from the inbox, board refresh after accept/dismiss/write,
  and a read-only guard offline or on cache-backed data.
- **Board SSE integration** (`app/sync.go`): `tag_added`, `tag_removed` and
  `tag_dismissed` task events refresh the suggestion/vocabulary lists (and the
  open task's timeline) instead of relying on a full board reload only.
- **Tags tab** in the shell segmented control; the panel is read-only offline.

### Task graph, subtasks and review (#22)

- **Clients** in `hubclient/taskgraph.go`: `GetTaskGraph`,
  `AddTaskDependencies`, `RemoveTaskDependency`, `DecomposeTask`,
  `RejectReview`, `ResubmitReview`, with `TaskGraph`/`TaskRef` decoded from
  `task.v1` (dependencies, dependents, subtasks, parent, start gate,
  unfinished dependencies, override token). `StartTaskSession` now forwards
  `dependency_override_confirmed/token/note`; a blocked start is wrapped in
  `hubclient.ErrStartBlocked`.
- **Task drawer** (`views/task_graph.go`): dependency and dependent lists,
  subtask list, a candidate picker that adds an edge in one click, per-edge
  removal, and a decompose dialog (`标题 | 1,2` lines, indexes refer to earlier
  lines).
- **Start gate**: while the graph reports unfinished dependencies the drawer
  shows a blocked panel with the unfinished list, an optional override reason
  and “忽略依赖并启动”. The ordinary Run button is disabled in that state, so
  an override always goes through the token-bearing confirmation
  (`DialogStartOverride`) and the note is audited by the Hub.
- **Review loop**: a review note draft plus “拒绝审核” (note required) and
  “重新提交审核”; successful writes patch the board card and refresh the
  graph/timeline.
- **App actions** (`app/graph_actions.go`): `SelectTask` loads the graph,
  writes reuse the offline/permission guards and idempotency keys, and the
  graph is refreshed again after each mutation and on tag board events.

## Build and run

```sh
cd cmd/agent-desktop
export GOWORK=off
export GOPROXY=https://proxy.golang.org,direct

go build ./...
go test ./...
go vet ./...

# Linux needs GTK 3 at runtime (no WebKitGTK, no cgo):
#   sudo apt install libgtk-3-0
go run .

# Packaged app (desktop entry, .deb/.rpm/tar.gz on Linux; .app on macOS):
go tool mygo build
go tool mygo dev                 # live reload
go tool mygo build -platform darwin/universal,windows/amd64,linux/amd64
```

Cross-compilation is pure Go and needs no extra toolchain:

```sh
GOWORK=off GOOS=windows GOARCH=amd64 go build ./...
GOWORK=off GOOS=darwin  GOARCH=arm64 go build ./...
```

## Configuration

Flags override environment variables.

| Flag | Env | Default |
|---|---|---|
| `--hub-url` | `AGENT_MESH_HUB_URL` | required |
| `--device-id` | `AGENT_MESH_DEVICE_ID` | generated once in `<data-dir>/device-id` (a stable `desktop-<hex>` fingerprint, not a UUID) |
| `--node-socket` | `AGENT_MESH_NODE_SOCKET` | agent-node's platform default (`$XDG_RUNTIME_DIR/agent-node.sock`, `~/Library/Caches/agent-node/agent-node.sock`, `\\.\pipe\agent-mesh-node`) |
| `--node-token-file` | `AGENT_MESH_NODE_TOKEN_FILE` | `<user cache dir>/agent-node/local-service.token` |
| `--node-autostart` | `AGENT_MESH_NODE_AUTOSTART` | off (explicit opt-in) |
| `--node-bin` | `AGENT_MESH_NODE_BIN` | required with autostart/daemon; must be absolute |
| `--node-arg` | `AGENT_MESH_NODE_ARGS` | extra static agent-node args (repeatable) |
| `--node-daemon` | `AGENT_MESH_NODE_DAEMON` | off (implies `--node-autostart`) |
| `--node-max-sessions` | `AGENT_MESH_NODE_MAX_SESSIONS` | `4` (daemon worker cap, 1–64) |
| `--data-dir` | `AGENT_MESH_DESKTOP_DATA` | `<user config dir>/agent-mesh` |

Example:

```sh
GOWORK=off \
AGENT_MESH_HUB_URL=https://hub.example.com \
AGENT_MESH_NODE_SOCKET=$XDG_RUNTIME_DIR/agent-node.sock \
AGENT_MESH_NODE_TOKEN_FILE=$HOME/.cache/agent-node/local-service.token \
go run .
```

### Credential storage

Hub access/refresh tokens go to `mygo.Secrets` (macOS Keychain, Windows
Credential Manager, libsecret on Linux). MyGo v0.11.1 does ship this API. When
the system store rejects the operation — headless Linux without a Secret
Service, a locked keyring, or a future MyGo without the API — the adapter in
`internal/desktop/platform/secrets.go` falls back to a JSON file at
`<data-dir>/secrets.json` written atomically with mode **0600**. The fallback
protects against other local users, not against a compromised process running as
the same user; it is documented here so the trade-off is explicit.

### Device identity and login

`--device-id` is a **local install fingerprint** (`desktop-<hex>`), not a Hub
device UUID. On login the desktop sends it as `device_fingerprint` with an empty
`device_id`; the Hub resolves or creates the device by fingerprint and returns
the assigned UUID via `GetMe`. That UUID is stored with the tokens and sent on
`RefreshToken`, so the token family stays bound to one device.

Older desktop builds (v0.0.1-beta and earlier) sent the same fingerprint in
`device_id`. Hub v0.0.1-beta.2 accepts that non-UUID value as a fingerprint
alias for login and skips the UUID mismatch check on refresh (the refresh token
itself already identifies the device), so those clients keep working without an
upgrade. A well-formed but mismatched UUID still revokes the token family.

## Architecture

```text
cmd/agent-desktop/
├── main.go                  config, single instance, deep link queue, window/tray wiring
└── internal/desktop/
    ├── platform/            thin MyGo adapters (window, tray, notification, URL scheme, secrets, clipboard)
    ├── hubclient/           ConnectRPC clients, token store + refresh single-flight, SSE resume
    ├── nodeclient/          UDS / named-pipe HTTP client for agent-node, 0600 token file
    ├── cache/               versioned SQLite snapshot cache (read-only mode supported)
    ├── kanban/              pure board state: ordering, selection, filters, optimistic moves, SSE reconcile
    ├── sessions/            pure transcript: block assembler, thinking/signature, diff extraction, milestone state
    ├── approvals/           pure inbox: filters, selection, modified-JSON validation, idempotency, optimistic removal
    ├── app/                 window-independent state, login/workspace/tab transitions, board/session/approval/tag/graph actions, supervisor
    └── views/               MyGo views: shell, login, board (+card/detail), session transcript, approvals, tags, task graph, node status
```

Dependency direction is `main → views/app → hubclient/nodeclient/cache →
platform → MyGo`. Views read `app.State` and call an `Actions` interface; they
never perform RPCs. `kanban`, `sessions` and `approvals` are pure packages with
no I/O. `BoardModel`, `SessionModel` and `ApprovalsModel` remain the seams for
the views.

### MyGo API surface used

- `mygo.App.WhenReady/Run/Quit/SetName`, `RequestSingleInstanceLock`,
  `OnSecondInstance`, `RegisterURLScheme`, `OnOpenURL`
- `mygo.NewWindow(mygo.WindowOptions{Content: ui.View(...)})`,
  `Window.Update/OnClose/Show/Focus/SetTitle`
- `mygo.NewTray`, `Tray.SetTitle/SetToolTip/Destroy`, `mygo.NewMenu`
- `mygo.NewNotification(...).Show()`
- `mygo.Secrets.Get/Set/Delete`, `mygo.Theme.IsDark/OnUpdated`
- `mygo.Clipboard.ReadImage/WriteImage`, `mygo.Dialog.Open` (adapters exist for
  phase 2)
- `ui` widgets: `Row/Column/Box/Text/Field/TextInput/Password/Button/
  PrimaryButton/Segmented/Sidebar/SidebarItem/List/Badge/Divider/Spinner/
  Collapsible/ScrollHorizontal`, `ui.NewTester` for headless tests
- `ui/markdown.Stream` for growing assistant text, `ui/editor.DiffState` +
  `editor.DiffView` for tool-result diffs, `ui.ListState.FollowEnd` with
  `FollowAnimation` for chat-style scroll-follow

The verified MyGo v0.11.1 spike (issue #4) is the reference for drag/drop
(`Element.Drag`, `ui.Drop`), `ui/editor.DiffView`, `ui/markdown.Stream` and
clipboard images.

## Hub route and event contracts

- RPCs use the generated Connect clients under
  `gen/proto/{auth,task,hub}/v1` (root module, imported via
  `replace github.com/devcxl/agent-mesh => ../..`).
- SSE routes match `internal/hub/gateway/dualplane.go`:
  - `GET /v1/streams/sessions/{session_id}`
  - `GET /v1/streams/workspaces/{workspace_id}/board`
- Both accept `Authorization: Bearer <access>` and `Last-Event-ID: <seq>:<id>`
  (also `?last_event_id=`).
- Event envelopes and cursors come from `internal/protocol` (`SSEEvent`,
  `ParseLastEventID`). Board snapshots use the gateway JSON shape; board deltas
  are parsed as the protojson `task.v1.SubscribeBoardEventsResponse` payload with
  a legacy `{type,data}` fallback. Session snapshots are protojson
  `hub.v1.SessionSnapshot`; deltas are the gateway's typed JSON envelopes
  (`block_delta`, `status_changed`, `approval_required`) and are also accepted
  as proto JSON `hub.v1.SubscribeSessionStreamResponse` oneofs.
- `ResolveApproval` and `RestoreCheckpoint` use the generated
  `ApprovalService`/`CheckpointService` clients. Checkpoint restore sends the
  node fencing token when known, `create_safety_snapshot=true`, and a stable
  idempotency key. There is no `ListCheckpoints` RPC.

## Local node supervision

`agent-node` writes its local-service Bearer token to
`<state-dir>/local-service.token` (0600). The desktop client reads that file on
each `/v1/status` call and rejects group/other-readable files on Unix. `/healthz`
is unauthenticated; `/v1/status` requires the token.

The desktop polls the node every 5 s and shows what `/v1/status` actually
reports: `node_id`, `version`, `protocol`, `state`, `wg_handshake_at`,
`lease_session_id`, `fencing_token` and `uptime_seconds`. Fields the node cannot
observe (for example a handshake on a non-WireGuard node) stay empty and render
as unknown/未建立 rather than a fake value. The legacy “未上报” placeholder is
gone.

### Optional autostart (explicit opt-in)

Autostart is **off by default**. Enable it only with an explicit binary path:

```sh
AGENT_MESH_NODE_AUTOSTART=1 \
AGENT_MESH_NODE_BIN=/usr/local/bin/agent-node \
AGENT_MESH_NODE_ARGS="--workspace-id <uuid> --session-id <uuid> ..." \
agent-desktop
```

`--node-autostart`, `--node-bin` (must be absolute) and repeated `--node-arg`
mirror the environment. The child inherits the desktop environment and is
started with `exec.Command` (never a shell). Behaviour:

- **Observe first**: a node is spawned only after `/healthz` fails, so an
  already healthy node is never duplicated (agent-node's worktree lock is the
  second line of defence).
- **Backoff**: crashes restart after 1s → 2s → 4s … capped at 30s, up to 5
  attempts, then the supervisor gives up and shows the reason.
- **Never restarted**: clean exit (status 0) and local-token failures
  (missing/unsafe token file or HTTP 401) — a restart cannot fix either.
- **Owned child only**: on window close the supervisor sends SIGINT to the
  process it started (Kill fallback on Windows) and never touches an externally
  started node.
- Every start/restart/give-up is logged with structured slog and surfaced in the
  node panel (`starting`, `backoff`, `gave-up`, `exited`, `auth-failed`).

### Resident daemon mode

`--node-daemon` (or `AGENT_MESH_NODE_DAEMON=1`) starts the same owned child as
`agent-node --daemon --max-sessions=N` instead of one pinned session. It implies
autostart, still needs an absolute `--node-bin`, and is opt-in because the node
then executes any queued work routed to this device. `--node-max-sessions` /
`AGENT_MESH_NODE_MAX_SESSIONS` bounds concurrent workers (default 4, 1–64).

Daemon mode is incompatible with static `--session-id`, `--worktree-id` or
`--follow` in `AGENT_MESH_NODE_ARGS`/`--node-arg`; the desktop exits with a clear
error rather than letting agent-node crash-loop. The supervisor also clears
inherited `AGENT_MESH_SESSION_ID`/`AGENT_MESH_WORKTREE_ID`/`AGENT_MESH_FOLLOW`
for the child so a desktop environment pinned to one session cannot leak into
the daemon.

`/v1/status` from a daemon additionally reports `max_sessions`,
`active_sessions` and a `sessions[]` list. The node panel and Settings → Hub
render the mode plus each worker (short session id, kind, state, last error), so
a parked, running or failed worker is visible without attaching a debugger.
Clean exit still counts as a stop (no restart); crashes keep the same
backoff/max-attempts rules, except the attempt counter is only reset after the
managed child stays healthy for `StableHealth` (default 30s).

**Persisted settings and live apply (beta.10, #161):** the Settings section
persists local-node intent (`autostart`, `mode` single/daemon, `max_sessions`)
to `<data-dir>/node-settings.json` (0600 atomic write, no secrets). Startup
precedence is **CLI flag > environment > persisted file > defaults**.
Changes to mode/max-sessions are applied live to a desktop-owned child (graceful
stop + restart under the existing single-instance/health/backoff rules and
mode-scoped endpoint switch). An externally started node is never stopped or
shadowed; if its running settings disagree with the saved intent, the UI shows
an explicit **Restart required** banner with the saved settings that will apply
next launch. Explicit `--device-id` installs get isolated
`<data-dir>/devices/<scope>/` state directories, and the node namespaces its
daemon lock/token/socket by `--device-id`/`AGENT_MESH_DEVICE_ID` (stale
lock/socket/token recovery never steals a live socket).

## Offline cache

SQLite tables: `boards`, `tasks`, `approvals`, `session_cursors`
(`PRAGMA user_version = 1`). The cache is written only from live Hub snapshots,
skipped entirely while the app is offline, and can be opened with
`cache.Open(path, cache.Options{ReadOnly: true})`. There are no writes to the
Hub from the cache or UI in phase 1.

## Tests

```sh
GOWORK=off go test ./...
```

Covered without external network or a display server:

- `hubclient`: httptest Connect server for `LoginLocal` + refresh-on-401,
  concurrent refresh single-flight, SSE `Last-Event-ID` resume, session
  snapshot/delta decoding.
- `nodeclient`: real Unix-socket HTTP server for `/healthz` + `/v1/status`
  (including the new supervision fields), 0600 token enforcement, offline error.
- `app` supervisor: an injected fake runner exercises start-when-offline,
  healthy-no-start, exponential backoff, give-up, clean-exit no-restart,
  auth-failure no-restart and shutdown of the owned child — no real process is
  spawned in tests.
- `cache`: save/load board, tasks, approvals, session cursor, read-only
  rejection, schema-too-new rejection.
- `app`: login → workspace → live data, offline cache fallback, logout,
  supervisor online/offline transitions, queued deep links, session cursor.
- `kanban`: pure state tests for cross/within-column moves, midpoint and
  append positions, WIP hard block/override, exact rollback, SSE upsert/moved
  idempotency and filter logic.
- `hubclient`: httptest Connect handlers for `MoveTask` (explicit and
  computed append positions, WIP error mapping), `StartTaskSession`,
  `ArchiveTask`, `ListTaskEvents`, `CreateTask`; position-math unit tests;
  board delta decoding for typed and legacy shapes.
- `views`: `ui.Tester` frames for the kanban cards (WIP badge, tag chips,
  parent/review/session/device hints), filter chips, card click, detail
  drawer, confirmation panel, read-only mode — plus a real headless drag of a
  card onto another card asserting the MoveTask intent.
- `sessions`: seq ordering, replay dedupe, thinking signature preservation,
  snapshot/parent metadata, status/unread/streaming and completion, approval
  linkage, reconnect state, unified and old/new diff extraction.
- `approvals`: workspace/session/status filters, selection across refresh,
  pending count, optimistic removal/rollback, JSON-object validation, decision
  parsing and stable idempotency keys.
- `hubclient`: typed session event decoding for legacy and proto JSON,
  `StreamSessionEvents` cursor resume, `ResolveApproval` request/response
  mapping, `RestoreCheckpoint` fencing/safety/idempotency fields.
- `app`: session stream snapshot + delta application, follow-end toggle,
  reconnect indicator, double-confirmed checkpoint restore with fencing token,
  approval optimistic remove/rollback, modified-argument rejection, offline
  read-only guard, reject-reason requirement, `?approval=` deep link and
  session filter.
- `views` (session/approval): block rendering (text/thinking/tool/diff/
  attachment), approval jump, checkpoint dialog, follow controls,
  modified-approve JSON validation, approve/reject actions, redacted arguments,
  offline read-only.
- `hubclient` (tags/graph): paged suggestions, accept/dismiss request mapping,
  vocabulary upsert/archive, graph snapshot decoding, dependency add/remove,
  decompose specs, reject/resubmit, start-gate token/note forwarding,
  `PermissionDenied`/offline classification.
- `app` (tags/graph): inbox/vocabulary refresh, accept/dismiss guards and
  board refresh, offline write guards, vocabulary upsert/archive, graph load
  on `SelectTask`, dependency add/remove, decompose validation, reject-note
  requirement, resubmit, start-override dialog token/note, permission banners.
- `views` (tags/graph): suggestion inbox and accept/dismiss, proposed-name
  dismissal hidden, vocabulary archive/create form, read-only mode, graph
  dependency/subtask rendering, add/remove dependency, decompose draft parsing,
  review reject/resubmit, start-override action, note propagation.

Not testable headlessly: tray/notification visuals, IME, drag feel on real
hardware, real SSE against a live Hub, GTK/WebView availability.

## Documented gaps (board phase 2)

- Only `Task` fields, tag links, parent/children and review note are shown;
  automation JSON, budgets, due dates and metadata are not surfaced.
- Board writes require a live board stream (`Source == live`); the offline
  cache stays read-only by design.

## Documented gaps (tags + task graph, phase 3)

- **Proposed-name dismissal is unsupported by the schema.** `DismissTagSuggestion`
  requires a `tag_id` and the Hub answers `InvalidArgument` for allow-new-tag
  drafts; the UI therefore hides dismiss for them (accept, or wait for the
  classifier to match an existing tag). Hiding an unsupported proposal needs a
  Hub-side dismissal record keyed by `classifier_run_id` + proposed name.
- **Graph data has no stream or list.** `TaskGraph` is refreshed on task
  selection, after each graph write, after a resolved start and on tag board
  events; edge changes made by other clients while the drawer stays open are
  not pushed. A `task_graph` board delta would remove the manual refresh.
- **Tag vocabulary is not cached offline.** Offline the Tags tab keeps the last
  live data in memory and is read-only; it is not persisted to SQLite.
- **Dependency picker is bounded.** It offers up to ten cards from the loaded
  board (excluding self, existing/target edges and the parent) with no search,
  and needs the task to be present on the current board.
- **Decompose is a text draft.** One batch of `标题 | 依赖序号` lines; there is
  no DAG editor, reordering or per-subtask column/priority picker (the Hub
  fields exist and default server-side).
- **Review columns are not enforced client-side.** Reject/resubmit are offered
  on any task; the Hub decides whether the transition is valid and the desktop
  surfaces the error as a notice.

## Documented gaps (session/approval phase 2)

- **No `ListCheckpoints` RPC.** `hub.v1.CheckpointService` exposes only
  `CreateCheckpoint` and `RestoreCheckpoint`; the panel therefore accepts a
  checkpoint ID (and surfaces IDs carried by pending approvals) rather than a
  checkpoint history. A real list needs a Hub RPC.
- **Tool diff heuristics.** Tool results vary by MCP server: the extractor
  looks for a unified diff or a small set of old/new key names, including one
  level of nesting under `result`/`output`. Results that encode changes in a
  custom schema will render as plain text, not a diff.
- **No historical message pagination.** The session snapshot carries the
  active branch only; there is no older-message page RPC. Long branches are
  bounded by the Hub snapshot (and compaction), not by lazy loading.
- **Batch wake is inferred.** The desktop refreshes the session when a resolve
  returns `batch_woken` and the approval belongs to the focused session; it
  does not maintain its own batch scheduler. Session wake/status still arrives
  through the SSE status event.
- **Tool call/approval linkage** is by `message_block_id` then `tool_id`,
  because `ToolApproval` has no `tool_call_id` field. Approvals created without
  either id cannot be linked to a block, but still work from the inbox.
- **Task link on approval cards** is resolved client-side from the board's
  `active_session_id`; a session not on the loaded board shows no task link.
- Modified-argument editing is raw JSON, not a schema-driven form; validation
  only enforces a single JSON object (the Hub re-validates against the tool's
  input schema and policy).

## Known later-phase gaps

- Session: branch switching/truncation beyond checkpoint restore, and
  historical pagination (needs Hub RPCs).
- Approvals: batch-level actions, notification-channel configuration and
  approval audit history.
- Node: auto-start/restart, version handshake, WireGuard handshake reporting
  (needs an agent-node local API addition).
- Multi-window, context menus, global shortcuts, model/provider settings,
  command palette, update channel.
- Tray count currently uses the tray title/tooltip; badge art is a placeholder.
