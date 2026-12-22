package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/approvals"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/kanban"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/nodeclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/sessions"
	"github.com/devcxl/agent-mesh/internal/node/worktreerestore"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

// AuthAPI is the authentication surface the application needs.
type AuthAPI interface {
	Authenticated() bool
	LoginLocal(ctx context.Context, email, password string) (hubclient.Tokens, error)
	RefreshNow(ctx context.Context) (hubclient.Tokens, error)
	Logout(ctx context.Context) error
	ListWorkspaces(ctx context.Context) ([]hubclient.Workspace, error)
}

// BoardAPI reads the board over ConnectRPC.
type BoardAPI interface {
	FetchBoard(ctx context.Context, workspaceID string) (hubclient.BoardSnapshot, error)
}

// ApprovalsAPI reads the approval inbox.
type ApprovalsAPI interface {
	ListPendingApprovals(ctx context.Context, workspaceID string) ([]hubclient.Approval, error)
}

// ApprovalActionsAPI resolves approvals. It is separate from ApprovalsAPI so
// offline/test runs can leave decisions unconfigured (the inbox is then
// read-only).
type ApprovalActionsAPI interface {
	ResolveApproval(ctx context.Context, workspaceID, approvalID, decision, modifiedArgumentsJSON, decisionNote, idempotencyKey string) (hubclient.ResolveApprovalResult, error)
}

// CheckpointAPI lists and restores conversation/code checkpoints.
type CheckpointAPI interface {
	ListCheckpoints(ctx context.Context, workspaceID, sessionID, worktreeID string, includeSafety bool, pageSize int32, pageToken string) (hubclient.ListCheckpointsResult, error)
	PreflightRestoreCheckpoint(ctx context.Context, workspaceID, sessionID, checkpointID, worktreeID string, fencingToken int64) (hubclient.RestorePreflightResult, error)
	RestoreCheckpoint(ctx context.Context, workspaceID, sessionID, checkpointID string, fencingToken int64, createSafetySnapshot bool, idempotencyKey string) (hubclient.RestoreCheckpointResult, error)
	CreateCheckpoint(ctx context.Context, in hubclient.CreateCheckpointInput) (hubclient.Checkpoint, error)
}

// TaggingAPI is the tag review surface: suggestion inbox and
// vocabulary.
type TaggingAPI interface {
	ListTagSuggestions(ctx context.Context, workspaceID, taskID string) ([]hubclient.TagSuggestion, error)
	AcceptTagSuggestion(ctx context.Context, workspaceID, taskID, classifierRunID, tagID, proposedName, idempotencyKey string) (hubclient.SuggestionAcceptResult, error)
	DismissTagSuggestion(ctx context.Context, workspaceID, taskID, tagID, proposedName, classifierRunID, reason, idempotencyKey string) (hubclient.SuggestionDismissResult, error)
	ListTags(ctx context.Context, workspaceID string, includeArchived bool) ([]hubclient.Tag, error)
	UpsertTag(ctx context.Context, in hubclient.UpsertTagInput) (hubclient.UpsertTagResult, error)
	ArchiveTag(ctx context.Context, workspaceID, tagID string, archive bool, idempotencyKey string) (hubclient.Tag, error)
	AddTaskTag(ctx context.Context, workspaceID, taskID, tagID, idempotencyKey string) (hubclient.AddTaskTagResult, error)
	RemoveTaskTag(ctx context.Context, workspaceID, taskID, tagID, idempotencyKey string) (hubclient.RemoveTaskTagResult, error)
	GetTaggingPolicy(ctx context.Context, workspaceID string) (hubclient.TaggingPolicy, error)
	UpsertTaggingPolicy(ctx context.Context, in hubclient.TaggingPolicyInput) (hubclient.TaggingPolicyResult, error)
	ReclassifyTask(ctx context.Context, workspaceID, taskID string, force bool, idempotencyKey string) (hubclient.ReclassifyResult, error)
}

// TaskGraphAPI is the dependency/subtask/review surface.
type TaskGraphAPI interface {
	GetTaskGraph(ctx context.Context, workspaceID, taskID string) (hubclient.TaskGraph, error)
	AddTaskDependencies(ctx context.Context, workspaceID, taskID string, dependsOn []string, idempotencyKey string) (hubclient.TaskGraph, []string, []string, error)
	RemoveTaskDependency(ctx context.Context, workspaceID, taskID, dependsOnTaskID, idempotencyKey string) (hubclient.TaskGraph, error)
	DecomposeTask(ctx context.Context, in hubclient.DecomposeInput) (hubclient.TaskGraph, []hubclient.TaskRef, error)
	RejectReview(ctx context.Context, workspaceID, taskID, note, idempotencyKey string) (hubclient.RejectReviewResult, error)
	ResubmitReview(ctx context.Context, workspaceID, taskID, idempotencyKey string) (hubclient.BoardTask, error)
}

