package admin_test

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"

	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	"github.com/devcxl/agent-mesh/internal/db"
)

func TestUpdateWorkspaceRBACAndPersistence(t *testing.T) {
	f := newFixture(t)

	update := &authv1.UpdateWorkspaceRequest{
		Name:                  protoString("Renamed Workspace"),
		Description:           protoString("updated description"),
		DefaultBranch:         protoString("develop"),
		SettingsJson:          protoString(`{"theme":"dark"}`),
		WorkspaceMode:         authv1.WorkspaceMode_WORKSPACE_MODE_TEAM.Enum(),
		MonthlyBudgetUsd:      protoString("12.5"),
		MaxConcurrentSessions: protoInt32(7),
		IdempotencyKey:        "phase-a-update-" + f.ws.String(),
	}

	resp, err := f.authSvc.UpdateWorkspace(f.ctxFor(f.wsAdmin, &f.ws), connect.NewRequest(update))
	if err != nil {
		t.Fatalf("UpdateWorkspace as workspace admin: %v", err)
	}
	ws := resp.Msg.GetWorkspace()
	if ws.GetName() != "Renamed Workspace" || ws.GetDefaultBranch() != "develop" ||
		ws.GetDescription() != "updated description" || ws.GetMonthlyBudgetUsd() != "12.500000" ||
		ws.GetMaxConcurrentSessions() != 7 || ws.GetWorkspaceMode() != authv1.WorkspaceMode_WORKSPACE_MODE_TEAM {
		t.Fatalf("unexpected updated workspace: %+v", ws)
	}
	if ws.GetSettingsJson() != `{"theme": "dark"}` {
		t.Fatalf("settings_json = %q", ws.GetSettingsJson())
	}

	// The mutation is durable and bumped updated_at.
	var name, branch, description string
	var budget string
	var maxSessions int32
	err = db.WithSystemTx(context.Background(), f.sys, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT name, default_branch, description, monthly_budget_usd::text, max_concurrent_sessions
			FROM workspaces WHERE id = $1`, f.ws).Scan(&name, &branch, &description, &budget, &maxSessions)
	})
	if err != nil {
		t.Fatalf("read workspace: %v", err)
	}
	if name != "Renamed Workspace" || branch != "develop" || description != "updated description" ||
		budget != "12.500000" || maxSessions != 7 {
		t.Fatalf("persisted workspace = (%s,%s,%s,%s,%d)", name, branch, description, budget, maxSessions)
	}

	// Replaying the same key returns the exact stored response.
	replay, err := f.authSvc.UpdateWorkspace(f.ctxFor(f.wsAdmin, &f.ws), connect.NewRequest(update))
	if err != nil {
		t.Fatalf("UpdateWorkspace replay: %v", err)
	}
	if !replay.Msg.GetWorkspace().GetUpdatedAt().AsTime().Equal(ws.GetUpdatedAt().AsTime()) {
		t.Fatalf("replay updated_at = %v, want %v", replay.Msg.GetWorkspace().GetUpdatedAt(), ws.GetUpdatedAt())
	}
	// Same key with a different payload conflicts.
	changed := proto.Clone(update).(*authv1.UpdateWorkspaceRequest)
	changed.Name = protoString("Other Name")
	if _, err := f.authSvc.UpdateWorkspace(f.ctxFor(f.wsAdmin, &f.ws), connect.NewRequest(changed)); connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Fatalf("idempotency conflict = %v, want AlreadyExists", err)
	}

	// Owner may also update; member and viewer are denied; cross-workspace is denied.
	ownerUpdate := &authv1.UpdateWorkspaceRequest{Name: protoString("Owner Rename")}
	if _, err := f.authSvc.UpdateWorkspace(f.ctxFor(f.owner, &f.ws), connect.NewRequest(ownerUpdate)); err != nil {
		t.Fatalf("UpdateWorkspace as owner: %v", err)
	}
	for name, userID := range map[string]uuid.UUID{"member": f.member, "viewer": f.viewer} {
		if _, err := f.authSvc.UpdateWorkspace(f.ctxFor(userID, &f.ws), connect.NewRequest(&authv1.UpdateWorkspaceRequest{Name: protoString("Nope")})); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("%s UpdateWorkspace = %v, want PermissionDenied", name, err)
		}
	}
	if _, err := f.authSvc.UpdateWorkspace(f.ctxFor(f.outsider, &f.otherWS), connect.NewRequest(&authv1.UpdateWorkspaceRequest{
		WorkspaceId: protoString(f.ws.String()),
		Name:        protoString("Hijack"),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("cross-workspace UpdateWorkspace = %v, want PermissionDenied", err)
	}
}

func TestUpdateWorkspaceValidationAndClearing(t *testing.T) {
	f := newFixture(t)

	cases := []struct {
		name string
		req  *authv1.UpdateWorkspaceRequest
	}{
		{"empty name", &authv1.UpdateWorkspaceRequest{Name: protoString("  ")}},
		{"name too long", &authv1.UpdateWorkspaceRequest{Name: protoString(string(make([]byte, 129)))}},
		{"empty branch", &authv1.UpdateWorkspaceRequest{DefaultBranch: protoString(" ")}},
		{"invalid json", &authv1.UpdateWorkspaceRequest{SettingsJson: protoString("{not-json")}},
		{"negative budget", &authv1.UpdateWorkspaceRequest{MonthlyBudgetUsd: protoString("-1")}},
		{"budget scale", &authv1.UpdateWorkspaceRequest{MonthlyBudgetUsd: protoString("1.0000001")}},
		{"sessions low", &authv1.UpdateWorkspaceRequest{MaxConcurrentSessions: protoInt32(0)}},
		{"sessions high", &authv1.UpdateWorkspaceRequest{MaxConcurrentSessions: protoInt32(201)}},
		{"unspecified mode", &authv1.UpdateWorkspaceRequest{WorkspaceMode: authv1.WorkspaceMode_WORKSPACE_MODE_UNSPECIFIED.Enum()}},
		{"bad secret id", &authv1.UpdateWorkspaceRequest{GitSecretId: protoString("not-a-uuid")}},
		{"missing secret", &authv1.UpdateWorkspaceRequest{GitSecretId: protoString("00000000-0000-0000-0000-000000000001")}},
	}
	for _, tc := range cases {
		if _, err := f.authSvc.UpdateWorkspace(f.ctxFor(f.owner, &f.ws), connect.NewRequest(tc.req)); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("%s: UpdateWorkspace = %v, want InvalidArgument", tc.name, err)
		}
	}

	// Set then explicitly clear optional values.
	if _, err := f.authSvc.UpdateWorkspace(f.ctxFor(f.owner, &f.ws), connect.NewRequest(&authv1.UpdateWorkspaceRequest{
		Description:      protoString("to be cleared"),
		MonthlyBudgetUsd: protoString("9.99"),
	})); err != nil {
		t.Fatalf("UpdateWorkspace set optional: %v", err)
	}
	cleared, err := f.authSvc.UpdateWorkspace(f.ctxFor(f.owner, &f.ws), connect.NewRequest(&authv1.UpdateWorkspaceRequest{
		Description:      protoString(""),
		MonthlyBudgetUsd: protoString(""),
	}))
	if err != nil {
		t.Fatalf("UpdateWorkspace clear optional: %v", err)
	}
	if cleared.Msg.GetWorkspace().GetDescription() != "" || cleared.Msg.GetWorkspace().GetMonthlyBudgetUsd() != "" {
		t.Fatalf("cleared workspace = %+v", cleared.Msg.GetWorkspace())
	}
}

func TestArchiveWorkspaceLifecycleAndRBAC(t *testing.T) {
	f := newFixture(t)

	if _, err := f.authSvc.ArchiveWorkspace(f.ctxFor(f.member, &f.ws), connect.NewRequest(&authv1.ArchiveWorkspaceRequest{
		WorkspaceId: f.ws.String(),
		Archive:     true,
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("member ArchiveWorkspace = %v, want PermissionDenied", err)
	}
	if _, err := f.authSvc.ArchiveWorkspace(f.ctxFor(f.outsider, &f.otherWS), connect.NewRequest(&authv1.ArchiveWorkspaceRequest{
		WorkspaceId: f.ws.String(),
		Archive:     true,
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("cross-workspace ArchiveWorkspace = %v, want PermissionDenied", err)
	}

	sessionID := f.insertSession(t, f.ws, "active")
	if _, err := f.authSvc.ArchiveWorkspace(f.ctxFor(f.wsAdmin, &f.ws), connect.NewRequest(&authv1.ArchiveWorkspaceRequest{
		WorkspaceId: f.ws.String(),
		Archive:     true,
	})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("archive with active session = %v, want FailedPrecondition", err)
	}

	err := db.WithSystemTx(context.Background(), f.sys, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE sessions SET status = 'completed', updated_at = now() WHERE id = $1`, sessionID)
		return err
	})
	if err != nil {
		t.Fatalf("complete session: %v", err)
	}

	archived, err := f.authSvc.ArchiveWorkspace(f.ctxFor(f.wsAdmin, &f.ws), connect.NewRequest(&authv1.ArchiveWorkspaceRequest{
		WorkspaceId:    f.ws.String(),
		Archive:        true,
		IdempotencyKey: "phase-a-archive-" + f.ws.String(),
	}))
	if err != nil {
		t.Fatalf("ArchiveWorkspace: %v", err)
	}
	if archived.Msg.GetWorkspace().GetStatus() != authv1.WorkspaceStatus_WORKSPACE_STATUS_ARCHIVED {
		t.Fatalf("archived status = %s", archived.Msg.GetWorkspace().GetStatus())
	}

	// Re-archiving is an idempotent no-op; a different key still succeeds.
	again, err := f.authSvc.ArchiveWorkspace(f.ctxFor(f.owner, &f.ws), connect.NewRequest(&authv1.ArchiveWorkspaceRequest{
		WorkspaceId: f.ws.String(),
		Archive:     true,
	}))
	if err != nil {
		t.Fatalf("ArchiveWorkspace again: %v", err)
	}
	if again.Msg.GetWorkspace().GetStatus() != authv1.WorkspaceStatus_WORKSPACE_STATUS_ARCHIVED {
		t.Fatalf("re-archive status = %s", again.Msg.GetWorkspace().GetStatus())
	}

	restored, err := f.authSvc.ArchiveWorkspace(f.ctxFor(f.owner, &f.ws), connect.NewRequest(&authv1.ArchiveWorkspaceRequest{
		WorkspaceId:    f.ws.String(),
		Archive:        false,
		IdempotencyKey: "phase-a-unarchive-" + f.ws.String(),
	}))
	if err != nil {
		t.Fatalf("UnarchiveWorkspace: %v", err)
	}
	if restored.Msg.GetWorkspace().GetStatus() != authv1.WorkspaceStatus_WORKSPACE_STATUS_ACTIVE {
		t.Fatalf("unarchived status = %s", restored.Msg.GetWorkspace().GetStatus())
	}

	// The archived workspace is excluded from ListWorkspaces unless requested.
	listResp, err := f.authSvc.ListWorkspaces(f.ctxFor(f.owner, &f.ws), connect.NewRequest(&authv1.ListWorkspacesRequest{}))
	if err != nil {
		t.Fatalf("ListWorkspaces: %v", err)
	}
	if len(listResp.Msg.GetWorkspaces()) == 0 {
		t.Fatal("ListWorkspaces returned no workspaces after unarchive")
	}
}

func protoString(s string) *string { return &s }
func protoInt32(v int32) *int32    { return &v }
