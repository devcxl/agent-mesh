package app

import (
	"reflect"
	"strings"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/approvals"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/kanban"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/nodeclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/sessions"
)

// Phase is the coarse login state.
type Phase string

const (
	PhaseSetup     Phase = "setup"
	PhaseLoggedOut Phase = "logged-out"
	PhaseLoading   Phase = "loading"
	PhaseReady     Phase = "ready"
)

// Tab is the active main-view panel.
type Tab string

const (
	TabBoard     Tab = "board"
	TabSessions  Tab = "sessions"
	TabFiles     Tab = "files"
	TabApprovals Tab = "approvals"
	TabTags      Tab = "tags"
	TabAdmin     Tab = "admin"
	TabSettings  Tab = "settings"
)

// Workspace is a workspace entry in the switcher.
type Workspace struct {
	ID                    string
	Name                  string
	Description           string
	Status                string
	Mode                  string
	MonthlyBudgetUSD      string
	MaxConcurrentSessions int32
}

// Membership is the signed-in user's role in one workspace, from GetMe.
type Membership struct {
	WorkspaceID string
	Role        string
}

// Account is the signed-in user's profile as reported by GetMe.
type Account struct {
	ID          string
	Email       string
	DisplayName string
	SystemRole  string
	Memberships []Membership
}

// RoleFor returns the user's role in workspaceID, or "" when unknown.
func (a Account) RoleFor(workspaceID string) string {
	for _, m := range a.Memberships {
		if m.WorkspaceID == workspaceID {
			return m.Role
		}
	}
	return ""
}

// Passkey is one registered WebAuthn credential.
type Passkey struct {
	ID             string
	Label          string
	Transports     []string
	BackupEligible bool
	BackupState    bool
	CreatedAt      time.Time
	LastUsedAt     time.Time
}

// PasskeysState is the settings screen's passkey list.
type PasskeysState struct {
	Items    []Passkey
	Loading  bool
	Err      string
	LoadedAt time.Time
}

// SessionsState is the session browser's list state. Filter is one of
// "all", "active", "waiting", "queued", "completed" or "failed"; Page is
// zero-based and PageSize is the server page size.
type SessionsState struct {
	Items    []hubclient.SessionSummary
	Total    int64
	Filter   string
	Page     int
	PageSize int32
	Loading  bool
	Err      string
	Source   Source
	LoadedAt time.Time
}

// PageCount returns the 1-based page count for display, at least 1.
func (s SessionsState) PageCount() int {
	if s.PageSize <= 0 || s.Total <= 0 {
		return 1
	}
	count := int((s.Total + int64(s.PageSize) - 1) / int64(s.PageSize))
	if count < 1 {
		return 1
	}
	return count
}

// HasNextPage reports whether the current page is not the last one.
func (s SessionsState) HasNextPage() bool {
	if s.PageSize <= 0 {
		return false
	}
	return int64((s.Page+1)*int(s.PageSize)) < s.Total
}

// HasPrevPage reports whether the browser is past the first page.
func (s SessionsState) HasPrevPage() bool { return s.Page > 0 }

// Live returns the sessions that belong in the live mesh rail: active or
// waiting for approval, in the order the Hub returned them.
func (s SessionsState) Live() []hubclient.SessionSummary {
	out := make([]hubclient.SessionSummary, 0, len(s.Items))
	for _, session := range s.Items {
		switch normalizeSessionStatus(session.Status) {
		case "ACTIVE", "WAITING_APPROVAL", "WAITING_INPUT":
			out = append(out, session)
		}
	}
	return out
}

func normalizeSessionStatus(status string) string {
	status = strings.ToUpper(strings.TrimSpace(status))
	return strings.TrimPrefix(status, "SESSION_STATUS_")
}

// Source says where a panel's data came from.
type Source string

const (
	SourceNone  Source = "none"
	SourceLive  Source = "live"
	SourceCache Source = "cache"
)

