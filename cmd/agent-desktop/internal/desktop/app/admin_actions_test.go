package app

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

type fakeAccount struct {
	profile hubclient.UserProfile
	err     error
}

func (f *fakeAccount) GetMe(context.Context) (hubclient.UserProfile, error) {
	if f.err != nil {
		return hubclient.UserProfile{}, f.err
	}
	return f.profile, nil
}

type fakeAdmin struct {
	mu sync.Mutex

	workspaces   []hubclient.Workspace
	members      []hubclient.WorkspaceMember
	devices      []hubclient.Device
	agents       []hubclient.Agent
	builtinTools []hubclient.BuiltinTool
	agentDetail  hubclient.AgentDetail
	providers    []hubclient.ModelProvider
	models       []hubclient.Model
	secrets      []hubclient.SecretMetadata
	channels     []hubclient.NotificationChannel

	listWorkspaceCalls int
	listMemberCalls    int
	listDeviceCalls    int
	listAgentCalls     int
	listBuiltinCalls   int
	getAgentCalls      int
	createAgentCalls   int
	updateAgentCalls   int
	deleteAgentCalls   int
	lastAgentID        string
	lastAgentCreate    hubclient.CreateAgentInput
	lastAgentUpdate    hubclient.UpdateAgentInput
	listProviderCalls  int
	listModelCalls     int
	listSecretCalls    int
	listChannelCalls   int

	lastMemberQuery string
	lastDeviceInput hubclient.ListDevicesInput
	lastSecretScope string
	lastChannelWS   string

	createCalls  int
	createInput  hubclient.CreateWorkspaceInput
	updateCalls  int
	updateInput  hubclient.UpdateWorkspaceInput
	archiveCalls int
	archiveID    string
	archiveFlag  bool

	addMemberCalls int
	addMemberID    string
	addMemberEmail string
	addMemberRole  string
	removeCalls    int
	removeUserID   string

	grantCalls     int
	grantDevice    string
	grantWorkspace string
	grantMode      string
	ungrantCalls   int
	ungrantDevice  string

	tokenInput hubclient.EnrollmentTokenInput
	tokenCalls int
	token      hubclient.EnrollmentToken

	revokeCalls  int
	revokeDevice string

	providerUpsertCalls int
	providerUpsertInput hubclient.UpsertModelProviderInput
	providerUpsertWS    string
	providerDeleteCalls int
	providerDeleteID    string
	modelUpsertCalls    int
	modelUpsertInput    hubclient.UpsertModelInput
	modelUpsertWS       string
	modelDeleteCalls    int
	modelDeleteID       string
	secretCreateCalls   int
	secretCreateInput   hubclient.CreateSecretInput
	secretCreateWS      string
	secretDeleteCalls   int
	secretDeleteID      string
	secretDeleteWS      string
	channelCreateCalls  int
	channelCreateInput  hubclient.CreateNotificationChannelInput
	channelCreateWS     string
	channelDeleteCalls  int
	channelDeleteID     string
	channelTestCalls    int
	channelTestID       string
	channelTestTitle    string
	channelTestBody     string

	listErr     error
	memberErr   error
	deviceErr   error
	agentErr    error
	createErr   error
	updateErr   error
	archiveErr  error
	addErr      error
	removeErr   error
	grantErr    error
	tokenErr    error
	revokeErr   error
	providerErr error
	modelErr    error
	secretErr   error
	channelErr  error
	testErr     error

	usageSummary          hubclient.UsageSummary
	usageRecords          []hubclient.UsageRecord
	usageTotal            int64
	usageErr              error
	usageSummaryCalls     int
	usageRecordsCalls     int
	lastUsageSummaryInput hubclient.UsageSummaryInput
	lastUsageRecordsInput hubclient.ListUsageRecordsInput
	memories              []hubclient.Memory
	memoryTotal           int64
	memoryErr             error
	memoryCalls           int
	lastMemoryInput       hubclient.ListMemoriesInput
	memorySearchResults   []hubclient.ScoredMemory
	memorySearchMode      string
	memorySearchDegraded  string
	memorySearchCalls     int
	lastMemorySearchInput hubclient.SearchMemoriesInput
	memoryVerifyCalls     int
	memoryVerifyWS        string
	memoryVerifyID        string
	memoryVerifyTrust     string
	memoryDeleteCalls     int
	memoryDeleteWS        string
	memoryDeleteID        string

	auditEvents    []hubclient.AuditEvent
	auditTotal     int64
	auditErr       error
	auditCalls     int
	lastAuditInput hubclient.ListAuditEventsInput

	deliveries         []hubclient.NotificationDelivery
	deliveryTotal      int64
	deliveryErr        error
	deliveryCalls      int
	lastDeliveryInput  hubclient.ListNotificationDeliveriesInput
	usageSnapshots     []hubclient.UsageSnapshot
	usageSnapshotTotal int64
	usageSnapshotErr   error
	usageSnapshotCalls int
	lastSnapshotInput  hubclient.ListUsageSnapshotsInput
	reembedCalls       int
	reembedWS          string
	reembedLimit       int32
	reembedResult      hubclient.ReembedResult
	reembedErr         error
}

