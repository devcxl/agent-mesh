package views

import (
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/command"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
)

// BoardModel lets the board panel read state from a richer model in later
// lanes without changing the shell. Phase 1 uses app.State directly; the
// interface exists so board drag/optimistic updates can be added in place.
type BoardModel interface {
	Board() app.BoardState
}

// SessionModel is the session panel's model seam: the streaming/diff view will
// implement it without restructuring the shell.
type SessionModel interface {
	Session() app.SessionState
}

// ApprovalsModel is the approval inbox's model seam: decisions and batch
// actions will live behind it.
type ApprovalsModel interface {
	Approvals() app.ApprovalsState
}

// Actions are the user intents the shell can raise. Implementations must not
// block the UI thread.
type Actions interface {
	// ConfigureHub validates and persists the Hub URL on the setup screen. It
	// returns a human-readable error, or "" on success.
	ConfigureHub(url string) string
	OpenHubSetup()
	DismissBanner()
	Login(email, password string)
	Logout()
	SelectWorkspace(id string)
	SelectTab(tab app.Tab)
	Refresh()

	// Settings preferences. SetLocale accepts "system", "zh-CN" or "en";
	// SetTheme accepts "system", "light" or "dark".
	SetLocale(preference string) error
	SetTheme(preference string)
	SetNotifications(enabled bool)
	RefreshAccount()
	RefreshPasskeys()
	DeletePasskey(id string)

	// Session browser.
	RefreshSessions()
	SetSessionFilter(filter string)
	SessionsPrevPage()
	SessionsNextPage()

	// Board actions.
	RefreshBoard()
	SelectTask(taskID string)
	CloseTaskDetail()
	ToggleTagFilter(tagID string)
	ToggleUnlabeledFilter()
	ToggleColumnCollapsed(columnID string)
	MoveTask(taskID, targetColumnID, beforeTaskID string)
	RequestRunTask(taskID string)
	RequestArchiveTask(taskID string)
	ConfirmBoardDialog()
	CancelBoardDialog()
	RefreshTaskEvents(taskID string)
	LoadMoreTaskEvents()
	CreateTask(columnID, title, description, priority string)
	UpdateTask(taskID, title, description, priority, dueDate, reviewNote string)
	AddTaskTag(taskID, tagID string)
	RemoveTaskTag(taskID, tagID string)
	ReclassifyTask(taskID string)
	OpenSession(sessionID string)

	// Tag review (issue #20).
	RefreshTags()
	AcceptTagSuggestion(taskID, classifierRunID, tagID, proposedName string)
	DismissTagSuggestion(taskID, classifierRunID, tagID, proposedName string)
	SelectTag(tagID string)
	ToggleTagsArchived()
	UpsertTag(tagID, name, description, color, parentTagID string)
	ArchiveTag(tagID string, archive bool)
	RefreshTaggingPolicy()
	SaveTaggingPolicy(in hubclient.TaggingPolicyInput)

	// Task graph and review (issue #22).
	RefreshTaskGraph(taskID string)
	AddDependency(taskID, dependsOnTaskID string)
	RemoveDependency(taskID, dependsOnTaskID string)
	DecomposeTask(taskID string, specs []hubclient.SubtaskInput)
	RejectReview(taskID, note string)
	ResubmitReview(taskID string)
	RequestStartOverride(taskID, note string)

	// Session actions.
	RefreshSession()
	ReconnectSession()
	SetFollowEnd(follow bool)
	ScrollSessionToEnd()
	MarkSessionRead()
	LoadOlderMessages()
	OpenCheckpointPicker()
	RefreshCheckpoints()
	CreateCheckpoint(label string)
	SelectCheckpointForRestore(ref app.CheckpointRef)
	RequestRestoreCheckpoint(checkpointID string)
	ConfirmRestoreCheckpoint()
	RetryRestoreCheckpoint()
	CancelRestoreCheckpoint()

	// Multi-turn composer and terminal close.
	SetSessionDraft(text string)
	AddSessionAttachment()
	AddSessionAttachmentFromPath(path string)
	RemoveSessionAttachment(id string)
	SendSessionMessage()
	CloseSession()
	RequestCloseSession()
	ConfirmCloseSession()
	CancelCloseSession()

	// Approval actions.
	RefreshApprovals()
	SelectApproval(approvalID string)
	ResolveApproval(approvalID, decision, modifiedArgumentsJSON, note string)
	ToggleApprovalSessionFilter()
	ClearApprovalFilter()

	// Files actions.
	RefreshFiles()
	UploadFile()
	UploadFileFromPath(path string)
	SetFilesFilter(filter string)
	DownloadAttachment(id string)
	RequestDeleteAttachment(id string)
	ConfirmDeleteAttachment()
	CancelDeleteAttachment()
	PreviewAttachment(id string)
	ClosePreview()

	// Node supervision and persisted local-node settings.
	RestartNode()
	SetNodeSettings(settings app.NodeSettings) error
	NodeBin() string
	SetNodeBin(path string) error
	DetectNodeBin() string
	SetupLocalNode() error

	// Admin console (issue #123).
	RefreshAdmin()
	SelectAdminSection(section app.AdminSection)
	AdminMemberSearch(query string)
	AdminDeviceFilter(status string, includeRevoked bool)
	CreateWorkspace(in hubclient.CreateWorkspaceInput)
	UpdateWorkspace(in hubclient.UpdateWorkspaceInput)
	RequestArchiveWorkspace(workspaceID string, archive bool)
	ArchiveWorkspace(workspaceID string, archive bool)
	AddMember(emailOrID, role string)
	RequestRemoveMember(userID string)
	RemoveMember(userID string)
	GrantDevice(deviceID, accessMode string)
	RemoveDeviceGrant(deviceID string)
	RequestRevokeDevice(deviceID string)
	RevokeDevice(deviceID string)
	CreateEnrollmentToken(in hubclient.EnrollmentTokenInput)
	CloseEnrollmentToken()
	ConfirmAdmin()
	CancelAdmin()
	RefreshAgents()
	SwitchAdminWorkspace(workspaceID string)
	UpsertModelProvider(in hubclient.UpsertModelProviderInput)
	DeleteModelProvider(providerID string)
	UpsertModel(in hubclient.UpsertModelInput)
	DeleteModel(modelID string)
	LoadAgent(agentID string)
	SaveAgent(agentID string, in hubclient.CreateAgentInput)
	DeleteAgent(agentID string)
	RequestDeleteAgent(agentID string)
	CreateSecret(global bool, in hubclient.CreateSecretInput)
	DeleteSecret(secretID string, global bool)
	CreateNotificationChannel(in hubclient.CreateNotificationChannelInput)
	DeleteNotificationChannel(channelID string)
	TestNotificationChannel(channelID, title, body string)
	RequestDeleteProvider(providerID string)
	RequestDeleteModel(modelID string)
	RequestDeleteSecret(secretID string, global bool)
	RequestDeleteChannel(channelID string)

	// Usage, memory and A2A monitor (issue #123 Phase B).
	SetAdminUsageGroup(group string)
	SetAdminUsagePeriod(from, to string)
	SetAdminUsageKind(kind string)
	SetAdminUsagePage(delta int)
	SetAdminUsageSnapshotFilter(from, to string)
	SetAdminUsageSnapshotPage(delta int)
	ViewAdminUsageSnapshot(start, end time.Time)
	SetAdminMemoryScope(scope string)
	SetAdminMemoryFilter(memoryType, trust string, includeSuperseded bool)
	SetAdminMemoryQuery(query string)
	SetAdminMemoryPage(delta int)
	SearchAdminMemories(query string)
	ClearAdminMemorySearch()
	VerifyMemory(memoryID, trust string, global bool)
	RequestDeleteMemory(memoryID string, global bool)
	SetAdminMemoryReembedLimit(limit int32)
	RequestReembedMemories(limit int32)
	SetAdminNotificationFilter(channelID, status, from, to string)
	ResetAdminNotificationFilters()
	SetAdminNotificationPage(delta int)
	SetAdminDelegationFilter(status, parent, target, from, to string)
	SetAdminDelegationPage(delta int)
	SelectDelegation(delegationID string)
	CloseDelegationDetail()

	// Audit feed (issue #123 Phase B3).
	SetAdminAuditFilter(source, eventType, actorUserID, actorDeviceID, from, to string)
	ResetAdminAuditFilters()
	SetAdminAuditPage(delta int)
}