// BoardState is the board panel's view state. Snapshot is the last wire
// snapshot (used by the offline cache); Kanban is the interactive model the
// views render and drag against.
type BoardState struct {
	Snapshot    hubclient.BoardSnapshot
	Source      Source
	LastEventID string
	LoadedAt    time.Time
	Err         string
	Kanban      kanban.State
	Events      TaskEventsState
	Dialog      *BoardDialog
	// Queued maps a task id to the session id the Hub queued for it because
	// the routed device was offline. It is refreshed with the board (one
	// ListSessions call, never per card) and cleared once the session becomes
	// active or finishes.
	Queued map[string]string
}

// TaskEventsState is the timeline of the task open in the detail drawer.
type TaskEventsState struct {
	TaskID        string
	Items         []hubclient.TaskEvent
	NextPageToken string
	Loading       bool
	Err           string
}

// BoardDialogKind names a confirmation the board is waiting on.
type BoardDialogKind string

const (
	// DialogRunTask confirms starting an agent session for a task.
	DialogRunTask BoardDialogKind = "run-task"
	// DialogArchiveTask confirms archiving a task.
	DialogArchiveTask BoardDialogKind = "archive-task"
	// DialogWIPOverride confirms exceeding a column's WIP limit.
	DialogWIPOverride BoardDialogKind = "wip-override"
	// DialogStartOverride confirms starting despite unfinished dependencies.
	DialogStartOverride BoardDialogKind = "start-override"
)

// BoardDialog is the data behind the board's confirmation panel.
type BoardDialog struct {
	Kind              BoardDialogKind
	TaskID            string
	TaskTitle         string
	AgentID           string
	WorktreeID        string
	PreferredDeviceID string
	TargetColumnID    string
	BeforeTaskID      string
	WIPLimit          int
	WIPCount          int
	OverrideToken     string
	OverrideNote      string
}

// TagsState is the tag review surface from issue #20: the classifier inbox and
// the workspace vocabulary manager.
type TagsState struct {
	Suggestions     []hubclient.TagSuggestion
	Vocabulary      []hubclient.Tag
	IncludeArchived bool
	Filter          string
	Selected        string
	Notice          string
	Loading         bool
	Source          Source
	LoadedAt        time.Time
	Err             string
	Policy          TaggingPolicyState
}

// TaggingPolicyState is the workspace classifier policy as loaded from the
// Hub. Exists is false when the workspace has no policy row yet.
type TaggingPolicyState struct {
	Policy   hubclient.TaggingPolicy
	Exists   bool
	Loading  bool
	Err      string
	Notice   string
	LoadedAt time.Time
}

// AdminSection is the active admin-console section.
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

// AdminState is the admin console's view state (issue #123, Phase A).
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

	// Usage/memory/A2A surfaces (issue #123 Phase B). Filters are the last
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

	// Notification deliveries is the durable delivery attempt history
	// (issue #141). Filters are the last submitted values; rows never carry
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

	// Audit is the read-only task/approval feed (issue #123 Phase B3). Source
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
// detail drawer (issue #22). ReviewNote and OverrideNote are the drafts the
// drawer submits; they are app state so headless tests can seed them.
type TaskGraphState struct {
	TaskID       string
	Graph        hubclient.TaskGraph
	Loading      bool
	Err          string
	Notice       string
	ReviewNote   string
	OverrideNote string
	LoadedAt     time.Time
}

// FilesState is the workspace file browser: the live attachment list, the
// quota snapshot, and the current filter/delete/upload state.
type FilesState struct {
	Items       []hubclient.Attachment
	Total       int64
	Usage       hubclient.StorageUsage
	UsageLoaded bool
	// Filter is "all", "images" or "documents".
	Filter string
	// DeleteConfirm is the attachment id waiting for the delete confirmation.
	DeleteConfirm string
	Loading       bool
	Uploading     bool
	UploadName    string
	DeletingID    string
	DownloadingID string
	PreviewingID  string
	Err           string
	Notice        string
	Source        Source
	LoadedAt      time.Time
}

// File filter values exposed by the Files toolbar.
const (
	FileFilterAll       = "all"
	FileFilterImages    = "images"
	FileFilterDocuments = "documents"
)

