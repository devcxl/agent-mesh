package hubclient

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	enrollmentv1 "github.com/devcxl/agent-mesh/gen/proto/enrollment/v1"
)

// ErrLastOwner marks a roster mutation the Hub rejected because it would leave
// a workspace without an owner.
var ErrLastOwner = errors.New("hubclient: cannot remove or demote the last workspace owner")

// IsLastOwner reports whether err is the Hub's last-owner precondition.
func IsLastOwner(err error) bool { return errors.Is(err, ErrLastOwner) }

// WorkspaceMember is one row of the admin roster.
type WorkspaceMember struct {
	WorkspaceID string
	UserID      string
	Email       string
	DisplayName string
	Role        string
	CreatedAt   time.Time
}

// WorkspaceMemberPage is one page of ListWorkspaceMembers.
type WorkspaceMemberPage struct {
	Members []WorkspaceMember
	Total   int64
}

// SystemUser is one row of the system user list.
type SystemUser struct {
	ID           string
	Email        string
	DisplayName  string
	SystemRole   string
	Status       string
	AuthProvider string
	CreatedAt    time.Time
}

// SystemUserPage is one page of ListUsers.
type SystemUserPage struct {
	Users []SystemUser
	Total int64
}

// DeviceWorkspaceGrant is a device's access projection for one workspace.
type DeviceWorkspaceGrant struct {
	WorkspaceID string
	AccessMode  string
}

// DeviceEndpoint is a service endpoint advertised by a device.
type DeviceEndpoint struct {
	ServiceType       string
	Protocol          string
	Port              int32
	HealthStatus      string
	LastHealthCheckAt time.Time
}

// Device is the admin projection of a device. It never carries PSK, token or
// enrollment material.
type Device struct {
	ID                   string
	Name                 string
	DeviceType           string
	ACLRole              string
	Status               string
	OwnerUserID          string
	LastSeenAt           time.Time
	WGIP                 string
	WGLastHandshakeAt    time.Time
	ProtocolVersion      string
	SupportedBuiltinKeys []string
	Grants               []DeviceWorkspaceGrant
	Endpoints            []DeviceEndpoint
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

// DevicePage is one page of ListDevices.
type DevicePage struct {
	Devices []Device
	Total   int64
}

// Agent is the read-only admin projection of an agent.
type Agent struct {
	ID               string
	WorkspaceID      string
	Name             string
	RoleType         string
	ModelID          string
	ModelDisplayName string
	SystemPrompt     string
	IsDefault        bool
	MaxSteps         int32
	DefaultBudgetUSD string
	ToolKeys         []string
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// AgentPage is one page of ListAgents.
type AgentPage struct {
	Agents []Agent
	Total  int64
}

// ListDevicesInput filters the device list.
type ListDevicesInput struct {
	WorkspaceID    string
	IncludeRevoked bool
	Status         string
	Limit          int32
	Offset         int32
}

// ListAgentsInput filters the agent list.
type ListAgentsInput struct {
	WorkspaceID   string
	IncludeGlobal bool
	Limit         int32
	Offset        int32
}

// CreateWorkspaceInput is the create form payload.
type CreateWorkspaceInput struct {
	Name                  string
	Description           string
	Mode                  string
	MonthlyBudgetUSD      string
	MaxConcurrentSessions int32
	IdempotencyKey        string
}

// UpdateWorkspaceInput is the edit form payload. Every field is sent, so the
// form is a complete replacement of the editable fields.
type UpdateWorkspaceInput struct {
	WorkspaceID           string
	Name                  string
	Description           string
	Mode                  string
	MonthlyBudgetUSD      string
	MaxConcurrentSessions int32
	IdempotencyKey        string
}

// EnrollmentTokenInput is the create-token form payload.
type EnrollmentTokenInput struct {
	ACLRole        string
	WorkspaceIDs   []string
	TargetUserID   string
	Note           string
	TTLSeconds     int32
	IdempotencyKey string
}

// EnrollmentToken is the one-time result of CreateEnrollmentToken. The caller
// must show Plaintext/JoinCommand once and never persist or log them.
type EnrollmentToken struct {
	TokenID      string
	Plaintext    string
	JoinCommand  string
	ACLRole      string
	WorkspaceIDs []string
	TargetUserID string
	ExpiresAt    time.Time
}

// mapAdminError tags the Hub's role and last-owner rejections so the app can
// render precise copy. The raw message stays attached for diagnostics.
func mapAdminError(err error) error {
	if err == nil {
		return nil
	}
	switch connect.CodeOf(err) {
	case connect.CodePermissionDenied:
		return fmt.Errorf("%w: %v", ErrPermissionDenied, err)
	case connect.CodeFailedPrecondition:
		if strings.Contains(strings.ToLower(err.Error()), "last owner") {
			return fmt.Errorf("%w: %v", ErrLastOwner, err)
		}
	}
	return err
}

// ListAdminWorkspaces lists every workspace (including archived) the caller
// can read. It is the admin console's source for status/mode/budget.
func (c *Client) ListAdminWorkspaces(ctx context.Context) ([]Workspace, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return nil, err
	}
	var out []Workspace
	pageToken := ""
	for {
		token := pageToken
		resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[authv1.ListWorkspacesResponse], error) {
			return c.auth.ListWorkspaces(ctx, c.withAuth(connect.NewRequest(&authv1.ListWorkspacesRequest{
				IncludeArchived: true,
				PageSize:        100,
				PageToken:       token,
			})))
		})
		if err != nil {
			return nil, mapAdminError(err)
		}
		for _, ws := range resp.GetWorkspaces() {
			out = append(out, workspaceFromProto(ws))
		}
		next := resp.GetNextPageToken()
		if next == "" || next == pageToken {
			break
		}
		pageToken = next
	}
	return out, nil
}