// Shell is the root MyGo view. Its fields are mutated only on the UI thread;
// application state arrives through State.
type Shell struct {
	State   func() app.State
	Actions Actions

	Board     BoardModel
	Session   SessionModel
	Approvals ApprovalsModel

	loginEmail    string
	loginPassword string
	lastPhase     app.Phase
	hubURL        string
	setupErr      string
	lastWorkspace string
	workspaceInit bool

	boardLists map[string]*ui.ListState

	palette            command.State
	sessionsList       *ui.ListState
	settingsNotice     string
	nodeBinInput       string
	nodeBinInit        bool
	settingsNoticeInfo bool

	sessionList     *ui.ListState
	sessionDraft    string
	thinkingOpen    map[string]*bool
	diffs           map[string]*diffEntry
	checkpointInput string
	checkpointLabel string
	checkpointList  *ui.ListState

	editTaskID       string
	editTitle        string
	editDescription  string
	editPriority     string
	editDue          string
	editReviewNote   string
	policySeen       bool
	policyVersion    int32
	policyEnabled    bool
	policyOnCreate   bool
	policyOnUpdate   bool
	policyAllowNew   bool
	policyAutoApply  bool
	policyConfidence string
	policyMaxTags    string
	policyKind       string
	policyStrategy   string
	policyNotes      string

	approvalList  *ui.ListState
	approvalDraft *approvalDraft

	filesList *ui.ListState

	previewOpen bool

	createOpen     bool
	createColumn   int
	createPriority int
	createTitle    string
	createDesc     string

	tagFilter      string
	tagEditingID   string
	tagName        string
	tagDescription string
	tagColor       string
	tagParentID    string

	graphTaskID   string
	reviewNote    string
	overrideNote  string
	decomposeOpen bool
	decomposeText string

	// Admin console drafts (issue #123). Nothing here is secret material.
	adminCreateOpen        bool
	adminCreateName        string
	adminCreateDescription string
	adminCreateMode        int
	adminCreateBudget      string
	adminCreateConcurrency string

	adminEditOpen        bool
	adminEditID          string
	adminEditName        string
	adminEditDescription string
	adminEditMode        int
	adminEditBudget      string
	adminEditConcurrency string

	adminMemberSearch   string
	adminAddMember      string
	adminAddRole        int
	adminMemberRole     map[string]string
	adminDeviceFilter   int
	adminIncludeRevoked bool
	adminGrantMode      map[string]int
	adminTokenRole      int
	adminTokenNote      string
	adminTokenTTL       string

	// Catalog/vault/notification drafts (issue #123 Phase A remainder).
	// adminSecretPlaintext and adminChannelSecret are write-only form fields:
	// they are cleared on submit and never copied into app.State.
	adminProviderOpen       bool
	adminProviderEditID     string
	adminProviderScope      int
	adminProviderName       string
	adminProviderType       int
	adminProviderBaseURL    string
	adminProviderSecret     int
	adminProviderHeaders    string
	adminProviderEnabled    bool
	adminModelOpen          bool
	adminModelEditID        string
	adminModelProvider      int
	adminModelCode          string
	adminModelDisplay       string
	adminModelContext       string
	adminModelMaxOutput     string
	adminModelCapabilities  string
	adminModelPricingInput  string
	adminModelPricingOutput string
	adminModelPricingRead   string
	adminModelPricingWrite  string
	adminModelEnabled       bool
	adminAgentOpen          bool
	adminAgentEditID        string
	adminAgentLoadedID      string
	adminAgentName          string
	adminAgentRole          string
	adminAgentModelID       string
	adminAgentSystemPrompt  string
	adminAgentModelParams   string
	adminAgentMemoryPolicy  string
	adminAgentMaxSteps      string
	adminAgentBudget        string
	adminAgentDefault       bool
	adminAgentTools         []agentToolDraft
	adminSecretOpen         bool
	adminSecretScope        int
	adminSecretName         string
	adminSecretType         int
	adminSecretPlaintext    string
	adminSecretExpiry       string
	adminChannelOpen        bool
	adminChannelType        int
	adminChannelName        string
	adminChannelConfig      string
	adminChannelSecret      string
	adminChannelDeviceID    string
	adminChannelEnabled     bool
	adminChannelTestTitle   string
	adminChannelTestBody    string

	// Notification delivery history drafts (issue #141).
	adminNotificationFrom string
	adminNotificationTo   string

	// Usage/memory/A2A drafts (issue #123 Phase B). They are form buffers only;
	// the submitted filters live in app.AdminState.
	adminUsageFrom         string
	adminUsageTo           string
	adminUsageSnapshotFrom string
	adminUsageSnapshotTo   string
	adminMemoryQuery       string
	adminMemorySearch      string
	adminDelegationParent  string
	adminDelegationTarget  string
	adminDelegationFrom    string
	adminDelegationTo      string
	adminAuditEventType    string
	adminAuditActorUser    string
	adminAuditActorDevice  string
	adminAuditFrom         string
	adminAuditTo           string

	adminWorkspaceList     *ui.ListState
	adminMemberList        *ui.ListState
	adminDeviceList        *ui.ListState
	adminProviderList      *ui.ListState
	adminModelList         *ui.ListState
	adminAgentList         *ui.ListState
	adminSecretList        *ui.ListState
	adminChannelList       *ui.ListState
	adminNotificationList  *ui.ListState
	adminUsageSeriesList   *ui.ListState
	adminUsageRecordsList  *ui.ListState
	adminUsageSnapshotList *ui.ListState
	adminMemoryList        *ui.ListState
	adminMemorySearchList  *ui.ListState
	adminDelegationList    *ui.ListState
	adminAuditList         *ui.ListState

	adminAuditPayloadOpen map[string]*bool

	adminDelegationDetailID   string
	adminDelegationDetailOpen bool
}

