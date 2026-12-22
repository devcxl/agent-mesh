package views

import (
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/kanban"
)

type fakeActions struct {
	selected      string
	tab           app.Tab
	closed        bool
	runTask       string
	archiveTask   string
	confirmCalls  int
	cancelCalls   int
	tagToggles    []string
	unlabeled     int
	refreshed     int
	taskRefreshed string
	moveTask      string
	moveTarget    string
	moveBefore    string
	createColumn  string
	createTitle   string
	sessionID     string

	sessionRefreshed   int
	sessionReconnected int
	followEnd          *bool
	restoreRequests    []string
	restoreConfirms    int
	restoreRetries     int
	checkpointOpened   int
	checkpointRefresh  int
	checkpointSelected []app.CheckpointRef
	approvalRefreshed  int
	selectedApproval   string
	resolved           []resolvedApproval
	filterToggles      int
	clearFilters       int

	refreshTags    int
	accepted       []acceptedSuggestion
	dismissed      []acceptedSuggestion
	selectedTag    string
	archivedToggle int
	upserts        []tagUpsert
	archives       []tagArchive
	graphRefresh   string
	addedDeps      [][2]string
	removedDeps    [][2]string
	decomposed     []decomposeCall
	rejected       []reviewReject
	resubmitted    []string
	startOverrides [][2]string
	nodeRestarts   int
	handoffRetries []string
	nodeSettings   []app.NodeSettings

	updatedTasks    []taskEdit
	tagAdds         [][2]string
	tagRemoves      [][2]string
	policyInputs    []hubclient.TaggingPolicyInput
	policyRefreshes int
	reclassified    []string
	checkpointNew   []string

	localePref     string
	themePref      string
	notifications  *bool
	accountRefresh int
	passkeyRefresh int
	deletedPasskey []string
	sessionRefresh int
	sessionFilter  string
	sessionPrev    int
	sessionNext    int

	filesRefreshes     int
	filesFilter        string
	filesUploads       int
	filesUploadPath    string
	filesDownload      string
	filesDeleteReq     string
	filesDeleteOK      int
	filesDeleteNo      int
	filesPreview       string
	filesClosed        int
	olderLoaded        int
	composerDraft      string
	composerAttach     int
	composerAttachPath string
	composerRemove     string
	composerSends      int
	composerClose      int
	composerCloseReq   int
	composerCloseOK    int
	composerCloseNo    int

	adminRefreshes      int
	adminSection        app.AdminSection
	adminSearch         string
	adminDeviceStatus   string
	adminIncludeRevoked bool
	adminCreate         hubclient.CreateWorkspaceInput
	adminUpdate         hubclient.UpdateWorkspaceInput
	adminArchiveReq     adminArchiveRequest
	adminArchive        adminArchiveRequest
	adminMemberAdd      [2]string
	adminRemoveReq      string
	adminRemove         string
	adminGrant          [2]string
	adminGrantRemove    string
	adminRevokeReq      string
	adminRevoke         string
	adminTokenCreate    hubclient.EnrollmentTokenInput
	adminTokenClosed    int
	adminConfirmed      int
	adminCancelled      int
	adminSwitch         string
	agentLoadedID       string
	agentSavedID        string
	agentSavedInput     hubclient.CreateAgentInput
	agentDeleteReq      string
	agentDelete         string
}

type adminArchiveRequest struct {
	ID      string
	Archive bool
}

type resolvedApproval struct {
	ID       string
	Decision string
	Args     string
	Note     string
}

type acceptedSuggestion struct {
	TaskID   string
	RunID    string
	TagID    string
	Proposed string
}

type tagUpsert struct {
	ID, Name, Description, Color, Parent string
}

type tagArchive struct {
	ID      string
	Archive bool
}

type decomposeCall struct {
	TaskID string
	Specs  []hubclient.SubtaskInput
}

type reviewReject struct {
	TaskID string
	Note   string
}

type taskEdit struct {
	TaskID, Title, Description, Priority, Due, ReviewNote string
}

func (f *fakeActions) ConfigureHub(string) string { return "" }
func (f *fakeActions) OpenHubSetup()              {}
func (f *fakeActions) DismissBanner()             {}
func (f *fakeActions) Login(string, string)       {}
func (f *fakeActions) Logout()                    {}
func (f *fakeActions) SelectWorkspace(string)     {}
func (f *fakeActions) SelectTab(tab app.Tab)      { f.tab = tab }
func (f *fakeActions) Refresh()                   {}

func (f *fakeActions) SetLocale(preference string) error {
	f.localePref = preference
	return nil
}
func (f *fakeActions) SetTheme(preference string) { f.themePref = preference }
func (f *fakeActions) SetNotifications(enabled bool) {
	f.notifications = &enabled
}
func (f *fakeActions) RefreshAccount()         { f.accountRefresh++ }
func (f *fakeActions) RefreshPasskeys()        { f.passkeyRefresh++ }
func (f *fakeActions) DeletePasskey(id string) { f.deletedPasskey = append(f.deletedPasskey, id) }
func (f *fakeActions) RefreshSessions()        { f.sessionRefresh++ }
func (f *fakeActions) SetSessionFilter(filter string) {
	f.sessionFilter = filter
}
func (f *fakeActions) SessionsPrevPage() { f.sessionPrev++ }
func (f *fakeActions) SessionsNextPage() { f.sessionNext++ }

func (f *fakeActions) RefreshBoard()                { f.refreshed++ }
func (f *fakeActions) SelectTask(id string)         { f.selected = id }
func (f *fakeActions) CloseTaskDetail()             { f.closed = true }
func (f *fakeActions) ToggleTagFilter(id string)    { f.tagToggles = append(f.tagToggles, id) }
func (f *fakeActions) ToggleUnlabeledFilter()       { f.unlabeled++ }
func (f *fakeActions) ToggleColumnCollapsed(string) {}
func (f *fakeActions) MoveTask(taskID, columnID, beforeID string) {
	f.moveTask, f.moveTarget, f.moveBefore = taskID, columnID, beforeID
}
func (f *fakeActions) RequestRunTask(id string)     { f.runTask = id }
func (f *fakeActions) RequestArchiveTask(id string) { f.archiveTask = id }
func (f *fakeActions) ConfirmBoardDialog()          { f.confirmCalls++ }
func (f *fakeActions) CancelBoardDialog()           { f.cancelCalls++ }
func (f *fakeActions) RefreshTaskEvents(id string)  { f.taskRefreshed = id }
func (f *fakeActions) LoadMoreTaskEvents()          {}
func (f *fakeActions) CreateTask(columnID, title, description, priority string) {
	f.createColumn, f.createTitle = columnID, title
}
func (f *fakeActions) UpdateTask(taskID, title, description, priority, dueDate, reviewNote string) {
	f.updatedTasks = append(f.updatedTasks, taskEdit{TaskID: taskID, Title: title, Description: description, Priority: priority, Due: dueDate, ReviewNote: reviewNote})
}
func (f *fakeActions) AddTaskTag(taskID, tagID string) {
	f.tagAdds = append(f.tagAdds, [2]string{taskID, tagID})
}
func (f *fakeActions) RemoveTaskTag(taskID, tagID string) {
	f.tagRemoves = append(f.tagRemoves, [2]string{taskID, tagID})
}
func (f *fakeActions) ReclassifyTask(taskID string) { f.reclassified = append(f.reclassified, taskID) }
func (f *fakeActions) OpenSession(id string)        { f.sessionID = id }

