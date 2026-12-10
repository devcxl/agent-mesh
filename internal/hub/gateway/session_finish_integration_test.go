package gateway

import (
	"context"
	"testing"

	"connectrpc.com/connect"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
)

// TestSessionFinishTerminalReplayIgnoresStaleFencingIntegration pins P1-6: once
// a session is terminal, a finish replay must return the cached terminal state
// even when the caller presents a stale or missing fencing token. Fencing only
// guards the live transition.
func TestSessionFinishTerminalReplayIgnoresStaleFencingIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedGatewayFixtures(t, sysPool)
	ctx := context.Background()

	scope := db.Scope{UserID: &f.userID, DeviceID: &f.deviceID, WorkspaceID: &f.workspace}
	client := startHubControlClient(t, appPool, scope)

	liveToken := int64(5)
	first, err := client.SessionFinish(ctx, connect.NewRequest(&hubv1.SessionFinishRequest{
		SessionId:            f.sessionID.String(),
		TerminalStatus:       hubv1.SessionTerminalStatus_SESSION_TERMINAL_STATUS_COMPLETED,
		ExpectedFencingToken: &liveToken,
	}))
	if err != nil {
		t.Fatalf("first SessionFinish: %v", err)
	}
	if !first.Msg.GetTransitioned() || first.Msg.GetStatus() != "completed" {
		t.Fatalf("first finish = %+v, want transitioned to completed", first.Msg)
	}

	staleToken := int64(99)
	replay, err := client.SessionFinish(ctx, connect.NewRequest(&hubv1.SessionFinishRequest{
		SessionId:            f.sessionID.String(),
		TerminalStatus:       hubv1.SessionTerminalStatus_SESSION_TERMINAL_STATUS_COMPLETED,
		ExpectedFencingToken: &staleToken,
	}))
	if err != nil {
		t.Fatalf("stale-token terminal replay must not fail: %v", err)
	}
	if replay.Msg.GetTransitioned() || !replay.Msg.GetAlreadyTerminal() || replay.Msg.GetStatus() != "completed" {
		t.Fatalf("stale-token replay = %+v, want already_terminal completed", replay.Msg)
	}

	absent, err := client.SessionFinish(ctx, connect.NewRequest(&hubv1.SessionFinishRequest{
		SessionId:      f.sessionID.String(),
		TerminalStatus: hubv1.SessionTerminalStatus_SESSION_TERMINAL_STATUS_COMPLETED,
	}))
	if err != nil {
		t.Fatalf("absent-token terminal replay must not fail: %v", err)
	}
	if absent.Msg.GetTransitioned() || !absent.Msg.GetAlreadyTerminal() || absent.Msg.GetStatus() != "completed" {
		t.Fatalf("absent-token replay = %+v, want already_terminal completed", absent.Msg)
	}

	// A live session still requires the active epoch token.
	liveSecond, err := client.SessionFinish(ctx, connect.NewRequest(&hubv1.SessionFinishRequest{
		SessionId:      f.session2ID.String(),
		TerminalStatus: hubv1.SessionTerminalStatus_SESSION_TERMINAL_STATUS_FAILED,
	}))
	if err == nil {
		t.Fatalf("live finish without expected token succeeded: %+v", liveSecond.Msg)
	}
	if got := connect.CodeOf(err); got != connect.CodeFailedPrecondition {
		t.Fatalf("live finish without token code = %v, want failed_precondition", got)
	}
}