func (f *fakeAdmin) ListAdminWorkspaces(context.Context) ([]hubclient.Workspace, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listWorkspaceCalls++
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.workspaces, nil
}

func (f *fakeAdmin) ListWorkspaceMembers(_ context.Context, _ string, query string, _ int32, _ int32) (hubclient.WorkspaceMemberPage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listMemberCalls++
	f.lastMemberQuery = query
	if f.memberErr != nil {
		return hubclient.WorkspaceMemberPage{}, f.memberErr
	}
	return hubclient.WorkspaceMemberPage{Members: f.members, Total: int64(len(f.members))}, nil
}

func (f *fakeAdmin) ListUsers(context.Context, string, int32, int32) (hubclient.SystemUserPage, error) {
	return hubclient.SystemUserPage{}, nil
}

func (f *fakeAdmin) ListDevices(_ context.Context, in hubclient.ListDevicesInput) (hubclient.DevicePage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listDeviceCalls++
	f.lastDeviceInput = in
	if f.deviceErr != nil {
		return hubclient.DevicePage{}, f.deviceErr
	}
	return hubclient.DevicePage{Devices: f.devices, Total: int64(len(f.devices))}, nil
}

func (f *fakeAdmin) ListAgents(_ context.Context, _ hubclient.ListAgentsInput) (hubclient.AgentPage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listAgentCalls++
	if f.agentErr != nil {
		return hubclient.AgentPage{}, f.agentErr
	}
	return hubclient.AgentPage{Agents: f.agents, Total: int64(len(f.agents))}, nil
}

func (f *fakeAdmin) GetAgent(_ context.Context, _, agentID string) (hubclient.AgentDetail, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getAgentCalls++
	f.lastAgentID = agentID
	if f.agentErr != nil {
		return hubclient.AgentDetail{}, f.agentErr
	}
	detail := f.agentDetail
	if detail.ID == "" {
		detail.ID = agentID
	}
	return detail, nil
}

func (f *fakeAdmin) CreateAgent(_ context.Context, workspaceID string, in hubclient.CreateAgentInput) (hubclient.AgentDetail, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createAgentCalls++
	f.lastAgentCreate = in
	if f.agentErr != nil {
		return hubclient.AgentDetail{}, f.agentErr
	}
	return hubclient.AgentDetail{ID: "a-new", WorkspaceID: workspaceID, Name: in.Name, RoleType: in.RoleType, ModelID: in.ModelID, Tools: nil}, nil
}

func (f *fakeAdmin) UpdateAgent(_ context.Context, workspaceID, agentID string, in hubclient.UpdateAgentInput) (hubclient.AgentDetail, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updateAgentCalls++
	f.lastAgentID = agentID
	f.lastAgentUpdate = in
	if f.agentErr != nil {
		return hubclient.AgentDetail{}, f.agentErr
	}
	return hubclient.AgentDetail{ID: agentID, WorkspaceID: workspaceID, Name: in.Name, RoleType: in.RoleType, ModelID: in.ModelID}, nil
}

func (f *fakeAdmin) DeleteAgent(_ context.Context, _, agentID string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteAgentCalls++
	f.lastAgentID = agentID
	if f.agentErr != nil {
		return false, f.agentErr
	}
	return true, nil
}

func (f *fakeAdmin) ListBuiltinCatalog(_ context.Context, _ string) ([]hubclient.BuiltinTool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listBuiltinCalls++
	if f.agentErr != nil {
		return nil, f.agentErr
	}
	return f.builtinTools, nil
}

func (f *fakeAdmin) CreateWorkspace(_ context.Context, in hubclient.CreateWorkspaceInput) (hubclient.Workspace, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createCalls++
	f.createInput = in
	if f.createErr != nil {
		return hubclient.Workspace{}, f.createErr
	}
	return hubclient.Workspace{ID: "ws-new", Name: in.Name, Description: in.Description, Mode: in.Mode, Status: "active"}, nil
}

func (f *fakeAdmin) UpdateWorkspace(_ context.Context, in hubclient.UpdateWorkspaceInput) (hubclient.Workspace, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updateCalls++
	f.updateInput = in
	if f.updateErr != nil {
		return hubclient.Workspace{}, f.updateErr
	}
	return hubclient.Workspace{ID: in.WorkspaceID, Name: in.Name, Description: in.Description, Mode: in.Mode, Status: "active"}, nil
}

func (f *fakeAdmin) ArchiveWorkspace(_ context.Context, id string, archive bool, _ string) (hubclient.Workspace, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.archiveCalls++
	f.archiveID = id
	f.archiveFlag = archive
	if f.archiveErr != nil {
		return hubclient.Workspace{}, f.archiveErr
	}
	status := "active"
	if archive {
		status = "archived"
	}
	return hubclient.Workspace{ID: id, Name: "One", Status: status}, nil
}

