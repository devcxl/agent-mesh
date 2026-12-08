# agent-desktop (MyGo)

Phase 1 of [#18](https://github.com/devcxl/agent-mesh/issues/18): the native
desktop shell for Agent Mesh, built with
[MyGo](https://github.com/egoist/mygo) v0.11.1 native UI (`ui` package, no
webview). Phase 2 (this lane) adds the kanban board; see
[What phase 2 ships](#what-phase-2-ships-board-18).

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
  cached snapshot with an explicit “offline read-only” banner. Session is a
  placeholder that shows the cached `Last-Event-ID`; streaming is phase 2.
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
- **Read-only mode**: offline or cache-backed boards disable drag, writes and
  the create dialog, with an explicit banner.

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
| `--device-id` | `AGENT_MESH_DEVICE_ID` | generated once in `<data-dir>/device-id` |
| `--node-socket` | `AGENT_MESH_NODE_SOCKET` | agent-node's platform default (`$XDG_RUNTIME_DIR/agent-node.sock`, `~/Library/Caches/agent-node/agent-node.sock`, `\\.\pipe\agent-mesh-node`) |
| `--node-token-file` | `AGENT_MESH_NODE_TOKEN_FILE` | `<user cache dir>/agent-node/local-service.token` |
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
    ├── app/                 window-independent state, login/workspace/tab transitions, board actions, supervisor
    └── views/               MyGo views: shell, login, board (+card/detail), session, approvals, node status
```

Dependency direction is `main → views/app → hubclient/nodeclient/cache →
platform → MyGo`. Views read `app.State` and call an `Actions` interface; they
never perform RPCs. `BoardModel`, `SessionModel` and `ApprovalsModel` are the
seams phase-2 lanes will implement without restructuring the shell.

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
  ScrollHorizontal`, `ui.NewTester` for headless tests

The verified MyGo v0.11.1 spike (issue #4) is the reference for drag/drop
(`Element.Drag`, `ui.Drop`), `ui/editor.DiffView`, `ui/markdown.Stream` and
clipboard images; those are phase-2 lanes.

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
  (`block_delta`, `status_changed`, `approval_required`).

## Local node supervision

`agent-node` writes its local-service Bearer token to
`<state-dir>/local-service.token` (0600). The desktop client reads that file on
each `/v1/status` call and rejects group/other-readable files on Unix. `/healthz`
is unauthenticated; `/v1/status` requires the token.

Phase 1 detects node offline/online every 5 s and displays state, protocol,
version and WireGuard handshake. **Auto-starting the node is intentionally not
implemented**: the desktop app must not spawn a long-lived privileged process in
this phase. `agent-node`'s current `/v1/status` schema does not report a version
or WireGuard handshake yet; `nodeclient.Status` already accepts optional
`version` and `wg_handshake` JSON fields and the UI shows “未上报” until the node
adds them.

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
- `nodeclient`: real Unix-socket HTTP server for `/healthz` + `/v1/status`,
  0600 token enforcement, offline error.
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

Not testable headlessly: tray/notification visuals, IME, drag feel on real
hardware, real SSE against a live Hub, GTK/WebView availability.

## Documented gaps (board phase 2)

- **Tag suggestions** (accept/dismiss) and tag vocabulary management need new
  RPCs; `task.v1` only exposes tag links on `Task` and the tag list on
  `GetBoard`. Tracked as the #20 follow-up. The desktop shows tag links and
  filters on them, but cannot create/rename tags or accept classifier
  suggestions.
- **Dependency edges** (add/remove) and the review-reject action need new
  RPCs; `TaskEventType.REVIEW_REJECTED` exists for the timeline only. Tracked
  as the #22 follow-up.
- Only `Task` fields, tag links, parent/children and review note are shown;
  automation JSON, budgets, due dates and metadata are not surfaced.
- Board writes require a live board stream (`Source == live`); the offline
  cache stays read-only by design.

## Known later-phase gaps

- Session: live `StreamSession` wiring into a block list, thinking/tool blocks,
  `ui/editor.DiffView`, checkpoint restore and branch truncation.
- Approvals: `ResolveApproval` actions (approve / modify-approve / reject),
  batch wake, per-approval detail and risk inspection.
- Node: auto-start/restart, version handshake, WireGuard handshake reporting
  (needs an agent-node local API addition).
- Multi-window, context menus, global shortcuts, model/provider settings,
  command palette, update channel.
- Tray count currently uses the tray title/tooltip; badge art is a placeholder.