// SessionsAPI lists workspace sessions for the browser and live mesh rail.
type SessionsAPI interface {
	ListSessions(ctx context.Context, workspaceID string, filter hubclient.SessionFilter) (hubclient.SessionPage, error)
}

// AccountAPI reads the signed-in user's profile for the settings screen.
type AccountAPI interface {
	GetMe(ctx context.Context) (hubclient.UserProfile, error)
}

// AdminAPI is the admin console surface: read rosters, devices
// and agents, plus the workspace/member/device/enrollment mutations the Hub
// authorizes server-side.
type AdminAPI interface {
	ListAdminWorkspaces(ctx context.Context) ([]hubclient.Workspace, error)
	ListWorkspaceMembers(ctx context.Context, workspaceID, query string, limit, offset int32) (hubclient.WorkspaceMemberPage, error)
	ListUsers(ctx context.Context, query string, limit, offset int32) (hubclient.SystemUserPage, error)
	ListDevices(ctx context.Context, in hubclient.ListDevicesInput) (hubclient.DevicePage, error)
	ListAgents(ctx context.Context, in hubclient.ListAgentsInput) (hubclient.AgentPage, error)
	GetAgent(ctx context.Context, workspaceID, agentID string) (hubclient.AgentDetail, error)
	CreateAgent(ctx context.Context, workspaceID string, in hubclient.CreateAgentInput) (hubclient.AgentDetail, error)
	UpdateAgent(ctx context.Context, workspaceID, agentID string, in hubclient.UpdateAgentInput) (hubclient.AgentDetail, error)
	DeleteAgent(ctx context.Context, workspaceID, agentID string) (bool, error)
	ListBuiltinCatalog(ctx context.Context, workspaceID string) ([]hubclient.BuiltinTool, error)
	CreateWorkspace(ctx context.Context, in hubclient.CreateWorkspaceInput) (hubclient.Workspace, error)
	UpdateWorkspace(ctx context.Context, in hubclient.UpdateWorkspaceInput) (hubclient.Workspace, error)
	ArchiveWorkspace(ctx context.Context, workspaceID string, archive bool, idempotencyKey string) (hubclient.Workspace, error)
	AddWorkspaceMember(ctx context.Context, workspaceID, userID, email, role, idempotencyKey string) (hubclient.WorkspaceMember, error)
	RemoveWorkspaceMember(ctx context.Context, workspaceID, userID, email, idempotencyKey string) (bool, error)
	GrantDeviceWorkspace(ctx context.Context, workspaceID, deviceID, accessMode, idempotencyKey string) (hubclient.DeviceWorkspaceGrant, error)
	RemoveDeviceWorkspace(ctx context.Context, workspaceID, deviceID, idempotencyKey string) (bool, error)
	CreateEnrollmentToken(ctx context.Context, in hubclient.EnrollmentTokenInput) (hubclient.EnrollmentToken, error)
	RevokeDevice(ctx context.Context, deviceID, reason, idempotencyKey string) (bool, error)

	// Catalog, vault and notification administration.
	ListModelProviders(ctx context.Context, workspaceID string, enabledOnly bool) ([]hubclient.ModelProvider, error)
	UpsertModelProvider(ctx context.Context, workspaceID string, in hubclient.UpsertModelProviderInput) (hubclient.ModelProvider, error)
	DeleteModelProvider(ctx context.Context, workspaceID, providerID, idempotencyKey string) (bool, error)
	ListModels(ctx context.Context, workspaceID, providerID string, enabledOnly bool) ([]hubclient.Model, error)
	UpsertModel(ctx context.Context, workspaceID string, in hubclient.UpsertModelInput) (hubclient.Model, error)
	DeleteModel(ctx context.Context, workspaceID, modelID, idempotencyKey string) (bool, error)
	ListSecretsMetadata(ctx context.Context, workspaceID string) ([]hubclient.SecretMetadata, error)
	CreateSecret(ctx context.Context, workspaceID string, in hubclient.CreateSecretInput) (hubclient.SecretMetadata, error)
	DeleteSecret(ctx context.Context, workspaceID, secretID, idempotencyKey string) (bool, error)
	ListNotificationChannels(ctx context.Context, workspaceID string) ([]hubclient.NotificationChannel, error)
	CreateNotificationChannel(ctx context.Context, workspaceID string, in hubclient.CreateNotificationChannelInput) (hubclient.NotificationChannel, error)
	DeleteNotificationChannel(ctx context.Context, workspaceID, channelID, idempotencyKey string) (bool, error)
	TestNotificationChannel(ctx context.Context, workspaceID, channelID, title, body string) (hubclient.NotificationTestResult, error)

	// Usage, memory and accounting reads. Reads are open
	// to workspace members; memory mutations are workspace owner/admin or
	// system owner/admin, enforced by the Hub.
	GetUsageSummary(ctx context.Context, in hubclient.UsageSummaryInput) (hubclient.UsageSummary, error)
	ListUsageRecords(ctx context.Context, in hubclient.ListUsageRecordsInput) (hubclient.UsageRecordPage, error)
	ListUsageSnapshots(ctx context.Context, in hubclient.ListUsageSnapshotsInput) (hubclient.UsageSnapshotPage, error)
	ListMemories(ctx context.Context, in hubclient.ListMemoriesInput) (hubclient.MemoryPage, error)
	SearchMemories(ctx context.Context, in hubclient.SearchMemoriesInput) (hubclient.MemorySearchResult, error)
	ReembedMemories(ctx context.Context, workspaceID string, limit int32) (hubclient.ReembedResult, error)
	DeleteMemory(ctx context.Context, workspaceID, memoryID, idempotencyKey string) (bool, error)
	VerifyMemory(ctx context.Context, workspaceID, memoryID, trustLevel, idempotencyKey string) (hubclient.Memory, error)

	// ListAuditEvents reads the read-only audit feed.
	// Membership is required by the Hub; approval arguments and decision notes
	// are never part of the projection.
	ListAuditEvents(ctx context.Context, in hubclient.ListAuditEventsInput) (hubclient.AuditEventPage, error)

	// ListNotificationDeliveries reads the durable delivery attempt history.
	// It never returns channel config, endpoints or secrets.
	ListNotificationDeliveries(ctx context.Context, in hubclient.ListNotificationDeliveriesInput) (hubclient.NotificationDeliveryPage, error)
}

