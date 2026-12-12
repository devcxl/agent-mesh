package real_e2e

import (
	"context"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"

	a2av1 "github.com/devcxl/agent-mesh/gen/proto/a2a/v1"
	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
)

// testAdminA2AList issues a real delegation through the public listener and
// reads it back through the admin-console monitoring RPCs. It proves the owner
// token can list/get budgets, status and call chain, that a throwaway workspace
// is isolated, and that neither response ever carries ticket material.
func testAdminA2AList(t *testing.T, f *e2eFixture) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	// Start an active parent session (no Node is needed; the Hub only checks
	// that the parent exists and is not terminal).
	_, parentSessionID := f.newSession(t, "Real E2E A2A admin list", "issued by tests/e2e/real")

	public := newClients(f.publicURL, f.ownerCfg.AccessToken, f.boot.WorkspaceID)
	issued, err := public.a2a.IssueTicket(ctx, connect.NewRequest(&a2av1.IssueTicketRequest{
		WorkspaceId:      f.boot.WorkspaceID,
		ParentSessionId:  parentSessionID,
		TargetAgentId:    f.agentID,
		TargetDeviceId:   f.device.DeviceID,
		BudgetLimitUsd:   "0.400000",
		TimeoutSeconds:   600,
		DelegationDepth:  1,
		InputPayloadJson: `{"prompt":"real e2e admin a2a list"}`,
	}))
	if err != nil {
		t.Fatalf("public IssueTicket: %v", err)
	}
	delegationID := issued.Msg.GetDelegationId()
	if _, err := uuid.Parse(delegationID); err != nil {
		t.Fatalf("IssueTicket returned invalid delegation id %q: %v", delegationID, err)
	}
	ticket := issued.Msg.GetTicket()
	if ticket == "" {
		t.Fatal("IssueTicket returned an empty ticket")
	}
	f.h.secretTaint = append(f.h.secretTaint, ticket)

	var ticketJTI uuid.UUID
	if err := f.h.adminPool.QueryRow(ctx,
		`SELECT ticket_jti FROM agent_delegations WHERE id = $1`, delegationID).Scan(&ticketJTI); err != nil {
		t.Fatalf("read ticket_jti: %v", err)
	}

	// List over the public plane: owner sees the row with fixed-point USD and
	// the parent session in the call chain.
	listed, err := public.a2a.ListDelegations(ctx, connect.NewRequest(&a2av1.ListDelegationsRequest{
		WorkspaceId: f.boot.WorkspaceID,
	}))
	if err != nil {
		t.Fatalf("public ListDelegations: %v", err)
	}
	var summary *a2av1.DelegationSummary
	for _, d := range listed.Msg.GetDelegations() {
		if d.GetId() == delegationID {
			summary = d
		}
	}
	if summary == nil {
		t.Fatalf("issued delegation %s missing from ListDelegations (%d rows)", delegationID, len(listed.Msg.GetDelegations()))
	}
	if summary.GetWorkspaceId() != f.boot.WorkspaceID ||
		summary.GetParentSessionId() != parentSessionID ||
		summary.GetTargetAgentId() != f.agentID ||
		summary.GetTargetDeviceId() != f.device.DeviceID {
		t.Fatalf("delegation summary lineage = %+v", summary)
	}
	if summary.GetBudgetLimitUsd() != "0.400000" || summary.GetReservedBudgetUsd() != "0.400000" {
		t.Fatalf("delegation budgets = limit %q reserved %q", summary.GetBudgetLimitUsd(), summary.GetReservedBudgetUsd())
	}
	if summary.GetStatus() != a2av1.DelegationStatus_DELEGATION_STATUS_DISPATCHED {
		t.Fatalf("delegation status = %s, want dispatched", summary.GetStatus())
	}
	if !containsString(summary.GetCallChain(), parentSessionID) {
		t.Fatalf("delegation call chain = %v, want parent %s", summary.GetCallChain(), parentSessionID)
	}
	rawList, err := protojson.Marshal(listed.Msg)
	if err != nil {
		t.Fatalf("marshal ListDelegations: %v", err)
	}
	assertNoTicketMaterial(t, string(rawList), ticket, ticketJTI.String())

	// Get returns the same projection plus timeline, and still no ticket.
	detail, err := public.a2a.GetDelegation(ctx, connect.NewRequest(&a2av1.GetDelegationRequest{
		WorkspaceId:  f.boot.WorkspaceID,
		DelegationId: delegationID,
	}))
	if err != nil {
		t.Fatalf("public GetDelegation: %v", err)
	}
	got := detail.Msg.GetDetail().GetDelegation()
	if got.GetId() != delegationID || got.GetStatus() != a2av1.DelegationStatus_DELEGATION_STATUS_DISPATCHED {
		t.Fatalf("GetDelegation detail = %+v", got)
	}
	events := make(map[string]bool)
	for _, entry := range detail.Msg.GetDetail().GetTimeline() {
		events[entry.GetEvent()] = true
	}
	if !events["created"] || !events["dispatched"] {
		t.Fatalf("delegation timeline = %v, want created+dispatched", events)
	}
	if detail.Msg.GetDetail().GetReturnArtifact() != nil {
		t.Fatal("unregistered delegation returned return-artifact metadata")
	}
	rawDetail, err := protojson.Marshal(detail.Msg)
	if err != nil {
		t.Fatalf("marshal GetDelegation: %v", err)
	}
	assertNoTicketMaterial(t, string(rawDetail), ticket, ticketJTI.String())

	// A throwaway workspace is tenant-isolated: the owner is a member there,
	// but the original delegation is absent, and a direct foreign get is NotFound.
	throwaway, err := public.auth.CreateWorkspace(ctx, connect.NewRequest(&authv1.CreateWorkspaceRequest{
		Name:           "Real E2E A2A Throwaway " + uuid.NewString()[:8],
		WorkspaceMode:  authv1.WorkspaceMode_WORKSPACE_MODE_TEAM,
		IdempotencyKey: "real-e2e-a2a-throwaway-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("CreateWorkspace throwaway: %v", err)
	}
	throwawayID := throwaway.Msg.GetWorkspace().GetId()
	throwawayClients := newClients(f.publicURL, f.ownerCfg.AccessToken, throwawayID)
	foreignList, err := throwawayClients.a2a.ListDelegations(ctx, connect.NewRequest(&a2av1.ListDelegationsRequest{
		WorkspaceId: throwawayID,
	}))
	if err != nil {
		t.Fatalf("ListDelegations throwaway: %v", err)
	}
	if foreignList.Msg.GetTotalCount() != 0 {
		t.Fatalf("throwaway workspace leaked %d delegation(s)", foreignList.Msg.GetTotalCount())
	}
	if _, err := throwawayClients.a2a.GetDelegation(ctx, connect.NewRequest(&a2av1.GetDelegationRequest{
		WorkspaceId:  throwawayID,
		DelegationId: delegationID,
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("foreign GetDelegation = %v, want NotFound", err)
	}

	// A body/header workspace mismatch is rejected before any read.
	if _, err := public.a2a.ListDelegations(ctx, connect.NewRequest(&a2av1.ListDelegationsRequest{
		WorkspaceId: throwawayID,
	})); connect.CodeOf(err) != connect.CodePermissionDenied && connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("cross-workspace ListDelegations = %v, want PermissionDenied/InvalidArgument", err)
	}

	// Cancelling the delegation cleans up the reserved budget and proves the
	// lifecycle RPC still accepts the issued ticket alongside the read API.
	cancelled, err := public.a2a.Cancel(ctx, connect.NewRequest(&a2av1.CancelRequest{
		DelegationId: delegationID,
		Ticket:       ticket,
		WorkspaceId:  f.boot.WorkspaceID,
		Reason:       "real e2e admin a2a list cleanup",
	}))
	if err != nil {
		t.Fatalf("public Cancel: %v", err)
	}
	if !cancelled.Msg.GetCancelled() {
		t.Fatalf("Cancel did not cancel the delegation: %+v", cancelled.Msg)
	}
	afterCancel, err := public.a2a.GetDelegation(ctx, connect.NewRequest(&a2av1.GetDelegationRequest{
		WorkspaceId:  f.boot.WorkspaceID,
		DelegationId: delegationID,
	}))
	if err != nil {
		t.Fatalf("GetDelegation after cancel: %v", err)
	}
	if afterCancel.Msg.GetDetail().GetDelegation().GetStatus() != a2av1.DelegationStatus_DELEGATION_STATUS_CANCELLED {
		t.Fatalf("post-cancel status = %s, want cancelled", afterCancel.Msg.GetDetail().GetDelegation().GetStatus())
	}
	if afterCancel.Msg.GetDetail().GetDelegation().GetReservedBudgetUsd() != "0.000000" {
		t.Fatalf("post-cancel reserved budget = %s, want 0.000000", afterCancel.Msg.GetDetail().GetDelegation().GetReservedBudgetUsd())
	}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func assertNoTicketMaterial(t *testing.T, raw, ticket, jti string) {
	t.Helper()
	if ticket != "" && strings.Contains(raw, ticket) {
		t.Fatal("response leaked the delegation ticket JWT")
	}
	if jti != "" && strings.Contains(raw, jti) {
		t.Fatal("response leaked the delegation ticket jti")
	}
}