// ListWorkspaceMembers reads a workspace roster. Only workspace owner/admin
// may call it; the Hub enforces that and returns PermissionDenied otherwise.
func (c *Client) ListWorkspaceMembers(ctx context.Context, workspaceID, query string, limit, offset int32) (WorkspaceMemberPage, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return WorkspaceMemberPage{}, err
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[adminv1.ListWorkspaceMembersResponse], error) {
		return c.admin.ListWorkspaceMembers(ctx, c.withAuth(connect.NewRequest(&adminv1.ListWorkspaceMembersRequest{
			WorkspaceId: workspaceID,
			Query:       query,
			Limit:       limit,
			Offset:      offset,
		})))
	})
	if err != nil {
		return WorkspaceMemberPage{}, mapAdminError(err)
	}
	page := WorkspaceMemberPage{Total: resp.GetTotalCount()}
	for _, member := range resp.GetMembers() {
		page.Members = append(page.Members, WorkspaceMember{
			WorkspaceID: workspaceID,
			UserID:      member.GetUserId(),
			Email:       member.GetEmail(),
			DisplayName: member.GetDisplayName(),
			Role:        normalizeEnum(member.GetRole().String(), "WORKSPACE_ROLE_"),
			CreatedAt:   timestampTime(member.GetCreatedAt()),
		})
	}
	return page, nil
}

// ListUsers reads the system user directory. Restricted to system owner/admin.
func (c *Client) ListUsers(ctx context.Context, query string, limit, offset int32) (SystemUserPage, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return SystemUserPage{}, err
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[adminv1.ListUsersResponse], error) {
		return c.admin.ListUsers(ctx, c.withAuth(connect.NewRequest(&adminv1.ListUsersRequest{
			Query:  query,
			Limit:  limit,
			Offset: offset,
		})))
	})
	if err != nil {
		return SystemUserPage{}, mapAdminError(err)
	}
	page := SystemUserPage{Total: resp.GetTotalCount()}
	for _, user := range resp.GetUsers() {
		page.Users = append(page.Users, SystemUser{
			ID:           user.GetId(),
			Email:        user.GetEmail(),
			DisplayName:  user.GetDisplayName(),
			SystemRole:   normalizeEnum(user.GetSystemRole().String(), "SYSTEM_ROLE_"),
			Status:       normalizeEnum(user.GetStatus().String(), "USER_STATUS_"),
			AuthProvider: normalizeEnum(user.GetAuthProvider().String(), "AUTH_PROVIDER_"),
			CreatedAt:    timestampTime(user.GetCreatedAt()),
		})
	}
	return page, nil
}