// DelegationAPI is the read-only A2A monitor surface.
// It never issues tickets or mutates a delegation.
type DelegationAPI interface {
	ListDelegations(ctx context.Context, in hubclient.ListDelegationsInput) (hubclient.DelegationPage, error)
	GetDelegation(ctx context.Context, workspaceID, delegationID string) (hubclient.DelegationDetail, error)
}

// StreamAPI is the SSE surface: the workspace board and typed session streams.
type StreamAPI interface {
	StreamBoard(ctx context.Context, workspaceID, lastEventID string, cfg hubclient.StreamConfig, h hubclient.BoardHandlers) error
	StreamSession(ctx context.Context, sessionID, lastEventID string, cfg hubclient.StreamConfig, h hubclient.SessionHandlers) error
	StreamSessionEvents(ctx context.Context, sessionID, lastEventID string, cfg hubclient.StreamConfig, h hubclient.SessionEventHandlers) error
}

// NodeAPI probes the local agent-node.
type NodeAPI interface {
	Health(ctx context.Context) (nodeclient.Health, error)
	Status(ctx context.Context) (nodeclient.Status, error)
}

// WorktreeLister resolves worktrees registered for the local device so the
// single-session handoff can launch agent-node with the registered local_path.
type WorktreeLister interface {
	ListWorktrees(ctx context.Context, workspaceID, deviceID string) ([]hubclient.Worktree, error)
	DeviceID() string
}

// NodeRestoreAPI is the node-local worktree restore surface. It is separate
// from NodeAPI so test/offline apps that only supervise status keep compiling;
// production passes the same *nodeclient.Client for both.
type NodeRestoreAPI interface {
	RestoreWorktree(ctx context.Context, req worktreerestore.Request) (worktreerestore.Result, error)
	CompleteWorktreeRestore(ctx context.Context, idempotencyKey string) (worktreerestore.Result, error)
	WorktreeRestoreStatus(ctx context.Context, idempotencyKey string) (worktreerestore.Result, error)
}

// FilesAPI is the StorageService surface the Files view and attachment
// metadata need. Object transfer methods use presigned URLs and are separate
// from the Connect client so no Hub credentials leak to a storage host.
type FilesAPI interface {
	ListAttachments(ctx context.Context, in hubclient.ListAttachmentsInput) (hubclient.AttachmentPage, error)
	GetStorageUsage(ctx context.Context, workspaceID string) (hubclient.StorageUsage, error)
	CreateUploadURL(ctx context.Context, in hubclient.CreateUploadInput) (hubclient.UploadTicket, error)
	PutObject(ctx context.Context, rawURL string, headers map[string]string, data []byte) error
	ConfirmUpload(ctx context.Context, workspaceID, attachmentID, idempotencyKey string) (hubclient.Attachment, error)
	UploadAttachment(ctx context.Context, in hubclient.AttachmentUploadInput) (hubclient.Attachment, error)
	CreateDownloadURL(ctx context.Context, workspaceID, attachmentID string) (hubclient.DownloadTicket, error)
	GetObject(ctx context.Context, rawURL string, limit int64) ([]byte, error)
	DeleteAttachment(ctx context.Context, workspaceID, attachmentID, idempotencyKey string) (hubclient.DeleteAttachmentResult, error)
}

// SessionComposerAPI appends user follow-ups to idle sessions and closes them
// terminally. It is separate from SessionsAPI so a test or offline app can
// leave follow-ups disabled (the composer then renders read-only).
type SessionComposerAPI interface {
	AppendUserMessage(ctx context.Context, in hubclient.AppendUserMessageInput) (hubclient.AppendUserMessageResult, error)
	CloseSession(ctx context.Context, in hubclient.CloseSessionInput) (hubclient.CloseSessionResult, error)
}

