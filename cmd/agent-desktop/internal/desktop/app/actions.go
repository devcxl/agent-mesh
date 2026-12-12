package app

import (
	"context"
	"errors"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/approvals"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/kanban"
)

// LoginAsync runs Login with a bounded context and reports errors as banners.
func (a *App) LoginAsync(email, password string) {
	go func() {
		ctx, cancel := a.actionContext(45 * time.Second)
		defer cancel()
		_ = a.Login(ctx, email, password)
	}()
}

// Logout revokes the session, clears local state and wipes the offline cache
// so the next account on this machine cannot read the previous user's data.
func (a *App) Logout(ctx context.Context) error {
	a.cancelStreams()
	var err error
	if a.auth != nil {
		err = a.auth.Logout(ctx)
	}
	// Flip the phase first so queued cache writes bail out, then wipe SQLite.
	a.clearSession("")
	if a.cache != nil {
		if cerr := a.cache.Clear(ctx); cerr != nil {
			a.logger.Warn("clear desktop cache failed", "err", cerr)
		}
	}
	a.logger.Info("desktop logged out")
	return err
}

// LogoutAsync runs Logout in the background.
func (a *App) LogoutAsync() {
	go func() {
		ctx, cancel := a.actionContext(15 * time.Second)
		defer cancel()
		if err := a.Logout(ctx); err != nil {
			a.logger.Warn("logout failed", "err", err)
		}
	}()
}

func (a *App) clearSession(banner string) {
	a.cancelStreams()
	a.mu.Lock()
	if a.session != nil {
		a.session.Reset("", "")
	}
	if a.inbox != nil {
		*a.inbox = approvals.State{}
	}
	a.pendingApproval = ""
	a.mu.Unlock()
	a.update(func(s *State) {
		s.Phase = PhaseLoggedOut
		s.UserName = ""
		s.Workspaces = nil
		s.CurrentWorkspace = ""
		s.PendingApprovals = 0
		s.Board = BoardState{Source: SourceNone, Kanban: kanban.New()}
		s.Approvals = ApprovalsState{Source: SourceNone}
		s.Tags = TagsState{Source: SourceNone}
		s.Admin = AdminState{Section: AdminSectionWorkspaces}
		s.TaskGraph = TaskGraphState{}
		s.Session = SessionState{Source: SourceNone, FollowEnd: true}
		s.Sessions = SessionsState{Filter: hubclient.SessionFilterAll, PageSize: defaultSessionPageSize, Source: SourceNone}
		s.Files = FilesState{Filter: FileFilterAll, Source: SourceNone}
		s.Preview = nil
		s.Account = Account{}
		s.Passkeys = PasskeysState{}
		s.Banner = banner
	})
}

func (a *App) setWorkspaces(list []hubclient.Workspace) {
	a.update(func(s *State) {
		s.Workspaces = make([]Workspace, 0, len(list))
		for _, ws := range list {
			s.Workspaces = append(s.Workspaces, Workspace{
				ID:                    ws.ID,
				Name:                  ws.Name,
				Description:           ws.Description,
				Status:                ws.Status,
				Mode:                  ws.Mode,
				MonthlyBudgetUSD:      ws.MonthlyBudgetUSD,
				MaxConcurrentSessions: ws.MaxConcurrentSessions,
			})
		}
		if s.CurrentWorkspace == "" && len(s.Workspaces) > 0 {
			s.CurrentWorkspace = s.Workspaces[0].ID
		}
	})
}

func (a *App) currentWorkspace() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.state.CurrentWorkspace
}

