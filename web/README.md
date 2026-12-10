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

- **Auth**: `POST /auth.v1.AuthService/LoginLocal` with Connect-JSON
  (`{"email","password"}`), token storage in `localStorage`, and single-flight
  refresh through `/auth.v1.AuthService/RefreshToken` on any `401`.
- **Approval inbox**: `ListPendingApprovals` with no workspace filter aggregates
  across readable workspaces; selecting a workspace sends `X-Workspace-Id`.
  Approve / modify-and-approve / reject call `ResolveApproval` with a fresh
  `idempotency_key` from `crypto.randomUUID()`. Modified arguments are parsed and
  validated as a JSON object before submission.
- **Board**: `GetBoard`, `ListTasks`, and `ListTaskEvents` rendered read-only.
- **Live session**: server-sent events from
  `GET /v1/streams/sessions/{session_id}` (the actual gateway route), with
  `Last-Event-ID` resume and capped exponential reconnect. Text, thinking, tool
  calls, and tool results are rendered without HTML injection.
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
//go:embed index.html app.js ... config.json
var Assets embed.FS

func Handler() http.Handler // embedded app shell + SPA fallback
func WithVAPIDPublicKey(base fs.FS, key string) fs.FS // runtime config.json overlay
```

The gateway takes an injected `fs.FS` (`ServerDeps.WebFS`). Wave 4 consolidation
wires `web.Assets` into `cmd/agent-hub`; this package deliberately does not edit
anything outside `web/`.