// Visible returns the attachments matching the active filter. Filtering is a
// pure projection of the loaded page; it never fabricates rows.
func (s FilesState) Visible() []hubclient.Attachment {
	if s.Filter == "" || s.Filter == FileFilterAll {
		return s.Items
	}
	out := make([]hubclient.Attachment, 0, len(s.Items))
	for _, item := range s.Items {
		image := item.IsImage()
		switch s.Filter {
		case FileFilterImages:
			if image {
				out = append(out, item)
			}
		case FileFilterDocuments:
			if !image {
				out = append(out, item)
			}
		}
	}
	return out
}

// AttachmentPreview is the modal payload for PreviewAttachment. Data is the
// downloaded bytes; Image reports whether the MIME type is inline-previewable.
type AttachmentPreview struct {
	Attachment hubclient.Attachment
	Data       []byte
	Image      bool
	Loading    bool
	Err        string
}

// TagsReadOnly reports that tag writes are disabled: offline, or showing a
// cached vocabulary. A fresh workspace starts at SourceNone, which is still
// writable once loaded.
func (s State) TagsReadOnly() bool { return s.Offline || s.Tags.Source == SourceCache }

// PolicyReady reports whether a forced reclassification can run: the workspace
// has an enabled policy bound to a model and the panel is online.
func (s State) PolicyReady() bool {
	p := s.Tags.Policy
	return !s.Offline && p.Exists && p.Policy.Enabled && p.Policy.ModelID != ""
}

// TaskGraphReadOnly reports that dependency/review writes are disabled when
// the app is offline.
func (s State) TaskGraphReadOnly() bool { return s.Offline }

// ComposerAttachment is one attachment staged for a follow-up message. It
// carries only metadata; the bytes already live in the Hub's storage.
type ComposerAttachment struct {
	ID        string
	Filename  string
	MimeType  string
	SizeBytes int64
}

// PendingFollowUp is a follow-up the Hub accepted but has not started yet
// (waiting_input with pending_turn_at set). It keeps the local id so the
// optimistic transcript entry can be reconciled or repaired after a snapshot.
type PendingFollowUp struct {
	LocalID     string
	MessageID   string
	Text        string
	Attachments []ComposerAttachment
	SentAt      time.Time
}

// SessionComposer is the follow-up composer state: draft text, staged
// attachments, in-flight send/upload flags, the queued follow-up and the close
// confirmation.
type SessionComposer struct {
	Draft        string
	Attachments  []ComposerAttachment
	Uploading    bool
	UploadName   string
	Sending      bool
	Closing      bool
	Pending      *PendingFollowUp
	CloseConfirm bool
	Notice       string
	Err          string
}

// Attachment limits enforced by the Hub for a follow-up turn. The desktop
// checks them before reserving quota so the user gets a local error.
const (
	SessionAttachmentMaxBytes int64 = 20 << 20
	SessionTurnMaxBytes       int64 = 40 << 20
)

// Composer modes shown in the session status line.
const (
	ComposerModeNone     = "none"
	ComposerModeReady    = "ready"
	ComposerModeWorking  = "working"
	ComposerModeWaiting  = "waiting"
	ComposerModeTerminal = "terminal"
)

// SessionStatusName is the normalized (lowercase) session status.
func (s State) SessionStatusName() string {
	return strings.ToLower(normalizeSessionStatus(s.Session.Status))
}

// SessionComposerMode classifies the composer state for the status line and
// the enabled/disabled controls.
func (s State) SessionComposerMode() string {
	switch s.SessionStatusName() {
	case "":
		if s.Session.SessionID == "" {
			return ComposerModeNone
		}
		return ComposerModeWaiting
	case "waiting_input":
		if s.Session.Composer.Pending != nil {
			return ComposerModeWaiting
		}
		return ComposerModeReady
	case "waiting_approval":
		return ComposerModeWaiting
	case "queued", "active", "paused":
		return ComposerModeWorking
	case "completed", "failed", "aborted", "archived":
		return ComposerModeTerminal
	default:
		return ComposerModeWaiting
	}
}

// SessionCanCompose reports whether the composer may send or attach: an
// online idle waiting_input session without a queued follow-up and without an
// in-flight upload/send.
func (s State) SessionCanCompose() bool {
	if s.Offline || s.Session.SessionID == "" || s.SessionReadOnly() {
		return false
	}
	if s.SessionStatusName() != "waiting_input" {
		return false
	}
	c := s.Session.Composer
	return c.Pending == nil && !c.Sending && !c.Uploading && !c.Closing
}