func (f *fakeAdmin) AddWorkspaceMember(_ context.Context, _, userID, email, role, _ string) (hubclient.WorkspaceMember, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.addMemberCalls++
	f.addMemberID, f.addMemberEmail, f.addMemberRole = userID, email, role
	if f.addErr != nil {
		return hubclient.WorkspaceMember{}, f.addErr
	}
	return hubclient.WorkspaceMember{UserID: userID, Email: email, Role: role, DisplayName: "Bob"}, nil
}

func (f *fakeAdmin) RemoveWorkspaceMember(_ context.Context, _, userID, _, _ string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removeCalls++
	f.removeUserID = userID
	if f.removeErr != nil {
		return false, f.removeErr
	}
	return true, nil
}

func (f *fakeAdmin) GrantDeviceWorkspace(_ context.Context, workspaceID, deviceID, mode, _ string) (hubclient.DeviceWorkspaceGrant, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.grantCalls++
	f.grantWorkspace, f.grantDevice, f.grantMode = workspaceID, deviceID, mode
	if f.grantErr != nil {
		return hubclient.DeviceWorkspaceGrant{}, f.grantErr
	}
	return hubclient.DeviceWorkspaceGrant{WorkspaceID: workspaceID, AccessMode: mode}, nil
}

func (f *fakeAdmin) RemoveDeviceWorkspace(_ context.Context, _, deviceID, _ string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ungrantCalls++
	f.ungrantDevice = deviceID
	return true, nil
}

func (f *fakeAdmin) CreateEnrollmentToken(_ context.Context, in hubclient.EnrollmentTokenInput) (hubclient.EnrollmentToken, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokenCalls++
	f.tokenInput = in
	if f.tokenErr != nil {
		return hubclient.EnrollmentToken{}, f.tokenErr
	}
	return f.token, nil
}

func (f *fakeAdmin) RevokeDevice(_ context.Context, deviceID, _, _ string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.revokeCalls++
	f.revokeDevice = deviceID
	if f.revokeErr != nil {
		return false, f.revokeErr
	}
	return true, nil
}

func (f *fakeAdmin) ListModelProviders(_ context.Context, workspaceID string, enrolledOnly bool) ([]hubclient.ModelProvider, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listProviderCalls++
	if f.providerErr != nil {
		return nil, f.providerErr
	}
	return f.providers, nil
}

func (f *fakeAdmin) UpsertModelProvider(_ context.Context, workspaceID string, in hubclient.UpsertModelProviderInput) (hubclient.ModelProvider, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.providerUpsertCalls++
	f.providerUpsertWS = workspaceID
	f.providerUpsertInput = in
	if f.providerErr != nil {
		return hubclient.ModelProvider{}, f.providerErr
	}
	return hubclient.ModelProvider{ID: "p-new", Name: in.Name, ProviderType: in.ProviderType}, nil
}

func (f *fakeAdmin) DeleteModelProvider(_ context.Context, workspaceID, providerID, _ string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.providerDeleteCalls++
	f.providerDeleteID = providerID
	if f.providerErr != nil {
		return false, f.providerErr
	}
	return true, nil
}

func (f *fakeAdmin) ListModels(_ context.Context, workspaceID, providerID string, enabledOnly bool) ([]hubclient.Model, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listModelCalls++
	if f.modelErr != nil {
		return nil, f.modelErr
	}
	return f.models, nil
}

func (f *fakeAdmin) UpsertModel(_ context.Context, workspaceID string, in hubclient.UpsertModelInput) (hubclient.Model, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.modelUpsertCalls++
	f.modelUpsertWS = workspaceID
	f.modelUpsertInput = in
	if f.modelErr != nil {
		return hubclient.Model{}, f.modelErr
	}
	return hubclient.Model{ID: "m-new", ProviderID: in.ProviderID, ModelCode: in.ModelCode}, nil
}

func (f *fakeAdmin) DeleteModel(_ context.Context, workspaceID, modelID, _ string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.modelDeleteCalls++
	f.modelDeleteID = modelID
	if f.modelErr != nil {
		return false, f.modelErr
	}
	return true, nil
}

func (f *fakeAdmin) ListSecretsMetadata(_ context.Context, workspaceID string) ([]hubclient.SecretMetadata, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listSecretCalls++
	f.lastSecretScope = workspaceID
	if f.secretErr != nil {
		return nil, f.secretErr
	}
	var out []hubclient.SecretMetadata
	for _, secret := range f.secrets {
		if secret.WorkspaceID == workspaceID {
			out = append(out, secret)
		}
	}
	return out, nil
}

func (f *fakeAdmin) CreateSecret(_ context.Context, workspaceID string, in hubclient.CreateSecretInput) (hubclient.SecretMetadata, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.secretCreateCalls++
	f.secretCreateWS = workspaceID
	f.secretCreateInput = in
	if f.secretErr != nil {
		return hubclient.SecretMetadata{}, f.secretErr
	}
	return hubclient.SecretMetadata{ID: "s-new", WorkspaceID: workspaceID, Name: in.Name}, nil
}

func (f *fakeAdmin) DeleteSecret(_ context.Context, workspaceID, secretID, _ string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.secretDeleteCalls++
	f.secretDeleteWS = workspaceID
	f.secretDeleteID = secretID
	if f.secretErr != nil {
		return false, f.secretErr
	}
	return true, nil
}

