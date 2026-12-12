package hubclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	"github.com/devcxl/agent-mesh/gen/proto/admin/v1/adminv1connect"
	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	enrollmentv1 "github.com/devcxl/agent-mesh/gen/proto/enrollment/v1"
	"github.com/devcxl/agent-mesh/gen/proto/enrollment/v1/enrollmentv1connect"
)

type adminStub struct {
	adminv1connect.UnimplementedAdminServiceHandler

	memberResp *adminv1.ListWorkspaceMembersResponse
	memberErr  error
	userResp   *adminv1.ListUsersResponse
	userErr    error
	deviceResp *adminv1.ListDevicesResponse
	deviceErr  error
	agentResp  *adminv1.ListAgentsResponse
	agentErr   error
	lastMember *adminv1.ListWorkspaceMembersRequest
	lastDevice *adminv1.ListDevicesRequest
	lastAgent  *adminv1.ListAgentsRequest
}

func (s *adminStub) ListWorkspaceMembers(_ context.Context, req *connect.Request[adminv1.ListWorkspaceMembersRequest]) (*connect.Response[adminv1.ListWorkspaceMembersResponse], error) {
	s.lastMember = req.Msg
	if s.memberErr != nil {
		return nil, s.memberErr
	}
	return connect.NewResponse(s.memberResp), nil
}

func (s *adminStub) ListUsers(_ context.Context, _ *connect.Request[adminv1.ListUsersRequest]) (*connect.Response[adminv1.ListUsersResponse], error) {
	if s.userErr != nil {
		return nil, s.userErr
	}
	if s.userResp != nil {
		return connect.NewResponse(s.userResp), nil
	}
	return connect.NewResponse(&adminv1.ListUsersResponse{}), nil
}

func (s *adminStub) ListDevices(_ context.Context, req *connect.Request[adminv1.ListDevicesRequest]) (*connect.Response[adminv1.ListDevicesResponse], error) {
	s.lastDevice = req.Msg
	if s.deviceErr != nil {
		return nil, s.deviceErr
	}
	return connect.NewResponse(s.deviceResp), nil
}

func (s *adminStub) ListAgents(_ context.Context, req *connect.Request[adminv1.ListAgentsRequest]) (*connect.Response[adminv1.ListAgentsResponse], error) {
	s.lastAgent = req.Msg
	if s.agentErr != nil {
		return nil, s.agentErr
	}
	return connect.NewResponse(s.agentResp), nil
}

type enrollmentStub struct {
	tokenResp  *enrollmentv1.CreateEnrollmentTokenResponse
	tokenErr   error
	revoked    bool
	lastToken  *enrollmentv1.CreateEnrollmentTokenRequest
	lastRevoke *enrollmentv1.RevokeDeviceRequest
}

func (s *enrollmentStub) CreateEnrollmentToken(_ context.Context, req *connect.Request[enrollmentv1.CreateEnrollmentTokenRequest]) (*connect.Response[enrollmentv1.CreateEnrollmentTokenResponse], error) {
	s.lastToken = req.Msg
	if s.tokenErr != nil {
		return nil, s.tokenErr
	}
	return connect.NewResponse(s.tokenResp), nil
}

func (s *enrollmentStub) JoinMesh(context.Context, *connect.Request[enrollmentv1.JoinMeshRequest]) (*connect.Response[enrollmentv1.JoinMeshResponse], error) {
	return connect.NewResponse(&enrollmentv1.JoinMeshResponse{}), nil
}

func (s *enrollmentStub) RevokeDevice(_ context.Context, req *connect.Request[enrollmentv1.RevokeDeviceRequest]) (*connect.Response[enrollmentv1.RevokeDeviceResponse], error) {
	s.lastRevoke = req.Msg
	return connect.NewResponse(&enrollmentv1.RevokeDeviceResponse{Revoked: s.revoked, DeviceId: req.Msg.GetDeviceId()}), nil
}

