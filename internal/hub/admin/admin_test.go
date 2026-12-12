package admin_test

import (
	"strings"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
)

func TestListWorkspaceMembersRBACAndRoster(t *testing.T) {
	f := newFixture(t)

	resp, err := f.adminSvc.ListWorkspaceMembers(f.ctxFor(f.wsAdmin, &f.ws), connect.NewRequest(&adminv1.ListWorkspaceMembersRequest{
		WorkspaceId: f.ws.String(),
	}))
	if err != nil {
		t.Fatalf("ListWorkspaceMembers as workspace admin: %v", err)
	}
	if got := resp.Msg.GetTotalCount(); got != 4 {
		t.Fatalf("member total = %d, want 4", got)
	}
	roles := map[string]authv1.WorkspaceRole{}
	ids := map[string]bool{}
	for _, m := range resp.Msg.GetMembers() {
		roles[m.GetUserId()] = m.GetRole()
		ids[m.GetUserId()] = true
		if m.GetEmail() == "" && m.GetDisplayName() == "" {
			t.Fatalf("member %s has neither email nor display name", m.GetUserId())
		}
	}
	if roles[f.wsAdmin.String()] != authv1.WorkspaceRole_WORKSPACE_ROLE_ADMIN {
		t.Fatalf("workspace admin role = %s", roles[f.wsAdmin.String()])
	}
	if roles[f.viewer.String()] != authv1.WorkspaceRole_WORKSPACE_ROLE_VIEWER {
		t.Fatalf("viewer role = %s", roles[f.viewer.String()])
	}
	if ids[f.outsider.String()] {
		t.Fatal("member roster leaked a user outside the workspace")
	}

	// Query filter narrows by email without changing total semantics.
	filtered, err := f.adminSvc.ListWorkspaceMembers(f.ctxFor(f.owner, &f.ws), connect.NewRequest(&adminv1.ListWorkspaceMembersRequest{
		WorkspaceId: f.ws.String(),
		Query:       f.member.String(),
	}))
	if err != nil {
		t.Fatalf("ListWorkspaceMembers filtered: %v", err)
	}
	if len(filtered.Msg.GetMembers()) != 1 || filtered.Msg.GetMembers()[0].GetUserId() != f.member.String() {
		t.Fatalf("filtered members = %+v, want only %s", filtered.Msg.GetMembers(), f.member)
	}

	if _, err := f.adminSvc.ListWorkspaceMembers(f.ctxFor(f.member, &f.ws), connect.NewRequest(&adminv1.ListWorkspaceMembersRequest{WorkspaceId: f.ws.String()})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("member roster read = %v, want PermissionDenied", err)
	}
	if _, err := f.adminSvc.ListWorkspaceMembers(f.ctxFor(f.viewer, &f.ws), connect.NewRequest(&adminv1.ListWorkspaceMembersRequest{WorkspaceId: f.ws.String()})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("viewer roster read = %v, want PermissionDenied", err)
	}
	// Cross-workspace: a member of another workspace cannot read this roster.
	if _, err := f.adminSvc.ListWorkspaceMembers(f.ctxFor(f.outsider, &f.ws), connect.NewRequest(&adminv1.ListWorkspaceMembersRequest{WorkspaceId: f.ws.String()})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("cross-workspace roster read = %v, want PermissionDenied", err)
	}
	// Header/body mismatch is rejected before any read.
	if _, err := f.adminSvc.ListWorkspaceMembers(f.ctxFor(f.owner, &f.otherWS), connect.NewRequest(&adminv1.ListWorkspaceMembersRequest{WorkspaceId: f.ws.String()})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("scope mismatch roster read = %v, want PermissionDenied", err)
	}
}

