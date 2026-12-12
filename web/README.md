# Agent Mesh web / PWA light client

Dependency-free static client for reviewing approvals, watching the board, and
following live agent sessions from a phone or desktop browser. There is no npm
install and no build step: everything here is plain HTML, CSS, and ES modules,
embedded with `go:embed` via `web.Assets`.

## Run

The public gateway mounts static assets through
`internal/hub/gateway/web_embed.go` at `/` and serves the app together with the
ConnectRPC handlers on the same origin. Wave 4 consolidation passes `web.Assets`
to `gateway.ServerDeps.WebFS`; `web.Handler()` is available for callers that
want a ready-made embedded SPA handler. Build the Hub and open the public
listener:

```sh
export PATH="/home/devcxl/go/bin:$PATH"
go build ./cmd/agent-hub
```

Opening the public HTTPS address (or the insecure local HTTP address when
enabled) serves `index.html` for the app shell and every SPA deep link.

## What it does

- **Shell**: a flight-console layout (left rail, context bar, main canvas,
  inspector drawer, mobile bottom nav) with light/dark/system themes persisted in
  `localStorage`, a `zh-CN`/`en`/system locale choice, a command palette
  (Cmd/Ctrl+K), and a live mesh rail fed by real `ListSessions` data.
- **Auth**: `POST /auth.v1.AuthService/LoginLocal` with Connect-JSON
  (`{"email","password"}`), token storage in `localStorage`, and single-flight
  refresh through `/auth.v1.AuthService/RefreshToken` on any `401`.
- **Approval inbox**: `ListPendingApprovals` with no workspace filter aggregates
  across readable workspaces; selecting a workspace sends `X-Workspace-Id`.
  Approve / modify-and-approve / reject call `ResolveApproval` with a fresh
  `idempotency_key` from `crypto.randomUUID()`. Modified arguments are parsed and
  validated as a JSON object before submission.
- **Board**: `GetBoard`, `ListTasks`, and `ListTaskEvents`, with full task
  editing: `CreateTask` inline dialog, optimistic `UpdateTask`, pointer and
  keyboard drag/drop through `MoveTask` (including the `wip_override_confirmed`
  retry), `ArchiveTask` with an Archived filter/restore, and `StartTaskSession`
  with budget and dependency override. The inspector also edits tags
  (`AddTaskTag`/`RemoveTaskTag`, inline tag creation, classifier suggestions)
  and the dependency DAG (`GetTaskGraph`/`AddTaskDependencies`/
  `RemoveTaskDependency`); a workspace tag manager drives
  `ListTags`/`UpsertTag`/`ArchiveTag`.
- **Sessions**: real `HubControlService/ListSessions` (status filter including
  `waiting_input`/Ready, 50-row pagination, "load more"), and a transcript backed
  by the SSE stream plus `HubControlService/ListMessages` for older history.
  Text, thinking, tool calls, tool results, and attachment links render without
  HTML injection; `BlockDeltaEvent.role` puts user follow-ups on the user side.
  An idle `waiting_input` session enables the footer composer
  (`session-composer.js`): text plus image/PDF attachments uploaded through
  `CreateUploadURL`/signed PUT/`ConfirmUpload`, sent with `AppendUserMessage`
  (optimistic insert reconciled with the SSE delta and response), and
  `CloseSession` ends the session with confirmation. The inspector lists real
  `CheckpointService/ListCheckpoints` rows, restores a branch with
  `RestoreCheckpoint` (reloading the transcript from the new head), and creates
  manual checkpoints with `CreateCheckpoint`.
- **Files**: `files.js` owns the view; `file-upload.js` runs SHA-256 and the
  signed PUT, `file-dialogs.js` owns preview/delete, and `file-transfer.js`
  holds the shared MIME/size/digest helpers. Real `StorageService` attachments. Uploads hash the bytes with
  `crypto.subtle.digest`, call `CreateUploadURL`, PUT with `XMLHttpRequest`
  progress, then `ConfirmUpload`. The list pages `ListAttachments` (50 per page),
  filters images/documents, previews images and PDFs from same-origin blobs,
  downloads through `CreateDownloadURL`, deletes with confirmation, and renders
  `GetStorageUsage` counts/quota. The local backend's `/objects/...` URLs stay
  same-origin; S3/R2/MinIO are not exercised by the browser suite.
- **Settings**: language, appearance, account (`GetMe`), Web Push status/toggle/
  test, Hub origin/workspace facts, and passkey management through
  `ListPasskeys`/`BeginPasskeyRegistration`/`FinishPasskeyRegistration`/
  `DeletePasskey`. The login form also offers account-addressed
  `BeginPasskeyLogin`/`FinishPasskeyLogin` using the same device fingerprint as
  password login.
- **Type**: self-hosted Archivo (variable Latin) and IBM Plex Mono (400/500)
  woff2 files under `web/fonts/`, with OFL license files and `font-display: swap`.
  CJK falls back to system fonts.
