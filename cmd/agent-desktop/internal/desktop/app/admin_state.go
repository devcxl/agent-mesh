package app

import (
	"strings"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
)

type AdminSection string

const (
	AdminSectionWorkspaces    AdminSection = "workspaces"
	AdminSectionMembers       AdminSection = "members"
	AdminSectionDevices       AdminSection = "devices"
	AdminSectionAgents        AdminSection = "agents"
	AdminSectionModels        AdminSection = "models"
	AdminSectionSecrets       AdminSection = "secrets"
	AdminSectionNotifications AdminSection = "notifications"
	AdminSectionUsage         AdminSection = "usage"
	AdminSectionMemory        AdminSection = "memory"
	AdminSectionA2A           AdminSection = "a2a"
	AdminSectionAudit         AdminSection = "audit"
)

// AdminWorkspace is one row of the admin workspace list. Role is the
// signed-in user's membership role, derived from GetMe.
type AdminWorkspace struct {
	ID                    string
	Name                  string
	Description           string
	Status                string
	Mode                  string
	MonthlyBudgetUSD      string
	BudgetPeriodSpentUSD  string
	MaxConcurrentSessions int32
	OwnerUserID           string
	Role                  string
}

// AdminConfirmKind names a destructive action awaiting confirmation.
type AdminConfirmKind string

const (
	AdminConfirmArchive        AdminConfirmKind = "archive"
	AdminConfirmUnarchive      AdminConfirmKind = "unarchive"
	AdminConfirmRemove         AdminConfirmKind = "remove-member"
	AdminConfirmRevoke         AdminConfirmKind = "revoke-device"
	AdminConfirmDeleteProvider AdminConfirmKind = "delete-provider"
	AdminConfirmDeleteModel    AdminConfirmKind = "delete-model"
	AdminConfirmDeleteSecret   AdminConfirmKind = "delete-secret"
	AdminConfirmDeleteChannel  AdminConfirmKind = "delete-channel"
	AdminConfirmDeleteMemory   AdminConfirmKind = "delete-memory"
	AdminConfirmDeleteAgent    AdminConfirmKind = "delete-agent"
	AdminConfirmReembed        AdminConfirmKind = "reembed-memories"
)

// AdminConfirm is the data behind the admin confirmation dialog.
type AdminConfirm struct {
	Kind        AdminConfirmKind
	WorkspaceID string
	UserID      string
	DeviceID    string
	ProviderID  string
	ModelID     string
	SecretID    string
	// SecretGlobal marks a system-wide secret deletion; workspace secrets use
	// the current workspace scope.
	SecretGlobal bool
	ChannelID    string
	// MemoryID and MemoryGlobal identify a memory deletion; global rows use
	// the system scope instead of the current workspace.
	MemoryID     string
	MemoryGlobal bool
	// AgentID identifies the workspace agent awaiting deletion.
	AgentID string
	// ReembedLimit is the bounded batch size for a confirmed re-embed.
	ReembedLimit int32
}

// AdminNotificationTest is the last notification channel test result. It can
// hold a redacted error message but never secret material.
type AdminNotificationTest struct {
	ChannelID    string
	Delivered    bool
	ErrorMessage string
	TestedAt     time.Time
}

// AdminEnrollmentToken is the one-time enrollment result. The plaintext token
// and join command live only until the dialog is closed; they are never
// persisted, logged, or re-fetched.
type AdminEnrollmentToken struct {
	TokenID      string
	Plaintext    string
	JoinCommand  string
	ACLRole      string
	WorkspaceIDs []string
	TargetUserID string
	ExpiresAt    time.Time
}

