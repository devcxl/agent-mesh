package gateway

import (
	"context"
	"testing"

	"connectrpc.com/connect"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
)

// TestRegisterAndListWorktreesIntegration covers the first-run path added for
// P1 worktree registration: a device can publish its local checkout, the call
// is idempotent on (device, local_path), updates return the same UUID, and list
// defaults to the caller's active worktrees.
func TestRegisterAndListWorktreesIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedGatewayFixtures(t, sysPool)

	scope := db.Scope{UserID: &f.userID, DeviceID: &f.deviceID, WorkspaceID: &f.workspace}
	client := startHubControlClient(t, appPool, scope)
	ctx := context.Background()

	register := func(key, name string) *hubv1.RegisterWorktreeResponse {
		t.Helper()
		resp, err := client.RegisterWorktree(ctx, connect.NewRequest(&hubv1.RegisterWorktreeRequest{
			Name:           name,
			LocalPath:      "/tmp/registered-wt",
			BranchName:     "feat/registered",
			BaseBranch:     "main",
			BaseCommitSha:  "deadbeef",
			IdempotencyKey: key,
		}))
		if err != nil {
			t.Fatalf("RegisterWorktree(%s): %v", key, err)
		}
		return resp.Msg
	}

	first := register("register-1", "registered")
	if !first.GetCreated() || first.GetWorktree().GetId() == "" {
		t.Fatalf("first register = %+v, want created row", first)
	}
	if first.GetWorktree().GetDeviceId() != f.deviceID.String() {
		t.Fatalf("device = %s, want %s", first.GetWorktree().GetDeviceId(), f.deviceID)
	}

	// Same idempotency key replays the cached response byte for byte, including
	// the original created=true result.
	replay := register("register-1", "registered")
	if !replay.GetCreated() || replay.GetWorktree().GetId() != first.GetWorktree().GetId() {
		t.Fatalf("idempotent replay = %+v, want cached created row %s", replay, first.GetWorktree().GetId())
	}

	// A different key with the same (device, local_path) updates in place.
	second := register("register-2", "renamed")
	if second.GetCreated() || second.GetWorktree().GetId() != first.GetWorktree().GetId() {
		t.Fatalf("re-register = %+v, want update of %s", second, first.GetWorktree().GetId())
	}
	if second.GetWorktree().GetName() != "renamed" {
		t.Fatalf("name = %q, want renamed", second.GetWorktree().GetName())
	}

	list, err := client.ListWorktrees(ctx, connect.NewRequest(&hubv1.ListWorktreesRequest{}))
	if err != nil {
		t.Fatalf("ListWorktrees: %v", err)
	}
	ids := make(map[string]bool, len(list.Msg.GetWorktrees()))
	for _, wt := range list.Msg.GetWorktrees() {
		ids[wt.GetId()] = true
	}
	if !ids[f.worktreeID.String()] || !ids[first.GetWorktree().GetId()] {
		t.Fatalf("listed worktrees = %v, want seeded and registered", ids)
	}

	// Updating by explicit id only succeeds for the owning device.
	if _, err := client.RegisterWorktree(ctx, connect.NewRequest(&hubv1.RegisterWorktreeRequest{
		WorktreeId:    first.GetWorktree().GetId(),
		Name:          "explicit-update",
		LocalPath:     "/tmp/registered-wt",
		BranchName:    "feat/explicit",
		BaseBranch:    "main",
		BaseCommitSha: "deadbeef",
	})); err != nil {
		t.Fatalf("RegisterWorktree by id: %v", err)
	}
	userOnly := db.Scope{UserID: &f.userID, WorkspaceID: &f.workspace}
	userClient := startHubControlClient(t, appPool, userOnly)
	if _, err := userClient.RegisterWorktree(ctx, connect.NewRequest(&hubv1.RegisterWorktreeRequest{
		WorktreeId:    first.GetWorktree().GetId(),
		Name:          "device-less",
		LocalPath:     "/tmp/registered-wt",
		BranchName:    "main",
		BaseBranch:    "main",
		BaseCommitSha: "deadbeef",
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("device-less register error = %v, want PermissionDenied", err)
	}
}