// ListDevices reads the devices granted to workspaceID. Access and endpoints
// stay scoped to that workspace; revoked devices are opt-in.
func (c *Client) ListDevices(ctx context.Context, in ListDevicesInput) (DevicePage, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return DevicePage{}, err
	}
	status, err := deviceStatusEnum(in.Status)
	if err != nil {
		return DevicePage{}, err
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[adminv1.ListDevicesResponse], error) {
		return c.admin.ListDevices(ctx, c.withAuth(connect.NewRequest(&adminv1.ListDevicesRequest{
			WorkspaceId:    in.WorkspaceID,
			IncludeRevoked: in.IncludeRevoked,
			Status:         status,
			Limit:          in.Limit,
			Offset:         in.Offset,
		})))
	})
	if err != nil {
		return DevicePage{}, mapAdminError(err)
	}
	page := DevicePage{Total: resp.GetTotalCount()}
	for _, device := range resp.GetDevices() {
		item := Device{
			ID:                   device.GetId(),
			Name:                 device.GetName(),
			DeviceType:           device.GetDeviceType(),
			ACLRole:              device.GetAclRole(),
			Status:               normalizeEnum(device.GetStatus(), "DEVICE_STATUS_"),
			OwnerUserID:          device.GetOwnerUserId(),
			LastSeenAt:           timestampTime(device.GetLastSeenAt()),
			WGIP:                 device.GetWgIp(),
			WGLastHandshakeAt:    timestampTime(device.GetWgLastHandshakeAt()),
			ProtocolVersion:      device.GetProtocolVersion(),
			SupportedBuiltinKeys: append([]string(nil), device.GetSupportedBuiltinKeys()...),
			CreatedAt:            timestampTime(device.GetCreatedAt()),
			UpdatedAt:            timestampTime(device.GetUpdatedAt()),
		}
		for _, grant := range device.GetWorkspaceGrants() {
			item.Grants = append(item.Grants, DeviceWorkspaceGrant{
				WorkspaceID: grant.GetWorkspaceId(),
				AccessMode:  normalizeEnum(grant.GetAccessMode().String(), "DEVICE_ACCESS_MODE_"),
			})
		}
		for _, endpoint := range device.GetEndpoints() {
			item.Endpoints = append(item.Endpoints, DeviceEndpoint{
				ServiceType:       endpoint.GetServiceType(),
				Protocol:          endpoint.GetProtocol(),
				Port:              endpoint.GetPort(),
				HealthStatus:      normalizeEnum(endpoint.GetHealthStatus(), "HEALTH_STATUS_"),
				LastHealthCheckAt: timestampTime(endpoint.GetLastHealthCheckAt()),
			})
		}
		page.Devices = append(page.Devices, item)
	}
	return page, nil
}

// ListAgents reads the workspace agents plus global agents by default.
func (c *Client) ListAgents(ctx context.Context, in ListAgentsInput) (AgentPage, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return AgentPage{}, err
	}
	includeGlobal := in.IncludeGlobal
	req := &adminv1.ListAgentsRequest{
		WorkspaceId:   in.WorkspaceID,
		IncludeGlobal: &includeGlobal,
		Limit:         in.Limit,
		Offset:        in.Offset,
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[adminv1.ListAgentsResponse], error) {
		return c.admin.ListAgents(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return AgentPage{}, mapAdminError(err)
	}
	page := AgentPage{Total: resp.GetTotalCount()}
	for _, agent := range resp.GetAgents() {
		page.Agents = append(page.Agents, Agent{
			ID:               agent.GetId(),
			WorkspaceID:      agent.GetWorkspaceId(),
			Name:             agent.GetName(),
			RoleType:         agent.GetRoleType(),
			ModelID:          agent.GetModelId(),
			ModelDisplayName: agent.GetModelDisplayName(),
			SystemPrompt:     agent.GetSystemPrompt(),
			IsDefault:        agent.GetIsDefault(),
			MaxSteps:         agent.GetMaxSteps(),
			DefaultBudgetUSD: agent.GetDefaultBudgetUsd(),
			ToolKeys:         append([]string(nil), agent.GetToolKeys()...),
			CreatedAt:        timestampTime(agent.GetCreatedAt()),
			UpdatedAt:        timestampTime(agent.GetUpdatedAt()),
		})
	}
	return page, nil
}

// CreateWorkspace creates a workspace owned by the signed-in user.
func (c *Client) CreateWorkspace(ctx context.Context, in CreateWorkspaceInput) (Workspace, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return Workspace{}, err
	}
	mode, err := workspaceModeEnum(in.Mode)
	if err != nil {
		return Workspace{}, err
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[authv1.CreateWorkspaceResponse], error) {
		return c.auth.CreateWorkspace(ctx, c.withAuth(connect.NewRequest(&authv1.CreateWorkspaceRequest{
			Name:                  in.Name,
			Description:           in.Description,
			WorkspaceMode:         mode,
			MonthlyBudgetUsd:      in.MonthlyBudgetUSD,
			MaxConcurrentSessions: in.MaxConcurrentSessions,
			IdempotencyKey:        in.IdempotencyKey,
		})))
	})
	if err != nil {
		return Workspace{}, mapAdminError(err)
	}
	return workspaceFromProto(resp.GetWorkspace()), nil
}

