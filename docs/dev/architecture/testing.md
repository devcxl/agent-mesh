# Testing strategy

This repository uses four layers. Each layer answers a different question; do
not use a cheaper layer to claim a stronger guarantee.

| Layer | What it proves | Where | Default CI |
| --- | --- | --- | --- |
| Unit + package tests | Functions and services obey their contracts in isolation | `internal/**/*_test.go`, `cmd/agent-desktop/**/*_test.go` | yes |
| Headless desktop UI tests | Views/state transitions work without a window | `cmd/agent-desktop/internal/desktop/views/*_test.go`, `ui.Tester` | yes |
| Real-binary E2E | Hub/node/CLI work against PostgreSQL + pgvector | `tests/e2e/real/` (`scripts/real-e2e-local.sh`) | opt-in / nightly |
| Packaged desktop release smoke | The **downloaded release artifact** accepts typed credentials and logs in | `scripts/desktop-release-smoke.sh` | opt-in / release PR |

## Real-binary E2E

`tests/e2e/real` builds the real Hub, node and CLI, provisions a fresh database
with goose migrations, and exercises the public ConnectRPC/SSE contracts. Run it
with:

```bash
scripts/real-e2e-local.sh                     # starts pgvector via Docker
DATABASE_URL=... scripts/real-e2e-local.sh    # use an existing database
```

This layer is not a UI test: it never launches `agent-desktop`.

## Packaged desktop release smoke

The release workflow uploads installers/binaries, but a successful build does
not prove that the packaged app can log in. `scripts/desktop-release-smoke.sh`
closes that gap:

1. creates a disposable PostgreSQL/pgvector database and applies
   `sql/migrations`;
2. bootstraps a known owner/workspace with `agent-hub bootstrap`;
3. downloads the desktop tarball **from the release** and verifies
   `SHA256SUMS`;
4. starts the release `agent-hub` and the unpacked `agent-desktop` under Xvfb;
5. types the owner email and password into the real form with
   `xdotool search --name "Agent Mesh"` + keyboard events;
6. asserts that `auth_refresh_tokens` gained a row for that owner (the Hub
   received `LoginLocal`), that the login screen is gone, and that the process
   and window survive a bounded wait;
7. writes screenshots, window list, redacted logs and DB evidence to the
   artifact directory.

```bash
export SMOKE_PG_URL='postgres://agent_mesh:agent_mesh@127.0.0.1:5432/postgres?sslmode=disable'
export GH_TOKEN="$(gh auth token)"   # draft release asset access
RELEASE_TAG=v0.0.1-beta.5 scripts/desktop-release-smoke.sh
```

`SMOKE_HUB_FROM_SOURCE=1` builds the Hub from the current checkout while still
using the release desktop tarball; the default downloads both release assets so
the artifact under test is exactly what users get.

### Automation notes (observed on v0.0.1-beta.5)

- Bare Xvfb has no window manager. `xdotool windowactivate` fails with
  `_NET_ACTIVE_WINDOW` unsupported; the script uses `windowfocus --sync`
  (XSetInputFocus) and verifies the focused window name.
- Tab order from a freshly focused login window is email → password → primary
  button. `Return` inside the password field is a no-op in beta.5, so the
  script presses it once (for future artifacts), then tabs to the focused
  “登录” button and presses `Return`. This is still the UI's own activation
  path, not a direct RPC call.
- Success is detected from the database, not from pixels alone. The login
  button's solid blue rectangle is only used to reject “request succeeded but
  the login screen is still visible”.
- Logs are redacted before upload; the generated owner password, JWT key and
  vault KEK are never printed.

### Limits

- Linux/Xvfb only. Windows and macOS packaging, signing/notarization, native
  credential stores and window focus behavior still require manual acceptance.
- The disposable database is driven by an admin role, so this smoke does not
  prove RLS/app-role privileges; `tests/e2e/real` does.
- The smoke pins a release tag. It does not test the current branch's desktop
  code unless a new release artifact is built and tagged.
- Screenshot-based state checks assume the default theme's primary button
  color; a theme change fails closed (reported as “login screen still visible”)
  rather than silently passing.

CI entry point: `.github/workflows/desktop-release-smoke.yml`. It is
`workflow_dispatch`-only: draft-release assets require a token with push
access, and a read-only `GITHUB_TOKEN` gets 404 before the smoke starts
(verified on PR #110). The job requests `contents: write` solely to download
the draft, so it is deliberately not a `pull_request` gate. Run it against a
branch after a draft exists:

```bash
gh workflow run desktop-release-smoke.yml --ref <branch> -f version=v0.0.1-beta.6
```

`version` is the current input; `release_tag` remains as a deprecated alias for
older runbooks. Either way the tag selects the release whose artifacts are
downloaded, so the smoke can target any draft or published release.

The job runs on `ubuntu-latest` with the pgvector service, Xvfb, xdotool, GTK
runtime and Go, then uploads the artifact directory.