func (f *fakeActions) RefreshSession()   { f.sessionRefreshed++ }
func (f *fakeActions) ReconnectSession() { f.sessionReconnected++ }
func (f *fakeActions) SetFollowEnd(follow bool) {
	f.followEnd = &follow
}
func (f *fakeActions) ScrollSessionToEnd() {
	follow := true
	f.followEnd = &follow
}
func (f *fakeActions) MarkSessionRead() {}
func (f *fakeActions) LoadOlderMessages() {
	f.olderLoaded++
}
func (f *fakeActions) OpenCheckpointPicker() {
	f.checkpointOpened++
}
func (f *fakeActions) RefreshCheckpoints() {
	f.checkpointRefresh++
}
func (f *fakeActions) CreateCheckpoint(label string) {
	f.checkpointNew = append(f.checkpointNew, label)
}
func (f *fakeActions) SelectCheckpointForRestore(ref app.CheckpointRef) {
	f.checkpointSelected = append(f.checkpointSelected, ref)
}
func (f *fakeActions) RequestRestoreCheckpoint(id string) {
	f.restoreRequests = append(f.restoreRequests, id)
}
func (f *fakeActions) ConfirmRestoreCheckpoint() { f.restoreConfirms++ }
func (f *fakeActions) RetryRestoreCheckpoint()   { f.restoreRetries++ }
func (f *fakeActions) CancelRestoreCheckpoint()  {}

func (f *fakeActions) SetSessionDraft(text string) { f.composerDraft = text }
func (f *fakeActions) AddSessionAttachment()       { f.composerAttach++ }
func (f *fakeActions) AddSessionAttachmentFromPath(path string) {
	f.composerAttachPath = path
}
func (f *fakeActions) RemoveSessionAttachment(id string) { f.composerRemove = id }
func (f *fakeActions) SendSessionMessage()               { f.composerSends++ }
func (f *fakeActions) CloseSession()                     { f.composerClose++ }
func (f *fakeActions) RequestCloseSession()              { f.composerCloseReq++ }
func (f *fakeActions) ConfirmCloseSession()              { f.composerCloseOK++ }
func (f *fakeActions) CancelCloseSession()               { f.composerCloseNo++ }

func (f *fakeActions) RefreshApprovals() { f.approvalRefreshed++ }
func (f *fakeActions) SelectApproval(id string) {
	f.selectedApproval = id
}
func (f *fakeActions) ResolveApproval(id, decision, modifiedArgumentsJSON, note string) {
	f.resolved = append(f.resolved, resolvedApproval{ID: id, Decision: decision, Args: modifiedArgumentsJSON, Note: note})
}
func (f *fakeActions) ToggleApprovalSessionFilter() { f.filterToggles++ }
func (f *fakeActions) ClearApprovalFilter()         { f.clearFilters++ }

func (f *fakeActions) RefreshFiles()                { f.filesRefreshes++ }
func (f *fakeActions) UploadFile()                  { f.filesUploads++ }
func (f *fakeActions) UploadFileFromPath(p string)  { f.filesUploadPath = p }
func (f *fakeActions) SetFilesFilter(filter string) { f.filesFilter = filter }
func (f *fakeActions) DownloadAttachment(id string) { f.filesDownload = id }
func (f *fakeActions) RequestDeleteAttachment(id string) {
	f.filesDeleteReq = id
}
func (f *fakeActions) ConfirmDeleteAttachment() { f.filesDeleteOK++ }
func (f *fakeActions) CancelDeleteAttachment()  { f.filesDeleteNo++ }
func (f *fakeActions) PreviewAttachment(id string) {
	f.filesPreview = id
}
func (f *fakeActions) ClosePreview() { f.filesClosed++ }

func (f *fakeActions) RestartNode() { f.nodeRestarts++ }
func (f *fakeActions) RetryHandoff(sessionID string) {
	f.handoffRetries = append(f.handoffRetries, sessionID)
}
func (f *fakeActions) SetNodeSettings(settings app.NodeSettings) error {
	f.nodeSettings = append(f.nodeSettings, settings)
	return nil
}
func (f *fakeActions) NodeBin() string         { return "" }
func (f *fakeActions) SetNodeBin(string) error { return nil }
func (f *fakeActions) DetectNodeBin() string   { return "" }
func (f *fakeActions) SetupLocalNode() error   { return nil }

func (f *fakeActions) RefreshAdmin()                         { f.adminRefreshes++ }
func (f *fakeActions) SelectAdminSection(s app.AdminSection) { f.adminSection = s }
func (f *fakeActions) AdminMemberSearch(q string)            { f.adminSearch = q }
func (f *fakeActions) AdminDeviceFilter(status string, includeRevoked bool) {
	f.adminDeviceStatus = status
	f.adminIncludeRevoked = includeRevoked
}
func (f *fakeActions) CreateWorkspace(in hubclient.CreateWorkspaceInput) {
	f.adminCreate = in
}
func (f *fakeActions) UpdateWorkspace(in hubclient.UpdateWorkspaceInput) {
	f.adminUpdate = in
}
func (f *fakeActions) RequestArchiveWorkspace(id string, archive bool) {
	f.adminArchiveReq = adminArchiveRequest{ID: id, Archive: archive}
}
func (f *fakeActions) ArchiveWorkspace(id string, archive bool) {
	f.adminArchive = adminArchiveRequest{ID: id, Archive: archive}
}
func (f *fakeActions) AddMember(emailOrID, role string) {
	f.adminMemberAdd = [2]string{emailOrID, role}
}
func (f *fakeActions) RequestRemoveMember(userID string) { f.adminRemoveReq = userID }
func (f *fakeActions) RemoveMember(userID string)        { f.adminRemove = userID }
func (f *fakeActions) GrantDevice(deviceID, mode string) {
	f.adminGrant = [2]string{deviceID, mode}
}
func (f *fakeActions) RemoveDeviceGrant(deviceID string)   { f.adminGrantRemove = deviceID }
func (f *fakeActions) RequestRevokeDevice(deviceID string) { f.adminRevokeReq = deviceID }
func (f *fakeActions) RevokeDevice(deviceID string)        { f.adminRevoke = deviceID }
func (f *fakeActions) CreateEnrollmentToken(in hubclient.EnrollmentTokenInput) {
	f.adminTokenCreate = in
}
func (f *fakeActions) CloseEnrollmentToken()                                  { f.adminTokenClosed++ }
func (f *fakeActions) ConfirmAdmin()                                          { f.adminConfirmed++ }
func (f *fakeActions) CancelAdmin()                                           { f.adminCancelled++ }
func (f *fakeActions) RefreshAgents()                                         { f.adminRefreshes++ }
func (f *fakeActions) SwitchAdminWorkspace(id string)                         { f.adminSwitch = id }
func (f *fakeActions) UpsertModelProvider(hubclient.UpsertModelProviderInput) {}
func (f *fakeActions) DeleteModelProvider(string)                             {}
func (f *fakeActions) UpsertModel(hubclient.UpsertModelInput)                 {}
func (f *fakeActions) DeleteModel(string)                                     {}
func (f *fakeActions) LoadAgent(agentID string)                               { f.agentLoadedID = agentID }
func (f *fakeActions) SaveAgent(agentID string, in hubclient.CreateAgentInput) {
	f.agentSavedID = agentID
	f.agentSavedInput = in
}
func (f *fakeActions) DeleteAgent(agentID string)                     { f.agentDelete = agentID }
func (f *fakeActions) RequestDeleteAgent(agentID string)              { f.agentDeleteReq = agentID }
func (f *fakeActions) CreateSecret(bool, hubclient.CreateSecretInput) {}
func (f *fakeActions) DeleteSecret(string, bool)                      {}
func (f *fakeActions) CreateNotificationChannel(hubclient.CreateNotificationChannelInput) {
}
func (f *fakeActions) DeleteNotificationChannel(string)               {}
func (f *fakeActions) TestNotificationChannel(string, string, string) {}
func (f *fakeActions) RequestDeleteProvider(string)                   {}
func (f *fakeActions) RequestDeleteModel(string)                      {}
func (f *fakeActions) RequestDeleteSecret(string, bool)               {}
func (f *fakeActions) RequestDeleteChannel(string)                    {}