// SessionHistoryAPI pages a session's persisted messages for the transcript.
type SessionHistoryAPI interface {
	ListMessages(ctx context.Context, in hubclient.ListMessagesInput) (hubclient.MessagePage, error)
}

// FileDialogs is the native file picker/save seam. Platform code implements it
// with MyGo dialogs; tests inject a fake so no window is required.
type FileDialogs interface {
	// PickUploadFile returns the chosen path, or "" when the user cancels.
	PickUploadFile() (string, error)
	// SaveAttachment asks where to write data and writes it there, returning
	// the destination path. It returns "" when the user cancels.
	SaveAttachment(suggestedName string, data []byte) (string, error)
}

// CacheAPI is the offline snapshot store.
type CacheAPI interface {
	SaveBoard(ctx context.Context, snap hubclient.BoardSnapshot) error
	LoadBoard(ctx context.Context, workspaceID string) (hubclient.BoardSnapshot, error)
	ListWorkspaceIDs(ctx context.Context) ([]string, error)
	SaveApprovals(ctx context.Context, workspaceID string, items []hubclient.Approval) error
	LoadApprovals(ctx context.Context, workspaceID string) ([]hubclient.Approval, error)
	SaveSessionCursor(ctx context.Context, sessionID, lastEventID string) error
	LoadSessionCursor(ctx context.Context, sessionID string) (string, error)
	Clear(ctx context.Context) error
}

// Options wires the application to its services. Only Auth is required;
// tests may leave the rest nil.
type Options struct {
	// HubURL is the configured control-plane origin.
	HubURL string
	// NeedsHubSetup starts the app in PhaseSetup so the login screen can
	// collect and persist a Hub URL instead of the process exiting before the
	// window appears.
	NeedsHubSetup   bool
	Auth            AuthAPI
	Board           BoardAPI
	BoardActions    BoardActionsAPI
	Approvals       ApprovalsAPI
	ApprovalActions ApprovalActionsAPI
	Checkpoints     CheckpointAPI
	Tagging         TaggingAPI
	TaskGraph       TaskGraphAPI
	Sessions        SessionsAPI
	Account         AccountAPI
	// Passkeys lists and removes WebAuthn credentials. Registration itself lives
	// in the Web client. Tests leave it nil to render the feature unavailable.
	Passkeys       *hubclient.Client
	Admin          AdminAPI
	Delegations    DelegationAPI
	Streams        StreamAPI
	Files          FilesAPI
	SessionHistory SessionHistoryAPI
	Composer       SessionComposerAPI
	Dialogs        FileDialogs
	Node           NodeAPI
	NodeRestore    NodeRestoreAPI
	// NodeRunner/NodeLaunch enable optional agent-node autostart. Both are
	// inert unless NodeLaunch.Enabled is set explicitly.
	NodeRunner NodeRunner
	NodeLaunch NodeLaunchConfig
	// NodeEndpointForMode resolves the local socket/token endpoint for the
	// active launch mode. It lets a live single<->daemon switch follow the
	// node's mode-scoped default socket/token paths.
	NodeEndpointForMode func(mode string) (socketPath, tokenFile string)
	// NodeEndpointForWorktree resolves the worktree-scoped local socket/token
	// a single-session handoff process derives from its node config.
	NodeEndpointForWorktree func(worktreeID string) (socketPath, tokenFile string)
	// Worktrees reads Hub-registered worktrees and the local device UUID.
	Worktrees WorktreeLister
	// NodeConfigPath and NodeConfigSource record any discovered node.json
	// (empty when the node has not been enrolled yet).
	NodeConfigPath   string
	NodeConfigSource string
	// SaveNodeSettings persists a validated/requested settings intent before
	// the app applies it. Nil keeps settings in memory (tests).
	SaveNodeSettings   func(NodeSettings) error
	Cache              CacheAPI
	Notify             func()
	Notifier           func(title, body string)
	OnPendingApprovals func(n int)
	Now                func() time.Time
	PollInterval       time.Duration
	Logger             *slog.Logger

	// Appearance and locale preferences loaded from disk ("system" default).
	Theme            string
	LocalePreference string
	// BuildVersion is shown in Settings; main injects the release version.
	BuildVersion string
	// NotificationsEnabled defaults to true when nil.
	NotificationsEnabled *bool
}