func newAdminTestClient(t *testing.T, admin *adminStub, enrollment *enrollmentStub) *Client {
	t.Helper()
	mux := http.NewServeMux()
	adminPath, adminHandler := adminv1connect.NewAdminServiceHandler(admin)
	mux.Handle(adminPath, adminHandler)
	enrollmentPath, enrollmentHandler := enrollmentv1connect.NewEnrollmentServiceHandler(enrollment)
	mux.Handle(enrollmentPath, enrollmentHandler)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	now := time.Unix(1_700_000_000, 0)
	client, err := New(Config{
		BaseURL:  server.URL,
		Store:    &MemoryTokenStore{},
		DeviceID: "desktop-test",
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := client.SaveTokens(context.Background(), Tokens{
		AccessToken:  "access",
		RefreshToken: "refresh",
		ExpiresAt:    now.Add(time.Hour),
	}); err != nil {
		t.Fatalf("SaveTokens: %v", err)
	}
	return client
}

func TestListWorkspaceMembersMapsRoster(t *testing.T) {
	created := time.Unix(1_700_000_000, 0)
	stub := &adminStub{memberResp: &adminv1.ListWorkspaceMembersResponse{
		TotalCount: 2,
		Members: []*adminv1.WorkspaceMemberSummary{
			{
				UserId: "u-1", Email: "ada@example.invalid", DisplayName: "Ada",
				Role:      authv1.WorkspaceRole_WORKSPACE_ROLE_OWNER,
				CreatedAt: timestamppb.New(created),
			},
			{UserId: "u-2", Email: "bob@example.invalid", Role: authv1.WorkspaceRole_WORKSPACE_ROLE_MEMBER},
		},
	}}
	client := newAdminTestClient(t, stub, &enrollmentStub{})

	page, err := client.ListWorkspaceMembers(context.Background(), "ws-1", "ada", 25, 5)
	if err != nil {
		t.Fatalf("ListWorkspaceMembers: %v", err)
	}
	if stub.lastMember.GetWorkspaceId() != "ws-1" || stub.lastMember.GetQuery() != "ada" ||
		stub.lastMember.GetLimit() != 25 || stub.lastMember.GetOffset() != 5 {
		t.Fatalf("request = %+v", stub.lastMember)
	}
	if page.Total != 2 || len(page.Members) != 2 {
		t.Fatalf("page = %+v", page)
	}
	if page.Members[0].Role != "owner" || page.Members[1].Role != "member" {
		t.Fatalf("roles = %q/%q", page.Members[0].Role, page.Members[1].Role)
	}
	if !page.Members[0].CreatedAt.Equal(created) {
		t.Fatalf("created = %v", page.Members[0].CreatedAt)
	}
}

func TestListUsersMapsSystemFields(t *testing.T) {
	stub := &adminStub{userResp: &adminv1.ListUsersResponse{
		TotalCount: 1,
		Users: []*adminv1.SystemUserSummary{{
			Id: "u-1", Email: "ada@example.invalid", DisplayName: "Ada",
			SystemRole:   authv1.SystemRole_SYSTEM_ROLE_ADMIN,
			Status:       authv1.UserStatus_USER_STATUS_ACTIVE,
			AuthProvider: authv1.AuthProvider_AUTH_PROVIDER_LOCAL,
			CreatedAt:    timestamppb.New(time.Unix(1_700_000_000, 0)),
		}},
	}}
	client := newAdminTestClient(t, stub, &enrollmentStub{})

	page, err := client.ListUsers(context.Background(), "ada", 20, 0)
	if err != nil {
		t.Fatalf("ListUsers: %v", err)
	}
	if page.Total != 1 || len(page.Users) != 1 {
		t.Fatalf("page = %+v", page)
	}
	user := page.Users[0]
	if user.SystemRole != "admin" || user.Status != "active" || user.AuthProvider != "local" {
		t.Fatalf("user = %+v", user)
	}
}

func TestListDevicesMapsGrantsAndEndpoints(t *testing.T) {
	stub := &adminStub{deviceResp: &adminv1.ListDevicesResponse{
		TotalCount: 1,
		Devices: []*adminv1.DeviceSummary{{
			Id: "d-1", Name: "builder", DeviceType: "server_node", AclRole: "worker_node",
			Status: "online", OwnerUserId: "u-1", WgIp: "10.8.0.2", ProtocolVersion: "v2",
			LastSeenAt:           timestamppb.New(time.Unix(1_700_000_000, 0)),
			SupportedBuiltinKeys: []string{"fs.read"},
			WorkspaceGrants: []*adminv1.DeviceWorkspaceGrant{{
				WorkspaceId: "ws-1",
				AccessMode:  authv1.DeviceAccessMode_DEVICE_ACCESS_MODE_EXECUTE,
			}, {
				WorkspaceId: "ws-2",
				AccessMode:  authv1.DeviceAccessMode_DEVICE_ACCESS_MODE_READ_ONLY,
			}},
			Endpoints: []*adminv1.DeviceEndpointSummary{{
				ServiceType: "agent_runtime", Protocol: "grpc", Port: 5010, HealthStatus: "healthy",
			}},
		}},
	}}
	client := newAdminTestClient(t, stub, &enrollmentStub{})

	page, err := client.ListDevices(context.Background(), ListDevicesInput{
		WorkspaceID: "ws-1", IncludeRevoked: true, Status: "online", Limit: 10,
	})
	if err != nil {
		t.Fatalf("ListDevices: %v", err)
	}
	if !stub.lastDevice.GetIncludeRevoked() ||
		stub.lastDevice.GetStatus() != adminv1.DeviceStatus_DEVICE_STATUS_ONLINE {
		t.Fatalf("request = %+v", stub.lastDevice)
	}
	if len(page.Devices) != 1 {
		t.Fatalf("devices = %+v", page.Devices)
	}
	device := page.Devices[0]
	if device.Status != "online" || len(device.Grants) != 2 ||
		device.Grants[0].AccessMode != "execute" || device.Grants[1].AccessMode != "read_only" {
		t.Fatalf("device = %+v", device)
	}
	if len(device.Endpoints) != 1 || device.Endpoints[0].ServiceType != "agent_runtime" {
		t.Fatalf("endpoints = %+v", device.Endpoints)
	}
}

func TestListAgentsMapsReadOnlyProjection(t *testing.T) {
	stub := &adminStub{agentResp: &adminv1.ListAgentsResponse{
		TotalCount: 1,
		Agents: []*adminv1.AgentSummary{{
			Id: "a-1", WorkspaceId: "ws-1", Name: "coder", ModelId: "m-1",
			ModelDisplayName: "E2E Model", IsDefault: true, MaxSteps: 12,
			DefaultBudgetUsd: "3.000000", ToolKeys: []string{"fs.read", "shell"},
			SystemPrompt: "be useful",
		}},
	}}
	client := newAdminTestClient(t, stub, &enrollmentStub{})

	page, err := client.ListAgents(context.Background(), ListAgentsInput{WorkspaceID: "ws-1", IncludeGlobal: false})
	if err != nil {
		t.Fatalf("ListAgents: %v", err)
	}
	if stub.lastAgent.GetIncludeGlobal() {
		t.Fatal("include_global should be false")
	}
	if len(page.Agents) != 1 {
		t.Fatalf("agents = %+v", page.Agents)
	}
	agent := page.Agents[0]
	if !agent.IsDefault || agent.DefaultBudgetUSD != "3.000000" ||
		len(agent.ToolKeys) != 2 || agent.SystemPrompt != "be useful" {
		t.Fatalf("agent = %+v", agent)
	}
}

func TestAdminReadsMapPermissionAndLastOwnerErrors(t *testing.T) {
	stub := &adminStub{memberErr: connect.NewError(connect.CodePermissionDenied, errors.New("workspace owner or admin role required"))}
	client := newAdminTestClient(t, stub, &enrollmentStub{})
	if _, err := client.ListWorkspaceMembers(context.Background(), "ws-1", "", 0, 0); !IsPermissionDenied(err) {
		t.Fatalf("permission error = %v", err)
	}

	deviceStub := &adminStub{deviceErr: connect.NewError(connect.CodeFailedPrecondition, errors.New("cannot remove the last owner of a workspace"))}
	client = newAdminTestClient(t, deviceStub, &enrollmentStub{})
	if _, err := client.ListDevices(context.Background(), ListDevicesInput{WorkspaceID: "ws-1"}); !IsLastOwner(err) {
		t.Fatalf("last owner error = %v", err)
	}
}

func TestCreateEnrollmentTokenAndRevokeDevice(t *testing.T) {
	expires := time.Unix(1_700_000_600, 0)
	enrollment := &enrollmentStub{tokenResp: &enrollmentv1.CreateEnrollmentTokenResponse{
		TokenId:        "t-1",
		PlaintextToken: "plain-secret",
		AclRole:        enrollmentv1.AclRole_ACL_ROLE_WORKER_NODE,
		WorkspaceIds:   []string{"ws-1"},
		ExpiresAt:      timestamppb.New(expires),
		JoinCommand:    "agent-node join --hub http://hub --token plain-secret",
	}, revoked: true}
	client := newAdminTestClient(t, &adminStub{}, enrollment)

	token, err := client.CreateEnrollmentToken(context.Background(), EnrollmentTokenInput{
		ACLRole:      "worker_node",
		WorkspaceIDs: []string{"ws-1"},
		Note:         "build box",
		TTLSeconds:   600,
	})
	if err != nil {
		t.Fatalf("CreateEnrollmentToken: %v", err)
	}
	if token.Plaintext != "plain-secret" || token.JoinCommand == "" || token.ACLRole != "worker_node" {
		t.Fatalf("token = %+v", token)
	}
	if !token.ExpiresAt.Equal(expires) {
		t.Fatalf("expires = %v", token.ExpiresAt)
	}
	if enrollment.lastToken.GetAclRole() != enrollmentv1.AclRole_ACL_ROLE_WORKER_NODE ||
		enrollment.lastToken.GetNote() != "build box" || enrollment.lastToken.GetTtlSeconds() != 600 {
		t.Fatalf("request = %+v", enrollment.lastToken)
	}

	revoked, err := client.RevokeDevice(context.Background(), "dev-1", "lost", "key-1")
	if err != nil || !revoked {
		t.Fatalf("RevokeDevice = %v/%v", revoked, err)
	}
	if enrollment.lastRevoke.GetDeviceId() != "dev-1" || enrollment.lastRevoke.GetReason() != "lost" {
		t.Fatalf("revoke request = %+v", enrollment.lastRevoke)
	}
}

func TestAdminEnumMappings(t *testing.T) {
	if got, err := workspaceModeEnum("team"); err != nil || got != authv1.WorkspaceMode_WORKSPACE_MODE_TEAM {
		t.Fatalf("team mode = %v/%v", got, err)
	}
	if got, err := workspaceModeEnum(""); err != nil || got != authv1.WorkspaceMode_WORKSPACE_MODE_PERSONAL {
		t.Fatalf("default mode = %v/%v", got, err)
	}
	if _, err := workspaceModeEnum("galaxy"); err == nil {
		t.Fatal("unknown mode must fail")
	}
	if got, err := workspaceRoleEnum("viewer"); err != nil || got != authv1.WorkspaceRole_WORKSPACE_ROLE_VIEWER {
		t.Fatalf("viewer role = %v/%v", got, err)
	}
	if got, err := deviceStatusEnum("busy"); err != nil || got != adminv1.DeviceStatus_DEVICE_STATUS_BUSY {
		t.Fatalf("busy status = %v/%v", got, err)
	}
	if got, err := deviceAccessModeEnum("read-only"); err != nil || got != authv1.DeviceAccessMode_DEVICE_ACCESS_MODE_READ_ONLY {
		t.Fatalf("read-only = %v/%v", got, err)
	}
	if got, err := enrollmentACLRoleEnum("owner_device"); err != nil || got != enrollmentv1.AclRole_ACL_ROLE_OWNER_DEVICE {
		t.Fatalf("owner device = %v/%v", got, err)
	}
	if _, err := enrollmentACLRoleEnum("god"); err == nil {
		t.Fatal("unknown ACL role must fail")
	}
}

func TestWorkspaceFromProtoMapsAdminFields(t *testing.T) {
	ws := workspaceFromProto(&authv1.Workspace{
		Id: "ws-1", Name: "Acme", Description: "d", Status: authv1.WorkspaceStatus_WORKSPACE_STATUS_ARCHIVED,
		WorkspaceMode:    authv1.WorkspaceMode_WORKSPACE_MODE_TEAM,
		MonthlyBudgetUsd: "100.000000", BudgetPeriodSpentUsd: "12.500000",
		MaxConcurrentSessions: 7, OwnerUserId: "u-1",
	})
	if ws.Status != "archived" || ws.Mode != "team" || ws.MonthlyBudgetUSD != "100.000000" ||
		ws.BudgetPeriodSpentUSD != "12.500000" || ws.MaxConcurrentSessions != 7 || ws.OwnerUserID != "u-1" {
		t.Fatalf("workspace = %+v", ws)
	}
}