// Admin analytics surfaces.
func (f *fakeActions) SetAdminUsageGroup(string)                                 {}
func (f *fakeActions) SetAdminUsagePeriod(string, string)                        {}
func (f *fakeActions) SetAdminUsageKind(string)                                  {}
func (f *fakeActions) SetAdminUsagePage(int)                                     {}
func (f *fakeActions) SetAdminUsageSnapshotFilter(string, string)                {}
func (f *fakeActions) SetAdminUsageSnapshotPage(int)                             {}
func (f *fakeActions) ViewAdminUsageSnapshot(time.Time, time.Time)               {}
func (f *fakeActions) SetAdminMemoryScope(string)                                {}
func (f *fakeActions) SetAdminMemoryFilter(string, string, bool)                 {}
func (f *fakeActions) SetAdminMemoryQuery(string)                                {}
func (f *fakeActions) SetAdminMemoryPage(int)                                    {}
func (f *fakeActions) SearchAdminMemories(string)                                {}
func (f *fakeActions) ClearAdminMemorySearch()                                   {}
func (f *fakeActions) VerifyMemory(string, string, bool)                         {}
func (f *fakeActions) RequestDeleteMemory(string, bool)                          {}
func (f *fakeActions) SetAdminMemoryReembedLimit(int32)                          {}
func (f *fakeActions) RequestReembedMemories(int32)                              {}
func (f *fakeActions) SetAdminNotificationFilter(string, string, string, string) {}
func (f *fakeActions) ResetAdminNotificationFilters()                            {}
func (f *fakeActions) SetAdminNotificationPage(int)                              {}
func (f *fakeActions) SetAdminDelegationFilter(string, string, string, string, string) {
}
func (f *fakeActions) SetAdminDelegationPage(int) {}
func (f *fakeActions) SelectDelegation(string)    {}
func (f *fakeActions) CloseDelegationDetail()     {}
func (f *fakeActions) SetAdminAuditFilter(source, eventType, actorUserID, actorDeviceID, from, to string) {
}
func (f *fakeActions) ResetAdminAuditFilters() {}
func (f *fakeActions) SetAdminAuditPage(int)   {}

func (f *fakeActions) RefreshTags() { f.refreshTags++ }
func (f *fakeActions) AcceptTagSuggestion(taskID, runID, tagID, proposedName string) {
	f.accepted = append(f.accepted, acceptedSuggestion{TaskID: taskID, RunID: runID, TagID: tagID, Proposed: proposedName})
}
func (f *fakeActions) DismissTagSuggestion(taskID, runID, tagID, proposedName string) {
	f.dismissed = append(f.dismissed, acceptedSuggestion{TaskID: taskID, RunID: runID, TagID: tagID, Proposed: proposedName})
}
func (f *fakeActions) SelectTag(tagID string) { f.selectedTag = tagID }
func (f *fakeActions) ToggleTagsArchived()    { f.archivedToggle++ }
func (f *fakeActions) UpsertTag(tagID, name, description, color, parentTagID string) {
	f.upserts = append(f.upserts, tagUpsert{ID: tagID, Name: name, Description: description, Color: color, Parent: parentTagID})
}
func (f *fakeActions) ArchiveTag(tagID string, archive bool) {
	f.archives = append(f.archives, tagArchive{ID: tagID, Archive: archive})
}
func (f *fakeActions) RefreshTaggingPolicy() { f.policyRefreshes++ }
func (f *fakeActions) SaveTaggingPolicy(in hubclient.TaggingPolicyInput) {
	f.policyInputs = append(f.policyInputs, in)
}
func (f *fakeActions) RefreshTaskGraph(taskID string) { f.graphRefresh = taskID }
func (f *fakeActions) AddDependency(taskID, dependsOnTaskID string) {
	f.addedDeps = append(f.addedDeps, [2]string{taskID, dependsOnTaskID})
}
func (f *fakeActions) RemoveDependency(taskID, dependsOnTaskID string) {
	f.removedDeps = append(f.removedDeps, [2]string{taskID, dependsOnTaskID})
}
func (f *fakeActions) DecomposeTask(taskID string, specs []hubclient.SubtaskInput) {
	f.decomposed = append(f.decomposed, decomposeCall{TaskID: taskID, Specs: specs})
}
func (f *fakeActions) RejectReview(taskID, note string) {
	f.rejected = append(f.rejected, reviewReject{TaskID: taskID, Note: note})
}
func (f *fakeActions) ResubmitReview(taskID string) { f.resubmitted = append(f.resubmitted, taskID) }
func (f *fakeActions) RequestStartOverride(taskID, note string) {
	f.startOverrides = append(f.startOverrides, [2]string{taskID, note})
}

func boardSnapshot() hubclient.BoardSnapshot {
	updated := time.Unix(1700000000, 0)
	return hubclient.BoardSnapshot{
		WorkspaceID: "ws-1",
		BoardID:     "b1",
		BoardName:   "Delivery",
		Columns: []hubclient.BoardColumn{
			{ID: "c1", Name: "Ready", WIPLimit: 2},
			{ID: "c2", Name: "Done"},
		},
		Tasks: []hubclient.BoardTask{
			{
				ID: "t1", ColumnID: "c1", Title: "Fix login", Priority: "TASK_PRIORITY_P0",
				Position: "1000.0000000000", Description: "Reset the token flow",
				ActiveSessionID: "s1", ReviewNote: "needs tests",
				Tags:      []hubclient.TaskTag{{ID: "tag-1", Name: "bug", Color: "#e5484d"}},
				UpdatedAt: updated,
			},
			{
				ID: "t2", ColumnID: "c1", Title: "Ship desktop", Position: "2000.0000000000",
				ParentTaskID: "t1", PreferredDeviceID: "device-abcdef123456",
			},
			{ID: "t3", ColumnID: "c2", Title: "Old work", Position: "1000.0000000000"},
		},
	}
}

func readyState() app.State {
	snap := boardSnapshot()
	return app.State{
		Phase:            app.PhaseReady,
		UserName:         "Ada",
		CurrentWorkspace: "ws-1",
		Workspaces:       []app.Workspace{{ID: "ws-1", Name: "Main Space"}},
		Tab:              app.TabBoard,
		PendingApprovals: 1,
		Node:             app.NodeState{Reachable: true, State: "running", Protocol: "v1"},
		Board: app.BoardState{
			Source:   app.SourceLive,
			Snapshot: snap,
			Kanban:   kanban.FromSnapshot(snap),
		},
		Approvals: app.ApprovalsState{
			Source: app.SourceLive,
			Items:  []hubclient.Approval{{ID: "a1", ToolName: "git push", SessionID: "s1", Status: "APPROVAL_STATUS_PENDING"}},
		},
	}
}