func TestListUsersSystemAdminOnly(t *testing.T) {
	f := newFixture(t)

	resp, err := f.adminSvc.ListUsers(f.ctxFor(f.owner, nil), connect.NewRequest(&adminv1.ListUsersRequest{}))
	if err != nil {
		t.Fatalf("ListUsers as system owner: %v", err)
	}
	if resp.Msg.GetTotalCount() < 5 {
		t.Fatalf("user total = %d, want at least 5 seeded users", resp.Msg.GetTotalCount())
	}
	for _, u := range resp.Msg.GetUsers() {
		if u.GetId() == "" || u.GetSystemRole() == authv1.SystemRole_SYSTEM_ROLE_UNSPECIFIED {
			t.Fatalf("incomplete user summary: %+v", u)
		}
		if strings.Contains(strings.ToLower(u.GetEmail()), "password") {
			t.Fatalf("user projection looks like it leaked credentials: %q", u.GetEmail())
		}
	}

	filtered, err := f.adminSvc.ListUsers(f.ctxFor(f.owner, nil), connect.NewRequest(&adminv1.ListUsersRequest{
		Query:      f.member.String(),
		SystemRole: authv1.SystemRole_SYSTEM_ROLE_MEMBER,
		Status:     authv1.UserStatus_USER_STATUS_ACTIVE,
	}))
	if err != nil {
		t.Fatalf("ListUsers filtered: %v", err)
	}
	if filtered.Msg.GetTotalCount() != 1 || filtered.Msg.GetUsers()[0].GetId() != f.member.String() {
		t.Fatalf("filtered users = %+v total=%d, want only %s", filtered.Msg.GetUsers(), filtered.Msg.GetTotalCount(), f.member)
	}

	// A system member is denied even when they are a workspace owner/admin.
	if _, err := f.adminSvc.ListUsers(f.ctxFor(f.wsAdmin, nil), connect.NewRequest(&adminv1.ListUsersRequest{})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("member ListUsers = %v, want PermissionDenied", err)
	}
	if _, err := f.adminSvc.ListUsers(f.ctxFor(f.outsider, &f.otherWS), connect.NewRequest(&adminv1.ListUsersRequest{})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("outsider ListUsers = %v, want PermissionDenied", err)
	}
}

func TestListDevicesWorkspaceScoped(t *testing.T) {
	f := newFixture(t)

	resp, err := f.adminSvc.ListDevices(f.ctxFor(f.member, &f.ws), connect.NewRequest(&adminv1.ListDevicesRequest{
		WorkspaceId: f.ws.String(),
	}))
	if err != nil {
		t.Fatalf("ListDevices as member: %v", err)
	}
	if resp.Msg.GetTotalCount() != 1 || len(resp.Msg.GetDevices()) != 1 {
		t.Fatalf("devices = %d total=%d, want only the granted live device", len(resp.Msg.GetDevices()), resp.Msg.GetTotalCount())
	}
	device := resp.Msg.GetDevices()[0]
	if device.GetId() != f.deviceGranted.String() {
		t.Fatalf("device id = %s, want %s", device.GetId(), f.deviceGranted)
	}
	if device.GetOwnerUserId() != f.owner.String() || device.GetProtocolVersion() == "" {
		t.Fatalf("device projection incomplete: %+v", device)
	}
	if len(device.GetEndpoints()) != 1 || device.GetEndpoints()[0].GetPort() != 5010 || device.GetEndpoints()[0].GetServiceType() != "agent_runtime" {
		t.Fatalf("endpoints = %+v, want one agent_runtime:5010", device.GetEndpoints())
	}
	if len(device.GetWorkspaceGrants()) != 1 || device.GetWorkspaceGrants()[0].GetWorkspaceId() != f.ws.String() {
		t.Fatalf("grants = %+v, want only workspace %s", device.GetWorkspaceGrants(), f.ws)
	}

	// No secret or fingerprint material may appear in the wire projection.
	raw, err := protojson.Marshal(resp.Msg)
	if err != nil {
		t.Fatalf("marshal device response: %v", err)
	}
	for _, forbidden := range []string{f.deviceFingerprint, f.pskSecretID, "wg_public_key", "wg_psk"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("device response leaked %q: %s", forbidden, raw)
		}
	}

	withRevoked, err := f.adminSvc.ListDevices(f.ctxFor(f.viewer, &f.ws), connect.NewRequest(&adminv1.ListDevicesRequest{
		WorkspaceId:    f.ws.String(),
		IncludeRevoked: true,
	}))
	if err != nil {
		t.Fatalf("ListDevices include revoked: %v", err)
	}
	if withRevoked.Msg.GetTotalCount() != 2 {
		t.Fatalf("device total with revoked = %d, want 2", withRevoked.Msg.GetTotalCount())
	}
	for _, d := range withRevoked.Msg.GetDevices() {
		if d.GetId() == f.deviceForeign.String() {
			t.Fatal("cross-tenant device leaked into workspace listing")
		}
	}

	revokedOnly, err := f.adminSvc.ListDevices(f.ctxFor(f.member, &f.ws), connect.NewRequest(&adminv1.ListDevicesRequest{
		WorkspaceId:    f.ws.String(),
		IncludeRevoked: true,
		Status:         adminv1.DeviceStatus_DEVICE_STATUS_REVOKED,
	}))
	if err != nil {
		t.Fatalf("ListDevices status filter: %v", err)
	}
	if len(revokedOnly.Msg.GetDevices()) != 1 || revokedOnly.Msg.GetDevices()[0].GetId() != f.deviceRevoked.String() {
		t.Fatalf("revoked filter = %+v, want only %s", revokedOnly.Msg.GetDevices(), f.deviceRevoked)
	}

	if _, err := f.adminSvc.ListDevices(f.ctxFor(f.outsider, &f.otherWS), connect.NewRequest(&adminv1.ListDevicesRequest{WorkspaceId: f.ws.String()})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("cross-workspace device read = %v, want PermissionDenied", err)
	}
}