// UpdateWorkspace edits the current workspace's editable fields.
func (c *Client) UpdateWorkspace(ctx context.Context, in UpdateWorkspaceInput) (Workspace, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return Workspace{}, err
	}
	mode, err := workspaceModeEnum(in.Mode)
	if err != nil {
		return Workspace{}, err
	}
	workspaceID := in.WorkspaceID
	name := in.Name
	description := in.Description
	modeValue := mode
	budget := in.MonthlyBudgetUSD
	maxSessions := in.MaxConcurrentSessions
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[authv1.UpdateWorkspaceResponse], error) {
		return c.auth.UpdateWorkspace(ctx, c.withAuth(connect.NewRequest(&authv1.UpdateWorkspaceRequest{
			WorkspaceId:           &workspaceID,
			Name:                  &name,
			Description:           &description,
			WorkspaceMode:         &modeValue,
			MonthlyBudgetUsd:      &budget,
			MaxConcurrentSessions: &maxSessions,
			IdempotencyKey:        in.IdempotencyKey,
		})))
	})
	if err != nil {
		return Workspace{}, mapAdminError(err)
	}
	return workspaceFromProto(resp.GetWorkspace()), nil
}

// ArchiveWorkspace moves a workspace active <-> archived.
func (c *Client) ArchiveWorkspace(ctx context.Context, workspaceID string, archive bool, idempotencyKey string) (Workspace, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return Workspace{}, err
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[authv1.ArchiveWorkspaceResponse], error) {
		return c.auth.ArchiveWorkspace(ctx, c.withAuth(connect.NewRequest(&authv1.ArchiveWorkspaceRequest{
			WorkspaceId:    workspaceID,
			Archive:        archive,
			IdempotencyKey: idempotencyKey,
		})))
	})
	if err != nil {
		return Workspace{}, mapAdminError(err)
	}
	return workspaceFromProto(resp.GetWorkspace()), nil
}

// AddWorkspaceMember upserts a member by user id or e-mail.
func (c *Client) AddWorkspaceMember(ctx context.Context, workspaceID, userID, email, role, idempotencyKey string) (WorkspaceMember, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return WorkspaceMember{}, err
	}
	roleEnum, err := workspaceRoleEnum(role)
	if err != nil {
		return WorkspaceMember{}, err
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[authv1.ManageWorkspaceMemberResponse], error) {
		return c.auth.ManageWorkspaceMember(ctx, c.withAuth(connect.NewRequest(&authv1.ManageWorkspaceMemberRequest{
			WorkspaceId:    workspaceID,
			UserId:         userID,
			Email:          email,
			Role:           roleEnum,
			Action:         authv1.MembershipAction_MEMBERSHIP_ACTION_UPSERT,
			IdempotencyKey: idempotencyKey,
		})))
	})
	if err != nil {
		return WorkspaceMember{}, mapAdminError(err)
	}
	membership := resp.GetMembership()
	return WorkspaceMember{
		WorkspaceID: workspaceID,
		UserID:      membership.GetUserId(),
		Email:       membership.GetUserEmail(),
		DisplayName: membership.GetUserDisplayName(),
		Role:        normalizeEnum(membership.GetRole().String(), "WORKSPACE_ROLE_"),
		CreatedAt:   timestampTime(membership.GetCreatedAt()),
	}, nil
}

// RemoveWorkspaceMember deletes a member by user id or e-mail. It reports
// whether a row was removed.
func (c *Client) RemoveWorkspaceMember(ctx context.Context, workspaceID, userID, email, idempotencyKey string) (bool, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return false, err
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[authv1.ManageWorkspaceMemberResponse], error) {
		return c.auth.ManageWorkspaceMember(ctx, c.withAuth(connect.NewRequest(&authv1.ManageWorkspaceMemberRequest{
			WorkspaceId:    workspaceID,
			UserId:         userID,
			Email:          email,
			Action:         authv1.MembershipAction_MEMBERSHIP_ACTION_REMOVE,
			IdempotencyKey: idempotencyKey,
		})))
	})
	if err != nil {
		return false, mapAdminError(err)
	}
	return resp.GetRemoved(), nil
}

