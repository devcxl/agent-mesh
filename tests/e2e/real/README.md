# Real-binary E2E (opt-in)

This suite proves that the **built** `agent-hub`, `agent-node`, and `agent-cli`
can finish one task end to end. Unlike `tests/e2e/control_plane_test.go`, the
Hub and Node are real child processes; the test does not link `internal/testhub`
or call Node internals. The only local stub is the OpenAI-compatible model
endpoint required by the task.

Tracked by [#86](https://github.com/devcxl/agent-mesh/issues/86) and the
"P2 发布验收缺少真实执行链路" gap in
[`docs/dev/architecture/project-gap-analysis.md`](../../../docs/dev/architecture/project-gap-analysis.md).

## What runs

1. Creates a disposable PostgreSQL database on the server in `DATABASE_URL`
   (the role must be allowed to `CREATE DATABASE`), runs goose migrations from
   `sql/migrations` to the current version, and provisions the
   `agent_mesh_app` `NOSUPERUSER NOBYPASSRLS` role plus the grants documented in
   [`docs/ops/self-hosting.md`](../../../docs/ops/self-hosting.md).
2. Builds `agent-hub`, `agent-node`, and `agent-cli` from the current tree into
   a temporary directory with `go build`.
3. Starts a local OpenAI-compatible HTTP stub that streams a deterministic
   assistant reply and rejects requests without the expected user prompt.
4. Starts the real Hub on ephemeral loopback ports with throwaway JWT/KEK keys
   and the app role, then uses the real CLI to bootstrap the owner/workspace,
   log in, issue an enrollment token, join a device, and register a temporary
   Git worktree.
5. Creates a task and session through the real TaskBoard RPC, pushes one user
   message through the real HubControl RPC, and runs the real Node. The Node
   acquires the worktree lease, calls the Hub LLM gateway, persists the reply,
   finishes the session, and exits.
6. Asserts that:
   - the final assistant message is persisted exactly once;
   - the session reaches `completed`;
   - the worktree lease is released;
   - the temporary Git worktree is unchanged (no tool ran);
   - starting the Node again on the completed session fails without adding a
     message or block;
   - the Hub exits `0` on `SIGINT`.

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

## Test-only Hub switches

The real Node runs on loopback, so it cannot own the `10.66.x` WireGuard address
that device JWTs are normally bound to. The test sets:

- `AGENT_MESH_ALLOW_LOOPBACK_DEVICE_AUTH=1` — accepts device tokens from
  loopback while still enforcing token status, token version, device
  revocation, and `device_workspaces` grants. **Never enable this on a
  reachable Hub.**
- `AGENT_MESH_WG_ENABLED` remains false, so the Hub does not touch WireGuard,
  nftables, or conntrack during enrollment.

The Node's control-plane transport enables cleartext HTTP/2 (h2c) so bidi
`StreamChat` works over the Hub's unencrypted internal plane.

## Not covered

- A real kernel WireGuard dataplane or nftables ACLs (out of scope here; the
  test only proves enrollment and the control/LLM/tool path over loopback).
- Killing the Node mid-turn and resuming the same turn. The restart assertion
  covers a retry after the session is already `completed`; mid-turn crash
  recovery is tracked separately.
- macOS/Windows desktop interaction and packaged Desktop artifacts.
- Approval/UI flows; the prompt is no-tool and completes in one LLM round.