// AdminState is the admin console's view state.
type AdminState struct {
	Enabled bool
	Section AdminSection
	// Searches are the last submitted filters, kept for state tests and so a
	// section refresh reuses them.
	MemberSearch   string
	DeviceStatus   string
	IncludeRevoked bool

	Workspaces []AdminWorkspace
	Members    []hubclient.WorkspaceMember
	Devices    []hubclient.Device
	Agents     []hubclient.Agent
	Providers  []hubclient.ModelProvider
	Models     []hubclient.Model
	// BuiltinTools feeds the agent tool picker; AgentDetail is the full
	// workspace agent loaded by GetAgent for editing.
	BuiltinTools []hubclient.BuiltinTool
	AgentDetail  *hubclient.AgentDetail
	Secrets      []hubclient.SecretMetadata
	Channels     []hubclient.NotificationChannel

	WorkspacesLoading   bool
	MembersLoading      bool
	DevicesLoading      bool
	AgentsLoading       bool
	ProvidersLoading    bool
	ModelsLoading       bool
	BuiltinToolsLoading bool
	AgentDetailLoading  bool
	SecretsLoading      bool
	ChannelsLoading     bool

	WorkspacesErr   string
	MembersErr      string
	DevicesErr      string
	AgentsErr       string
	ProvidersErr    string
	ModelsErr       string
	BuiltinToolsErr string
	AgentDetailErr  string
	SecretsErr      string
	ChannelsErr     string

	// Usage/memory/A2A surfaces. Filters are the last
	// submitted values so a section refresh and a workspace switch reuse them.
	UsageGroupBy        string
	UsageFrom           string
	UsageTo             string
	UsageKind           string
	UsageOffset         int32
	UsageSummary        hubclient.UsageSummary
	UsageRecords        []hubclient.UsageRecord
	UsageTotal          int64
	UsageSummaryLoading bool
	UsageRecordsLoading bool
	UsageSummaryErr     string
	UsageRecordsErr     string
	// UsageSummaryStart/End override the date inputs for an exact snapshot
	// window. They are set by ViewAdminUsageSnapshot and cleared by any
	// manual period apply, so the summary can request a closed period with
	// full timestamp precision.
	UsageSummaryStart     time.Time
	UsageSummaryEnd       time.Time
	UsageSnapshotFrom     string
	UsageSnapshotTo       string
	UsageSnapshotOffset   int32
	UsageSnapshots        []hubclient.UsageSnapshot
	UsageSnapshotTotal    int64
	UsageSnapshotsLoading bool
	UsageSnapshotsErr     string

	MemoryScope             string
	MemoryType              string
	MemoryTrust             string
	MemoryIncludeSuperseded bool
	MemoryQuery             string
	MemorySearchQuery       string
	MemoryOffset            int32
	Memories                []hubclient.Memory
	MemoryTotal             int64
	MemorySearchResults     []hubclient.ScoredMemory
	MemorySearchActive      bool
	MemorySearchMode        string
	MemorySearchDegraded    string
	MemoryReembedLimit      int32
	MemoryReembedResult     *hubclient.ReembedResult
	MemoryReembedLoading    bool
	MemoryLoading           bool
	MemorySearchLoading     bool
	MemoryErr               string
	MemorySearchErr         string

	DelegationStatus        string
	DelegationParent        string
	DelegationTarget        string
	DelegationFrom          string
	DelegationTo            string
	DelegationOffset        int32
	Delegations             []hubclient.Delegation
	DelegationTotal         int64
	DelegationDetail        *hubclient.DelegationDetail
	DelegationDetailID      string
	DelegationsLoading      bool
	DelegationDetailLoading bool
	DelegationsErr          string
	DelegationDetailErr     string

	// Notification deliveries is the durable delivery attempt history.
	// Filters are the last submitted values; rows never carry
	// channel config, endpoints, recipient addresses or secrets.
	NotificationChannelID string
	NotificationStatus    string
	NotificationFrom      string
	NotificationTo        string
	NotificationOffset    int32
	Notifications         []hubclient.NotificationDelivery
	NotificationTotal     int64
	NotificationsLoading  bool
	NotificationsErr      string

	// Audit is the read-only task/approval feed. Source
	// is a hubclient.AuditSource* value; EventType is an exact event-type
	// filter.
	AuditSource        string
	AuditEventType     string
	AuditActorUserID   string
	AuditActorDeviceID string
	AuditFrom          string
	AuditTo            string
	AuditOffset        int32
	AuditEvents        []hubclient.AuditEvent
	AuditTotal         int64
	AuditLoading       bool
	AuditErr           string

	// Err is an action error (mutation or permission) that is not tied to a
	// single section load.
	Err string

	Notice string
	// Confirm is non-nil while a destructive confirmation is open.
	Confirm *AdminConfirm
	// EnrollmentToken is non-nil only between a successful create and the
	// dialog close. It carries secret material and must not be re-rendered
	// after CloseEnrollmentToken.
	EnrollmentToken *AdminEnrollmentToken
	// NotificationTest is the last channel test outcome; it is UI state only.
	NotificationTest *AdminNotificationTest
	LoadedAt         time.Time
}

