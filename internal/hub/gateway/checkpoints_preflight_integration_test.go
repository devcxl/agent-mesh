package gateway

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
)

func TestPreflightRestoreCheckpointIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedGatewayFixtures(t, sysPool)
	ctx := context.Background()
	scope := db.Scope{UserID: &f.userID, DeviceID: &f.deviceID, WorkspaceID: &f.workspace}
	client := startCheckpointClient(t, appPool, scope)

	created, err := client.CreateCheckpoint(ctx, connect.NewRequest(&hubv1.CreateCheckpointRequest{
		SessionId:    f.sessionID.String(),
		MessageId:    f.m3.String(),
		WorktreeId:   f.worktreeID.String(),
		Label:        "preflight-target",
		FencingToken: 5,
	}))
	if err != nil {
		t.Fatalf("CreateCheckpoint: %v", err)
	}
	cpID := created.Msg.GetCheckpoint().GetId()
	if cpID == "" {
		t.Fatal("missing checkpoint id")
	}

	var headBefore *uuid.UUID
	var cpCountBefore int
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT head_message_id FROM sessions WHERE id = $1`, f.sessionID).Scan(&headBefore); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT count(*) FROM checkpoints WHERE workspace_id = $1`, f.workspace).Scan(&cpCountBefore)
	}); err != nil {
		t.Fatal(err)
	}

	preflight := func(sessionID, checkpointID, worktreeID string, token int64) (*hubv1.PreflightRestoreCheckpointResponse, error) {
		resp, err := client.PreflightRestoreCheckpoint(ctx, connect.NewRequest(&hubv1.PreflightRestoreCheckpointRequest{
			SessionId:    sessionID,
			CheckpointId: checkpointID,
			WorktreeId:   worktreeID,
			FencingToken: token,
		}))
		if err != nil {
			return nil, err
		}
		return resp.Msg, nil
	}

	resp, err := preflight(f.sessionID.String(), cpID, f.worktreeID.String(), 5)
	if err != nil {
		t.Fatalf("valid preflight rejected: %v", err)
	}
	if resp.GetCheckpoint().GetId() != cpID || resp.GetWorktreeId() != f.worktreeID.String() ||
		resp.GetSessionStatus() != "active" {
		t.Fatalf("preflight response = %+v", resp)
	}

	// Authorization/workspace mismatch.
	otherScope := db.Scope{UserID: &f.otherUser, DeviceID: &f.deviceID, WorkspaceID: &f.otherWS}
	otherClient := startCheckpointClient(t, appPool, otherScope)
	if _, err := otherClient.PreflightRestoreCheckpoint(ctx, connect.NewRequest(&hubv1.PreflightRestoreCheckpointRequest{
		SessionId: f.sessionID.String(), CheckpointId: cpID, FencingToken: 5,
	})); err == nil {
		t.Fatal("foreign-scope preflight accepted")
	}

	// Fencing: zero and stale tokens rejected.
	if _, err := preflight(f.sessionID.String(), cpID, f.worktreeID.String(), 0); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("zero fence error = %v, want FailedPrecondition", err)
	}
	if _, err := preflight(f.sessionID.String(), cpID, f.worktreeID.String(), 4); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("stale fence error = %v, want FailedPrecondition", err)
	}

	// Wrong checkpoint (belongs to another session) and wrong worktree.
	if _, err := preflight(f.sessionID.String(), uuid.NewString(), f.worktreeID.String(), 5); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("missing checkpoint error = %v, want NotFound", err)
	}
	otherCP := uuid.New()
	otherMsg := uuid.New()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO messages (id, session_id, parent_id, role, status)
			VALUES ($1, $2, NULL, 'user', 'completed')`, otherMsg, f.session2ID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO checkpoints (id, workspace_id, session_id, message_id, worktree_id, label, agent_state, created_at)
			VALUES ($1, $2, $3, $4, $5, 'other-session', '{}'::jsonb, now())`,
			otherCP, f.workspace, f.session2ID, otherMsg, f.worktreeID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := preflight(f.sessionID.String(), otherCP.String(), f.worktreeID.String(), 5); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("wrong-session checkpoint error = %v, want NotFound", err)
	}
	if _, err := preflight(f.sessionID.String(), cpID, uuid.NewString(), 5); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("wrong worktree error = %v, want FailedPrecondition", err)
	}

	// Preflight must not mutate the session head or create safety checkpoints.
	var headAfter *uuid.UUID
	var cpCountAfter int
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT head_message_id FROM sessions WHERE id = $1`, f.sessionID).Scan(&headAfter); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT count(*) FROM checkpoints WHERE workspace_id = $1`, f.workspace).Scan(&cpCountAfter)
	}); err != nil {
		t.Fatal(err)
	}
	if cpCountAfter != cpCountBefore+1 {
		// +1 from the other-session checkpoint inserted above, nothing else.
		t.Fatalf("checkpoint count after preflights = %d, want %d", cpCountAfter, cpCountBefore+1)
	}
	if (headBefore == nil) != (headAfter == nil) || (headBefore != nil && *headBefore != *headAfter) {
		t.Fatalf("preflight mutated session head: %v -> %v", headBefore, headAfter)
	}
	// Terminal completed/archived sessions are rejected without mutation.
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE sessions SET status = 'completed' WHERE id = $1`, f.sessionID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE sessions SET status = 'archived' WHERE id = $1`, f.session2ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := preflight(f.sessionID.String(), cpID, f.worktreeID.String(), 5); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("completed session error = %v, want FailedPrecondition", err)
	}
	if _, err := preflight(f.session2ID.String(), otherCP.String(), f.worktreeID.String(), 5); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("archived session error = %v, want FailedPrecondition", err)
	}
}
