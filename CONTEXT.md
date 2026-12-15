# Agent-Mesh Context

This glossary records the shared product vocabulary used in code, issues, and
documentation. Only settled terms are listed.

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
