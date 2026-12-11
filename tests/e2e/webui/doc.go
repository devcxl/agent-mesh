// Package webui runs the real Agent Mesh PWA in Chromium against an in-process
// Hub backed by PostgreSQL.
//
// Unlike web/e2e (Web Push with mocked Hub routes) this suite mounts the real
// embedded web assets at "/" and drives the real ConnectRPC, SSE, and auth
// endpoints through internal/testhub. It is opt-in: it skips unless
// AGENT_MESH_WEB_UI_E2E=1 and DATABASE_URL point at a disposable PostgreSQL
// server with pgvector (the role must be allowed to CREATE DATABASE).
package webui