// App owns the window-independent application state and the background
// supervisor/stream goroutines.
type App struct {
	auth                    AuthAPI
	board                   BoardAPI
	boardActions            BoardActionsAPI
	approvals               ApprovalsAPI
	approvalActions         ApprovalActionsAPI
	checkpoints             CheckpointAPI
	tagging                 TaggingAPI
	taskGraph               TaskGraphAPI
	streams                 StreamAPI
	node                    NodeAPI
	nodeRestore             NodeRestoreAPI
	nodeRunner              NodeRunner
	nodeLaunch              NodeLaunchConfig
	nodeDesired             NodeSettings
	nodeEndpointForMode     func(mode string) (socketPath, tokenFile string)
	nodeEndpointForWorktree func(worktreeID string) (socketPath, tokenFile string)
	worktrees               WorktreeLister
	handoffMu               sync.Mutex
	handoffs                map[string]*handoffRecord
	saveNodeSettings        func(NodeSettings) error
	nodeWakeCh              chan struct{}
	nodeSettingsMu          sync.Mutex
	nodeExitCh              chan nodeExit
	nodeExitWait            chan struct{}
	nodeRun                 nodeRunState
	cache                   CacheAPI
	sessionLister           SessionsAPI
	account                 AccountAPI
	passkeys                *hubclient.Client
	admin                   AdminAPI
	delegations             DelegationAPI
	files                   FilesAPI
	sessionHistory          SessionHistoryAPI
	composer                SessionComposerAPI
	dialogs                 FileDialogs
	notify                  func()
	notifier                func(title, body string)
	onPendingApprovals      func(n int)
	now                     func() time.Time
	pollInterval            time.Duration
	logger                  *slog.Logger

	mu              sync.Mutex
	state           State
	pendingLinks    []string
	pendingApproval string
	session         *sessions.Store
	inbox           *approvals.State
	boardCancel     context.CancelFunc
	sessionCancel   context.CancelFunc
	rootCtx         context.Context
	rootCancel      context.CancelFunc
	started         bool
	// graphSync debounces dependency/review deltas into one TaskGraph reload;
	// depsCursor drops replayed dependency events.
	graphSync  *graphSyncDebouncer
	depsCursor protocol.Cursor
	// workspaceEpoch increases on every workspace switch. Async responses
	// captured under an older epoch are dropped so a slow first workspace
	// cannot overwrite the newly selected one.
	workspaceEpoch uint64
	// sessionsEpoch increases on every filter/page change so a slow page
	// cannot overwrite a newer one.
	sessionsEpoch uint64
	// filesEpoch orders attachment list refreshes so a stale response cannot
	// resurrect a row deleted after the request started.
	filesEpoch uint64
	// adminEpoch orders admin refreshes so a slow workspace's roster cannot
	// overwrite a newer selection.
	adminEpoch uint64
	// composerEpoch orders follow-up sends/closes so a stale reply from a
	// previous session (or a superseded attempt) cannot mutate the composer.
	composerEpoch uint64
	// sessionEpoch is the transcript view/branch epoch. Focus changes,
	// workspace switches and checkpoint reloads bump it; async pages,
	// attachment refreshes and stream events captured under an older epoch are
	// dropped so they cannot contaminate the restored branch.
	sessionEpoch uint64
	// sessionStreamSeq identifies the current session stream subscription. A
	// superseded stream (explicit reconnect, restore) must not deliver events,
	// cursors or snapshots even within the same view epoch.
	sessionStreamSeq uint64
	// checkpointRestores tracks app-initiated restores and the restore heads a
	// snapshot reload already covered. It makes the initiator's explicit reload
	// idempotent with a peer checkpoint_restored event.
	checkpointRestores map[string]*checkpointRestoreState
	// restoreLocks maps session/worktree resource keys to the idempotency key
	// of the single outstanding restore that owns them through completion or
	// reconciliation. New restores for the same resource are rejected.
	restoreLocks map[string]string
	// restoreStatuses keeps the latest restore status per session so a
	// background completion is preserved even after the user focuses another
	// session.
	restoreStatuses map[string]*CheckpointRestoreStatus
	// tagSeq/tagOps order concurrent manual tag mutations per task+tag so a
	// slow add reply cannot resurrect a tag the user already removed.
	tagSeq uint64
	tagOps map[string]uint64
}

// checkpointRestoreState is the idempotency bookkeeping for one session's
// checkpoint restore. It is guarded by App.mu.
type checkpointRestoreState struct {
	// pending is set while the app's own RestoreCheckpoint RPC is in flight;
	// checkpoint_restored events are absorbed by the explicit reload instead
	// of starting a second stream.
	pending bool
	// pendingKey scopes the pending marker to the operation that set it so a
	// failed/early-exit operation clears only its own bookkeeping.
	pendingKey string
	// eventID/head identify the last checkpoint_restored delivery a reload
	// already covered, so replayed or post-RPC duplicates do not reload again.
	eventID string
	head    string
}

// nodeRunState is the supervisor's bookkeeping for the child it owns. It is
// guarded by App.mu.
type nodeRunState struct {
	proc           NodeProcess
	starting       bool
	attempts       int
	nextRetry      time.Time
	startedAt      time.Time
	healthySince   time.Time
	gaveUp         bool
	authFailed     bool
	restarting     bool
	stopping       bool
	restartPending bool
	restartFailed  bool
	launch         NodeLaunchConfig
	phase          string
	lastError      string
}