// NewAdminState returns the admin console state with its filter defaults. Every
// reset (logout, workspace switch) uses this so a fresh workspace starts on the
// workspace scope with no filters rather than an ambiguous zero value.
func NewAdminState() AdminState {
	return AdminState{
		Section:            AdminSectionWorkspaces,
		UsageGroupBy:       hubclient.UsageGroupModel,
		UsageKind:          hubclient.UsageKindAll,
		MemoryScope:        hubclient.MemoryScopeWorkspace,
		MemoryType:         hubclient.MemoryFilterAll,
		MemoryTrust:        hubclient.MemoryFilterAll,
		MemoryReembedLimit: 50,
		DelegationStatus:   hubclient.DelegationStatusAll,
		AuditSource:        hubclient.AuditSourceAll,
		NotificationStatus: hubclient.DeliveryStatusAll,
	}
}

// TaskGraphState is the dependency/review snapshot for the task open in the
// detail drawer. ReviewNote and OverrideNote are the drafts the
// drawer submits; they are app state so headless tests can seed them.
func (s State) AdminAllowed() bool {
	switch strings.ToLower(strings.TrimSpace(s.Account.SystemRole)) {
	case "owner", "admin":
		return true
	}
	switch strings.ToLower(strings.TrimSpace(s.Account.RoleFor(s.CurrentWorkspace))) {
	case "owner", "admin":
		return true
	}
	return false
}

// SystemAdmin reports whether the signed-in user is an active system
// owner/admin. Model providers/models and global secrets are system-only
// writes; the Hub enforces the same rule.
func (s State) SystemAdmin() bool {
	switch strings.ToLower(strings.TrimSpace(s.Account.SystemRole)) {
	case "owner", "admin":
		return true
	}
	return false
}

// AdminWorkspaceAdmin reports whether the user is owner/admin of the current
// workspace (without necessarily being a system admin).
func (s State) AdminWorkspaceAdmin() bool {
	switch strings.ToLower(strings.TrimSpace(s.Account.RoleFor(s.CurrentWorkspace))) {
	case "owner", "admin":
		return true
	}
	return false
}

// AdminCanCreateCatalog reports whether the user can create catalog entries
// in either the global catalog (system admins) or the active workspace.
func (s State) AdminCanCreateCatalog() bool {
	return s.SystemAdmin() || (s.AdminWorkspaceAdmin() && strings.TrimSpace(s.CurrentWorkspace) != "")
}

// AdminCanWriteCatalogItem reports whether the user can edit or delete a catalog
// item with itemWorkspaceID (empty means global).
func (s State) AdminCanWriteCatalogItem(itemWorkspaceID string) bool {
	wsID := strings.TrimSpace(itemWorkspaceID)
	if wsID == "" {
		return s.SystemAdmin()
	}
	return s.SystemAdmin() || (wsID == s.CurrentWorkspace && s.AdminWorkspaceAdmin())
}

// AdminSecretDependents counts catalog providers and notification channels that
// reference secretID. The view turns these into a deletion warning; no RPC is
// needed because both lists are already loaded.
func (s State) AdminSecretDependents(secretID string) (providers, channels int) {
	if strings.TrimSpace(secretID) == "" {
		return 0, 0
	}
	for _, provider := range s.Admin.Providers {
		if provider.SecretID == secretID {
			providers++
		}
	}
	for _, channel := range s.Admin.Channels {
		if channel.SecretID == secretID {
			channels++
		}
	}
	return providers, channels
}

// AdminVisible reports whether the Admin tab belongs in navigation. It is
// always visible; non-admins see the permission state instead of controls.
func (s State) AdminVisible() bool { return s.Phase == PhaseReady }

// PendingApprovalCount returns the number of pending approvals.
