package app

import (
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/nodeclient"
)

// Phase is the coarse login state.
type Phase string

const (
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

// BoardState is the board panel's view state.
type BoardState struct {
	Snapshot    hubclient.BoardSnapshot
	Source      Source
	LastEventID string
	LoadedAt    time.Time
	Err         string
}

// SessionState is the session panel's view state. Phase 1 shows the cached SSE
// cursor and status; the stream itself is wired in the next lane.
type SessionState struct {
	SessionID   string
	Status      string
	LastEventID string
	Source      Source
	Err         string
}

// ApprovalsState is the approval inbox view state.
type ApprovalsState struct {
	Items    []hubclient.Approval
	Source   Source
	LoadedAt time.Time
	Err      string
}

// NodeState is the local agent-node supervisor state.
type NodeState struct {
	Reachable    bool
	State        string
	Version      string
	Protocol     string
	WGHandshake  string
	SessionID    string
	FencingToken int64
	LastError    string
	CheckedAt    time.Time
}

// State is a snapshot of the application state. Callers may read it but must
// not mutate it; App replaces slices instead of editing them in place.
type State struct {
	Phase            Phase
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
	UpdatedAt        time.Time
}

// PendingApprovalCount returns the number of pending approvals.
func (s State) PendingApprovalCount() int { return s.PendingApprovals }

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
	out.Approvals.Items = append([]hubclient.Approval(nil), s.Approvals.Items...)
	return out
}

func nodeStateFromStatus(st nodeclient.Status) NodeState {
	return NodeState{
		Reachable:    true,
		State:        st.State,
		Version:      st.Version,
		Protocol:     st.Protocol,
		WGHandshake:  st.WGHandshake,
		SessionID:    st.SessionID,
		FencingToken: st.FencingToken,
	}
}