// SessionCanSend reports whether Send is enabled: the composer is ready and
// carries text or an attachment.
func (s State) SessionCanSend() bool {
	c := s.Session.Composer
	if !s.SessionCanCompose() {
		return false
	}
	return strings.TrimSpace(c.Draft) != "" || len(c.Attachments) > 0
}

// SessionCanAttach reports whether another attachment may be staged.
func (s State) SessionCanAttach() bool {
	if !s.SessionCanCompose() {
		return false
	}
	attachments := s.Session.Composer.Attachments
	if len(attachments) >= 32 {
		return false
	}
	var total int64
	for _, att := range attachments {
		total += att.SizeBytes
	}
	return total < SessionTurnMaxBytes
}

// SessionCanClose reports whether Complete session is enabled. The Hub only
// closes an idle waiting_input session; active/approval/queued/paused and
// terminal sessions are rejected there too.
func (s State) SessionCanClose() bool {
	return !s.Offline && !s.SessionReadOnly() && s.Session.SessionID != "" &&
		s.SessionStatusName() == "waiting_input" && !s.Session.Composer.Closing &&
		!s.Session.Composer.Sending
}

// SessionComposerUnavailableReason names why the composer is disabled. It
// returns an i18n key, or "" when the composer is usable. Nothing here is a
// user-facing string: the view localizes it.
func (s State) SessionComposerUnavailableReason() string {
	status := s.SessionStatusName()
	switch {
	case s.Session.SessionID == "":
		return "session.composer.status.noSession"
	case s.Offline:
		return "session.composer.status.offline"
	case status == "waiting_input" && s.Session.Composer.Pending != nil:
		return "session.composer.status.waiting"
	case status == "waiting_input":
		return ""
	case status == "":
		return "session.composer.status.waiting"
	case status == "active", status == "queued", status == "paused", status == "waiting_approval":
		return "session.composer.status.working"
	case status == "completed", status == "failed", status == "aborted", status == "archived":
		return "session.composer.status.terminal"
	default:
		return "session.composer.status.waiting"
	}
}

// SessionState is the session panel's view state. The transcript, streaming
// flags and checkpoint restore dialog are phase 2 additions; the cursor and
// source fields remain compatible with the cached phase-1 view.
type SessionState struct {
	SessionID     string
	WorkspaceID   string
	WorktreeID    string
	Status        string
	HeadMessageID string
	Summary       string
	// CompactedUpToMessageID is the compaction watermark the Hub snapshot
	// reports. Messages up to it are folded into Summary, so the snapshot's
	// active branch starts after it. The panel carries it for diagnostics and
	// header context; the transcript itself never renders compacted history.
	CompactedUpToMessageID string
	Blocks                 []sessions.Block
	Messages               []sessions.Message
	Streaming              bool
	Unread                 bool
	FollowEnd              bool
	LastEventID            string
	Source                 Source
	Err                    string
	Reconnecting           bool
	RetryAttempts          int
	ApprovalPending        int
	Checkpoints            []CheckpointRef
	// Budget fields are parsed from the Hub session snapshot. They are kept so
	// the transcript header can show spend against the workspace budget.
	MaxBudgetUSD      string
	SpentUSD          string
	ReservedBudgetUSD string
	// CheckpointList is the checkpoints loaded from the Hub's ListCheckpoints
	// RPC for the focused session. CheckpointSessionID makes the list drop
	// stale entries when the focused session changes.
	CheckpointList      []CheckpointRef
	CheckpointSessionID string
	CheckpointsLoading  bool
	CheckpointsErr      string
	CheckpointsLoadedAt time.Time
	CheckpointCreating  bool
	Restore             *RestoreDialog
	RestoreStatus       *CheckpointRestoreStatus
	LoadedAt            time.Time
	// Attachments maps attachment_id to metadata for the focused session. It is
	// loaded from ListAttachments and lets transcript attachment blocks render
	// real names/sizes instead of a bare id.
	Attachments          map[string]hubclient.Attachment
	AttachmentsSessionID string
	AttachmentsLoading   bool
	AttachmentsErr       string
	// History is the backward ListMessages pager for older transcript pages.
	HistoryLoading   bool
	HistoryErr       string
	HistoryExhausted bool
	HistoryPageToken string
	// Composer is the follow-up message composer (draft, attachments, send and
	// close state) for interactive waiting_input sessions.
	Composer SessionComposer
}