// New builds an application. Call Start before using the async helpers.
func New(opts Options) *App {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	interval := opts.PollInterval
	if interval <= 0 {
		interval = 5 * time.Second
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	phase := PhaseLoggedOut
	if opts.NeedsHubSetup {
		phase = PhaseSetup
	}
	launch := opts.NodeLaunch.normalized()
	desired := NodeSettingsFromLaunch(launch)
	app := &App{
		auth:                    opts.Auth,
		board:                   opts.Board,
		boardActions:            opts.BoardActions,
		approvals:               opts.Approvals,
		approvalActions:         opts.ApprovalActions,
		checkpoints:             opts.Checkpoints,
		tagging:                 opts.Tagging,
		taskGraph:               opts.TaskGraph,
		streams:                 opts.Streams,
		sessionLister:           opts.Sessions,
		account:                 opts.Account,
		passkeys:                opts.Passkeys,
		admin:                   opts.Admin,
		delegations:             opts.Delegations,
		files:                   opts.Files,
		sessionHistory:          opts.SessionHistory,
		composer:                opts.Composer,
		dialogs:                 opts.Dialogs,
		node:                    opts.Node,
		nodeRestore:             opts.NodeRestore,
		nodeRunner:              opts.NodeRunner,
		nodeLaunch:              launch,
		nodeDesired:             desired,
		nodeEndpointForMode:     opts.NodeEndpointForMode,
		nodeEndpointForWorktree: opts.NodeEndpointForWorktree,
		worktrees:               opts.Worktrees,
		handoffs:                make(map[string]*handoffRecord),
		saveNodeSettings:        opts.SaveNodeSettings,
		nodeWakeCh:              make(chan struct{}, 1),
		nodeExitCh:              make(chan nodeExit, 1),
		cache:                   opts.Cache,
		notify:                  opts.Notify,
		notifier:                opts.Notifier,
		onPendingApprovals:      opts.OnPendingApprovals,
		now:                     now,
		pollInterval:            interval,
		logger:                  logger,
		session:                 &sessions.Store{},
		inbox:                   &approvals.State{},
		state: State{
			Phase:                phase,
			Locale:               i18n.Current(),
			LocalePreference:     normalizeLocalePreference(opts.LocalePreference),
			Theme:                normalizeAppearance(opts.Theme),
			HubURL:               strings.TrimSpace(opts.HubURL),
			BuildVersion:         opts.BuildVersion,
			NotificationsEnabled: opts.NotificationsEnabled == nil || *opts.NotificationsEnabled,
			Tab:                  TabBoard,
			Board:                BoardState{Source: SourceNone, Kanban: kanban.New()},
			Sessions:             SessionsState{Filter: hubclient.SessionFilterAll, PageSize: defaultSessionPageSize, Source: SourceNone},
			Approvals: ApprovalsState{
				Source: SourceNone,
			},
			Tags:    TagsState{Source: SourceNone},
			Session: SessionState{Source: SourceNone, FollowEnd: true},
			Files:   FilesState{Filter: FileFilterAll, Source: SourceNone},
			Node: NodeState{
				AutostartEnabled:      launch.Enabled,
				DaemonConfigured:      launch.Mode == NodeModeDaemon,
				MaxSessions:           daemonMaxFor(launch),
				ConfiguredMode:        launch.Mode,
				ConfiguredMaxSessions: daemonMaxFor(launch),
				DesiredAutostart:      desired.Autostart,
				DesiredMode:           desired.Mode,
				DesiredMaxSessions:    desired.MaxSessions,
				ConfigPath:            strings.TrimSpace(opts.NodeConfigPath),
				ConfigSource:          strings.TrimSpace(opts.NodeConfigSource),
			},
		},
	}
	app.graphSync = newGraphSyncDebouncer(defaultGraphSyncDebounce, app.RefreshTaskGraphAsync)
	return app
}

// Configure attaches Hub-backed services after the user supplies a Hub URL on
// the setup screen. It leaves node supervision and the cache untouched so the
// already-running desktop keeps its local node and offline store.
func (a *App) Configure(hubURL string, opts Options) error {
	hubURL = strings.TrimRight(strings.TrimSpace(hubURL), "/")
	if hubURL == "" {
		return errors.New("app: hub URL is required")
	}
	if opts.Auth == nil {
		return errors.New("app: authentication is not configured")
	}
	a.mu.Lock()
	a.auth = opts.Auth
	a.board = opts.Board
	a.boardActions = opts.BoardActions
	a.approvals = opts.Approvals
	a.approvalActions = opts.ApprovalActions
	a.checkpoints = opts.Checkpoints
	a.tagging = opts.Tagging
	a.taskGraph = opts.TaskGraph
	a.sessionLister = opts.Sessions
	a.account = opts.Account
	a.passkeys = opts.Passkeys
	a.admin = opts.Admin
	a.delegations = opts.Delegations
	a.files = opts.Files
	a.sessionHistory = opts.SessionHistory
	a.composer = opts.Composer
	a.worktrees = opts.Worktrees
	if opts.NodeEndpointForWorktree != nil {
		a.nodeEndpointForWorktree = opts.NodeEndpointForWorktree
	}
	if opts.Dialogs != nil {
		a.dialogs = opts.Dialogs
	}
	a.streams = opts.Streams
	a.state.HubURL = hubURL
	a.state.Phase = PhaseLoggedOut
	a.state.LastError = ""
	a.state.Banner = ""
	a.state.UpdatedAt = a.now()
	a.mu.Unlock()
	a.graphSync.Reset()
	a.publish()
	return nil
}

// SetStartupError surfaces a configuration error on the login/setup screen.
func (a *App) SetStartupError(msg string) {
	a.update(func(s *State) { s.LastError = msg })
}

// SetBanner surfaces a non-fatal startup or runtime notice banner.
func (a *App) SetBanner(msg string) {
	a.update(func(s *State) { s.Banner = msg })
}

// DismissBanner clears the active global banner.
func (a *App) DismissBanner() {
	a.update(func(s *State) { s.Banner = "" })
}

// OpenHubSetup switches the UI to the Hub URL setup screen while keeping the
// current Hub URL prefilled for editing.
func (a *App) OpenHubSetup() {
	a.cancelStreams()
	a.update(func(s *State) {
		s.Phase = PhaseSetup
		s.LastError = ""
	})
}

// NodeBin returns the configured local agent-node binary path.
func (a *App) NodeBin() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.nodeLaunch.Path
}

