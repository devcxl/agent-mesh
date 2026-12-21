# Agent-Mesh Context

This glossary records the shared product vocabulary used in code, issues, and
documentation. Only settled terms are listed.

## Infrastructure and identity

| Term | Meaning |
| --- | --- |
| **Hub** | The central control plane that owns accounts, workspaces, tasks, sessions, approvals, devices, and worktree records. Clients and nodes report to the Hub; they do not write its database directly. |
| **User / Workspace** | A User is a human account. A Workspace is an isolated project boundary that owns tasks, boards, sessions, members, worktrees, and settings. A user can belong to multiple workspaces. |
| **Device** | A machine or client identity enrolled into Agent-Mesh. A device receives mesh connectivity and a device credential, and devices are granted access to workspaces. |
| **Enrollment Token** | A single-use, time-limited credential that authorizes joining a new Device to the Hub, optionally bound to specific workspaces and an ACL role. |
| **Node Runtime (`agent-node`)** | The executable installed on a Device that executes Hub-assigned sessions: it runs the agent runtime, calls the Hub, leases a Worktree, and invokes tools inside the local sandbox. It is a separate binary from `agent-cli`. |
| **Daemon** | A resident mode of the Node Runtime that keeps polling the Hub for queued work on its Device and executes multiple sessions concurrently up to a configured limit. |
| **Worktree** | A local Git checkout (or linked worktree) registered on a Device and bound to a Workspace. Sessions execute against a Worktree under a lease. |
| **Setup** | The one-command onboarding flow for a Node Runtime (`agent-node setup`): authenticates or consumes an Enrollment Token, joins the Device, prepares connectivity, registers Worktree(s), writes local configuration and credentials, and starts the runtime when requested. |
| **CLI (`agent-cli`)** | The Hub-management command-line client for login, workspaces, members, Enrollment Tokens, devices, and worktree records. It does not run or supervise a Node Runtime. |
| **Dual plane** | The Hub exposes a public ConnectRPC/HTTP plane (user and desktop clients, including read-only catalog) and an internal WireGuard plane (node execution RPCs). Both share handlers; auth and network reachability differ. |
| **Flight console** | The shared Web/PWA and MyGo desktop information architecture: left rail navigation, context bar, mesh rail, inspector drawer, and command palette. |

## Work and execution

| Term | Meaning |
| --- | --- |
| **Session** | One agent execution bound to a Device and Worktree (and optionally a Task). It moves through queued/active/waiting states and records messages, blocks, checkpoints, and usage. |
| **Task** | A unit of work on a Board column, owned by a Workspace. Tasks carry tags, dependencies, review state, and at most one open Session. |
| **Board** | The per-workspace kanban view of Tasks: columns (with WIP limits), positions, automation rules, and task events. |
| **Task graph** | A Task's dependency DAG, subtask tree, and start-gate eligibility. Code and RPCs use the single term `TaskGraph` / `taskgraph`. |
| **Agent** | A configured agent profile (model, system prompt, tools, approval policy) that a Session runs as. Workspace agents are editable; global agents are read-only. |
| **Delegation (A2A)** | A cross-device/cross-agent handoff tracked by the Hub with a signed ticket, budget and concurrency limits, and parent/child Session links. |
| **Lease / Fencing token** | A Worktree or Session execution claim held by one Device; every heartbeat and mutation carries a fencing token so a stale owner cannot write. |
| **Checkpoint** | A conversation branch anchor (and, in dev-only builds, a worktree snapshot) used to restore a Session. Default builds restore conversation history only. |
| **Approval** | A request to execute a tool (local or builtin) that requires user/device review. Approvals are grouped in batches and resolved approve/modify/reject. |
| **Approval execution claim** | The Hub-authoritative record that grants one Device the right to execute an approved tool call, with statuses `authorized`/`claimed`/`completed`. Pre-cutover approvals without a claim fail closed. |
| **Builtin tool** | A Hub-executed control-plane tool (task, agent, memory, session operations) exposed through `tool.v1.BuiltinToolService`; distinct from node-local tools in `internal/node/toolhost`. |
| **Tagging** | Automatic and manual task classification: classifier policies, suggestion review, vocabulary tags, and a durable classification queue. |

## Hub data and services

| Term | Meaning |
| --- | --- |
| **Model catalog** | Providers and models available to Sessions, scoped globally or per workspace. Code package: `internal/hub/modelcatalog` (providers/models); builtin tool definitions live in `internal/hub/builtin/toolcatalog.go`. |
| **Vault** | Encrypted secret storage with workspace or global scope; secrets are write-only over RPC and decrypted only inside the Hub. |
| **Notification channel** | A configured delivery target (webhook, SMTP, ntfy, Bark, Web Push, IM adapters) plus durable delivery history. Owned by `internal/hub/notification` and exposed through `notification.v1.NotificationService` (`CreateChannel`, `ListChannels`, `DeleteChannel`, `TestChannel`, `ListDeliveries`). |
| **Memory** | Long-term extracted knowledge with trust levels, supersede chains, and hybrid vector + trigram retrieval. |
| **Audit event** | Durable append-only record of workspace mutations and approval decisions surfaced in the admin console. |
| **Idempotency key** | Client-supplied key stored in `hub_idempotency_keys` (or `global_idempotency_keys`) so mutating RPCs replay the first response; max 160 characters, 24h TTL. |
| **Scope** | `db.Scope` (user/device + workspace) injected into PostgreSQL transactions for RLS; derived from the auth Principal via `auth.ScopeFromContext` or attached in tests via `auth.WithScope`. |

## Code map conventions

| Area | Package / path |
| --- | --- |
| Hub control plane services | `internal/hub/{auth,approval,builtin,delegation,gateway,llmgw,memory,modelcatalog,notification,storage,tagging,taskboard,vault,wgrelay,wss,webui,...}` |
| Task board / dependency graph / A2A delegation | `internal/hub/taskboard` (board + task graph) and `internal/hub/delegation` |
| Node runtime | `internal/node/{runtime,sandbox,toolhost,policy,lease,gitops,wgclient,a2a,worktreerestore}` |
| Shared helpers | `internal/protocol` (wire payloads, redaction, money), `internal/hub/connectx` (RPC parsing, hashing, pagination, error mapping) |
| Desktop client | `cmd/agent-desktop/internal/desktop/{app,views,hubclient,...}` (separate Go module, build with `GOWORK=off`) |
| Web client | `web/` (vanilla ES modules, embedded into `agent-hub`) |

Historical plan labels such as "Wave N" or "Phase A/B" in older issues and PRs
refer to the MVP delivery plan in `docs/architecture/roadmap.md`; new code and
comments should describe the domain instead of those labels.