- **PWA**: `manifest.webmanifest`, app-shell service worker, offline fallback,
  Web Push subscribe flow (`NotificationChannelService/CreateNotificationChannel`
  with `NOTIFICATION_CHANNEL_TYPE_WEB_PUSH`), and notification click routing.
- **Deep links**: `agentmesh://workspace/<ws>/task/<task>?approval=<id>`,
  `agentmesh://session/<id>`, `agentmesh://approval/<id>`, plus HTTPS equivalents
  such as `/workspace/<ws>/task/<task>?approval=<id>` and
  `/?workspace=<ws>&task=<task>`.

## Configuration

VAPID public key lookup order:

1. `window.__AGENT_MESH_VAPID_PUBLIC_KEY__` (injected by a deployment wrapper)
2. `GET ./config.json` → `{"vapidPublicKey":"..."}`

The checked-in `config.json` is empty, so the Alerts button reports that Web
Push is not configured instead of failing the app. In production the Hub
overlays `config.json` with `web.WithVAPIDPublicKey` and only the public key is
exposed.

The Hub signs pushes with its managed VAPID key:

```sh
# P-256 private key as base64 (raw scalar), hex, PEM, or
# {"vapid_private_key":"..."} JSON. The public key is derived and checked.
export AGENT_MESH_VAPID_PRIVATE_KEY="..."
export AGENT_MESH_VAPID_PUBLIC_KEY="..."   # optional; must match if set
# Local development only: generate an ephemeral pair when no key is configured.
export AGENT_MESH_VAPID_ALLOW_EPHEMERAL=true
```

A notification channel may still carry its own Vault secret for a dedicated
key; when it does not, the Hub-managed key is used. The browser client
deliberately never handles the private key.

## Browser E2E (Web Push / service worker)

`web/e2e/` is a self-contained Playwright project (its own `package.json`, no
build step for the app) that runs the real `sw.js` in Chromium. A tiny localhost
static server provides a secure context, and every Hub HTTP/SSE endpoint is
mocked, so the suite uses no network, no external push service, and no VAPID
private key.

```sh
cd web/e2e
npm ci
npx playwright install --with-deps chromium
npx playwright test
```

Covered: service-worker registration/activation and page control, notification
permission, synthetic push delivery through CDP
`ServiceWorker.deliverPushMessage`, notification title/body/tag/deep-link
mapping, `notificationclick` focus/navigate/openWindow behavior (including the
`/workspace/<id>/...` prefix), and `pushsubscriptionchange` re-subscribe
orchestration.

Not covered: encryption to a real push service or VAPID JWT signing — those run
in the Hub's Go `httptest` suite. The E2E server serves a fixed dummy P-256
public key and never holds a matching private key. CI runs the suite via
`.github/workflows/web-push-e2e.yml` when `web/**` changes.

A small `self.__agentMeshSW` seam in `sw.js` exposes the click/rotation handlers
because Chromium cannot construct a `NotificationEvent` inside a service
worker; the seam carries no data or secrets.

## Browser E2E (real Hub)

`web/e2e-real/` is a second, isolated Playwright project that runs the real PWA
against a real in-process Hub and PostgreSQL. Unlike `web/e2e/`, nothing is
mocked: the suite logs in through the password form, reads the seeded
workspace/board over ConnectRPC, and exercises the live SSE endpoint. The Go
harness in `tests/e2e/webui` owns the database and Hub lifecycle:

```sh
# Requires a disposable PostgreSQL 16 + pgvector server whose role can CREATE DATABASE.
cd web/e2e-real && npm ci && npx playwright install --with-deps chromium && cd ../..

AGENT_MESH_WEB_UI_E2E=1 \
DATABASE_URL='postgres://agent_mesh:agent_mesh@127.0.0.1:5432/agent_mesh_webui?sslmode=disable' \
go test -count=1 ./tests/e2e/webui/... -v -timeout 12m
```

Covered: wrong-password rejection; real password login; workspace discovery;
shell navigation across every view; the 5-column board; task create, edit,
drag/drop (between and within columns), archive/restore, hard-reload
persistence, tag add/remove/inline create, classifier suggestion acceptance, tag
manager create/archive, dependency add/remove, a real WIP override retry, and a
task run that lands in the queued dispatch state (all through the real
`TaskBoardService`/`TaggingService`/`TaskGraphService`); tag rows and
server-side tag filtering; a pending approval from PostgreSQL resolved through
`ApprovalService`; the sessions browser listing real `ListSessions` rows and
opening a live transcript; the multi-turn composer on a real `waiting_input`
session (text follow-up, image attachment upload/send/persistence, role-aware
SSE rendering, busy-state rejection exposed to the user, and `CloseSession`);
status filters; settings theme/language persistence;
the command palette; the mobile 390px shell; the session view against the real
SSE endpoint (including its 404 handling); sign-out and access-token refresh on
reload.