func TestNodePanelRendersReportedStatus(t *testing.T) {
	st := readyState()
	st.Node = app.NodeState{
		Reachable:        true,
		State:            "running",
		Version:          "v9.9.9",
		Protocol:         "v1",
		WGHandshake:      "2026-12-09T10:00:00Z",
		NodeID:           "node-1",
		LeaseSessionID:   "s1",
		FencingToken:     7,
		UptimeSeconds:    3660,
		Supervised:       true,
		SupervisorPhase:  "running",
		AutostartEnabled: true,
	}
	st.Tab = app.TabSettings
	shell := &Shell{State: func() app.State { return st }, Actions: &fakeActions{}}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	for _, want := range []string{
		"Local node: online",
		"Managed by desktop",
		"Version v9.9.9",
		"Protocol v1",
		"WG handshake 2026-12-09T10:00:00Z",
		"Lease session s1",
		"Fencing 7",
		"Uptime 1h 1m",
		"Autostart: Running",
	} {
		if !tt.HasText(want) {
			t.Errorf("missing node panel text %q", want)
		}
	}
	if tt.HasText("Unreported") {
		t.Errorf("node panel must not show a placeholder when status is reported")
	}
}

func TestNodePanelRendersDaemonAndSessions(t *testing.T) {
	st := readyState()
	st.Node = app.NodeState{
		Reachable:        true,
		State:            "running",
		Version:          "v9.9.9",
		Protocol:         "v1",
		Daemon:           true,
		DaemonConfigured: true,
		MaxSessions:      4,
		ActiveSessions:   1,
		Sessions: []app.NodeSession{{
			SessionID: "abcdef123456", WorkspaceID: "ws-1", WorktreeID: "wt-1",
			Kind: "task", State: "running",
		}},
		Supervised:       true,
		SupervisorPhase:  "running",
		AutostartEnabled: true,
	}
	st.Tab = app.TabSettings
	shell := &Shell{State: func() app.State { return st }, Actions: &fakeActions{}}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	for _, want := range []string{
		"Daemon · 1/4 sessions active",
		"abcdef12 · task · running",
		"Local node mode",
		"Resident daemon",
	} {
		if !tt.HasText(want) {
			t.Errorf("missing daemon text %q; texts=%v", want, tt.Texts())
		}
	}
}

func TestNodePanelOfflineAndUnknownHandshake(t *testing.T) {
	st := readyState()
	st.Node = app.NodeState{
		Reachable: true,
		State:     "running",
		Version:   "dev",
		Protocol:  "v1",
		LastError: "",
		CheckedAt: st.UpdatedAt,
	}
	st.Tab = app.TabSettings
	shell := &Shell{State: func() app.State { return st }, Actions: &fakeActions{}}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	if !tt.HasText("WG handshake not established") {
		t.Errorf("expected honest unknown handshake label: %v", tt.Texts())
	}
	if tt.HasText("Unreported") {
		t.Errorf("must not render a legacy placeholder")
	}
}

func TestNodeSettingsShowsSystemServiceAndSetupCard(t *testing.T) {
	st := readyState()
	st.Tab = app.TabSettings
	st.HubURL = "https://hub.example.com"
	st.CurrentWorkspace = "ws-1"
	st.Account.SystemRole = "owner"
	st.Node = app.NodeState{
		ConfigPath:   "/etc/agent-node/node.json",
		ConfigSource: "system",
	}
	shell := &Shell{State: func() app.State { return st }, Actions: &fakeActions{}}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	if !tt.HasText("System-managed agent-node detected") {
		t.Fatalf("expected system service banner; texts=%v", tt.Texts())
	}

	st.Node = app.NodeState{}
	tt.Frame()
	if !tt.HasText("Set up local agent-node") || !tt.HasText("agent-node setup --hub https://hub.example.com --workspace ws-1 --no-worktree") {
		t.Fatalf("expected onboarding card when unconfigured; texts=%v", tt.Texts())
	}
}

func TestLoginViewRenders(t *testing.T) {
	st := app.State{Phase: app.PhaseLoggedOut}
	shell := &Shell{State: func() app.State { return st }, Actions: &fakeActions{}}
	tt := ui.NewTester(shell.View, 1200, 800)
	tt.Frame()
	if !tt.HasText("Agent Mesh") || !tt.HasText("Sign in") || !tt.HasText("Sign in to Hub") {
		t.Fatalf("login view text missing: %v", tt.Texts())
	}
}

func TestShellBoardAndTabsRender(t *testing.T) {
	st := readyState()
	shell := &Shell{State: func() app.State { return st }, Actions: &fakeActions{}}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	for _, want := range []string{"Board", "Main Space", "Delivery", "Ready", "Fix login", "Local node", "Live mesh"} {
		if !tt.HasText(want) {
			t.Errorf("missing text %q", want)
		}
	}

	st.Tab = app.TabApprovals
	tt.Frame()
	if !tt.HasText("Approval inbox") || !tt.HasText("git push") {
		t.Errorf("approvals panel text missing: %v", tt.Texts())
	}
	if !tt.HasText("1 pending") {
		t.Errorf("approval count missing")
	}

	st.Tab = app.TabSessions
	st.Session = app.SessionState{SessionID: "s1", LastEventID: "9:abc", Source: app.SourceCache}
	tt.Frame()
	for _, want := range []string{"Session s1", "Last-Event-ID 9:abc"} {
		if !tt.HasText(want) {
			t.Errorf("missing session text %q", want)
		}
	}
}

func TestOfflineBannerRenders(t *testing.T) {
	st := readyState()
	st.Offline = true
	st.Board.Source = app.SourceCache
	st.LastError = "dial tcp: unreachable"
	shell := &Shell{State: func() app.State { return st }, Actions: &fakeActions{}}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	if !tt.HasText("Offline read-only mode") || !tt.HasText("Cache") {
		t.Fatalf("offline banner missing: %v", tt.Texts())
	}
}

func TestBoardRendersCardsTagsAndWIP(t *testing.T) {
	st := readyState()
	shell := &Shell{State: func() app.State { return st }, Actions: &fakeActions{}}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	for _, want := range []string{
		"2/2",             // WIP badge at limit
		"bug",             // tag chip
		"↳ Subtask",       // parent badge
		"⚠ Needs changes", // review note warning
		"● Session",       // active session dot
		"Device device-a", // preferred device hint
		"Ship desktop",
	} {
		if !tt.HasText(want) {
			t.Errorf("missing board text %q; texts=%v", want, tt.Texts())
		}
	}
}

func TestBoardCardShowsQueuedBadge(t *testing.T) {
	st := readyState()
	st.Board.Queued = map[string]string{"t3": "s-queued"}
	shell := &Shell{State: func() app.State { return st }, Actions: &fakeActions{}}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	if !tt.HasText("● Queued") {
		t.Fatalf("queued badge missing; texts=%v", tt.Texts())
	}
}

func TestBoardFilterAndRefreshActions(t *testing.T) {
	st := readyState()
	actions := &fakeActions{}
	shell := &Shell{State: func() app.State { return st }, Actions: actions}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	if err := tt.Click("bug"); err != nil {
		t.Fatalf("click tag chip: %v", err)
	}
	if len(actions.tagToggles) != 1 || actions.tagToggles[0] != "tag-1" {
		t.Fatalf("tag toggles = %v", actions.tagToggles)
	}
	if err := tt.Click("Unlabeled"); err != nil {
		t.Fatalf("click unlabeled: %v", err)
	}
	if actions.unlabeled != 1 {
		t.Fatalf("unlabeled toggles = %d", actions.unlabeled)
	}
}

func TestBoardCardClickOpensDetail(t *testing.T) {
	st := readyState()
	actions := &fakeActions{}
	shell := &Shell{State: func() app.State { return st }, Actions: actions}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	if err := tt.Click("Fix login"); err != nil {
		t.Fatalf("click card: %v", err)
	}
	if actions.selected != "t1" {
		t.Fatalf("selected = %q", actions.selected)
	}
}

