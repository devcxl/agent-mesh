package app

import (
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
	TabApprovals Tab = "approvals"
	TabTags      Tab = "tags"
)

// Workspace is a workspace entry in the switcher.
type Workspace struct {
	ID   string
	Name string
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

// TagsReadOnly reports that tag writes are disabled: offline, or showing a
// cached vocabulary. A fresh workspace starts at SourceNone, which is still
// writable once loaded.
func (s State) TagsReadOnly() bool { return s.Offline || s.Tags.Source == SourceCache }

// TaskGraphReadOnly reports that dependency/review writes are disabled when
// the app is offline.
func (s State) TaskGraphReadOnly() bool { return s.Offline }

// SessionState is the session panel's view state. The transcript, streaming
// flags and checkpoint restore dialog are phase 2 additions; the cursor and
// source fields remain compatible with the cached phase-1 view.
type SessionState struct {
	SessionID       string
	WorkspaceID     string
	Status          string
	HeadMessageID   string
	Summary         string
	Blocks          []sessions.Block
	Messages        []sessions.Message
	Streaming       bool
	Unread          bool
	FollowEnd       bool
	LastEventID     string
	Source          Source
	Err             string
	Reconnecting    bool
	RetryAttempts   int
	ApprovalPending int
	Checkpoints     []CheckpointRef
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
	Restore             *RestoreDialog
	LoadedAt            time.Time
}

// CheckpointRef is a checkpoint the panel can offer for restore. References
// come from the Hub's ListCheckpoints RPC and, when an approval pins a
// checkpoint, from the approval inbox. FromApproval marks the latter.
type CheckpointRef struct {
	ID               string
	Label            string
	CreatedAt        time.Time
	GitBranchName    string
	GitTreeSHA       string
	IsSafetySnapshot bool
	FromApproval     bool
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
	// Supervised reports that the running node is the child process this
	// desktop instance started (as opposed to an externally started node).
	Supervised bool
	// SupervisorPhase is the autostart state machine phase: "", "starting",
	// "backoff", "gave-up", "exited" or "auth-failed".
	SupervisorPhase string
	// AutostartEnabled mirrors the explicit AGENT_MESH_NODE_AUTOSTART config.
	AutostartEnabled bool
	// Attempts counts consecutive failed starts/restarts.
	Attempts  int
	LastError string
	CheckedAt time.Time
}

// State is a snapshot of the application state. Callers may read it but must
// not mutate it; App replaces slices instead of editing them in place.
type State struct {
	Phase Phase
	// Locale is the active UI locale ("zh-CN" or "en"). A later Settings
	// screen can show it; rendering itself reads the i18n package.
	Locale           string
	HubURL           string
	UserName         string
	Workspaces       []Workspace
	CurrentWorkspace string
	Tab              Tab
	Offline          bool
	Syncing          bool
	Banner           string
	LastError        string
	PendingApprovals int
	Node             NodeState
	Board            BoardState
	Session          SessionState
	Approvals        ApprovalsState
	Tags             TagsState
	TaskGraph        TaskGraphState
	UpdatedAt        time.Time
}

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
	out.Board.Snapshot.Columns = append([]hubclient.BoardColumn(nil), s.Board.Snapshot.Columns...)
	out.Board.Snapshot.Tasks = append([]hubclient.BoardTask(nil), s.Board.Snapshot.Tasks...)
	out.Board.Snapshot.Tags = append([]hubclient.TaskTag(nil), s.Board.Snapshot.Tags...)
	out.Board.Kanban = s.Board.Kanban.Clone()
	out.Board.Events.Items = append([]hubclient.TaskEvent(nil), s.Board.Events.Items...)
	if s.Board.Dialog != nil {
		dialog := *s.Board.Dialog
		out.Board.Dialog = &dialog
	}
	out.Approvals.Items = append([]hubclient.Approval(nil), s.Approvals.Items...)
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
	if s.Session.Restore != nil {
		restore := *s.Session.Restore
		out.Session.Restore = &restore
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
	return NodeState{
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
	}
}