// GrantDeviceWorkspace upserts a device's access to a workspace.
func (c *Client) GrantDeviceWorkspace(ctx context.Context, workspaceID, deviceID, accessMode, idempotencyKey string) (DeviceWorkspaceGrant, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return DeviceWorkspaceGrant{}, err
	}
	mode, err := deviceAccessModeEnum(accessMode)
	if err != nil {
		return DeviceWorkspaceGrant{}, err
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[authv1.ManageDeviceWorkspaceResponse], error) {
		return c.auth.ManageDeviceWorkspace(ctx, c.withAuth(connect.NewRequest(&authv1.ManageDeviceWorkspaceRequest{
			WorkspaceId:    workspaceID,
			DeviceId:       deviceID,
			AccessMode:     mode,
			Action:         authv1.MembershipAction_MEMBERSHIP_ACTION_UPSERT,
			IdempotencyKey: idempotencyKey,
		})))
	})
	if err != nil {
		return DeviceWorkspaceGrant{}, mapAdminError(err)
	}
	grant := resp.GetDeviceWorkspace()
	return DeviceWorkspaceGrant{
		WorkspaceID: grant.GetWorkspaceId(),
		AccessMode:  normalizeEnum(grant.GetAccessMode().String(), "DEVICE_ACCESS_MODE_"),
	}, nil
}

// RemoveDeviceWorkspace revokes a device's access to a workspace.
func (c *Client) RemoveDeviceWorkspace(ctx context.Context, workspaceID, deviceID, idempotencyKey string) (bool, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return false, err
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[authv1.ManageDeviceWorkspaceResponse], error) {
		return c.auth.ManageDeviceWorkspace(ctx, c.withAuth(connect.NewRequest(&authv1.ManageDeviceWorkspaceRequest{
			WorkspaceId:    workspaceID,
			DeviceId:       deviceID,
			Action:         authv1.MembershipAction_MEMBERSHIP_ACTION_REMOVE,
			IdempotencyKey: idempotencyKey,
		})))
	})
	if err != nil {
		return false, mapAdminError(err)
	}
	return resp.GetRemoved(), nil
}

// CreateEnrollmentToken mints a one-time device enrollment token. The plaintext
// token is returned exactly once; callers must never persist or log it.
func (c *Client) CreateEnrollmentToken(ctx context.Context, in EnrollmentTokenInput) (EnrollmentToken, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return EnrollmentToken{}, err
	}
	role, err := enrollmentACLRoleEnum(in.ACLRole)
	if err != nil {
		return EnrollmentToken{}, err
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[enrollmentv1.CreateEnrollmentTokenResponse], error) {
		return c.enrollment.CreateEnrollmentToken(ctx, c.withAuth(connect.NewRequest(&enrollmentv1.CreateEnrollmentTokenRequest{
			AclRole:        role,
			WorkspaceIds:   in.WorkspaceIDs,
			TargetUserId:   in.TargetUserID,
			Note:           in.Note,
			TtlSeconds:     in.TTLSeconds,
			IdempotencyKey: in.IdempotencyKey,
		})))
	})
	if err != nil {
		return EnrollmentToken{}, mapAdminError(err)
	}
	return EnrollmentToken{
		TokenID:      resp.GetTokenId(),
		Plaintext:    resp.GetPlaintextToken(),
		JoinCommand:  resp.GetJoinCommand(),
		ACLRole:      normalizeEnum(resp.GetAclRole().String(), "ACL_ROLE_"),
		WorkspaceIDs: append([]string(nil), resp.GetWorkspaceIds()...),
		TargetUserID: resp.GetTargetUserId(),
		ExpiresAt:    timestampTime(resp.GetExpiresAt()),
	}, nil
}

// RevokeDevice revokes a device globally (all workspace grants stop working).
func (c *Client) RevokeDevice(ctx context.Context, deviceID, reason, idempotencyKey string) (bool, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return false, err
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[enrollmentv1.RevokeDeviceResponse], error) {
		return c.enrollment.RevokeDevice(ctx, c.withAuth(connect.NewRequest(&enrollmentv1.RevokeDeviceRequest{
			DeviceId:       deviceID,
			Reason:         reason,
			IdempotencyKey: idempotencyKey,
		})))
	})
	if err != nil {
		return false, mapAdminError(err)
	}
	return resp.GetRevoked(), nil
}