func (f *fakeAdmin) ListNotificationChannels(_ context.Context, workspaceID string) ([]hubclient.NotificationChannel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listChannelCalls++
	f.lastChannelWS = workspaceID
	if f.channelErr != nil {
		return nil, f.channelErr
	}
	return f.channels, nil
}

func (f *fakeAdmin) CreateNotificationChannel(_ context.Context, workspaceID string, in hubclient.CreateNotificationChannelInput) (hubclient.NotificationChannel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.channelCreateCalls++
	f.channelCreateWS = workspaceID
	f.channelCreateInput = in
	if f.channelErr != nil {
		return hubclient.NotificationChannel{}, f.channelErr
	}
	return hubclient.NotificationChannel{ID: "c-new", Name: in.Name, ChannelType: in.ChannelType}, nil
}

func (f *fakeAdmin) DeleteNotificationChannel(_ context.Context, workspaceID, channelID, _ string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.channelDeleteCalls++
	f.channelDeleteID = channelID
	if f.channelErr != nil {
		return false, f.channelErr
	}
	return true, nil
}

func (f *fakeAdmin) TestNotificationChannel(_ context.Context, workspaceID, channelID, title, body string) (hubclient.NotificationTestResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.channelTestCalls++
	f.channelTestID = channelID
	f.channelTestTitle = title
	f.channelTestBody = body
	if f.testErr != nil {
		return hubclient.NotificationTestResult{}, f.testErr
	}
	return hubclient.NotificationTestResult{Delivered: true}, nil
}

func (f *fakeAdmin) GetUsageSummary(_ context.Context, in hubclient.UsageSummaryInput) (hubclient.UsageSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.usageSummaryCalls++
	f.lastUsageSummaryInput = in
	if f.usageErr != nil {
		return hubclient.UsageSummary{}, f.usageErr
	}
	return f.usageSummary, nil
}

func (f *fakeAdmin) ListUsageRecords(_ context.Context, in hubclient.ListUsageRecordsInput) (hubclient.UsageRecordPage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.usageRecordsCalls++
	f.lastUsageRecordsInput = in
	if f.usageErr != nil {
		return hubclient.UsageRecordPage{}, f.usageErr
	}
	return hubclient.UsageRecordPage{Records: f.usageRecords, Total: f.usageTotal}, nil
}

func (f *fakeAdmin) ListMemories(_ context.Context, in hubclient.ListMemoriesInput) (hubclient.MemoryPage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.memoryCalls++
	f.lastMemoryInput = in
	if f.memoryErr != nil {
		return hubclient.MemoryPage{}, f.memoryErr
	}
	return hubclient.MemoryPage{Memories: f.memories, Total: f.memoryTotal}, nil
}

func (f *fakeAdmin) SearchMemories(_ context.Context, in hubclient.SearchMemoriesInput) (hubclient.MemorySearchResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.memorySearchCalls++
	f.lastMemorySearchInput = in
	if f.memoryErr != nil {
		return hubclient.MemorySearchResult{}, f.memoryErr
	}
	mode := f.memorySearchMode
	if mode == "" {
		mode = hubclient.MemorySearchModeHybrid
	}
	return hubclient.MemorySearchResult{
		Memories:       f.memorySearchResults,
		SearchMode:     mode,
		DegradedReason: f.memorySearchDegraded,
	}, nil
}

func (f *fakeAdmin) ReembedMemories(_ context.Context, workspaceID string, limit int32) (hubclient.ReembedResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reembedCalls++
	f.reembedWS = workspaceID
	f.reembedLimit = limit
	if f.reembedErr != nil {
		return hubclient.ReembedResult{}, f.reembedErr
	}
	return f.reembedResult, nil
}

func (f *fakeAdmin) ListNotificationDeliveries(_ context.Context, in hubclient.ListNotificationDeliveriesInput) (hubclient.NotificationDeliveryPage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deliveryCalls++
	f.lastDeliveryInput = in
	if f.deliveryErr != nil {
		return hubclient.NotificationDeliveryPage{}, f.deliveryErr
	}
	return hubclient.NotificationDeliveryPage{Deliveries: f.deliveries, Total: f.deliveryTotal}, nil
}

func (f *fakeAdmin) ListUsageSnapshots(_ context.Context, in hubclient.ListUsageSnapshotsInput) (hubclient.UsageSnapshotPage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.usageSnapshotCalls++
	f.lastSnapshotInput = in
	if f.usageSnapshotErr != nil {
		return hubclient.UsageSnapshotPage{}, f.usageSnapshotErr
	}
	return hubclient.UsageSnapshotPage{Snapshots: f.usageSnapshots, Total: f.usageSnapshotTotal}, nil
}

func (f *fakeAdmin) VerifyMemory(_ context.Context, workspaceID, memoryID, trustLevel, _ string) (hubclient.Memory, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.memoryVerifyCalls++
	f.memoryVerifyWS = workspaceID
	f.memoryVerifyID = memoryID
	f.memoryVerifyTrust = trustLevel
	if f.memoryErr != nil {
		return hubclient.Memory{}, f.memoryErr
	}
	updated := hubclient.Memory{ID: memoryID, WorkspaceID: workspaceID, TrustLevel: trustLevel}
	return updated, nil
}