func TestBoardDetailDrawer(t *testing.T) {
	st := readyState()
	st.Board.Kanban.Select("t1")
	st.Board.Events = app.TaskEventsState{
		TaskID: "t1",
		Items:  []hubclient.TaskEvent{{ID: "e1", EventType: "TASK_EVENT_TYPE_MOVED", FromColumnID: "backlog", ToColumnID: "c1"}},
	}
	actions := &fakeActions{}
	shell := &Shell{State: func() app.State { return st }, Actions: actions}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	for _, want := range []string{
		"Reset the token flow", "Review note", "needs tests", "Subtasks (1)",
		"Events", "Moved", "Run with Agent", "Open session", "Archive", "Move to",
	} {
		if !tt.HasText(want) {
			t.Errorf("missing detail text %q; texts=%v", want, tt.Texts())
		}
	}

	st.Board.Kanban.Select("t2")
	tt.Frame()
	if !tt.HasText("Parent") || !tt.HasText("Fix login") {
		t.Fatalf("child detail missing parent link: %v", tt.Texts())
	}
}

func TestBoardConfirmDialogRendersAndConfirms(t *testing.T) {
	st := readyState()
	st.Board.Dialog = &app.BoardDialog{
		Kind: app.DialogWIPOverride, TaskID: "t1", TaskTitle: "Fix login",
		TargetColumnID: "c2", WIPLimit: 2, WIPCount: 2,
	}
	actions := &fakeActions{}
	shell := &Shell{State: func() app.State { return st }, Actions: actions}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	if !tt.HasText("WIP limit exceeded") || !tt.HasText("2/2") {
		t.Fatalf("confirm dialog missing: %v", tt.Texts())
	}
	if err := tt.Click("Force move"); err != nil {
		t.Fatalf("click confirm: %v", err)
	}
	if actions.confirmCalls != 1 {
		t.Fatalf("confirm calls = %d", actions.confirmCalls)
	}
}

func TestBoardReadOnlyHidesWrites(t *testing.T) {
	st := readyState()
	st.Offline = true
	st.Board.Source = app.SourceCache
	st.Board.Kanban.Select("t1")
	shell := &Shell{State: func() app.State { return st }, Actions: &fakeActions{}}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	if tt.HasText("Run with Agent") || tt.HasText("New task") {
		t.Fatal("read-only board must not offer writes")
	}
	if !tt.HasText("Read-only") {
		t.Fatalf("read-only hint missing: %v", tt.Texts())
	}
}

func TestBoardDragMovesCardBeforeTarget(t *testing.T) {
	st := readyState()
	actions := &fakeActions{}
	shell := &Shell{State: func() app.State { return st }, Actions: actions}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()

	from, ok := tt.Find("Old work")
	if !ok {
		t.Skip("card text not found")
	}
	to, ok := tt.Find("Fix login")
	if !ok {
		t.Skip("target card not found")
	}
	tt.Press(from.X+from.W/2, from.Y+from.H/2)
	tt.Move(to.X+to.W/2, to.Y+to.H/2)
	tt.Release(to.X+to.W/2, to.Y+to.H/2)
	tt.Frame()

	if actions.moveTask != "t3" || actions.moveTarget != "c1" || actions.moveBefore != "t1" {
		t.Fatalf("drag = task=%q target=%q before=%q", actions.moveTask, actions.moveTarget, actions.moveBefore)
	}
}

func TestApprovalTaskJumpSwitchesToBoard(t *testing.T) {
	st := readyState()
	st.Tab = app.TabApprovals
	actions := &fakeActions{}
	shell := &Shell{State: func() app.State { return st }, Actions: actions}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	if err := tt.Click("· Task Fix login"); err != nil {
		t.Fatalf("click task jump: %v", err)
	}
	if actions.selected != "t1" {
		t.Fatalf("selected task = %q", actions.selected)
	}
	if actions.tab != app.TabBoard {
		t.Fatalf("tab = %q, want board", actions.tab)
	}
}

func TestStartOverrideDialogHasTitleAndBody(t *testing.T) {
	st := readyState()
	st.Board.Dialog = &app.BoardDialog{
		Kind: app.DialogStartOverride, TaskID: "t1", TaskTitle: "Fix login",
		OverrideToken: "tok", OverrideNote: "known risk",
	}
	shell := &Shell{State: func() app.State { return st }, Actions: &fakeActions{}}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	for _, want := range []string{"Unfinished dependencies", "Fix login", "known risk", "Ignore dependencies and start"} {
		if !tt.HasText(want) {
			t.Errorf("override dialog missing %q: %v", want, tt.Texts())
		}
	}
}

func TestTruncateIsUTF8Safe(t *testing.T) {
	got := truncate("你好世界", 2)
	if got != "你好…" {
		t.Fatalf("truncate = %q", got)
	}
	if truncate("abc", 10) != "abc" {
		t.Fatal("short strings must pass through")
	}
}

func TestHubSetupViewRendersWithoutExiting(t *testing.T) {
	st := app.State{Phase: app.PhaseSetup}
	actions := &fakeActions{}
	shell := &Shell{State: func() app.State { return st }, Actions: actions}
	tt := ui.NewTester(shell.View, 1200, 800)
	tt.Frame()
	for _, want := range []string{"Configure Hub URL", "Hub URL", "Save and continue"} {
		if !tt.HasText(want) {
			t.Errorf("setup view missing %q: %v", want, tt.Texts())
		}
	}
	if err := tt.Click("Save and continue"); err != nil {
		t.Fatalf("click save: %v", err)
	}
}

func settingsState() app.State {
	st := readyState()
	st.Tab = app.TabSettings
	st.Theme = "system"
	st.LocalePreference = i18n.En
	st.Locale = i18n.En
	st.HubURL = "https://hub.example.com"
	st.BuildVersion = "v1.2.3"
	st.Account = app.Account{
		Email:       "ada@example.com",
		DisplayName: "Ada Lovelace",
		Memberships: []app.Membership{{WorkspaceID: "ws-1", Role: "owner"}},
	}
	st.Passkeys = app.PasskeysState{Items: []app.Passkey{{
		ID: "pk-1", Label: "Laptop", CreatedAt: time.Unix(1700000000, 0),
	}}}
	st.NotificationsEnabled = true
	return st
}

func TestSettingsRendersRealSections(t *testing.T) {
	st := settingsState()
	shell := &Shell{State: func() app.State { return st }, Actions: &fakeActions{}}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	for _, want := range []string{
		"Language", "Appearance", "Account", "ada@example.com", "Ada Lovelace",
		"Role", "Owner", "Hub", "https://hub.example.com", "v1.2.3",
		"Local node mode", "Single session",
		"Notifications", "Passkeys", "Laptop", "Diagnostics",
	} {
		if !tt.HasText(want) {
			t.Errorf("settings missing %q; texts=%v", want, tt.Texts())
		}
	}
}

func TestSettingsActions(t *testing.T) {
	st := settingsState()
	actions := &fakeActions{}
	shell := &Shell{State: func() app.State { return st }, Actions: actions}
	// The settings page scrolls in real windows; a tall tester keeps every
	// section clickable in one frame.
	tt := ui.NewTester(shell.View, 1600, 1800)
	tt.Frame()
	if err := tt.Click("Dark"); err != nil {
		t.Fatalf("click dark: %v", err)
	}
	if actions.themePref != "dark" {
		t.Fatalf("theme preference = %q", actions.themePref)
	}
	if err := tt.Click("中文"); err != nil {
		t.Fatalf("click Chinese: %v", err)
	}
	if actions.localePref != i18n.ZhCN {
		t.Fatalf("locale preference = %q", actions.localePref)
	}
	if err := tt.Click("Remove"); err != nil {
		t.Fatalf("click remove passkey: %v", err)
	}
	if len(actions.deletedPasskey) != 1 || actions.deletedPasskey[0] != "pk-1" {
		t.Fatalf("deleted passkeys = %v", actions.deletedPasskey)
	}
	if err := tt.Click("Restart local node"); err != nil {
		t.Fatalf("click restart: %v", err)
	}
	if actions.nodeRestarts != 1 {
		t.Fatalf("node restarts = %d", actions.nodeRestarts)
	}
}