func (s *Shell) currentBoard(st app.State) app.BoardState {
	if s.Board != nil {
		return s.Board.Board()
	}
	return st.Board
}

func (s *Shell) currentSession(st app.State) app.SessionState {
	if s.Session != nil {
		return s.Session.Session()
	}
	return st.Session
}

func (s *Shell) currentApprovals(st app.State) app.ApprovalsState {
	if s.Approvals != nil {
		return s.Approvals.Approvals()
	}
	return st.Approvals
}

func (s *Shell) state() app.State {
	if s.State == nil {
		return app.State{Phase: app.PhaseLoggedOut}
	}
	return s.State()
}

// resetWorkspaceScoped drops per-workspace UI caches (list scroll state,
// open thinking/tool diffs, tag drafts) so a workspace switch cannot leak
// memory or show another workspace's expanded blocks.
func (s *Shell) resetWorkspaceScoped() {
	s.boardLists = nil
	s.sessionsList = nil
	s.sessionList = nil
	s.thinkingOpen = nil
	s.diffs = nil
	s.checkpointList = nil
	s.approvalList = nil
	s.approvalDraft = nil
	s.filesList = nil
	s.createOpen = false
	s.decomposeOpen = false
	s.tagEditingID = ""
	s.graphTaskID = ""
	s.reviewNote = ""
	s.overrideNote = ""
	s.editTaskID = ""
	s.policySeen = false
	s.adminCreateOpen = false
	s.adminEditOpen = false
	s.adminEditID = ""
	s.adminMemberRole = nil
	s.adminGrantMode = nil
	s.adminWorkspaceList = nil
	s.adminMemberList = nil
	s.adminDeviceList = nil
	s.adminAddMember = ""
	s.adminMemberSearch = ""
	s.adminDeviceFilter = 0
	s.adminIncludeRevoked = false
	s.adminTokenNote = ""
	s.adminTokenTTL = ""
	s.adminProviderOpen = false
	s.adminProviderEditID = ""
	s.adminProviderScope = 0
	s.adminProviderSecret = 0
	s.adminModelOpen = false
	s.adminModelEditID = ""
	s.adminModelProvider = 0
	s.adminAgentOpen = false
	s.adminAgentEditID = ""
	s.adminAgentLoadedID = ""
	s.adminAgentTools = nil
	s.adminAgentList = nil
	s.adminSecretOpen = false
	s.adminSecretScope = 0
	s.adminSecretPlaintext = ""
	s.adminChannelOpen = false
	s.adminChannelSecret = ""
	s.adminProviderList = nil
	s.adminModelList = nil
	s.adminSecretList = nil
	s.adminChannelList = nil
	s.adminNotificationList = nil
	s.adminNotificationFrom = ""
	s.adminNotificationTo = ""
	s.adminUsageFrom = ""
	s.adminUsageTo = ""
	s.adminUsageSnapshotFrom = ""
	s.adminUsageSnapshotTo = ""
	s.adminUsageSnapshotList = nil
	s.adminMemoryQuery = ""
	s.adminMemorySearch = ""
	s.adminDelegationParent = ""
	s.adminDelegationTarget = ""
	s.adminDelegationFrom = ""
	s.adminDelegationTo = ""
	s.adminAuditEventType = ""
	s.adminAuditActorUser = ""
	s.adminAuditActorDevice = ""
	s.adminAuditFrom = ""
	s.adminAuditTo = ""
	s.adminUsageSeriesList = nil
	s.adminUsageRecordsList = nil
	s.adminMemoryList = nil
	s.adminMemorySearchList = nil
	s.adminDelegationList = nil
	s.adminAuditList = nil
	s.adminAuditPayloadOpen = nil
	s.adminDelegationDetailID = ""
	s.adminDelegationDetailOpen = false
}

func (s *Shell) listFor(columnID string) *ui.ListState {
	if s.boardLists == nil {
		s.boardLists = map[string]*ui.ListState{}
	}
	l := s.boardLists[columnID]
	if l == nil {
		l = &ui.ListState{}
		s.boardLists[columnID] = l
	}
	return l
}