func (f *fakeAdmin) DeleteMemory(_ context.Context, workspaceID, memoryID, _ string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.memoryDeleteCalls++
	f.memoryDeleteWS = workspaceID
	f.memoryDeleteID = memoryID
	if f.memoryErr != nil {
		return false, f.memoryErr
	}
	return true, nil
}

func (f *fakeAdmin) ListAuditEvents(_ context.Context, in hubclient.ListAuditEventsInput) (hubclient.AuditEventPage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.auditCalls++
	f.lastAuditInput = in
	if f.auditErr != nil {
		return hubclient.AuditEventPage{}, f.auditErr
	}
	return hubclient.AuditEventPage{Events: f.auditEvents, Total: f.auditTotal}, nil
}

// fakeAdminView is a lock-free copy of the fake's call log for assertions. The
// live fake mutates under its mutex from action goroutines.
type fakeAdminView struct {
	listWorkspaceCalls int
	listMemberCalls    int
	listDeviceCalls    int
	listAgentCalls     int
	listBuiltinCalls   int
	getAgentCalls      int
	createAgentCalls   int
	updateAgentCalls   int
	deleteAgentCalls   int
	lastAgentID        string
	lastAgentCreate    hubclient.CreateAgentInput
	lastAgentUpdate    hubclient.UpdateAgentInput
	lastMemberQuery    string
	lastDeviceInput    hubclient.ListDevicesInput
	createCalls        int
	createInput        hubclient.CreateWorkspaceInput
	updateCalls        int
	updateInput        hubclient.UpdateWorkspaceInput
	archiveCalls       int
	archiveID          string
	archiveFlag        bool
	addMemberCalls     int
	addMemberID        string
	addMemberEmail     string
	addMemberRole      string
	removeCalls        int
	removeUserID       string
	grantCalls         int
	grantDevice        string
	grantWorkspace     string
	grantMode          string
	ungrantCalls       int
	ungrantDevice      string
	tokenInput         hubclient.EnrollmentTokenInput
	tokenCalls         int
	revokeCalls        int
	revokeDevice       string

	usageSummaryCalls     int
	usageRecordsCalls     int
	lastUsageSummaryInput hubclient.UsageSummaryInput
	lastUsageRecordsInput hubclient.ListUsageRecordsInput
	memoryCalls           int
	memorySearchCalls     int
	memoryVerifyCalls     int
	memoryDeleteCalls     int
	lastMemoryInput       hubclient.ListMemoriesInput
	lastMemorySearchInput hubclient.SearchMemoriesInput
	memoryVerifyWS        string
	memoryVerifyID        string
	memoryVerifyTrust     string
	memoryDeleteWS        string
	memoryDeleteID        string

	auditCalls     int
	lastAuditInput hubclient.ListAuditEventsInput

	deliveryCalls     int
	lastDeliveryInput hubclient.ListNotificationDeliveriesInput
	snapshotCalls     int
	lastSnapshotInput hubclient.ListUsageSnapshotsInput
	reembedCalls      int
	reembedWS         string
	reembedLimit      int32

	listSecretCalls     int
	secretCreateCalls   int
	secretCreateWS      string
	secretCreateInput   hubclient.CreateSecretInput
	secretDeleteCalls   int
	secretDeleteWS      string
	secretDeleteID      string
	providerUpsertCalls int
	providerUpsertInput hubclient.UpsertModelProviderInput
	providerDeleteCalls int
	providerDeleteID    string
	modelUpsertCalls    int
	modelUpsertInput    hubclient.UpsertModelInput
	modelDeleteCalls    int
	modelDeleteID       string
	channelCreateCalls  int
	channelCreateInput  hubclient.CreateNotificationChannelInput
	channelCreateWS     string
	channelDeleteCalls  int
	channelDeleteID     string
	channelTestCalls    int
	channelTestID       string
	channelTestTitle    string
	channelTestBody     string
}