// SelectWorkspace switches the active workspace, loads the cached snapshot
// first, then refreshes from the Hub and opens the live board stream.
func (a *App) SelectWorkspace(ctx context.Context, workspaceID string) error {
	if workspaceID == "" {
		return errors.New("app: empty workspace id")
	}
	a.cancelBoardStream()
	// The old session stream belongs to the previous workspace and would keep
	// writing into the new one's panel.
	a.cancelSessionStream()
	a.mu.Lock()
	// Increment the epoch and install the new workspace in one critical
	// section so two overlapping switches cannot leave the state pointing at
	// the older workspace while a newer refresh runs.
	a.workspaceEpoch++
	epoch := a.workspaceEpoch
	if a.inbox != nil {
		*a.inbox = approvals.State{}
	}
	if a.session != nil {
		a.session.Reset("", "")
	}
	a.state.CurrentWorkspace = workspaceID
	a.state.Board = BoardState{Source: SourceNone, Kanban: kanban.New()}
	a.state.Approvals = ApprovalsState{Source: SourceNone}
	a.state.Tags = TagsState{Source: SourceNone}
	a.state.Admin = AdminState{Section: AdminSectionWorkspaces}
	a.state.TaskGraph = TaskGraphState{}
	a.state.Session = SessionState{Source: SourceNone, FollowEnd: true}
	a.state.Sessions = SessionsState{Filter: hubclient.SessionFilterAll, PageSize: defaultSessionPageSize, Source: SourceNone}
	a.state.Files = FilesState{Filter: FileFilterAll, Source: SourceNone}
	a.state.Preview = nil
	a.state.Passkeys = PasskeysState{}
	a.state.Tab = TabBoard
	a.state.UpdatedAt = a.now()
	a.mu.Unlock()
	a.publish()
	a.loadCached(ctx, workspaceID, epoch)
	err := a.refreshWorkspace(ctx, workspaceID, epoch)
	if a.workspaceIsCurrent(workspaceID, epoch) {
		a.startBoardStream(workspaceID)
	}
	return err
}

// workspaceIsCurrent reports whether ws (captured under epoch) is still the
// active workspace. Stale async responses use it to avoid clobbering newer UI
// state after a quick workspace switch.
func (a *App) workspaceIsCurrent(workspaceID string, epoch uint64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.workspaceEpoch == epoch && a.state.CurrentWorkspace == workspaceID
}

// SelectWorkspaceAsync is the UI entry point for the workspace switcher.
func (a *App) SelectWorkspaceAsync(workspaceID string) {
	go func() {
		ctx, cancel := a.actionContext(30 * time.Second)
		defer cancel()
		if err := a.SelectWorkspace(ctx, workspaceID); err != nil {
			a.logger.Warn("workspace switch failed", "workspace", workspaceID, "err", err)
		}
	}()
}

// SetTab switches the main panel and refreshes its data when needed. Opening
// the session panel marks the session read and resumes follow-end.
func (a *App) SetTab(tab Tab) {
	a.mu.Lock()
	if a.session != nil {
		a.session.SetFocused(tab == TabSessions)
	}
	a.mu.Unlock()
	a.update(func(s *State) {
		s.Tab = tab
		if tab == TabSessions {
			s.Session.Unread = false
			s.Session.FollowEnd = true
		}
	})
	if tab == TabApprovals {
		a.RefreshApprovalsAsync()
	}
	if tab == TabTags {
		a.RefreshTagsAsync()
	}
	if tab == TabSessions {
		a.RefreshSessionsAsync()
	}
	if tab == TabFiles {
		a.RefreshFilesAsync()
	}
	if tab == TabAdmin {
		a.RefreshAdmin()
	}
	if tab == TabSettings {
		a.RefreshPasskeysAsync()
	}
}

// RefreshAsync reloads the active workspace and node status.
func (a *App) RefreshAsync() {
	go func() {
		ctx, cancel := a.actionContext(30 * time.Second)
		defer cancel()
		a.mu.Lock()
		id, epoch := a.state.CurrentWorkspace, a.workspaceEpoch
		a.mu.Unlock()
		if id != "" {
			_ = a.refreshWorkspace(ctx, id, epoch)
		}
	}()
}

