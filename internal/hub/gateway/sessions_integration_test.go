package gateway

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
)

type listSessionsFixtures struct {
	userID    uuid.UUID
	otherUser uuid.UUID
	workspace uuid.UUID
	otherWS   uuid.UUID
	agentID   uuid.UUID
	otherAgt  uuid.UUID
	taskA     uuid.UUID
	taskB     uuid.UUID
	otherTask uuid.UUID
	s1        uuid.UUID // taskA, active, oldest
	s2        uuid.UUID // taskB, completed, child of s1
	s3        uuid.UUID // no task, active, newest
	s4        uuid.UUID // taskA, archived
	s5        uuid.UUID // other workspace
}

// seedListSessionsFixtures creates four sessions in one workspace (varying
// task/status/created_at) and one session in a second workspace. Timestamps are
// fixed so ordering and pagination assertions are deterministic.
func seedListSessionsFixtures(t *testing.T, sysPool *pgxpool.Pool) listSessionsFixtures {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	f := listSessionsFixtures{
		userID:    uuid.New(),
		otherUser: uuid.New(),
		workspace: uuid.New(),
		otherWS:   uuid.New(),
		agentID:   uuid.New(),
		otherAgt:  uuid.New(),
		taskA:     uuid.New(),
		taskB:     uuid.New(),
		otherTask: uuid.New(),
		s1:        uuid.New(),
		s2:        uuid.New(),
		s3:        uuid.New(),
		s4:        uuid.New(),
		s5:        uuid.New(),
	}
	provID := uuid.New()
	modelID := uuid.New()
	boardID := uuid.New()
	columnID := uuid.New()
	otherBoardID := uuid.New()
	otherColumnID := uuid.New()
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)

	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO users (id, email, display_name, system_role) VALUES
				($1, $3, 'List Sessions Alice', 'owner'),
				($2, $4, 'List Sessions Bob', 'owner')`,
			f.userID, f.otherUser,
			"list-sessions-alice-"+f.userID.String()+"@example.invalid",
			"list-sessions-bob-"+f.otherUser.String()+"@example.invalid",
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspaces (id, name, owner_user_id, workspace_mode) VALUES
				($1, 'list-sessions-ws', $3, 'team'),
				($2, 'list-sessions-other', $4, 'team')`,
			f.workspace, f.otherWS, f.userID, f.otherUser,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspace_members (workspace_id, user_id, role) VALUES
				($1, $3, 'owner'),
				($2, $4, 'owner')`,
			f.workspace, f.otherWS, f.userID, f.otherUser,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO model_providers (id, name, provider_type, base_url) VALUES
				($1, $2, 'openai_compatible', 'https://example.invalid')`,
			provID, "list-sessions-"+provID.String(),
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO models (id, provider_id, model_code, display_name, context_window, max_output_tokens) VALUES
				($1, $2, 'list-sessions-m1', 'M1', 8192, 2048)`,
			modelID, provID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO agents (id, workspace_id, name, model_id, is_default) VALUES
				($1, $3, 'list-sessions-agent', $5, true),
				($2, $4, 'list-sessions-other-agent', $5, true)`,
			f.agentID, f.otherAgt, f.workspace, f.otherWS, modelID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO task_boards (id, workspace_id, name) VALUES
				($1, $3, 'list-sessions-board'),
				($2, $4, 'list-sessions-other-board')`,
			boardID, otherBoardID, f.workspace, f.otherWS,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO task_columns (id, board_id, workspace_id, name, category, position, is_default) VALUES
				($1, $3, $5, 'Ready', 'ready', 1000, true),
				($2, $4, $6, 'Ready', 'ready', 1000, true)`,
			columnID, otherColumnID, boardID, otherBoardID, f.workspace, f.otherWS,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO tasks (id, board_id, workspace_id, column_id, title, priority, position) VALUES
				($1, $4, $6, $7, 'Task A', 'P1', 1000),
				($2, $4, $6, $7, 'Task B', 'P2', 2000),
				($3, $5, $8, $9, 'Other Task', 'P2', 1000)`,
			f.taskA, f.taskB, f.otherTask,
			boardID, otherBoardID, f.workspace, columnID, f.otherWS, otherColumnID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO sessions (
				id, workspace_id, agent_id, parent_session_id, task_id, title,
				max_budget_usd, spent_usd, reserved_budget_usd, status,
				session_depth, call_chain, created_at, updated_at
			) VALUES
				($1, $6, $7, NULL, $8, 'Alpha', 5.000000, 1.250000, 0.500000, 'active', 0, '{}', $12, $12),
				($2, $6, $7, $1, $9, 'Beta', 10.000000, 0.000000, 0.000000, 'completed', 1, ARRAY[$1]::uuid[], $13, $13),
				($3, $6, $7, NULL, NULL, 'Gamma', 2.000000, 0.000000, 0.000000, 'active', 0, '{}', $14, $14),
				($4, $6, $7, NULL, $8, 'Delta', 1.000000, 0.000000, 0.000000, 'archived', 0, '{}', $11, $11),
				($5, $10, $15, NULL, $16, 'Other Tenant', 3.000000, 0.000000, 0.000000, 'active', 0, '{}', $14, $14)`,
			f.s1, f.s2, f.s3, f.s4, f.s5,
			f.workspace, f.agentID, f.taskA, f.taskB,
			f.otherWS, base, base.Add(1*time.Second), base.Add(2*time.Second), base.Add(3*time.Second),
			f.otherAgt, f.otherTask,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO messages (session_id, role, status) VALUES
				($1, 'user', 'completed'),
				($1, 'assistant', 'completed'),
				($2, 'user', 'completed')`,
			f.s1, f.s2,
		); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed list sessions fixtures: %v", err)
	}

	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM workspaces WHERE id = ANY($1)`, []uuid.UUID{f.workspace, f.otherWS})
			_, _ = tx.Exec(ctx, `DELETE FROM models WHERE id = $1`, modelID)
			_, _ = tx.Exec(ctx, `DELETE FROM model_providers WHERE id = $1`, provID)
			_, _ = tx.Exec(ctx, `DELETE FROM users WHERE id = ANY($1)`, []uuid.UUID{f.userID, f.otherUser})
			return nil
		})
	})
	return f
}

func TestListSessionsIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedListSessionsFixtures(t, sysPool)
	ctx := context.Background()

	scope := db.Scope{UserID: &f.userID, WorkspaceID: &f.workspace}
	client := startHubControlClient(t, appPool, scope)

	// Default page: deterministic created_at DESC, id DESC, workspace-scoped.
	page1, err := client.ListSessions(ctx, connect.NewRequest(&hubv1.ListSessionsRequest{
		WorkspaceId: f.workspace.String(),
		Limit:       2,
	}))
	if err != nil {
		t.Fatalf("ListSessions page 1: %v", err)
	}
	if got := page1.Msg.GetTotalCount(); got != 4 {
		t.Fatalf("total_count = %d, want 4", got)
	}
	if got := sessionIDs(page1.Msg.GetSessions()); !equalIDs(got, []uuid.UUID{f.s3, f.s2}) {
		t.Fatalf("page 1 ids = %v, want [%s %s]", got, f.s3, f.s2)
	}

	// Second page continues without overlap.
	page2, err := client.ListSessions(ctx, connect.NewRequest(&hubv1.ListSessionsRequest{
		WorkspaceId: f.workspace.String(),
		Limit:       2,
		Offset:      2,
	}))
	if err != nil {
		t.Fatalf("ListSessions page 2: %v", err)
	}
	if got := sessionIDs(page2.Msg.GetSessions()); !equalIDs(got, []uuid.UUID{f.s1, f.s4}) {
		t.Fatalf("page 2 ids = %v, want [%s %s]", got, f.s1, f.s4)
	}

	// The summary projection carries task/title/status/budget/count fields.
	alpha := findSession(t, page2.Msg.GetSessions(), f.s1)
	if alpha.GetTaskId() != f.taskA.String() || alpha.GetTitle() != "Alpha" {
		t.Fatalf("alpha task/title = %q/%q", alpha.GetTaskId(), alpha.GetTitle())
	}
	if alpha.GetStatus() != hubv1.SessionStatus_SESSION_STATUS_ACTIVE {
		t.Fatalf("alpha status = %s", alpha.GetStatus())
	}
	if alpha.GetSpentUsd() != "1.250000" || alpha.GetMaxBudgetUsd() != "5.000000" || alpha.GetReservedBudgetUsd() != "0.500000" {
		t.Fatalf("alpha budget = spent %q max %q reserved %q", alpha.GetSpentUsd(), alpha.GetMaxBudgetUsd(), alpha.GetReservedBudgetUsd())
	}
	if alpha.GetMessageCount() != 2 {
		t.Fatalf("alpha message_count = %d, want 2", alpha.GetMessageCount())
	}
	if alpha.GetCreatedAt() == nil || alpha.GetUpdatedAt() == nil {
		t.Fatal("alpha timestamps are nil")
	}
	beta := findSession(t, page1.Msg.GetSessions(), f.s2)
	if beta.GetParentSessionId() != f.s1.String() {
		t.Fatalf("beta parent = %q, want %s", beta.GetParentSessionId(), f.s1)
	}
	if got := beta.GetCallChain(); len(got) != 1 || got[0] != f.s1.String() {
		t.Fatalf("beta call_chain = %v, want [%s]", got, f.s1)
	}

	// Filters compose: task A has Alpha (active) and Delta (archived).
	byTask, err := client.ListSessions(ctx, connect.NewRequest(&hubv1.ListSessionsRequest{
		WorkspaceId: f.workspace.String(),
		TaskId:      f.taskA.String(),
		Limit:       50,
	}))
	if err != nil {
		t.Fatalf("ListSessions by task: %v", err)
	}
	if got := sessionIDs(byTask.Msg.GetSessions()); !equalIDs(got, []uuid.UUID{f.s1, f.s4}) {
		t.Fatalf("task filter ids = %v, want [%s %s]", got, f.s1, f.s4)
	}
	if byTask.Msg.GetTotalCount() != 2 {
		t.Fatalf("task filter total = %d, want 2", byTask.Msg.GetTotalCount())
	}

	activeTaskA, err := client.ListSessions(ctx, connect.NewRequest(&hubv1.ListSessionsRequest{
		WorkspaceId: f.workspace.String(),
		TaskId:      f.taskA.String(),
		Status:      hubv1.SessionStatus_SESSION_STATUS_ACTIVE,
	}))
	if err != nil {
		t.Fatalf("ListSessions by task+status: %v", err)
	}
	if got := sessionIDs(activeTaskA.Msg.GetSessions()); !equalIDs(got, []uuid.UUID{f.s1}) {
		t.Fatalf("task+status ids = %v, want [%s]", got, f.s1)
	}

	active, err := client.ListSessions(ctx, connect.NewRequest(&hubv1.ListSessionsRequest{
		WorkspaceId: f.workspace.String(),
		Status:      hubv1.SessionStatus_SESSION_STATUS_ACTIVE,
	}))
	if err != nil {
		t.Fatalf("ListSessions by status: %v", err)
	}
	if got := sessionIDs(active.Msg.GetSessions()); !equalIDs(got, []uuid.UUID{f.s3, f.s1}) {
		t.Fatalf("status filter ids = %v, want [%s %s]", got, f.s3, f.s1)
	}
	if active.Msg.GetTotalCount() != 2 {
		t.Fatalf("status filter total = %d, want 2", active.Msg.GetTotalCount())
	}

	// A caller scoped to the other workspace sees only its own session.
	otherScope := db.Scope{UserID: &f.otherUser, WorkspaceID: &f.otherWS}
	otherClient := startHubControlClient(t, appPool, otherScope)
	otherList, err := otherClient.ListSessions(ctx, connect.NewRequest(&hubv1.ListSessionsRequest{
		WorkspaceId: f.otherWS.String(),
	}))
	if err != nil {
		t.Fatalf("ListSessions other workspace: %v", err)
	}
	if got := sessionIDs(otherList.Msg.GetSessions()); !equalIDs(got, []uuid.UUID{f.s5}) {
		t.Fatalf("other workspace ids = %v, want [%s]", got, f.s5)
	}
	if otherList.Msg.GetTotalCount() != 1 {
		t.Fatalf("other workspace total = %d, want 1", otherList.Msg.GetTotalCount())
	}
	for _, s := range page1.Msg.GetSessions() {
		if s.GetId() == f.s5.String() {
			t.Fatal("other tenant session leaked into workspace listing")
		}
	}

	// Cross-workspace workspace_id must not be accepted from another scope.
	if _, err := otherClient.ListSessions(ctx, connect.NewRequest(&hubv1.ListSessionsRequest{
		WorkspaceId: f.workspace.String(),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("cross-workspace request error = %v, want PermissionDenied", err)
	}

	// Missing workspace_id is invalid, and an unauthenticated caller is rejected.
	if _, err := client.ListSessions(ctx, connect.NewRequest(&hubv1.ListSessionsRequest{})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("missing workspace_id error = %v, want InvalidArgument", err)
	}
	unauth := startHubControlClient(t, appPool, db.Scope{})
	if _, err := unauth.ListSessions(ctx, connect.NewRequest(&hubv1.ListSessionsRequest{
		WorkspaceId: f.workspace.String(),
	})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("unauthenticated error = %v, want Unauthenticated", err)
	}

	// An unknown enum value is rejected instead of silently dropping the filter.
	if _, err := client.ListSessions(ctx, connect.NewRequest(&hubv1.ListSessionsRequest{
		WorkspaceId: f.workspace.String(),
		Status:      hubv1.SessionStatus(99),
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("invalid status error = %v, want InvalidArgument", err)
	}
}

func sessionIDs(sessions []*hubv1.SessionSummary) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(sessions))
	for _, s := range sessions {
		id, err := uuid.Parse(s.GetId())
		if err != nil {
			out = append(out, uuid.Nil)
			continue
		}
		out = append(out, id)
	}
	return out
}

func equalIDs(got, want []uuid.UUID) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func findSession(t *testing.T, sessions []*hubv1.SessionSummary, id uuid.UUID) *hubv1.SessionSummary {
	t.Helper()
	for _, s := range sessions {
		if s.GetId() == id.String() {
			return s
		}
	}
	t.Fatalf("session %s not present in page", id)
	return nil
}