func TestListAgentsWorkspaceAndGlobal(t *testing.T) {
	f := newFixture(t)

	resp, err := f.adminSvc.ListAgents(f.ctxFor(f.viewer, &f.ws), connect.NewRequest(&adminv1.ListAgentsRequest{
		WorkspaceId: f.ws.String(),
	}))
	if err != nil {
		t.Fatalf("ListAgents as viewer: %v", err)
	}
	if resp.Msg.GetTotalCount() != 2 || len(resp.Msg.GetAgents()) != 2 {
		t.Fatalf("agents = %d total=%d, want workspace + global", len(resp.Msg.GetAgents()), resp.Msg.GetTotalCount())
	}
	var sawWorkspace, sawGlobal bool
	for _, agent := range resp.Msg.GetAgents() {
		if agent.GetModelDisplayName() != "Phase A Model" {
			t.Fatalf("agent %s model display = %q", agent.GetId(), agent.GetModelDisplayName())
		}
		if agent.GetDefaultBudgetUsd() == "" {
			t.Fatalf("agent %s has empty default budget", agent.GetId())
		}
		switch agent.GetId() {
		case f.agentID.String():
			sawWorkspace = true
			if agent.GetWorkspaceId() != f.ws.String() || agent.GetSystemPrompt() != "workspace prompt" {
				t.Fatalf("workspace agent projection = %+v", agent)
			}
		case f.globalAgentID.String():
			sawGlobal = true
			if agent.GetWorkspaceId() != "" {
				t.Fatalf("global agent workspace_id = %q, want empty", agent.GetWorkspaceId())
			}
		}
	}
	if !sawWorkspace || !sawGlobal {
		t.Fatalf("workspace agent seen=%v global agent seen=%v", sawWorkspace, sawGlobal)
	}

	workspaceOnly, err := f.adminSvc.ListAgents(f.ctxFor(f.member, &f.ws), connect.NewRequest(&adminv1.ListAgentsRequest{
		WorkspaceId:   f.ws.String(),
		IncludeGlobal: boolPtr(false),
	}))
	if err != nil {
		t.Fatalf("ListAgents workspace only: %v", err)
	}
	if workspaceOnly.Msg.GetTotalCount() != 1 || workspaceOnly.Msg.GetAgents()[0].GetId() != f.agentID.String() {
		t.Fatalf("include_global=false agents = %+v", workspaceOnly.Msg.GetAgents())
	}

	if _, err := f.adminSvc.ListAgents(f.ctxFor(f.outsider, &f.otherWS), connect.NewRequest(&adminv1.ListAgentsRequest{WorkspaceId: f.ws.String()})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("cross-workspace agent read = %v, want PermissionDenied", err)
	}
}

func boolPtr(v bool) *bool { return &v }