func (f *fakeAdmin) inspect() fakeAdminView {
	f.mu.Lock()
	defer f.mu.Unlock()
	return fakeAdminView{
		listWorkspaceCalls:    f.listWorkspaceCalls,
		listMemberCalls:       f.listMemberCalls,
		listDeviceCalls:       f.listDeviceCalls,
		listAgentCalls:        f.listAgentCalls,
		listBuiltinCalls:      f.listBuiltinCalls,
		getAgentCalls:         f.getAgentCalls,
		createAgentCalls:      f.createAgentCalls,
		updateAgentCalls:      f.updateAgentCalls,
		deleteAgentCalls:      f.deleteAgentCalls,
		lastAgentID:           f.lastAgentID,
		lastAgentCreate:       f.lastAgentCreate,
		lastAgentUpdate:       f.lastAgentUpdate,
		lastMemberQuery:       f.lastMemberQuery,
		lastDeviceInput:       f.lastDeviceInput,
		createCalls:           f.createCalls,
		createInput:           f.createInput,
		updateCalls:           f.updateCalls,
		updateInput:           f.updateInput,
		archiveCalls:          f.archiveCalls,
		archiveID:             f.archiveID,
		archiveFlag:           f.archiveFlag,
		addMemberCalls:        f.addMemberCalls,
		addMemberID:           f.addMemberID,
		addMemberEmail:        f.addMemberEmail,
		addMemberRole:         f.addMemberRole,
		removeCalls:           f.removeCalls,
		removeUserID:          f.removeUserID,
		grantCalls:            f.grantCalls,
		grantDevice:           f.grantDevice,
		grantWorkspace:        f.grantWorkspace,
		grantMode:             f.grantMode,
		ungrantCalls:          f.ungrantCalls,
		ungrantDevice:         f.ungrantDevice,
		tokenInput:            f.tokenInput,
		tokenCalls:            f.tokenCalls,
		revokeCalls:           f.revokeCalls,
		revokeDevice:          f.revokeDevice,
		usageSummaryCalls:     f.usageSummaryCalls,
		usageRecordsCalls:     f.usageRecordsCalls,
		lastUsageSummaryInput: f.lastUsageSummaryInput,
		lastUsageRecordsInput: f.lastUsageRecordsInput,
		memoryCalls:           f.memoryCalls,
		memorySearchCalls:     f.memorySearchCalls,
		memoryVerifyCalls:     f.memoryVerifyCalls,
		memoryDeleteCalls:     f.memoryDeleteCalls,
		lastMemoryInput:       f.lastMemoryInput,
		lastMemorySearchInput: f.lastMemorySearchInput,
		memoryVerifyWS:        f.memoryVerifyWS,
		memoryVerifyID:        f.memoryVerifyID,
		memoryVerifyTrust:     f.memoryVerifyTrust,
		memoryDeleteWS:        f.memoryDeleteWS,
		memoryDeleteID:        f.memoryDeleteID,
		auditCalls:            f.auditCalls,
		lastAuditInput:        f.lastAuditInput,
		deliveryCalls:         f.deliveryCalls,
		lastDeliveryInput:     f.lastDeliveryInput,
		snapshotCalls:         f.usageSnapshotCalls,
		lastSnapshotInput:     f.lastSnapshotInput,
		reembedCalls:          f.reembedCalls,
		reembedWS:             f.reembedWS,
		reembedLimit:          f.reembedLimit,
		listSecretCalls:       f.listSecretCalls,
		secretCreateCalls:     f.secretCreateCalls,
		secretCreateWS:        f.secretCreateWS,
		secretCreateInput:     f.secretCreateInput,
		secretDeleteCalls:     f.secretDeleteCalls,
		secretDeleteWS:        f.secretDeleteWS,
		secretDeleteID:        f.secretDeleteID,
		providerUpsertCalls:   f.providerUpsertCalls,
		providerUpsertInput:   f.providerUpsertInput,
		providerDeleteCalls:   f.providerDeleteCalls,
		providerDeleteID:      f.providerDeleteID,
		modelUpsertCalls:      f.modelUpsertCalls,
		modelUpsertInput:      f.modelUpsertInput,
		modelDeleteCalls:      f.modelDeleteCalls,
		modelDeleteID:         f.modelDeleteID,
		channelCreateCalls:    f.channelCreateCalls,
		channelCreateInput:    f.channelCreateInput,
		channelCreateWS:       f.channelCreateWS,
		channelDeleteCalls:    f.channelDeleteCalls,
		channelDeleteID:       f.channelDeleteID,
		channelTestCalls:      f.channelTestCalls,
		channelTestID:         f.channelTestID,
		channelTestTitle:      f.channelTestTitle,
		channelTestBody:       f.channelTestBody,
	}
}

func ownerProfile() hubclient.UserProfile {
	return hubclient.UserProfile{
		ID: "u-owner", Email: "owner@example.invalid", DisplayName: "Owner",
		SystemRole:  "owner",
		Memberships: []hubclient.Membership{{WorkspaceID: "ws-1", Role: "owner"}},
	}
}

func memberProfile() hubclient.UserProfile {
	return hubclient.UserProfile{
		ID: "u-member", Email: "member@example.invalid", DisplayName: "Member",
		SystemRole:  "member",
		Memberships: []hubclient.Membership{{WorkspaceID: "ws-1", Role: "member"}},
	}
}

func newAdminApp(t *testing.T, admin *fakeAdmin, profile hubclient.UserProfile) *App {
	t.Helper()
	a := New(Options{
		Auth:    &fakeAuth{workspaces: []hubclient.Workspace{{ID: "ws-1", Name: "One"}}},
		Board:   &fakeBoard{},
		Account: &fakeAccount{profile: profile},
		Admin:   admin,
		Now:     func() time.Time { return time.Unix(1000, 0) },
	})
	if err := a.Login(context.Background(), "owner@example.invalid", "pw"); err != nil {
		t.Fatalf("Login: %v", err)
	}
	return a
}

