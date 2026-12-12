package real_e2e

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
	"google.golang.org/protobuf/encoding/protojson"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	"github.com/devcxl/agent-mesh/gen/proto/auth/v1/authv1connect"
)

// testAdminPhaseA drives the admin-console Phase A RPCs through the real public
// listener of the built Hub process: roster, device/agent reads, workspace
// update, archive/unarchive, and cross-tenant denial/absence.
func testAdminPhaseA(t *testing.T, f *e2eFixture) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	// Every call below uses the public HTTPS/HTTP plane, not the internal one.
	public := newClients(f.publicURL, f.ownerCfg.AccessToken, f.boot.WorkspaceID)

	members, err := public.admin.ListWorkspaceMembers(ctx, connect.NewRequest(&adminv1.ListWorkspaceMembersRequest{
		WorkspaceId: f.boot.WorkspaceID,
	}))
	if err != nil {
		t.Fatalf("public ListWorkspaceMembers: %v", err)
	}
	if members.Msg.GetTotalCount() == 0 {
		t.Fatal("workspace roster is empty")
	}
	sawOwner := false
	for _, m := range members.Msg.GetMembers() {
		if m.GetEmail() == f.ownerEmail && m.GetRole() == authv1.WorkspaceRole_WORKSPACE_ROLE_OWNER {
			sawOwner = true
		}
	}
	if !sawOwner {
		t.Fatalf("workspace roster has no owner entry for %s: %+v", f.ownerEmail, members.Msg.GetMembers())
	}

	devices, err := public.admin.ListDevices(ctx, connect.NewRequest(&adminv1.ListDevicesRequest{
		WorkspaceId: f.boot.WorkspaceID,
	}))
	if err != nil {
		t.Fatalf("public ListDevices: %v", err)
	}
	if devices.Msg.GetTotalCount() == 0 {
		t.Fatal("granted device is absent from the workspace device listing")
	}
	var sawEnrolled bool
	for _, d := range devices.Msg.GetDevices() {
		if d.GetId() == f.device.DeviceID {
			sawEnrolled = true
			if len(d.GetWorkspaceGrants()) == 0 || d.GetWorkspaceGrants()[0].GetWorkspaceId() != f.boot.WorkspaceID {
				t.Fatalf("enrolled device grants = %+v, want workspace %s", d.GetWorkspaceGrants(), f.boot.WorkspaceID)
			}
		}
	}
	if !sawEnrolled {
		t.Fatalf("enrolled device %s missing from ListDevices", f.device.DeviceID)
	}
	rawDevices, err := protojson.Marshal(devices.Msg)
	if err != nil {
		t.Fatalf("marshal device listing: %v", err)
	}
	if strings.Contains(string(rawDevices), f.device.SessionToken) {
		t.Fatal("device listing leaked the device session token")
	}

	agents, err := public.admin.ListAgents(ctx, connect.NewRequest(&adminv1.ListAgentsRequest{
		WorkspaceId: f.boot.WorkspaceID,
	}))
	if err != nil {
		t.Fatalf("public ListAgents: %v", err)
	}
	var sawAgent bool
	for _, a := range agents.Msg.GetAgents() {
		if a.GetId() == f.agentID {
			sawAgent = true
			if a.GetModelDisplayName() == "" {
				t.Fatalf("agent %s has no model display name", a.GetId())
			}
		}
	}
	if !sawAgent {
		t.Fatalf("workspace agent %s missing from ListAgents", f.agentID)
	}

	// Owner updates the shared workspace name over the public plane.
	renamed := "Real E2E Admin " + uuid.NewString()[:8]
	updateResp, err := public.auth.UpdateWorkspace(ctx, connect.NewRequest(&authv1.UpdateWorkspaceRequest{
		Name:           protoString(renamed),
		IdempotencyKey: "real-e2e-admin-update-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("public UpdateWorkspace: %v", err)
	}
	if updateResp.Msg.GetWorkspace().GetName() != renamed {
		t.Fatalf("updated workspace name = %q, want %q", updateResp.Msg.GetWorkspace().GetName(), renamed)
	}
	listed, err := public.auth.ListWorkspaces(ctx, connect.NewRequest(&authv1.ListWorkspacesRequest{}))
	if err != nil {
		t.Fatalf("public ListWorkspaces: %v", err)
	}
	seenRenamed := false
	for _, ws := range listed.Msg.GetWorkspaces() {
		if ws.GetId() == f.boot.WorkspaceID && ws.GetName() == renamed {
			seenRenamed = true
		}
	}
	if !seenRenamed {
		t.Fatalf("ListWorkspaces does not reflect the updated name %q", renamed)
	}

	// A throwaway workspace can be archived and unarchived; a device granted
	// only to the original workspace must be absent there.
	throwaway, err := public.auth.CreateWorkspace(ctx, connect.NewRequest(&authv1.CreateWorkspaceRequest{
		Name:           "Real E2E Throwaway " + uuid.NewString()[:8],
		WorkspaceMode:  authv1.WorkspaceMode_WORKSPACE_MODE_TEAM,
		IdempotencyKey: "real-e2e-throwaway-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("CreateWorkspace throwaway: %v", err)
	}
	throwawayID := throwaway.Msg.GetWorkspace().GetId()
	throwawayClients := newClients(f.publicURL, f.ownerCfg.AccessToken, throwawayID)

	throwawayDevices, err := throwawayClients.admin.ListDevices(ctx, connect.NewRequest(&adminv1.ListDevicesRequest{
		WorkspaceId: throwawayID,
	}))
	if err != nil {
		t.Fatalf("ListDevices throwaway: %v", err)
	}
	if throwawayDevices.Msg.GetTotalCount() != 0 {
		t.Fatalf("throwaway workspace leaked %d device(s) from another tenant", throwawayDevices.Msg.GetTotalCount())
	}
	throwawayAgents, err := throwawayClients.admin.ListAgents(ctx, connect.NewRequest(&adminv1.ListAgentsRequest{
		WorkspaceId: throwawayID,
	}))
	if err != nil {
		t.Fatalf("ListAgents throwaway: %v", err)
	}
	for _, a := range throwawayAgents.Msg.GetAgents() {
		if a.GetId() == f.agentID {
			t.Fatal("throwaway workspace listing leaked the original workspace agent")
		}
	}

	archived, err := throwawayClients.auth.ArchiveWorkspace(ctx, connect.NewRequest(&authv1.ArchiveWorkspaceRequest{
		WorkspaceId:    throwawayID,
		Archive:        true,
		IdempotencyKey: "real-e2e-archive-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("ArchiveWorkspace: %v", err)
	}
	if archived.Msg.GetWorkspace().GetStatus() != authv1.WorkspaceStatus_WORKSPACE_STATUS_ARCHIVED {
		t.Fatalf("archived status = %s", archived.Msg.GetWorkspace().GetStatus())
	}
	restored, err := throwawayClients.auth.ArchiveWorkspace(ctx, connect.NewRequest(&authv1.ArchiveWorkspaceRequest{
		WorkspaceId:    throwawayID,
		Archive:        false,
		IdempotencyKey: "real-e2e-unarchive-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("unarchive workspace: %v", err)
	}
	if restored.Msg.GetWorkspace().GetStatus() != authv1.WorkspaceStatus_WORKSPACE_STATUS_ACTIVE {
		t.Fatalf("unarchived status = %s", restored.Msg.GetWorkspace().GetStatus())
	}

	// Body/header mismatch is denied before any read.
	if _, err := newClients(f.publicURL, f.ownerCfg.AccessToken, f.boot.WorkspaceID).admin.ListWorkspaceMembers(
		ctx, connect.NewRequest(&adminv1.ListWorkspaceMembersRequest{WorkspaceId: throwawayID}),
	); connect.CodeOf(err) != connect.CodePermissionDenied && connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("cross-workspace roster request = %v, want a scope-mismatch denial", err)
	}

	// A user who belongs to no workspace is denied tenant-wide reads.
	foreignEmail := "real-e2e-foreign-" + strings.ReplaceAll(uuid.NewString(), "-", "") + "@example.invalid"
	foreignPassword := uuid.NewString()
	f.h.secretTaint = append(f.h.secretTaint, foreignPassword)
	hash, err := bcrypt.GenerateFromPassword([]byte(foreignPassword), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("hash foreign password: %v", err)
	}
	if _, err := f.h.adminPool.Exec(ctx, `
		INSERT INTO users (email, display_name, system_role, status, auth_provider, password_hash)
		VALUES ($1, 'Real E2E Foreign', 'member', 'active', 'local', $2)`,
		foreignEmail, string(hash)); err != nil {
		t.Fatalf("seed foreign user: %v", err)
	}
	bareAuth := authv1connect.NewAuthServiceClient(&http.Client{Timeout: 30 * time.Second}, f.publicURL)
	login, err := bareAuth.LoginLocal(ctx, connect.NewRequest(&authv1.LoginLocalRequest{
		Email:             foreignEmail,
		Password:          foreignPassword,
		DeviceFingerprint: "real-e2e-foreign-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("foreign LoginLocal: %v", err)
	}
	f.h.secretTaint = append(f.h.secretTaint, login.Msg.GetAccessToken())
	foreign := newClients(f.publicURL, login.Msg.GetAccessToken(), f.boot.WorkspaceID)
	if _, err := foreign.admin.ListWorkspaceMembers(ctx, connect.NewRequest(&adminv1.ListWorkspaceMembersRequest{
		WorkspaceId: f.boot.WorkspaceID,
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("foreign-member roster read = %v, want PermissionDenied", err)
	}
	if _, err := foreign.admin.ListDevices(ctx, connect.NewRequest(&adminv1.ListDevicesRequest{
		WorkspaceId: f.boot.WorkspaceID,
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("foreign-member device read = %v, want PermissionDenied", err)
	}
	if _, err := foreign.admin.ListUsers(ctx, connect.NewRequest(&adminv1.ListUsersRequest{})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("foreign-member ListUsers = %v, want PermissionDenied", err)
	}
}

func protoString(s string) *string { return &s }
