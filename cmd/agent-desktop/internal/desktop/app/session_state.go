package app

import (
	"strings"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/approvals"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/sessions"
)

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