// SetNodeBin updates the configured absolute path to the agent-node binary.
func (a *App) SetNodeBin(path string) error {
	trimmed := strings.TrimSpace(path)
	if trimmed != "" && !filepath.IsAbs(trimmed) {
		return fmt.Errorf("app: agent-node binary path must be absolute, got %q", trimmed)
	}
	a.mu.Lock()
	a.nodeLaunch.Path = trimmed
	a.mu.Unlock()
	a.publishNodePolicy()
	a.signalNodeWake()
	return nil
}

// SetLocale activates locale for this process and publishes it in State so a
// settings screen can reflect the choice and trigger a redraw.
func (a *App) SetLocale(locale string) error {
	if err := i18n.SetLocale(locale); err != nil {
		return err
	}
	a.update(func(s *State) {
		s.Locale = i18n.Current()
		s.LocalePreference = i18n.Current()
	})
	return nil
}

// SetLocalePreference applies a settings choice. "system" re-detects the
// environment locale; zh-CN and en set it explicitly. The preference is
// published alongside the active locale so the segmented control tracks it.
func (a *App) SetLocalePreference(preference string) error {
	preference = normalizeLocalePreference(preference)
	locale := preference
	if preference == "system" {
		locale = i18n.Detect()
	}
	if err := i18n.SetLocale(locale); err != nil {
		return err
	}
	a.update(func(s *State) {
		s.Locale = i18n.Current()
		s.LocalePreference = preference
	})
	return nil
}

// SetTheme applies the appearance preference ("system", "light" or "dark").
// Rendering reads State.Theme on the next frame; persistence is the caller's
// job so the app stays filesystem-free.
func (a *App) SetTheme(preference string) {
	preference = normalizeAppearance(preference)
	a.update(func(s *State) { s.Theme = preference })
}

// SetNotifications gates OS notifications. Persistence is the caller's job.
func (a *App) SetNotifications(enabled bool) {
	a.update(func(s *State) { s.NotificationsEnabled = enabled })
}

func normalizeAppearance(preference string) string {
	switch strings.TrimSpace(preference) {
	case "light":
		return "light"
	case "dark":
		return "dark"
	default:
		return "system"
	}
}

func normalizeLocalePreference(preference string) string {
	preference = strings.TrimSpace(preference)
	if strings.EqualFold(preference, "system") {
		return "system"
	}
	switch {
	case !i18n.Supported(preference):
		return "system"
	case strings.HasPrefix(strings.ToLower(preference), "zh"):
		return i18n.ZhCN
	default:
		return i18n.En
	}
}

// SetNotify replaces the redraw hook (used after the window exists).
func (a *App) SetNotify(fn func()) {
	a.mu.Lock()
	a.notify = fn
	a.mu.Unlock()
}

// State returns a snapshot safe to render from the UI thread.
func (a *App) State() State {
	a.mu.Lock()
	defer a.mu.Unlock()
	return cloneState(a.state)
}

func (a *App) publish() {
	a.mu.Lock()
	notify := a.notify
	pending := a.state.PendingApprovals
	onPending := a.onPendingApprovals
	a.mu.Unlock()
	if onPending != nil {
		onPending(pending)
	}
	if notify != nil {
		notify()
	}
}

func (a *App) update(fn func(*State)) State {
	a.mu.Lock()
	fn(&a.state)
	a.state.UpdatedAt = a.now()
	st := cloneState(a.state)
	a.mu.Unlock()
	a.publish()
	return st
}