Not covered: running agent sessions or streaming model output — that needs a
live Node and remains in [`tests/e2e/real/`](../../tests/e2e/real/README.md).
CI runs this suite from `.github/workflows/web-real-e2e.yml` on pull requests
touching `web/**` or the workflow itself.

## Transport notes

- Browser `EventSource` cannot attach a `Bearer` header, which the Hub's HTTP
  stream authenticator requires. `sse.js` therefore implements the same SSE
  framing over `fetch()` + `ReadableStream`, sends `Authorization` and
  `X-Workspace-Id`, and resumes with `Last-Event-ID` (and `last_event_id`).
- ConnectRPC JSON uses lowerCamelCase field names (`accessToken`,
  `argumentsSnapshotJson`, `channelType`, …). SSE payloads come from
  `protojson` with `UseProtoNames: true`, so the session viewer reads snake_case
  names from stream payloads.
- Tokens are never written to logs, URLs, or DOM text. They live in
  `localStorage`; use Sign out on shared devices.

## Wiring

`web/embed.go` exports:

```go
//go:embed index.html app.js api.js board.js board-drag.js board-render.js chrome.js commands.js deeplink.js dialog-kit.js dom.js inbox.js mesh.js palette.js pwa.js session.js session-format.js session-history.js sessions.js settings.js sse.js tag-manager.js task-actions.js task-api.js task-deps.js task-dialogs.js task-inspector.js task-tags.js theme-init.js theme.js views.js styles.css sw.js manifest.webmanifest icon.svg config.json i18n/index.js i18n/en.js i18n/zh-CN.js checkpoints.js file-dialogs.js file-transfer.js file-upload.js files.js passkey.js fonts/archivo-latin-var.woff2 fonts/ibm-plex-mono-latin-400.woff2 fonts/ibm-plex-mono-latin-500.woff2 fonts/OFL-Archivo.txt fonts/OFL-IBMPlexMono.txt
var Assets embed.FS

func Handler() http.Handler // embedded app shell + SPA fallback
func WithVAPIDPublicKey(base fs.FS, key string) fs.FS // runtime config.json overlay
```

The gateway takes an injected `fs.FS` (`ServerDeps.WebFS`). Wave 4 consolidation
wires `web.Assets` into `cmd/agent-hub`; this package deliberately does not edit
anything outside `web/`.

## Internationalization

The client ships two locales — `en` (default) and `zh-CN` — as flat-key ES
module catalogs:

- `web/i18n/index.js` — runtime (`t`, `tn`, `getLocale`, `getLocaleChoice`,
  `setLocale`, `setLocaleChoice`, `onLocaleChange`, `formatDate`,
  `formatRelativeTime`, `formatNumber`, `hasKey`). Choice resolution is
  `localStorage["agentmesh.locale.pref"]` (`system` follows the browser) →
  `localStorage["agentmesh.locale"]` (legacy explicit choice) →
  `navigator.languages`/`navigator.language` (`zh*` → `zh-CN`, `en*` → `en`) →
  `en`. `resolveLocale()` takes injected `storage`/`languages` so it is
  unit-tested without a browser.
- `web/i18n/en.js`, `web/i18n/zh-CN.js` — identical key sets, verified by
  `node --test web/i18n/catalog_test.mjs`. Missing keys fall back to English and
  then to the key itself, warning once per key.

Static HTML carries `data-i18n="key"` (textContent) and
`data-i18n-attr="attr:key;attr:key"` (attributes). The runtime applies them on
boot and after every locale switch, and keeps `<html lang>`, `document.title`
(via `<html data-doc-title>`), and the `meta description` in sync. Dynamic
views read copy through `t()`/`tn()` and re-render in place on switch; the page
is never reloaded.

Server error text is never translated blindly. `describeError` maps Connect
codes plus a small allowlist of known Hub messages to catalog keys and otherwise
shows the server message verbatim.

The language control lives in **Settings → Language** and as a compact
`<select>` in the context bar (plus `#login-locale-select` on the login panel);
all three accept `System`, `中文`, and `English`. The service worker is a module
worker: it imports the same catalogs, so notification fallback copy is not
duplicated. A service worker cannot read `localStorage`, so its locale follows
`navigator.language`.

`web/i18n/package.json` only marks the directory as ESM so Node can import the
catalogs in tests; it is not embedded (the `go:embed` list is explicit) and is
not servable (`web.Handler` only exposes `.js` modules under `i18n/`).

Browser tests select elements by `data-testid` and pin the locale before app
scripts run (`page.addInitScript`), so renaming copy never breaks them.
Intentionally untranslated: the `Agent Mesh` brand, tag/workspace/task names and
other server data, enum values the catalogs do not know, console/log output, and
the Web Push channel name registered with the Hub (`Web Push (<platform>)`).