// CheckpointRef is a checkpoint the panel can offer for restore. References
// come from the Hub's ListCheckpoints RPC and, when an approval pins a
// checkpoint, from the approval inbox. FromApproval marks the latter.
type CheckpointRef struct {
	ID               string
	Label            string
	CreatedAt        time.Time
	WorktreeID       string
	GitBranchName    string
	GitTreeSHA       string
	GitHeadSHA       string
	GitHeadDetached  bool
	GitStageTreeSHA  string
	IsSafetySnapshot bool
	FromApproval     bool
	// MetadataLoaded is true when this ref came from Hub checkpoint metadata
	// (as opposed to a typed id awaiting resolution). It lets the dialog warn
	// accurately when a checkpoint has no worktree snapshot.
	MetadataLoaded bool
}

// CheckpointRestoreStatus is the per-session desktop view of a combined
// worktree + conversation restore. Partial means disk restoration succeeded
// while the Hub conversation branch is still pending and retryable.
type CheckpointRestoreStatus struct {
	CheckpointID      string
	WorktreeID        string
	IdempotencyKey    string
	Stage             string
	InProgress        bool
	DiskRestored      bool
	HubRestored       bool
	CompletionPending bool
	Partial           bool
	Complete          bool
	Retryable         bool
	Error             string
	SafetyRef         string
	Selected          CheckpointRef
	FencingToken      int64
	SafetySnapshot    bool
}

// RestoreStep is how far the checkpoint restore dialog has been confirmed.
type RestoreStep int

const (
	// RestoreStepPick is the checkpoint picker: the user selects a checkpoint
	// from the list or types an id before the destructive confirmations.
	RestoreStepPick RestoreStep = iota + 1
	// RestoreStepWarn is the first confirmation with the irreversible warning.
	RestoreStepWarn
	// RestoreStepConfirm is the final confirmation.
	RestoreStepConfirm
)

// RestoreDialog is the two-step checkpoint restore confirmation.
type RestoreDialog struct {
	CheckpointID string
	// Selected carries the picked checkpoint's metadata for display; it is
	// zero when the user typed an id by hand.
	Selected       CheckpointRef
	Step           RestoreStep
	FencingToken   int64
	SafetySnapshot bool
	Error          string
}

// ApprovalsState is the approval inbox view state.
type ApprovalsState struct {
	Items    []hubclient.Approval
	Filter   approvals.Filter
	Selected string
	Notice   string
	Pending  int
	Source   Source
	LoadedAt time.Time
	Err      string
}

// NodeSession is one worker entry of a resident daemon's /v1/status payload.
type NodeSession struct {
	SessionID   string
	WorkspaceID string
	WorktreeID  string
	Kind        string
	State       string
	StartedAt   time.Time
	LastError   string
}

