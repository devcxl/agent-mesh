package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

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

// TestPreflightRestoreCheckpointEnforcesWriteAuthorizationIntegration proves
// B3: viewers and read-only devices are rejected with PermissionDenied inside
// the scoped read-only transaction before any session/checkpoint details are
// revealed, and no Hub state is mutated.
func TestPreflightRestoreCheckpointEnforcesWriteAuthorizationIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedGatewayFixtures(t, sysPool)
	ctx := context.Background()

	ownerScope := db.Scope{UserID: &f.userID, DeviceID: &f.deviceID, WorkspaceID: &f.workspace}
	ownerClient := startCheckpointClient(t, appPool, ownerScope)
	created, err := ownerClient.CreateCheckpoint(ctx, connect.NewRequest(&hubv1.CreateCheckpointRequest{
		SessionId:    f.sessionID.String(),
		MessageId:    f.m3.String(),
		WorktreeId:   f.worktreeID.String(),
		Label:        "write-auth-target",
		FencingToken: 5,
	}))
	if err != nil {
		t.Fatalf("CreateCheckpoint: %v", err)
	}
	cpID := created.Msg.GetCheckpoint().GetId()
	if cpID == "" {
		t.Fatal("missing checkpoint id")
	}

	viewerID := uuid.New()
	roDeviceID := uuid.New()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO users (id, email, display_name, system_role)
			VALUES ($1, $2, 'Preflight Viewer', 'member')`,
			viewerID, "preflight-viewer-"+viewerID.String()+"@example.invalid"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspace_members (workspace_id, user_id, role)
			VALUES ($1, $2, 'viewer')`, f.workspace, viewerID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO devices (id, device_fingerprint, name, device_type, owner_user_id)
			VALUES ($1, $2, 'preflight-ro-device', 'desktop', $3)`,
			roDeviceID, "fp-"+roDeviceID.String(), viewerID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO device_workspaces (device_id, workspace_id, access_mode)
			VALUES ($1, $2, 'read_only')`, roDeviceID, f.workspace)
		return err
	}); err != nil {
		t.Fatalf("seed readonly principals: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM devices WHERE id = $1`, roDeviceID)
			_, _ = tx.Exec(ctx, `DELETE FROM users WHERE id = $1`, viewerID)
			return nil
		})
	})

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

	preflightReq := &hubv1.PreflightRestoreCheckpointRequest{
		SessionId:    f.sessionID.String(),
		CheckpointId: cpID,
		WorktreeId:   f.worktreeID.String(),
		FencingToken: 5,
	}
	restoreReq := &hubv1.RestoreCheckpointRequest{
		SessionId:      f.sessionID.String(),
		CheckpointId:   cpID,
		FencingToken:   5,
		IdempotencyKey: "denied-restore-key",
	}

	principals := []struct {
		name  string
		scope db.Scope
	}{
		{name: "viewer user", scope: db.Scope{UserID: &viewerID, WorkspaceID: &f.workspace}},
		{name: "read-only device", scope: db.Scope{DeviceID: &roDeviceID, WorkspaceID: &f.workspace}},
	}
	for _, tc := range principals {
		t.Run(tc.name, func(t *testing.T) {
			client := startCheckpointClient(t, appPool, tc.scope)
			_, err := client.PreflightRestoreCheckpoint(ctx, connect.NewRequest(preflightReq))
			if connect.CodeOf(err) != connect.CodePermissionDenied {
				t.Fatalf("preflight error = %v (code=%v), want PermissionDenied", err, connect.CodeOf(err))
			}
			if msg := err.Error(); strings.Contains(msg, f.sessionID.String()) || strings.Contains(msg, cpID) || strings.Contains(msg, "terminal") {
				t.Fatalf("permission error leaked session/checkpoint details: %q", msg)
			}
			if _, err := client.RestoreCheckpoint(ctx, connect.NewRequest(restoreReq)); connect.CodeOf(err) != connect.CodePermissionDenied {
				t.Fatalf("restore error = %v (code=%v), want PermissionDenied", err, connect.CodeOf(err))
			}
		})
	}

	// Rejection must not mutate the session, checkpoints, or idempotency rows.
	var headAfter *uuid.UUID
	var cpCountAfter int
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT head_message_id FROM sessions WHERE id = $1`, f.sessionID).Scan(&headAfter); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM checkpoints WHERE workspace_id = $1`, f.workspace).Scan(&cpCountAfter); err != nil {
			return err
		}
		var idemCount int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM hub_idempotency_keys WHERE workspace_id = $1 AND idempotency_key = $2`,
			f.workspace, restoreReq.IdempotencyKey).Scan(&idemCount); err != nil {
			return err
		}
		if idemCount != 0 {
			t.Fatalf("denied restore created %d idempotency rows", idemCount)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if cpCountAfter != cpCountBefore {
		t.Fatalf("checkpoint count changed %d -> %d after denied requests", cpCountBefore, cpCountAfter)
	}
	if (headBefore == nil) != (headAfter == nil) || (headBefore != nil && *headBefore != *headAfter) {
		t.Fatalf("session head mutated after denied requests: %v -> %v", headBefore, headAfter)
	}
}