func TestRefreshAdminLoadsSectionsForOwner(t *testing.T) {
	admin := &fakeAdmin{
		workspaces: []hubclient.Workspace{{ID: "ws-1", Name: "One", Status: "active", Mode: "team", MonthlyBudgetUSD: "100.000000"}},
		members:    []hubclient.WorkspaceMember{{UserID: "u-1", Email: "ada@example.invalid", Role: "owner"}},
		devices:    []hubclient.Device{{ID: "d-1", Name: "builder", Status: "online"}},
		agents:     []hubclient.Agent{{ID: "a-1", Name: "coder", IsDefault: true}},
	}
	a := newAdminApp(t, admin, ownerProfile())

	a.RefreshAdmin()
	waitFor(t, "admin loaded", func() bool {
		st := a.State()
		return st.Admin.Enabled && !st.Admin.WorkspacesLoading && !st.Admin.MembersLoading &&
			!st.Admin.DevicesLoading && !st.Admin.AgentsLoading
	})
	st := a.State()
	if len(st.Admin.Workspaces) != 1 || st.Admin.Workspaces[0].Role != "owner" {
		t.Fatalf("workspaces = %+v", st.Admin.Workspaces)
	}
	if len(st.Admin.Members) != 1 || len(st.Admin.Devices) != 1 || len(st.Admin.Agents) != 1 {
		t.Fatalf("sections = members %d devices %d agents %d", len(st.Admin.Members), len(st.Admin.Devices), len(st.Admin.Agents))
	}
	if st.Admin.Err != "" {
		t.Fatalf("admin err = %q", st.Admin.Err)
	}
}

func TestRefreshAdminShowsPermissionStateForMember(t *testing.T) {
	admin := &fakeAdmin{}
	a := newAdminApp(t, admin, memberProfile())

	a.RefreshAdmin()
	waitFor(t, "permission state", func() bool { return a.State().Admin.Err != "" })

	st := a.State()
	if st.Admin.Enabled {
		t.Fatal("member must not be enabled for admin")
	}
	if st.Admin.Err == "" {
		t.Fatal("member must see a permission error")
	}
	view := admin.inspect()
	if adminCalls := view.listMemberCalls + view.listDeviceCalls + view.listAgentCalls; adminCalls != 0 {
		t.Fatalf("admin RPCs ran for a member: %d", adminCalls)
	}
}

func TestAdminMutationsRequirePermission(t *testing.T) {
	admin := &fakeAdmin{}
	a := newAdminApp(t, admin, memberProfile())

	a.CreateWorkspace(hubclient.CreateWorkspaceInput{Name: "Nope"})
	a.AddMember("bob@example.invalid", "member")
	a.GrantDevice("d-1", "execute")
	a.RevokeDevice("d-1")

	view := admin.inspect()
	if view.createCalls+view.addMemberCalls+view.grantCalls+view.revokeCalls != 0 {
		t.Fatalf("mutations reached the Hub for a member")
	}
	if a.State().Admin.Err == "" {
		t.Fatal("member mutation must surface a permission error")
	}
}

func TestAdminCreateUpdateArchiveWorkspace(t *testing.T) {
	admin := &fakeAdmin{}
	a := newAdminApp(t, admin, ownerProfile())

	a.CreateWorkspace(hubclient.CreateWorkspaceInput{
		Name: "New Team", Description: "d", Mode: "team", MonthlyBudgetUSD: "50.00", MaxConcurrentSessions: 4,
	})
	waitFor(t, "create workspace", func() bool { return admin.inspect().createCalls == 1 })
	view := admin.inspect()
	if view.createInput.Name != "New Team" || view.createInput.Mode != "team" ||
		view.createInput.MaxConcurrentSessions != 4 || view.createInput.IdempotencyKey == "" {
		t.Fatalf("create input = %+v", view.createInput)
	}

	a.UpdateWorkspace(hubclient.UpdateWorkspaceInput{WorkspaceID: "ws-1", Name: "Renamed", Mode: "personal", MaxConcurrentSessions: 2})
	waitFor(t, "update workspace", func() bool { return admin.inspect().updateCalls == 1 })
	view = admin.inspect()
	if view.updateInput.Name != "Renamed" || view.updateInput.IdempotencyKey == "" {
		t.Fatalf("update input = %+v", view.updateInput)
	}

	a.RequestArchiveWorkspace("ws-1", true)
	if confirm := a.State().Admin.Confirm; confirm == nil || confirm.Kind != AdminConfirmArchive {
		t.Fatalf("confirm = %+v", confirm)
	}
	a.ConfirmAdmin()
	waitFor(t, "archive workspace", func() bool { return admin.inspect().archiveCalls == 1 })
	view = admin.inspect()
	if view.archiveID != "ws-1" || !view.archiveFlag {
		t.Fatalf("archive = %s/%v", view.archiveID, view.archiveFlag)
	}
	if a.State().Admin.Confirm != nil {
		t.Fatal("confirm must clear after dispatch")
	}
}

