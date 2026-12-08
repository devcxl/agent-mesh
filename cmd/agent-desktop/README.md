# agent-desktop (MyGo)

Phase 1 of [#18](https://github.com/devcxl/agent-mesh/issues/18): the native
desktop shell for Agent Mesh, built with
[MyGo](https://github.com/egoist/mygo) v0.11.1 native UI (`ui` package, no
webview). Phase 2 added the kanban board
([board section](#what-phase-2-ships-board-18)); this lane adds the live
session transcript and the approval workspace
([session/approval section](#what-phase-2b-ships-sessions--approvals-18)).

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
    ├── sessions/            pure transcript: block assembler, thinking/signature, diff extraction, milestone state
    ├── approvals/           pure inbox: filters, selection, modified-JSON validation, idempotency, optimistic removal
    ├── app/                 window-independent state, login/workspace/tab transitions, board/session/approval actions, supervisor
    └── views/               MyGo views: shell, login, board (+card/detail), session transcript, approvals, node status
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
