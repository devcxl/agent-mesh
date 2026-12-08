package app

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/kanban"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/nodeclient"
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

// StreamAPI is the SSE surface. Phase 1 uses the board stream; sessions are
// wired in the next lane.
type StreamAPI interface {
	StreamBoard(ctx context.Context, workspaceID, lastEventID string, cfg hubclient.StreamConfig, h hubclient.BoardHandlers) error
	StreamSession(ctx context.Context, sessionID, lastEventID string, cfg hubclient.StreamConfig, h hubclient.SessionHandlers) error
}

// NodeAPI probes the local agent-node.
type NodeAPI interface {
	Health(ctx context.Context) (nodeclient.Health, error)
	Status(ctx context.Context) (nodeclient.Status, error)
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
}

// Options wires the application to its services. Only Auth is required;
// tests may leave the rest nil.
type Options struct {
	Auth               AuthAPI
	Board              BoardAPI
	BoardActions       BoardActionsAPI
	Approvals          ApprovalsAPI
	Streams            StreamAPI
	Node               NodeAPI
	Cache              CacheAPI
	Notify             func()
	Notifier           func(title, body string)
	OnPendingApprovals func(n int)
	Now                func() time.Time
	PollInterval       time.Duration
	Logger             *slog.Logger
}

// App owns the window-independent application state and the background
// supervisor/stream goroutines.
type App struct {
	auth               AuthAPI
	board              BoardAPI
	boardActions       BoardActionsAPI
	approvals          ApprovalsAPI
	streams            StreamAPI
	node               NodeAPI
	cache              CacheAPI
	notify             func()
	notifier           func(title, body string)
	onPendingApprovals func(n int)
	now                func() time.Time
	pollInterval       time.Duration
	logger             *slog.Logger

	mu            sync.Mutex
	state         State
	pendingLinks  []string
	boardCancel   context.CancelFunc
	sessionCancel context.CancelFunc
	rootCtx       context.Context
	rootCancel    context.CancelFunc
	started       bool
	lastNodeErr   string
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
	return &App{
		auth:               opts.Auth,
		board:              opts.Board,
		boardActions:       opts.BoardActions,
		approvals:          opts.Approvals,
		streams:            opts.Streams,
		node:               opts.Node,
		cache:              opts.Cache,
		notify:             opts.Notify,
		notifier:           opts.Notifier,
		onPendingApprovals: opts.OnPendingApprovals,
		now:                now,
		pollInterval:       interval,
		logger:             logger,
		state: State{
			Phase: PhaseLoggedOut,
			Tab:   TabBoard,
			Board: BoardState{Source: SourceNone, Kanban: kanban.New()},
			Approvals: ApprovalsState{
				Source: SourceNone,
			},
			Session: SessionState{Source: SourceNone},
		},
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
	a.logger.Info("desktop app started")
	if a.node != nil {
		go a.superviseNode(root)
	}
}

// Stop cancels streams and the supervisor. It is called on window close.
func (a *App) Stop() {
	a.mu.Lock()
	cancel := a.rootCancel
	boardCancel := a.boardCancel
	sessionCancel := a.sessionCancel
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
}

// Restore signs in from persisted tokens and loads the last workspace.
func (a *App) Restore(ctx context.Context) error {
	if a.auth == nil || !a.auth.Authenticated() {
		return nil
	}
	a.update(func(s *State) { s.Phase = PhaseLoading })
	refreshFailed := false
	if _, err := a.auth.RefreshNow(ctx); err != nil {
		if isUnauthenticated(err) {
			a.clearSession("登录已过期，请重新登录")
			return err
		}
		refreshFailed = true
		a.setOffline(err)
	}
	workspaces, err := a.auth.ListWorkspaces(ctx)
	if err != nil {
		if isUnauthenticated(err) && !refreshFailed {
			a.clearSession("登录已过期，请重新登录")
			return err
		}
		a.setOffline(err)
		a.update(func(s *State) { s.Phase = PhaseReady })
		a.restoreCachedWorkspaces(ctx)
		return err
	}
	a.setWorkspaces(workspaces)
	a.update(func(s *State) { s.Phase = PhaseReady })
	if id := a.currentWorkspace(); id != "" {
		_ = a.SelectWorkspace(ctx, id)
	}
	a.drainPendingLinks(ctx)
	return nil
}

// Login authenticates, stores the token, lists workspaces and selects the
// first one.
func (a *App) Login(ctx context.Context, email, password string) error {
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
	a.update(func(s *State) {
		s.Phase = PhaseReady
		s.UserName = tokens.UserName
		s.LastError = ""
		s.Offline = false
	})
	a.setWorkspaces(workspaces)
	if id := a.currentWorkspace(); id != "" {
		err := a.SelectWorkspace(ctx, id)
		a.drainPendingLinks(ctx)
		return err
	}
	a.drainPendingLinks(ctx)
	return nil
}