func TestSettingsNodeControlsAndRestartRequiredBanner(t *testing.T) {
	st := settingsState()
	st.Node = app.NodeState{
		Reachable:             true,
		State:                 "running",
		Daemon:                false,
		ConfiguredMode:        app.NodeModeDaemon,
		ConfiguredMaxSessions: 6,
		DesiredAutostart:      true,
		DesiredMode:           app.NodeModeDaemon,
		DesiredMaxSessions:    6,
		RestartRequired:       true,
		RestartReason:         app.RestartReasonExternal,
	}
	actions := &fakeActions{}
	shell := &Shell{State: func() app.State { return st }, Actions: actions}
	tt := ui.NewTester(shell.View, 1600, 1800)
	tt.Frame()
	for _, want := range []string{
		"Local node mode", "Resident daemon · max 6 sessions",
		"Running node", "Single session",
		"Restart required", "An externally started agent-node is running with different settings",
		"Will apply: Resident daemon · max 6 sessions",
		"Start agent-node automatically", "Daemon mode", "Max daemon sessions",
	} {
		if !tt.HasText(want) {
			t.Errorf("settings missing %q; texts=%v", want, tt.Texts())
		}
	}
	stepper, ok := tt.AccessByRole(ui.RoleStepper, "Max daemon sessions")
	if !ok {
		t.Fatalf("max sessions stepper not accessible: %v", accessibleNames(tt))
	}
	if stepper.Now != 6 || stepper.Min != 1 || stepper.Max != float64(app.MaxNodeSessions) {
		t.Fatalf("stepper = %+v, want range 1..64 now 6", stepper)
	}

	if err := tt.Click("Single session mode"); err != nil {
		t.Fatalf("click single mode: %v", err)
	}
	if len(actions.nodeSettings) != 1 || actions.nodeSettings[0].Mode != app.NodeModeSingle ||
		actions.nodeSettings[0].MaxSessions != 6 || !actions.nodeSettings[0].Autostart {
		t.Fatalf("mode change settings = %+v", actions.nodeSettings)
	}
	if err := tt.Click("Start agent-node automatically"); err != nil {
		t.Fatalf("click autostart toggle: %v", err)
	}
	if len(actions.nodeSettings) != 2 || actions.nodeSettings[1].Autostart {
		t.Fatalf("autostart toggle settings = %+v", actions.nodeSettings)
	}

	// The stepper changes max sessions through its accessible up arrow.
	stepper, _ = tt.AccessByRole(ui.RoleStepper, "Max daemon sessions")
	tt.ClickAt(stepper.Bounds.X+stepper.Bounds.W/2, stepper.Bounds.Y+stepper.Bounds.H/4)
	tt.Frame()
	if len(actions.nodeSettings) != 3 || actions.nodeSettings[2].MaxSessions != 7 {
		t.Fatalf("stepper settings = %+v, want max sessions 7", actions.nodeSettings)
	}
}

func TestSettingsChineseNodeLabels(t *testing.T) {
	t.Cleanup(func() { _ = i18n.SetLocale(i18n.En) })
	if err := i18n.SetLocale(i18n.ZhCN); err != nil {
		t.Fatal(err)
	}
	st := settingsState()
	st.Node = app.NodeState{
		Reachable: true, Daemon: true, MaxSessions: 4,
		DesiredMode: app.NodeModeDaemon, DesiredMaxSessions: 4,
		RestartRequired: true, RestartReason: app.RestartReasonExternal,
	}
	shell := &Shell{State: func() app.State { return st }, Actions: &fakeActions{}}
	tt := ui.NewTester(shell.View, 1600, 1800)
	tt.Frame()
	for _, want := range []string{
		"本地节点模式", "常驻守护进程 · 最多 4 个会话", "当前运行节点",
		"需要重启", "自动启动 agent-node", "守护进程模式", "守护进程最大会话数",
	} {
		if !tt.HasText(want) {
			t.Errorf("Chinese settings missing %q; texts=%v", want, tt.Texts())
		}
	}
}

func sessionsState() app.State {
	st := readyState()
	st.Tab = app.TabSessions
	st.Sessions = app.SessionsState{
		Items: []hubclient.SessionSummary{
			{ID: "s1", Title: "Launch checklist", Status: "ACTIVE", DeviceID: "device-abcdef123456", UpdatedAt: time.Unix(1700000000, 0), SpentUSD: "1.250000", MaxBudgetUSD: "5.000000", MessageCount: 4},
			{ID: "s2", Title: "Review pass", Status: "WAITING_APPROVAL", UpdatedAt: time.Unix(1700000060, 0)},
		},
		Total:    2,
		Filter:   hubclient.SessionFilterAll,
		PageSize: 25,
		Source:   app.SourceLive,
	}
	return st
}

func TestSessionsBrowserRendersAndOpensTranscript(t *testing.T) {
	st := sessionsState()
	actions := &fakeActions{}
	shell := &Shell{State: func() app.State { return st }, Actions: actions}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	for _, want := range []string{"Session history", "Launch checklist", "Review pass", "Waiting for approval", "spent $1.250000 / max $5.000000"} {
		if !tt.HasText(want) {
			t.Errorf("sessions browser missing %q; texts=%v", want, tt.Texts())
		}
	}
	if err := tt.Click("Launch checklist"); err != nil {
		t.Fatalf("open session: %v", err)
	}
	if actions.sessionID != "s1" {
		t.Fatalf("opened session = %q", actions.sessionID)
	}
	if err := tt.Click("Waiting"); err != nil {
		t.Fatalf("filter waiting: %v", err)
	}
	if actions.sessionFilter != hubclient.SessionFilterWaiting {
		t.Fatalf("filter = %q", actions.sessionFilter)
	}
}

func TestSessionsBrowserTranscriptAndStates(t *testing.T) {
	st := sessionsState()
	st.Session = app.SessionState{SessionID: "s1", LastEventID: "3:c", Source: app.SourceLive}
	shell := &Shell{State: func() app.State { return st }, Actions: &fakeActions{}}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	if !tt.HasText("Session s1") || !tt.HasText("Session history") {
		t.Fatalf("transcript + list missing: %v", tt.Texts())
	}

	st.Sessions = app.SessionsState{Filter: hubclient.SessionFilterAll}
	tt.Frame()
	if !tt.HasText("No sessions yet") {
		t.Fatalf("empty state missing: %v", tt.Texts())
	}

	st.Sessions = app.SessionsState{Filter: hubclient.SessionFilterFailed, Err: "boom"}
	tt.Frame()
	if !tt.HasText("boom") || !tt.HasText("No sessions match this filter") {
		t.Fatalf("error/filtered empty state missing: %v", tt.Texts())
	}
}

