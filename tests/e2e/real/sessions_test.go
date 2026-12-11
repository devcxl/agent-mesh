package real_e2e

import (
	"context"
	"net/http"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
)

// testSessionListing proves the public HTTPS plane can serve the client session
// browser: an owner token lists its own workspace's session with the task,
// title, status and budget fields, and never sees another workspace's session.
func testSessionListing(t *testing.T, f *e2eFixture) {
	taskID, sessionID := f.newSession(t, "Session listing task", "public-plane ListSessions coverage")

	// A second workspace the owner is deliberately not a member of.
	otherWS, otherSessionID := seedForeignWorkspaceSession(t, f)

	public := newClients(f.publicURL, f.ownerCfg.AccessToken, f.boot.WorkspaceID)
	list, err := public.hub.ListSessions(context.Background(), connect.NewRequest(&hubv1.ListSessionsRequest{
		WorkspaceId: f.boot.WorkspaceID,
		TaskId:      taskID,
		Limit:       50,
	}))
	if err != nil {
		t.Fatalf("ListSessions over public plane: %v", err)
	}
	if list.Msg.GetTotalCount() != 1 {
		t.Fatalf("total_count = %d, want 1", list.Msg.GetTotalCount())
	}
	summaries := list.Msg.GetSessions()
	if len(summaries) != 1 {
		t.Fatalf("ListSessions returned %d sessions, want 1", len(summaries))
	}
	s := summaries[0]
	if s.GetId() != sessionID {
		t.Fatalf("session id = %q, want %s", s.GetId(), sessionID)
	}
	if s.GetTaskId() != taskID {
		t.Fatalf("task_id = %q, want %s", s.GetTaskId(), taskID)
	}
	if s.GetTitle() != "Session listing task" {
		t.Fatalf("title = %q", s.GetTitle())
	}
	if s.GetStatus() != hubv1.SessionStatus_SESSION_STATUS_ACTIVE {
		t.Fatalf("status = %s, want active", s.GetStatus())
	}
	if s.GetMaxBudgetUsd() == "" || s.GetSpentUsd() == "" || s.GetReservedBudgetUsd() == "" {
		t.Fatalf("budget fields empty: max=%q spent=%q reserved=%q",
			s.GetMaxBudgetUsd(), s.GetSpentUsd(), s.GetReservedBudgetUsd())
	}
	if s.GetCreatedAt() == nil || s.GetUpdatedAt() == nil {
		t.Fatal("session timestamps are nil")
	}

	// The foreign session must not leak into the owner's workspace listing.
	all, err := public.hub.ListSessions(context.Background(), connect.NewRequest(&hubv1.ListSessionsRequest{
		WorkspaceId: f.boot.WorkspaceID,
		Limit:       200,
	}))
	if err != nil {
		t.Fatalf("ListSessions all: %v", err)
	}
	for _, row := range all.Msg.GetSessions() {
		if row.GetId() == otherSessionID {
			t.Fatal("another workspace's session leaked into the listing")
		}
		if row.GetWorkspaceId() != f.boot.WorkspaceID {
			t.Fatalf("session %s has workspace %s, want %s", row.GetId(), row.GetWorkspaceId(), f.boot.WorkspaceID)
		}
	}

	// Asking for the foreign workspace without a membership/scope match is denied
	// before any rows are read. Send no X-Workspace-Id so the body value is what
	// the auth interceptor checks.
	httpClient := &http.Client{Timeout: 60 * time.Second}
	unscoped := hubv1connect.NewHubControlServiceClient(httpClient, f.publicURL,
		connect.WithInterceptors(bearerHeaders{token: f.ownerCfg.AccessToken}))
	if _, err := unscoped.ListSessions(context.Background(), connect.NewRequest(&hubv1.ListSessionsRequest{
		WorkspaceId: otherWS.String(),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("foreign workspace error = %v, want PermissionDenied", err)
	}
}

// seedForeignWorkspaceSession inserts a workspace, agent and session the E2E
// owner cannot access. The disposable database is torn down with the fixture.
func seedForeignWorkspaceSession(t *testing.T, f *e2eFixture) (uuid.UUID, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	workspaceID := uuid.New()
	agentID := uuid.New()
	sessionID := uuid.New()

	if _, err := f.h.adminPool.Exec(ctx, `
		INSERT INTO workspaces (id, name, owner_user_id, workspace_mode)
		VALUES ($1, $2, $3, 'team')`,
		workspaceID, "real-e2e-foreign-"+workspaceID.String()[:8], f.boot.UserID,
	); err != nil {
		t.Fatalf("seed foreign workspace: %v", err)
	}
	if _, err := f.h.adminPool.Exec(ctx, `
		INSERT INTO agents (id, workspace_id, name, model_id, is_default)
		VALUES ($1, $2, 'real-e2e-foreign-agent', $3, true)`,
		agentID, workspaceID, f.modelID,
	); err != nil {
		t.Fatalf("seed foreign agent: %v", err)
	}
	if _, err := f.h.adminPool.Exec(ctx, `
		INSERT INTO sessions (id, workspace_id, agent_id, title, status)
		VALUES ($1, $2, $3, 'Foreign session', 'active')`,
		sessionID, workspaceID, agentID,
	); err != nil {
		t.Fatalf("seed foreign session: %v", err)
	}
	return workspaceID, sessionID.String()
}