func TestAdminAddAndRemoveMember(t *testing.T) {
	admin := &fakeAdmin{}
	a := newAdminApp(t, admin, ownerProfile())

	a.AddMember("bob@example.invalid", "admin")
	waitFor(t, "add member", func() bool { return admin.inspect().addMemberCalls == 1 })
	view := admin.inspect()
	if view.addMemberEmail != "bob@example.invalid" || view.addMemberRole != "admin" {
		t.Fatalf("add member = %+v", view)
	}

	a.AddMember("u-bob", "member")
	waitFor(t, "add member by id", func() bool { return admin.inspect().addMemberCalls == 2 })
	if got := admin.inspect().addMemberID; got != "u-bob" {
		t.Fatalf("member id = %q", got)
	}

	a.RequestRemoveMember("u-bob")
	a.ConfirmAdmin()
	waitFor(t, "remove member", func() bool { return admin.inspect().removeCalls == 1 })
	if got := admin.inspect().removeUserID; got != "u-bob" {
		t.Fatalf("remove = %q", got)
	}
}

func TestAdminRemoveMemberSurfacesLastOwnerError(t *testing.T) {
	admin := &fakeAdmin{removeErr: errors.Join(hubclient.ErrLastOwner, errors.New("cannot remove the last owner of a workspace"))}
	a := newAdminApp(t, admin, ownerProfile())

	a.RemoveMember("u-owner")
	waitFor(t, "remove error", func() bool { return a.State().Admin.Err != "" })
	if got, want := a.State().Admin.Err, i18n.T("admin.error.lastOwner"); got != want {
		t.Fatalf("err = %q, want %q", got, want)
	}
}

func TestAdminGrantAndRevokeDevice(t *testing.T) {
	admin := &fakeAdmin{}
	a := newAdminApp(t, admin, ownerProfile())

	a.GrantDevice("d-1", "read_only")
	waitFor(t, "grant", func() bool { return admin.inspect().grantCalls == 1 })
	view := admin.inspect()
	if view.grantWorkspace != "ws-1" || view.grantDevice != "d-1" || view.grantMode != "read_only" {
		t.Fatalf("grant = %+v", view)
	}

	a.RemoveDeviceGrant("d-1")
	waitFor(t, "ungrant", func() bool { return admin.inspect().ungrantCalls == 1 })
	if got := admin.inspect().ungrantDevice; got != "d-1" {
		t.Fatalf("ungrant = %q", got)
	}

	a.RequestRevokeDevice("d-1")
	if confirm := a.State().Admin.Confirm; confirm == nil || confirm.Kind != AdminConfirmRevoke {
		t.Fatalf("confirm = %+v", confirm)
	}
	a.ConfirmAdmin()
	waitFor(t, "revoke", func() bool { return admin.inspect().revokeCalls == 1 })
	if got := admin.inspect().revokeDevice; got != "d-1" {
		t.Fatalf("revoke = %q", got)
	}
}

func TestAdminEnrollmentTokenDialogIsOneTime(t *testing.T) {
	admin := &fakeAdmin{token: hubclient.EnrollmentToken{
		TokenID:      "t-1",
		Plaintext:    "plain-secret-token",
		JoinCommand:  "agent-node join --token plain-secret-token",
		ACLRole:      "worker_node",
		WorkspaceIDs: []string{"ws-1"},
		ExpiresAt:    time.Unix(2000, 0),
	}}
	a := newAdminApp(t, admin, ownerProfile())

	a.CreateEnrollmentToken(hubclient.EnrollmentTokenInput{ACLRole: "worker_node", TTLSeconds: 600})
	waitFor(t, "token dialog", func() bool {
		token := a.State().Admin.EnrollmentToken
		return token != nil && token.Plaintext == "plain-secret-token"
	})
	tokenInput := admin.inspect().tokenInput
	if tokenInput.IdempotencyKey == "" {
		t.Fatal("token create must carry an idempotency key")
	}
	if got := tokenInput.WorkspaceIDs; len(got) != 1 || got[0] != "ws-1" {
		t.Fatalf("token workspaces = %v", got)
	}

	// A refresh must not recreate or clear the one-time token while the dialog
	// is open.
	a.RefreshAdmin()
	waitFor(t, "refresh after token", func() bool { return !a.State().Admin.WorkspacesLoading })
	if a.State().Admin.EnrollmentToken == nil {
		t.Fatal("refresh cleared the open token dialog")
	}

	a.CloseEnrollmentToken()
	if a.State().Admin.EnrollmentToken != nil {
		t.Fatal("closing must drop the plaintext token")
	}
	a.RefreshAdmin()
	waitFor(t, "refresh after close", func() bool { return !a.State().Admin.WorkspacesLoading })
	if a.State().Admin.EnrollmentToken != nil {
		t.Fatal("refresh resurrected the plaintext token")
	}

	// Logout must also drop any open token.
	a.CreateEnrollmentToken(hubclient.EnrollmentTokenInput{ACLRole: "worker_node"})
	waitFor(t, "token before logout", func() bool { return a.State().Admin.EnrollmentToken != nil })
	if err := a.Logout(context.Background()); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	if a.State().Admin.EnrollmentToken != nil {
		t.Fatal("logout retained the plaintext token")
	}
}