func TestCommandPaletteNavigates(t *testing.T) {
	st := readyState()
	actions := &fakeActions{}
	shell := &Shell{State: func() app.State { return st }, Actions: actions}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()
	tt.Key(ui.Cmd, ui.KeyK)
	tt.Frame()
	if !tt.HasText("Go to Settings") || !tt.HasText("Switch workspace: Main Space") {
		t.Fatalf("palette items missing: %v", tt.Texts())
	}
	if err := tt.Click("Go to Settings"); err != nil {
		t.Fatalf("click palette item: %v", err)
	}
	if actions.tab != app.TabSettings {
		t.Fatalf("tab = %q, want settings", actions.tab)
	}
}

// TestLocaleSwitchChangesLabels proves a representative label follows the
// active locale without changing view code or state.
func TestLocaleSwitchChangesLabels(t *testing.T) {
	st := app.State{Phase: app.PhaseLoggedOut}
	shell := &Shell{State: func() app.State { return st }, Actions: &fakeActions{}}
	tt := ui.NewTester(shell.View, 1200, 800)
	tt.Frame()
	if !tt.HasText("Sign in to Hub") {
		t.Fatalf("English login title missing: %v", tt.Texts())
	}
	t.Cleanup(func() { _ = i18n.SetLocale(i18n.En) })
	if err := i18n.SetLocale(i18n.ZhCN); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.HasText("登录到 Hub") || tt.HasText("Sign in to Hub") {
		t.Fatalf("Chinese login title not rendered after switch: %v", tt.Texts())
	}
	if err := i18n.SetLocale(i18n.En); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.HasText("Sign in to Hub") {
		t.Fatalf("English title not restored: %v", tt.Texts())
	}
}

// TestAdminSectionsRender proves the usage, memory and A2A sections
// render real projection fields (and only those) for an admin.
func TestAdminSectionsRender(t *testing.T) {
	st := readyState()
	st.Tab = app.TabAdmin
	st.Account = app.Account{ID: "u-1", SystemRole: "owner",
		Memberships: []app.Membership{{WorkspaceID: "ws-1", Role: "owner"}}}
	st.Admin = app.NewAdminState()
	st.Admin.Enabled = true
	st.Admin.UsageSummary = hubclient.UsageSummary{
		TotalSpentUSD: "2.500000", BudgetUSD: "10.000000", Utilization: 0.25,
		SessionCount: 1, MessageCount: 2, DelegationSpentUSD: "0.300000",
		Series: []hubclient.UsageSeriesPoint{{Key: "e2e-model", SpentUSD: "2.000000", InputTokens: 110, OutputTokens: 55, SessionCount: 1}},
	}
	st.Admin.UsageRecords = []hubclient.UsageRecord{{
		Kind:    hubclient.UsageKindMessage,
		Message: &hubclient.MessageUsageRecord{ID: "msg-1", Status: "completed", CostUSD: "1.250000"},
	}}
	st.Admin.Memories = []hubclient.Memory{{
		ID: "mem-1", WorkspaceID: "ws-1", MemoryType: "fact", Content: "deploy on friday",
		Importance: 5, Confidence: 0.6, TrustLevel: "unverified",
	}}
	st.Admin.Delegations = []hubclient.Delegation{{
		ID: "del-1", ParentSessionID: "s-parent", ChildSessionID: "s-child",
		Status: "completed", BudgetLimitUSD: "2.000000", SpentUSD: "0.300000",
	}}
	shell := &Shell{State: func() app.State { return st }, Actions: &fakeActions{}}
	tt := ui.NewTester(shell.View, 1600, 1200)

	st.Admin.Section = app.AdminSectionUsage
	tt.Frame()
	for _, want := range []string{"Usage & cost", "2.500000", "10.000000", "2.000000", "110 / 55", "msg-1"} {
		if !tt.HasText(want) {
			t.Errorf("usage section missing %q; texts=%v", want, tt.Texts())
		}
	}

	st.Admin.Section = app.AdminSectionMemory
	tt.Frame()
	if !tt.HasText("deploy on friday") || !tt.HasText("Unverified") {
		t.Fatalf("memory section missing seeded content/trust; texts=%v", tt.Texts())
	}

	st.Admin.Section = app.AdminSectionA2A
	tt.Frame()
	if !tt.HasText("A2A delegations") || !tt.HasText("Completed") {
		t.Fatalf("A2A section missing seeded delegation; texts=%v", tt.Texts())
	}
	if _, ok := tt.AccessByRole(ui.RoleButton, "Open delegation del-1"); !ok {
		t.Fatalf("A2A detail control missing: %v", accessibleNames(tt))
	}
}

// TestAdminAuditSectionRender proves the audit feed renders both sources,
// actors, IDs, filters and a plain-text payload disclosure. Approval rows carry
// no payload toggle because the Hub never projects arguments or notes.
func TestAdminAuditSectionRender(t *testing.T) {
	taskEventID := "11111111-1111-1111-1111-111111111111"
	approvalID := "22222222-2222-2222-2222-222222222222"
	taskID := "55555555-5555-5555-5555-555555555555"
	st := readyState()
	st.Tab = app.TabAdmin
	st.Account = app.Account{ID: "u-1", SystemRole: "owner",
		Memberships: []app.Membership{{WorkspaceID: "ws-1", Role: "owner"}}}
	st.Admin = app.NewAdminState()
	st.Admin.Enabled = true
	st.Admin.AuditTotal = 2
	st.Admin.AuditEvents = []hubclient.AuditEvent{
		{
			ID: taskEventID, Source: hubclient.AuditSourceTask, EventType: "moved",
			ActorType: "user", ActorUserID: "33333333-3333-3333-3333-333333333333",
			ActorDeviceID: "44444444-4444-4444-4444-444444444444",
			TaskID:        taskID,
			SessionID:     "66666666-6666-6666-6666-666666666666",
			Summary:       `moved from "Todo" to "Doing"`,
			PayloadJSON:   `{"title":"<script>alert(1)</script>","api_key":"sk-test-secret","truncated":true}`,
			CreatedAt:     time.Unix(1_700_000_000, 0),
		},
		{
			ID: approvalID, Source: hubclient.AuditSourceApproval, EventType: "approval.approved",
			ActorType: "user", ActorUserID: "77777777-7777-7777-7777-777777777777",
			TaskID: taskID, SessionID: "66666666-6666-6666-6666-666666666666",
			ApprovalID: approvalID, Summary: "bash: reads environment variables",
			CreatedAt: time.Unix(1_700_000_060, 0),
		},
	}
	shell := &Shell{State: func() app.State { return st }, Actions: &fakeActions{}}
	tt := ui.NewTester(shell.View, 1600, 1200)
	st.Admin.Section = app.AdminSectionAudit
	tt.Frame()

	for _, want := range []string{
		"Audit events", "2 events", "moved", `moved from "Todo" to "Doing"`,
		"bash: reads environment variables", "Approval " + shortID(approvalID),
		"Task " + shortID(taskID), "Read-only",
	} {
		if !tt.HasText(want) {
			t.Errorf("audit section missing %q; texts=%v", want, tt.Texts())
		}
	}
	if _, ok := tt.AccessByRole(ui.RoleRadio, "Approval"); !ok {
		t.Errorf("audit source control missing: %v", accessibleNames(tt))
	}
	if _, ok := tt.AccessByRole(ui.RoleTextField, "Event type"); !ok {
		t.Fatalf("event type filter missing: %v", accessibleNames(tt))
	}
	for _, label := range []string{"Apply filters", "Reset filters"} {
		if _, ok := tt.AccessByRole(ui.RoleButton, label); !ok {
			t.Fatalf("audit button %q missing: %v", label, accessibleNames(tt))
		}
	}

	showLabel := i18n.T("admin.audit.payloadShow", shortID(taskEventID))
	if tt.HasText("sk-test-secret") {
		t.Fatalf("payload visible before opening; texts=%v", tt.Texts())
	}
	if _, ok := tt.AccessByRole(ui.RoleButton, showLabel); !ok {
		t.Fatalf("payload toggle missing: %v", accessibleNames(tt))
	}
	clickRole(t, tt, ui.RoleButton, showLabel)
	tt.Frame()
	if !tt.HasText("sk-test-secret") || !tt.HasText("<script>alert(1)</script>") {
		t.Fatalf("payload not rendered as plain text; texts=%v", tt.Texts())
	}
	if _, ok := tt.AccessByRole(ui.RoleButton, i18n.T("admin.audit.payloadShow", shortID(approvalID))); ok {
		t.Fatal("approval row must not offer a payload toggle")
	}
}