// Start launches the node supervisor and the root context. It is idempotent.
func (a *App) Start(ctx context.Context) {
	a.mu.Lock()
	if a.started {
		a.mu.Unlock()
		return
	}
	a.started = true
	a.rootCtx, a.rootCancel = context.WithCancel(ctx)
	root := a.rootCtx
	a.mu.Unlock()
	a.logger.Info("desktop app started", "node_autostart", a.nodeLaunch.Enabled, "node_mode", a.nodeLaunch.Mode)
	if a.node != nil {
		if a.nodeLaunch.Enabled && a.nodeRunner == nil {
			a.logger.Warn("node autostart enabled but no runner configured; autostart stays off")
		}
		go a.superviseNode(root)
	}
}

// Stop cancels streams and the supervisor, then waits for a managed agent-node
// child to exit before escalating to Kill. It is called on window close and on
// the tray Quit item so both paths run the same cleanup.
func (a *App) Stop() {
	a.mu.Lock()
	cancel := a.rootCancel
	boardCancel := a.boardCancel
	sessionCancel := a.sessionCancel
	proc := a.nodeRun.proc
	waitCh := a.nodeExitWait
	a.rootCancel, a.boardCancel, a.sessionCancel = nil, nil, nil
	a.mu.Unlock()
	if boardCancel != nil {
		boardCancel()
	}
	if sessionCancel != nil {
		sessionCancel()
	}
	if cancel != nil {
		cancel()
	}
	a.stopHandoffProcesses()
	if proc == nil {
		return
	}
	if waitCh == nil {
		if err := proc.Stop(); err != nil {
			a.logger.Warn("agent-node stop failed", "pid", proc.Pid(), "err", err)
		}
		return
	}
	select {
	case <-waitCh:
		return
	case <-time.After(5 * time.Second):
	}
	a.logger.Warn("agent-node did not exit after interrupt; killing", "pid", proc.Pid())
	if killer, ok := proc.(NodeProcessKiller); ok {
		if err := killer.Kill(); err != nil {
			a.logger.Warn("agent-node kill failed", "pid", proc.Pid(), "err", err)
		}
	}
}

// Restore signs in from persisted tokens and loads the last workspace.
func (a *App) Restore(ctx context.Context) error {
	a.mu.Lock()
	setup := a.state.Phase == PhaseSetup
	a.mu.Unlock()
	if setup || a.auth == nil || !a.auth.Authenticated() {
		return nil
	}
	a.graphSync.Reset()
	a.update(func(s *State) { s.Phase = PhaseLoading })
	refreshFailed := false
	if _, err := a.auth.RefreshNow(ctx); err != nil {
		if isUnauthenticated(err) {
			a.clearSession(i18n.T("session.notice.loginExpired"))
			return err
		}
		refreshFailed = true
		a.setOffline(err)
	}
	workspaces, err := a.auth.ListWorkspaces(ctx)
	if err != nil {
		if isUnauthenticated(err) && !refreshFailed {
			a.clearSession(i18n.T("session.notice.loginExpired"))
			return err
		}
		a.setOffline(err)
		a.update(func(s *State) { s.Phase = PhaseReady })
		a.restoreCachedWorkspaces(ctx)
		return err
	}
	a.setWorkspaces(workspaces)
	a.update(func(s *State) { s.Phase = PhaseReady })
	a.loadAccount(ctx)
	if id := a.currentWorkspace(); id != "" {
		_ = a.SelectWorkspace(ctx, id)
	}
	a.drainPendingLinks(ctx)
	return nil
}

// Login authenticates, stores the token, lists workspaces and selects the
// first one.
func (a *App) Login(ctx context.Context, email, password string) error {
	a.mu.Lock()
	setup := a.state.Phase == PhaseSetup
	a.mu.Unlock()
	if setup {
		return errors.New("app: configure the Hub URL before signing in")
	}
	if a.auth == nil {
		return errors.New("app: authentication is not configured")
	}
	a.update(func(s *State) {
		s.Phase = PhaseLoading
		s.LastError = ""
		s.Banner = ""
	})
	tokens, err := a.auth.LoginLocal(ctx, email, password)
	if err != nil {
		a.update(func(s *State) {
			s.Phase = PhaseLoggedOut
			s.LastError = hubclient.DescribeError(err)
		})
		return err
	}
	workspaces, err := a.auth.ListWorkspaces(ctx)
	if err != nil {
		a.update(func(s *State) {
			s.Phase = PhaseLoggedOut
			s.LastError = hubclient.DescribeError(err)
		})
		return err
	}
	// A logout in the same process stopped the debouncer; re-arm it for the
	// new session.
	a.graphSync.Reset()
	a.update(func(s *State) {
		s.Phase = PhaseReady
		s.UserName = tokens.UserName
		s.LastError = ""
		s.Offline = false
	})
	a.setWorkspaces(workspaces)
	a.loadAccount(ctx)
	if id := a.currentWorkspace(); id != "" {
		err := a.SelectWorkspace(ctx, id)
		a.drainPendingLinks(ctx)
		return err
	}
	a.drainPendingLinks(ctx)
	return nil
}