// NodeState is the local agent-node supervisor state: what /v1/status reports
// plus what the desktop supervisor did about it.
type NodeState struct {
	Reachable      bool
	State          string
	Version        string
	Protocol       string
	WGHandshake    string
	NodeID         string
	SessionID      string
	LeaseSessionID string
	FencingToken   int64
	UptimeSeconds  int64
	// Daemon reports that /v1/status came from a resident multi-session daemon
	// (it reported max_sessions or a sessions list).
	Daemon bool
	// DaemonConfigured mirrors NodeLaunchConfig.Mode so the panel can explain
	// that a daemon was requested even while it is offline.
	DaemonConfigured bool
	MaxSessions      int
	ActiveSessions   int
	Sessions         []NodeSession
	// Supervised reports that the running node is the child process this
	// desktop instance started (as opposed to an externally started node).
	Supervised bool
	// SupervisorPhase is the autostart state machine phase: "", "starting",
	// "backoff", "gave-up", "exited" or "auth-failed".
	SupervisorPhase string
	// AutostartEnabled mirrors the effective supervisor autostart policy.
	AutostartEnabled bool
	// ConfiguredMode/ConfiguredMaxSessions are the effective supervisor launch
	// settings used for the managed child (or the next child start).
	ConfiguredMode        string
	ConfiguredMaxSessions int
	// Desired* is the persisted user intent from Settings. It can differ from
	// the running node when an external node is present or a live restart is
	// still pending.
	DesiredAutostart   bool
	DesiredMode        string
	DesiredMaxSessions int
	// RestartRequired reports that the persisted intent cannot be applied to
	// the running node (for example an externally started node is active or a
	// live restart failed). RestartReason is "external" or "apply-failed".
	RestartRequired bool
	RestartReason   string
	// ConfigPath and ConfigSource record the active node.json discovered from
	// AGENT_MESH_NODE_CONFIG, $XDG_CONFIG_HOME/agent-mesh/node.json, or
	// /etc/agent-node/node.json.
	ConfigPath   string
	ConfigSource string
	// SetupBusy/SetupErr/SetupNotice track guided local node initialization.
	SetupBusy   bool
	SetupErr    string
	SetupNotice string
	// Attempts counts consecutive failed starts/restarts.
	Attempts  int
	LastError string
	CheckedAt time.Time
}

// State is a snapshot of the application state. Callers may read it but must
// not mutate it; App replaces slices instead of editing them in place.
type State struct {
	Phase Phase
	// Locale is the active UI locale ("zh-CN" or "en"). LocalePreference is
	// what the settings screen persists: "system", "zh-CN" or "en".
	Locale           string
	LocalePreference string
	// Theme is the appearance preference: "system", "light" or "dark".
	Theme    string
	HubURL   string
	UserName string
	// BuildVersion is the desktop binary version, injected by main.
	BuildVersion string
	// NotificationsEnabled gates OS notifications.
	NotificationsEnabled bool
	Account              Account
	Workspaces           []Workspace
	CurrentWorkspace     string
	Tab                  Tab
	Offline              bool
	Syncing              bool
	Banner               string
	LastError            string
	PendingApprovals     int
	Node                 NodeState
	Board                BoardState
	Session              SessionState
	Sessions             SessionsState
	Files                FilesState
	// Preview is the shared attachment preview modal, opened from Files or a
	// session attachment block.
	Preview   *AttachmentPreview
	Passkeys  PasskeysState
	Approvals ApprovalsState
	Tags      TagsState
	Admin     AdminState
	TaskGraph TaskGraphState
	UpdatedAt time.Time
}

// AdminAllowed reports whether the signed-in user may administer the current
// workspace: a system owner/admin, or a workspace owner/admin from GetMe. The
// Hub re-checks every mutation; this only gates the UI.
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
func (s State) PendingApprovalCount() int { return s.PendingApprovals }

// BoardReadOnly reports that the board panel must disable writes: offline, or
// showing the offline cache.
func (s State) BoardReadOnly() bool {
	return s.Offline || s.Board.Source != SourceLive
}

// ApprovalReadOnly reports that approval decisions are disabled: offline, or
// showing the cached inbox.
func (s State) ApprovalReadOnly() bool {
	return s.Offline || s.Approvals.Source != SourceLive
}

// SessionReadOnly reports that checkpoint restore is disabled: offline.
func (s State) SessionReadOnly() bool { return s.Offline }

// WorkspaceName resolves a workspace id to its display name.
func (s State) WorkspaceName(id string) string {
	for _, ws := range s.Workspaces {
		if ws.ID == id {
			return ws.Name
		}
	}
	return id
}