func TestAdminHistorySectionsRender(t *testing.T) {
	st := readyState()
	st.Tab = app.TabAdmin
	st.Account = app.Account{ID: "u-1", SystemRole: "owner",
		Memberships: []app.Membership{{WorkspaceID: "ws-1", Role: "owner"}}}
	st.Admin = app.NewAdminState()
	st.Admin.Enabled = true
	st.Admin.Notifications = []hubclient.NotificationDelivery{{
		ID: "del-1", ChannelID: "ch-1", ChannelType: "webhook", ChannelName: "e2e-notify",
		EventType: "notification.test", Status: hubclient.DeliveryStatusFailed,
		Attempt: 2, HTTPStatus: 503, ErrorCode: "upstream_unavailable",
		ErrorRedacted: "upstream returned 503", DurationMS: 42,
		RecipientHint: "webhook e2e-notify", CreatedAt: time.Unix(1_700_000_000, 0),
		FinishedAt: time.Unix(1_700_000_010, 0),
	}}
	st.Admin.NotificationTotal = 1
	st.Admin.UsageSummary = hubclient.UsageSummary{
		TotalSpentUSD: "1.750000", BudgetUSD: "10.000000", Source: hubclient.UsageSourceSnapshot,
	}
	st.Admin.UsageSnapshots = []hubclient.UsageSnapshot{{
		ID: "snap-1", PeriodKind: "budget_period",
		PeriodStart:   time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		PeriodEnd:     time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
		TotalSpentUSD: "1.750000", SettledMessageCostUSD: "1.500000",
		DelegationSpentUSD: "0.200000", SessionCount: 2, MessageCount: 3,
		GeneratedAt: time.Date(2026, 2, 1, 0, 1, 0, 0, time.UTC),
	}}
	st.Admin.UsageSnapshotTotal = 1
	st.Admin.Memories = []hubclient.Memory{{
		ID: "mem-1", WorkspaceID: "ws-1", MemoryType: "fact", Content: "deploy on friday",
		Importance: 5, Confidence: 0.6, TrustLevel: "unverified",
		EmbeddingStatus: "failed", EmbeddingErrorRedacted: "provider 503",
		EmbeddingAttemptedAt: time.Unix(1_700_000_000, 0), EmbeddingModelCode: "model-1",
	}}
	st.Admin.MemorySearchActive = true
	st.Admin.MemorySearchResults = []hubclient.ScoredMemory{{
		Memory: st.Admin.Memories[0], Score: 0.5,
	}}
	st.Admin.MemorySearchMode = hubclient.MemorySearchModeText
	st.Admin.MemorySearchDegraded = "query embedding unavailable: provider down"
	st.Admin.MemoryReembedResult = &hubclient.ReembedResult{Processed: 2, Ready: 1, Skipped: 1}
	st.Admin.AuditTotal = 1
	st.Admin.AuditEvents = []hubclient.AuditEvent{{
		ID: "evt-memory", Source: hubclient.AuditSourceMemory, EventType: "memory.deleted",
		ActorType: "user", ResourceType: "memory", ResourceID: "m-1",
		Summary: "memory.deleted", CreatedAt: time.Unix(1_700_000_000, 0),
	}}
	shell := &Shell{State: func() app.State { return st }, Actions: &fakeActions{}}
	tt := ui.NewTester(shell.View, 1600, 1200)

	st.Admin.Section = app.AdminSectionNotifications
	tt.Frame()
	for _, want := range []string{
		"Delivery history", "e2e-notify", "Failed", "attempt 2", "42 ms", "HTTP 503",
		"upstream_unavailable", "upstream returned 503", "webhook e2e-notify",
	} {
		if !tt.HasText(want) {
			t.Errorf("notification history missing %q; texts=%v", want, tt.Texts())
		}
	}
	for _, text := range tt.Texts() {
		if strings.Contains(text, "SECRET-ENDPOINT") || strings.Contains(text, "hooks.example.invalid") {
			t.Fatalf("channel config/endpoint rendered: %q", text)
		}
	}

	st.Admin.Section = app.AdminSectionUsage
	tt.Frame()
	for _, want := range []string{"Snapshot", "Usage snapshots", "1.750000", "1.500000", "0.200000"} {
		if !tt.HasText(want) {
			t.Errorf("usage snapshots missing %q; texts=%v", want, tt.Texts())
		}
	}
	if _, ok := tt.AccessByRole(ui.RoleButton, "View summary"); !ok {
		// The accessible label includes the period; match by prefix.
		found := false
		for _, name := range accessibleNames(tt) {
			if strings.HasPrefix(name, "View summary") {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("snapshot view control missing: %v", accessibleNames(tt))
		}
	}

	st.Admin.Section = app.AdminSectionMemory
	tt.Frame()
	for _, want := range []string{
		"failed", "provider 503", "Text search", "query embedding unavailable",
		"Processed 2", "model-1",
	} {
		if !tt.HasText(want) {
			t.Errorf("memory embedding surface missing %q; texts=%v", want, tt.Texts())
		}
	}
	if _, ok := tt.AccessByRole(ui.RoleButton, "Re-embed memories"); !ok {
		t.Fatalf("reembed control missing: %v", accessibleNames(tt))
	}

	st.Admin.Section = app.AdminSectionAudit
	tt.Frame()
	for _, want := range []string{"Notification", "Memory", "memory m-1", "memory.deleted"} {
		if !tt.HasText(want) {
			t.Errorf("audit source surface missing %q; texts=%v", want, tt.Texts())
		}
	}
}

func TestRailShowsHandoffPhasesAndRetry(t *testing.T) {
	st := readyState()
	st.Handoffs = []app.HandoffState{
		{SessionID: "s-q", Phase: app.HandoffPhaseQueued, Reason: "device_offline"},
		{SessionID: "s-run", Phase: app.HandoffPhaseRunning},
		{SessionID: "s-fail", Phase: app.HandoffPhaseFailed, Reason: "process_start_failed", Message: "permission denied", Retryable: true},
	}
	actions := &fakeActions{}
	shell := &Shell{State: func() app.State { return st }, Actions: actions}
	tt := ui.NewTester(shell.View, 1600, 1200)
	tt.Frame()
	for _, want := range []string{
		"Handoff s-q · Queued",
		"Device offline, waiting to reconnect",
		"Handoff s-run · Running",
		"Handoff s-fail · Failed",
		"Could not start agent-node: permission denied",
		"Retry handoff",
	} {
		if !tt.HasText(want) {
			t.Errorf("rail missing %q; texts=%v", want, tt.Texts())
		}
	}
	if err := tt.Click("Retry handoff"); err != nil {
		t.Fatalf("click retry handoff: %v", err)
	}
	if len(actions.handoffRetries) != 1 || actions.handoffRetries[0] != "s-fail" {
		t.Fatalf("handoff retries = %v", actions.handoffRetries)
	}
}
