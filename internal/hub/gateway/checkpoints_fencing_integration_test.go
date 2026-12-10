package gateway

import (
	"context"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
)

// TestCheckpointFencingIntegration pins the checkpoint fencing contract: an
// active session epoch requires the matching token for both create and restore,
// and a terminal session can never be rolled back.
func TestCheckpointFencingIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedGatewayFixtures(t, sysPool)
	ctx := context.Background()

	scope := db.Scope{UserID: &f.userID, DeviceID: &f.deviceID, WorkspaceID: &f.workspace}
	client := startCheckpointClient(t, appPool, scope)

	newCreate := func(token int64) *hubv1.CreateCheckpointRequest {
		return &hubv1.CreateCheckpointRequest{
			SessionId:    f.sessionID.String(),
			MessageId:    f.m3.String(),
			Label:        "fencing-test",
			FencingToken: token,
		}
	}
	// Zero token must not bypass fencing while the session has epoch 5.
	_, err := client.CreateCheckpoint(ctx, connect.NewRequest(newCreate(0)))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("CreateCheckpoint with zero token error = %v, want FailedPrecondition", err)
	}

	if _, err := client.CreateCheckpoint(ctx, connect.NewRequest(newCreate(4))); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("CreateCheckpoint with stale token error = %v, want FailedPrecondition", err)
	}

	created, err := client.CreateCheckpoint(ctx, connect.NewRequest(newCreate(5)))
	if err != nil {
		t.Fatalf("CreateCheckpoint with current token: %v", err)
	}
	checkpointID := created.Msg.GetCheckpoint().GetId()
	if checkpointID == "" {
		t.Fatal("CreateCheckpoint returned an empty checkpoint id")
	}

	newRestore := func(token int64) *hubv1.RestoreCheckpointRequest {
		return &hubv1.RestoreCheckpointRequest{
			SessionId:    f.sessionID.String(),
			CheckpointId: checkpointID,
			FencingToken: token,
		}
	}

	if _, err := client.RestoreCheckpoint(ctx, connect.NewRequest(newRestore(0))); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("RestoreCheckpoint with zero token error = %v, want FailedPrecondition", err)
	}

	if _, err := client.RestoreCheckpoint(ctx, connect.NewRequest(newRestore(4))); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("RestoreCheckpoint with stale token error = %v, want FailedPrecondition", err)
	}

	if _, err := client.RestoreCheckpoint(ctx, connect.NewRequest(newRestore(5))); err != nil {
		t.Fatalf("RestoreCheckpoint with current token: %v", err)
	}

	// Terminal sessions are immutable: even the correct epoch token is rejected.
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE sessions SET status = 'completed' WHERE id = $1`, f.sessionID)
		return err
	}); err != nil {
		t.Fatalf("mark session terminal: %v", err)
	}
	_, err = client.RestoreCheckpoint(ctx, connect.NewRequest(newRestore(5)))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "terminal") {
		t.Fatalf("RestoreCheckpoint on terminal session error = %v, want FailedPrecondition mentioning terminal", err)
	}
}