func cloneState(s State) State {
	out := s
	out.Workspaces = append([]Workspace(nil), s.Workspaces...)
	out.Account.Memberships = append([]Membership(nil), s.Account.Memberships...)
	out.Node.Sessions = append([]NodeSession(nil), s.Node.Sessions...)
	out.Passkeys.Items = append([]Passkey(nil), s.Passkeys.Items...)
	out.Sessions.Items = append([]hubclient.SessionSummary(nil), s.Sessions.Items...)
	out.Files.Items = append([]hubclient.Attachment(nil), s.Files.Items...)
	if s.Preview != nil {
		preview := *s.Preview
		// Data is immutable after the action stores it; share the slice so a
		// 32 MiB preview is not copied on every render-frame State() call.
		out.Preview = &preview
	}
	out.Board.Snapshot.Columns = append([]hubclient.BoardColumn(nil), s.Board.Snapshot.Columns...)
	out.Board.Snapshot.Tasks = append([]hubclient.BoardTask(nil), s.Board.Snapshot.Tasks...)
	out.Board.Snapshot.Tags = append([]hubclient.TaskTag(nil), s.Board.Snapshot.Tags...)
	out.Board.Kanban = s.Board.Kanban.Clone()
	out.Board.Events.Items = append([]hubclient.TaskEvent(nil), s.Board.Events.Items...)
	if s.Board.Queued != nil {
		queued := make(map[string]string, len(s.Board.Queued))
		for taskID, sessionID := range s.Board.Queued {
			queued[taskID] = sessionID
		}
		out.Board.Queued = queued
	}
	if s.Board.Dialog != nil {
		dialog := *s.Board.Dialog
		out.Board.Dialog = &dialog
	}
	out.Approvals.Items = append([]hubclient.Approval(nil), s.Approvals.Items...)
	out.Admin.Workspaces = append([]AdminWorkspace(nil), s.Admin.Workspaces...)
	out.Admin.Members = append([]hubclient.WorkspaceMember(nil), s.Admin.Members...)
	out.Admin.Devices = append([]hubclient.Device(nil), s.Admin.Devices...)
	for i := range out.Admin.Devices {
		out.Admin.Devices[i].Grants = append([]hubclient.DeviceWorkspaceGrant(nil), s.Admin.Devices[i].Grants...)
		out.Admin.Devices[i].Endpoints = append([]hubclient.DeviceEndpoint(nil), s.Admin.Devices[i].Endpoints...)
		out.Admin.Devices[i].SupportedBuiltinKeys = append([]string(nil), s.Admin.Devices[i].SupportedBuiltinKeys...)
	}
	out.Admin.Agents = append([]hubclient.Agent(nil), s.Admin.Agents...)
	for i := range out.Admin.Agents {
		out.Admin.Agents[i].ToolKeys = append([]string(nil), s.Admin.Agents[i].ToolKeys...)
	}
	out.Admin.Providers = append([]hubclient.ModelProvider(nil), s.Admin.Providers...)
	out.Admin.Models = append([]hubclient.Model(nil), s.Admin.Models...)
	out.Admin.BuiltinTools = append([]hubclient.BuiltinTool(nil), s.Admin.BuiltinTools...)
	if s.Admin.AgentDetail != nil {
		detail := *s.Admin.AgentDetail
		detail.Tools = append([]hubclient.AgentToolGrant(nil), s.Admin.AgentDetail.Tools...)
		out.Admin.AgentDetail = &detail
	}
	out.Admin.Secrets = append([]hubclient.SecretMetadata(nil), s.Admin.Secrets...)
	out.Admin.Channels = append([]hubclient.NotificationChannel(nil), s.Admin.Channels...)
	out.Admin.Notifications = append([]hubclient.NotificationDelivery(nil), s.Admin.Notifications...)
	out.Admin.UsageSnapshots = append([]hubclient.UsageSnapshot(nil), s.Admin.UsageSnapshots...)
	out.Admin.MemorySearchResults = append([]hubclient.ScoredMemory(nil), s.Admin.MemorySearchResults...)
	if s.Admin.MemoryReembedResult != nil {
		result := *s.Admin.MemoryReembedResult
		out.Admin.MemoryReembedResult = &result
	}
	if s.Admin.Confirm != nil {
		confirm := *s.Admin.Confirm
		out.Admin.Confirm = &confirm
	}
	if s.Admin.EnrollmentToken != nil {
		token := *s.Admin.EnrollmentToken
		token.WorkspaceIDs = append([]string(nil), s.Admin.EnrollmentToken.WorkspaceIDs...)
		out.Admin.EnrollmentToken = &token
	}
	if s.Admin.NotificationTest != nil {
		test := *s.Admin.NotificationTest
		out.Admin.NotificationTest = &test
	}
	out.Tags.Suggestions = append([]hubclient.TagSuggestion(nil), s.Tags.Suggestions...)
	out.Tags.Vocabulary = append([]hubclient.Tag(nil), s.Tags.Vocabulary...)
	out.TaskGraph.Graph.Dependencies = append([]hubclient.TaskRef(nil), s.TaskGraph.Graph.Dependencies...)
	out.TaskGraph.Graph.Dependents = append([]hubclient.TaskRef(nil), s.TaskGraph.Graph.Dependents...)
	out.TaskGraph.Graph.Subtasks = append([]hubclient.TaskRef(nil), s.TaskGraph.Graph.Subtasks...)
	out.TaskGraph.Graph.Unfinished = append([]hubclient.TaskRef(nil), s.TaskGraph.Graph.Unfinished...)
	out.Session.Blocks = cloneBlocks(s.Session.Blocks)
	out.Session.Messages = append([]sessions.Message(nil), s.Session.Messages...)
	out.Session.Checkpoints = append([]CheckpointRef(nil), s.Session.Checkpoints...)
	out.Session.CheckpointList = append([]CheckpointRef(nil), s.Session.CheckpointList...)
	if len(s.Session.Attachments) > 0 {
		attachments := make(map[string]hubclient.Attachment, len(s.Session.Attachments))
		for id, attachment := range s.Session.Attachments {
			attachments[id] = attachment
		}
		out.Session.Attachments = attachments
	}
	if s.Session.Restore != nil {
		restore := *s.Session.Restore
		out.Session.Restore = &restore
	}
	if s.Session.RestoreStatus != nil {
		status := *s.Session.RestoreStatus
		out.Session.RestoreStatus = &status
	}
	out.Session.Composer.Attachments = append([]ComposerAttachment(nil), s.Session.Composer.Attachments...)
	if s.Session.Composer.Pending != nil {
		pending := *s.Session.Composer.Pending
		pending.Attachments = append([]ComposerAttachment(nil), s.Session.Composer.Pending.Attachments...)
		out.Session.Composer.Pending = &pending
	}
	return out
}

