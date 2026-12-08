package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	"github.com/devcxl/agent-mesh/internal/db"
)

func startCheckpointClient(t *testing.T, pool *pgxpool.Pool, scope db.Scope) hubv1connect.CheckpointServiceClient {
	t.Helper()
	srv, err := NewServer(ServerConfig{
		Pool:           pool,
		ScopeExtractor: func(context.Context) (db.Scope, bool) { return scope, true },
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	mux := http.NewServeMux()
	mux.Handle(hubv1connect.NewCheckpointServiceHandler(srv))
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return hubv1connect.NewCheckpointServiceClient(ts.Client(), ts.URL)
}

type seededCheckpoint struct {
	id      uuid.UUID
	created time.Time
	safety  bool
}

// seedCheckpoints inserts checkpoints on the fixture session with explicit
// created_at values so ordering is deterministic. Two are safety snapshots, one
// is scoped to no worktree.
func seedCheckpoints(t *testing.T, sysPool *pgxpool.Pool, f gatewayFixtures) []seededCheckpoint {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	cps := []seededCheckpoint{
		{id: uuid.New(), created: base.Add(0 * time.Second)},
		{id: uuid.New(), created: base.Add(1 * time.Second), safety: true},
		{id: uuid.New(), created: base.Add(2 * time.Second)},
		{id: uuid.New(), created: base.Add(3 * time.Second)},
		{id: uuid.New(), created: base.Add(4 * time.Second), safety: true},
	}
	labels := []string{"first", "safety-1", "second", "third", "safety-2"}

	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		for i, cp := range cps {
			var worktreeID *uuid.UUID
			if i != 2 {
				worktreeID = &f.worktreeID
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO checkpoints (
					id, workspace_id, session_id, message_id, worktree_id, label,
					git_head_sha, git_tree_sha, git_branch_name, is_safety_snapshot,
					created_at
				) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'feat/hub-rpcs', $9, $10)`,
				cp.id, f.workspace, f.sessionID, f.m1, worktreeID, labels[i],
				"headsha"+string(rune('0'+i)), "treesha"+string(rune('0'+i)), cp.safety, cp.created,
			); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed checkpoints: %v", err)
	}

	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			ids := make([]uuid.UUID, len(cps))
			for i, cp := range cps {
				ids[i] = cp.id
			}
			_, _ = tx.Exec(ctx, `DELETE FROM checkpoints WHERE id = ANY($1)`, ids)
			return nil
		})
	})
	return cps
}

func TestListCheckpointsPaginationAndFiltersIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedGatewayFixtures(t, sysPool)
	cps := seedCheckpoints(t, sysPool, f)
	ctx := context.Background()

	scope := db.Scope{UserID: &f.userID, DeviceID: &f.deviceID, WorkspaceID: &f.workspace}
	client := startCheckpointClient(t, appPool, scope)

	// Page 1: safety snapshots hidden by default, newest first.
	page1, err := client.ListCheckpoints(ctx, connect.NewRequest(&hubv1.ListCheckpointsRequest{
		SessionId: f.sessionID.String(),
		PageSize:  2,
	}))
	if err != nil {
		t.Fatalf("ListCheckpoints page 1: %v", err)
	}
	got1 := page1.Msg.GetCheckpoints()
	if len(got1) != 2 {
		t.Fatalf("page 1 size = %d, want 2", len(got1))
	}
	if got1[0].GetId() != cps[3].id.String() || got1[1].GetId() != cps[2].id.String() {
		t.Fatalf("page 1 order = [%s %s], want [%s %s]",
			got1[0].GetId(), got1[1].GetId(), cps[3].id, cps[2].id)
	}
	for _, cp := range got1 {
		if cp.GetIsSafetySnapshot() {
			t.Fatalf("safety snapshot leaked into default listing: %s", cp.GetId())
		}
		if cp.GetSessionId() != f.sessionID.String() || cp.GetWorkspaceId() != f.workspace.String() {
			t.Fatalf("unexpected scope on checkpoint %+v", cp)
		}
		if cp.GetCreatedAt() == nil {
			t.Fatalf("checkpoint %s missing created_at", cp.GetId())
		}
	}
	if page1.Msg.GetNextPageToken() == "" {
		t.Fatal("expected next_page_token for older page")
	}

	// Page 2 via the opaque cursor.
	page2, err := client.ListCheckpoints(ctx, connect.NewRequest(&hubv1.ListCheckpointsRequest{
		SessionId: f.sessionID.String(),
		PageSize:  2,
		PageToken: page1.Msg.GetNextPageToken(),
	}))
	if err != nil {
		t.Fatalf("ListCheckpoints page 2: %v", err)
	}
	got2 := page2.Msg.GetCheckpoints()
	if len(got2) != 1 || got2[0].GetId() != cps[0].id.String() {
		t.Fatalf("page 2 = %+v, want [%s]", got2, cps[0].id)
	}
	if page2.Msg.GetNextPageToken() != "" {
		t.Fatalf("expected empty next_page_token on last page, got %q", page2.Msg.GetNextPageToken())
	}

	// include_safety_snapshots surfaces the hidden rows in order.
	withSafety, err := client.ListCheckpoints(ctx, connect.NewRequest(&hubv1.ListCheckpointsRequest{
		SessionId:              f.sessionID.String(),
		PageSize:               10,
		IncludeSafetySnapshots: true,
	}))
	if err != nil {
		t.Fatalf("ListCheckpoints include safety: %v", err)
	}
	all := withSafety.Msg.GetCheckpoints()
	if len(all) != 5 {
		t.Fatalf("include safety size = %d, want 5", len(all))
	}
	wantOrder := []uuid.UUID{cps[4].id, cps[3].id, cps[2].id, cps[1].id, cps[0].id}
	for i, cp := range all {
		if cp.GetId() != wantOrder[i].String() {
			t.Fatalf("include safety order[%d] = %s, want %s", i, cp.GetId(), wantOrder[i])
		}
	}

	// worktree filter includes the four worktree-scoped checkpoints only.
	byWorktree, err := client.ListCheckpoints(ctx, connect.NewRequest(&hubv1.ListCheckpointsRequest{
		SessionId:  f.sessionID.String(),
		WorktreeId: f.worktreeID.String(),
		PageSize:   10,
	}))
	if err != nil {
		t.Fatalf("ListCheckpoints worktree filter: %v", err)
	}
	if n := len(byWorktree.Msg.GetCheckpoints()); n != 2 {
		t.Fatalf("worktree filter (no safety) size = %d, want 2", n)
	}
	for _, cp := range byWorktree.Msg.GetCheckpoints() {
		if cp.GetWorktreeId() != f.worktreeID.String() {
			t.Fatalf("worktree filter returned %s with worktree %q", cp.GetId(), cp.GetWorktreeId())
		}
	}

	// page_size is clamped, not rejected, above the max.
	clamped, err := client.ListCheckpoints(ctx, connect.NewRequest(&hubv1.ListCheckpointsRequest{
		SessionId: f.sessionID.String(),
		PageSize:  100000,
	}))
	if err != nil {
		t.Fatalf("ListCheckpoints clamp: %v", err)
	}
	if n := len(clamped.Msg.GetCheckpoints()); n != 3 {
		t.Fatalf("clamped size = %d, want 3", n)
	}

	// An invalid cursor is rejected as InvalidArgument.
	if _, err := client.ListCheckpoints(ctx, connect.NewRequest(&hubv1.ListCheckpointsRequest{
		SessionId: f.sessionID.String(),
		PageToken: "!!!not-base64!!!",
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("invalid page_token code = %v, want InvalidArgument", connect.CodeOf(err))
	}
}

func TestListCheckpointsWorkspaceIsolationIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedGatewayFixtures(t, sysPool)
	seedCheckpoints(t, sysPool, f)
	ctx := context.Background()

	// A scope bound to another workspace must not see the fixture session's
	// checkpoints, even with the exact session id.
	otherScope := db.Scope{UserID: &f.otherUser, DeviceID: &f.deviceID, WorkspaceID: &f.otherWS}
	otherClient := startCheckpointClient(t, appPool, otherScope)
	_, err := otherClient.ListCheckpoints(ctx, connect.NewRequest(&hubv1.ListCheckpointsRequest{
		SessionId: f.sessionID.String(),
	}))
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("cross-workspace list code = %v, want NotFound", connect.CodeOf(err))
	}

	// An explicit workspace_id that disagrees with the scope is denied.
	ownScope := db.Scope{UserID: &f.userID, DeviceID: &f.deviceID, WorkspaceID: &f.workspace}
	ownClient := startCheckpointClient(t, appPool, ownScope)
	_, err = ownClient.ListCheckpoints(ctx, connect.NewRequest(&hubv1.ListCheckpointsRequest{
		WorkspaceId: f.otherWS.String(),
		SessionId:   f.sessionID.String(),
	}))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("mismatched workspace_id code = %v, want PermissionDenied", connect.CodeOf(err))
	}

	// A worktree id from another workspace is rejected.
	_, err = ownClient.ListCheckpoints(ctx, connect.NewRequest(&hubv1.ListCheckpointsRequest{
		SessionId:  f.sessionID.String(),
		WorktreeId: uuid.New().String(),
	}))
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("foreign worktree code = %v, want NotFound", connect.CodeOf(err))
	}
}