func workspaceFromProto(ws *authv1.Workspace) Workspace {
	if ws == nil {
		return Workspace{}
	}
	return Workspace{
		ID:                    ws.GetId(),
		Name:                  ws.GetName(),
		Description:           ws.GetDescription(),
		Status:                normalizeEnum(ws.GetStatus().String(), "WORKSPACE_STATUS_"),
		Mode:                  normalizeEnum(ws.GetWorkspaceMode().String(), "WORKSPACE_MODE_"),
		MonthlyBudgetUSD:      ws.GetMonthlyBudgetUsd(),
		BudgetPeriodSpentUSD:  ws.GetBudgetPeriodSpentUsd(),
		MaxConcurrentSessions: ws.GetMaxConcurrentSessions(),
		OwnerUserID:           ws.GetOwnerUserId(),
	}
}

func timestampTime(ts *timestamppb.Timestamp) time.Time {
	if ts == nil {
		return time.Time{}
	}
	return ts.AsTime()
}

func workspaceModeEnum(mode string) (authv1.WorkspaceMode, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", "personal":
		return authv1.WorkspaceMode_WORKSPACE_MODE_PERSONAL, nil
	case "team":
		return authv1.WorkspaceMode_WORKSPACE_MODE_TEAM, nil
	default:
		return authv1.WorkspaceMode_WORKSPACE_MODE_UNSPECIFIED, fmt.Errorf("hubclient: unsupported workspace mode %q", mode)
	}
}

func workspaceRoleEnum(role string) (authv1.WorkspaceRole, error) {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "owner":
		return authv1.WorkspaceRole_WORKSPACE_ROLE_OWNER, nil
	case "admin":
		return authv1.WorkspaceRole_WORKSPACE_ROLE_ADMIN, nil
	case "member":
		return authv1.WorkspaceRole_WORKSPACE_ROLE_MEMBER, nil
	case "viewer":
		return authv1.WorkspaceRole_WORKSPACE_ROLE_VIEWER, nil
	default:
		return authv1.WorkspaceRole_WORKSPACE_ROLE_UNSPECIFIED, fmt.Errorf("hubclient: unsupported workspace role %q", role)
	}
}

func deviceStatusEnum(status string) (adminv1.DeviceStatus, error) {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "", "all":
		return adminv1.DeviceStatus_DEVICE_STATUS_UNSPECIFIED, nil
	case "online":
		return adminv1.DeviceStatus_DEVICE_STATUS_ONLINE, nil
	case "offline":
		return adminv1.DeviceStatus_DEVICE_STATUS_OFFLINE, nil
	case "busy":
		return adminv1.DeviceStatus_DEVICE_STATUS_BUSY, nil
	case "revoked":
		return adminv1.DeviceStatus_DEVICE_STATUS_REVOKED, nil
	default:
		return adminv1.DeviceStatus_DEVICE_STATUS_UNSPECIFIED, fmt.Errorf("hubclient: unsupported device status %q", status)
	}
}

func deviceAccessModeEnum(mode string) (authv1.DeviceAccessMode, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "execute":
		return authv1.DeviceAccessMode_DEVICE_ACCESS_MODE_EXECUTE, nil
	case "read_only", "read-only", "readonly":
		return authv1.DeviceAccessMode_DEVICE_ACCESS_MODE_READ_ONLY, nil
	default:
		return authv1.DeviceAccessMode_DEVICE_ACCESS_MODE_UNSPECIFIED, fmt.Errorf("hubclient: unsupported device access mode %q", mode)
	}
}

func enrollmentACLRoleEnum(role string) (enrollmentv1.AclRole, error) {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "", "worker_node":
		return enrollmentv1.AclRole_ACL_ROLE_WORKER_NODE, nil
	case "owner_device":
		return enrollmentv1.AclRole_ACL_ROLE_OWNER_DEVICE, nil
	case "mobile_client":
		return enrollmentv1.AclRole_ACL_ROLE_MOBILE_CLIENT, nil
	case "readonly_client", "read_only_client":
		return enrollmentv1.AclRole_ACL_ROLE_READONLY_CLIENT, nil
	default:
		return enrollmentv1.AclRole_ACL_ROLE_UNSPECIFIED, fmt.Errorf("hubclient: unsupported ACL role %q", role)
	}
}