// HandleDeepLink parses and routes an agentmesh:// URL. The caller focuses the
// window; this method only changes application state.
func (a *App) HandleDeepLink(ctx context.Context, raw string) error {
	link, err := ParseDeepLink(raw)
	if err != nil {
		return err
	}
	a.mu.Lock()
	ready := a.state.Phase == PhaseReady
	a.mu.Unlock()
	if !ready {
		a.mu.Lock()
		a.pendingLinks = append(a.pendingLinks, raw)
		a.mu.Unlock()
		return nil
	}
	return a.applyDeepLink(ctx, link)
}

func (a *App) applyDeepLink(ctx context.Context, link DeepLink) error {
	if link.WorkspaceID != "" {
		if link.WorkspaceID != a.currentWorkspace() {
			if err := a.SelectWorkspace(ctx, link.WorkspaceID); err != nil {
				return err
			}
		}
	}
	if link.SessionID != "" {
		a.FocusSession(link.SessionID)
	}
	if link.ApprovalID != "" {
		a.OpenApproval(link.ApprovalID)
		return nil
	}
	if link.TaskID != "" && link.SessionID == "" {
		a.update(func(s *State) { s.Tab = TabBoard })
		a.SelectTask(link.TaskID)
	}
	return nil
}

// restoreCachedWorkspaces rebuilds the workspace switcher from cached boards
// when the Hub is unreachable at launch, then opens the cached board.
func (a *App) restoreCachedWorkspaces(ctx context.Context) {
	if a.cache == nil {
		return
	}
	ids, err := a.cache.ListWorkspaceIDs(ctx)
	if err != nil || len(ids) == 0 {
		return
	}
	list := make([]hubclient.Workspace, 0, len(ids))
	for _, id := range ids {
		list = append(list, hubclient.Workspace{ID: id, Name: id})
	}
	a.setWorkspaces(list)
	a.update(func(s *State) {
		s.CurrentWorkspace = ids[0]
		s.Tab = TabBoard
	})
	a.mu.Lock()
	a.workspaceEpoch++
	epoch := a.workspaceEpoch
	a.mu.Unlock()
	a.loadCached(ctx, ids[0], epoch)
	a.loadCachedApprovals(ctx, ids[0], epoch)
	if a.workspaceIsCurrent(ids[0], epoch) {
		a.startBoardStream(ids[0])
	}
}

func (a *App) drainPendingLinks(ctx context.Context) {
	a.mu.Lock()
	links := a.pendingLinks
	a.pendingLinks = nil
	a.mu.Unlock()
	for _, raw := range links {
		link, err := ParseDeepLink(raw)
		if err != nil {
			a.logger.Warn("ignoring invalid deep link", "url", raw, "err", err)
			continue
		}
		if err := a.applyDeepLink(ctx, link); err != nil {
			a.logger.Warn("deep link failed", "url", raw, "err", err)
		}
	}
}

// HandleArgs routes any agentmesh:// URLs in a command line.
func (a *App) HandleArgs(ctx context.Context, args []string) {
	for _, arg := range args {
		if err := a.HandleDeepLink(ctx, arg); err != nil && !errors.Is(err, ErrNotDeepLink) {
			a.logger.Warn("command line URL rejected", "arg", arg, "err", err)
		}
	}
}

func (a *App) actionContext(timeout time.Duration) (context.Context, context.CancelFunc) {
	a.mu.Lock()
	root := a.rootCtx
	a.mu.Unlock()
	if root == nil {
		root = context.Background()
	}
	return context.WithTimeout(root, timeout)
}

func (a *App) setOffline(err error) {
	a.update(func(s *State) {
		s.Offline = true
		s.Banner = i18n.T("offline.banner")
		s.LastError = hubclient.DescribeError(err)
	})
}

func (a *App) clearOffline() {
	a.update(func(s *State) {
		s.Offline = false
		// Preserve an action error/notice: a successful refresh must not make
		// a failed write look like it succeeded. Only the offline banner is
		// tied to this transition.
		if s.Banner == i18n.T("offline.banner") {
			s.Banner = ""
		}
	})
}

func isUnauthenticated(err error) bool {
	return hubclient.IsUnauthenticated(err)
}

// PendingApprovals is the tray/notification count.
func (a *App) PendingApprovals() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.state.PendingApprovals
}