func cloneBlocks(blocks []sessions.Block) []sessions.Block {
	out := make([]sessions.Block, len(blocks))
	for i, b := range blocks {
		out[i] = b
		if b.Thinking != nil {
			th := *b.Thinking
			out[i].Thinking = &th
		}
		if b.Diff != nil {
			d := *b.Diff
			out[i].Diff = &d
		}
	}
	return out
}

func nodeStateFromStatus(st nodeclient.Status) NodeState {
	out := NodeState{
		Reachable:      true,
		State:          st.State,
		Version:        st.Version,
		Protocol:       st.ProtocolVersionString(),
		WGHandshake:    st.WGHandshakeAt,
		NodeID:         st.NodeID,
		SessionID:      st.SessionID,
		LeaseSessionID: st.LeaseSessionID,
		FencingToken:   st.FencingToken,
		UptimeSeconds:  st.UptimeSeconds,
		Daemon:         st.IsDaemon(),
		MaxSessions:    st.MaxSessions,
		ActiveSessions: st.ActiveSessions,
	}
	if len(st.Sessions) > 0 {
		out.Sessions = make([]NodeSession, 0, len(st.Sessions))
		for _, session := range st.Sessions {
			out.Sessions = append(out.Sessions, NodeSession{
				SessionID:   session.SessionID,
				WorkspaceID: session.WorkspaceID,
				WorktreeID:  session.WorktreeID,
				Kind:        session.Kind,
				State:       session.State,
				StartedAt:   session.StartedAt,
				LastError:   session.LastError,
			})
		}
	}
	return out
}

// nodeStatesEqual compares two node states including their session lists,
// ignoring the CheckedAt timestamp that applyNode stamps on every publish.
func nodeStatesEqual(a, b NodeState) bool {
	a.CheckedAt, b.CheckedAt = time.Time{}, time.Time{}
	return reflect.DeepEqual(a, b)
}
