package app

import (
	"strings"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/approvals"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

// OpenApproval focuses the approval panel and selects one item. It is used by
// deep links and by approval jump buttons on tool blocks.
func (a *App) OpenApproval(approvalID string) { a.SelectApproval(approvalID) }

// SelectApproval selects an inbox item, clearing the filter when the item is
// outside it. The id is remembered until a refresh can resolve it.
func (a *App) SelectApproval(approvalID string) {
	approvalID = strings.TrimSpace(approvalID)
	if approvalID == "" {
		return
	}
	a.mu.Lock()
	if a.inbox == nil {
		a.mu.Unlock()
		return
	}
	found := a.inbox.Select(approvalID)
	if !found {
		a.inbox.ClearFilter()
		found = a.inbox.Select(approvalID)
	}
	if found {
		a.pendingApproval = ""
	} else {
		a.pendingApproval = approvalID
	}
	a.mirrorApprovalsLocked()
	a.state.Tab = TabApprovals
	a.state.UpdatedAt = a.now()
	a.mu.Unlock()
	a.publish()
	if !found {
		a.RefreshApprovalsAsync()
	}
}

// FilterApprovalsBySession restricts the inbox to one session.
func (a *App) FilterApprovalsBySession(sessionID string) {
	a.mu.Lock()
	if a.inbox != nil {
		a.inbox.Filter.SessionID = strings.TrimSpace(sessionID)
		a.inbox.SetFilter(a.inbox.Filter)
		a.mirrorApprovalsLocked()
	}
	a.state.UpdatedAt = a.now()
	a.mu.Unlock()
	a.publish()
}

// ToggleApprovalSessionFilter flips "only the current session".
func (a *App) ToggleApprovalSessionFilter() {
	a.mu.Lock()
	if a.inbox != nil {
		sessionID := a.state.Session.SessionID
		if sessionID != "" && a.inbox.Filter.SessionID == sessionID {
			a.inbox.Filter.SessionID = ""
		} else if sessionID != "" {
			a.inbox.Filter.SessionID = sessionID
		} else {
			a.inbox.Filter.SessionID = ""
		}
		a.inbox.SetFilter(a.inbox.Filter)
		a.mirrorApprovalsLocked()
	}
	a.state.UpdatedAt = a.now()
	a.mu.Unlock()
	a.publish()
}

// ClearApprovalFilter resets the inbox filter.
func (a *App) ClearApprovalFilter() {
	a.mu.Lock()
	if a.inbox != nil {
		a.inbox.ClearFilter()
		a.mirrorApprovalsLocked()
	}
	a.state.UpdatedAt = a.now()
	a.mu.Unlock()
	a.publish()
}

// ResolveApprovalAsync validates a decision, removes the item optimistically,
// calls the Hub, and rolls the item back on failure. Offline and cached panels
// are read-only.
func (a *App) ResolveApprovalAsync(approvalID, decision, modifiedArgumentsJSON, note string) {
	approvalID = strings.TrimSpace(approvalID)
	dec, err := approvals.ParseDecision(decision)
	if err != nil {
		a.update(func(s *State) { s.Approvals.Notice = i18n.T("approval.notice.invalidDecision") })
		return
	}
	normalizedArgs := ""
	if dec == approvals.ModifiedApproved {
		normalizedArgs, err = approvals.ValidateModifiedArguments(modifiedArgumentsJSON)
		if err != nil {
			a.update(func(s *State) { s.Approvals.Notice = i18n.T("approval.notice.invalidArgs", err.Error()) })
			return
		}
	}
	note = strings.TrimSpace(note)
	if dec == approvals.Rejected && note == "" {
		a.update(func(s *State) { s.Approvals.Notice = i18n.T("approval.notice.reasonRequired") })
		return
	}

	a.mu.Lock()
	if a.state.ApprovalReadOnly() {
		a.state.Approvals.Notice = i18n.T("approval.notice.offline")
		a.state.UpdatedAt = a.now()
		a.mu.Unlock()
		a.publish()
		return
	}
	if a.approvalActions == nil {
		a.state.Approvals.Notice = i18n.T("approval.notice.noService")
		a.state.UpdatedAt = a.now()
		a.mu.Unlock()
		a.publish()
		return
	}
	if a.inbox == nil {
		a.mu.Unlock()
		return
	}
	item, ok := a.inbox.Item(approvalID)
	if !ok {
		a.state.Approvals.Notice = i18n.T("approval.notice.gone")
		a.state.UpdatedAt = a.now()
		a.mu.Unlock()
		a.publish()
		return
	}
	workspaceID := item.WorkspaceID
	if workspaceID == "" {
		workspaceID = a.state.CurrentWorkspace
	}
	removal, _ := a.inbox.BeginResolve(approvalID)
	a.inbox.Notice = ""
	a.mirrorApprovalsLocked()
	a.state.UpdatedAt = a.now()
	api := a.approvalActions
	a.mu.Unlock()
	a.publish()

	key := approvals.IdempotencyKey(approvalID, dec, normalizedArgs, note)
	go func() {
		ctx, cancel := a.actionContext(30 * time.Second)
		defer cancel()
		res, err := api.ResolveApproval(ctx, workspaceID, approvalID, string(dec), normalizedArgs, note, key)
		a.mu.Lock()
		if err != nil {
			if a.inbox != nil {
				a.inbox.Rollback(removal)
				a.inbox.Notice = i18n.T("approval.notice.rollback", hubclient.DescribeError(err))
			}
			a.mirrorApprovalsLocked()
			a.state.UpdatedAt = a.now()
			a.mu.Unlock()
			a.publish()
			a.logger.Warn("resolve approval failed", "approval", approvalID, "err", err)
			return
		}
		if a.inbox != nil {
			a.inbox.Commit(removal)
			a.inbox.Notice = approvalNotice(dec, res)
		}
		a.mirrorApprovalsLocked()
		a.state.UpdatedAt = a.now()
		sessionAffected := a.state.Session.SessionID != "" && a.state.Session.SessionID == item.SessionID
		a.mu.Unlock()
		a.publish()
		if res.BatchWoken && sessionAffected {
			a.RefreshSession()
		}
	}()
}

func approvalNotice(dec approvals.Decision, res hubclient.ResolveApprovalResult) string {
	if !res.WonCAS {
		return i18n.T("approval.notice.otherDevice")
	}
	switch dec {
	case approvals.ModifiedApproved:
		return i18n.T("approval.notice.modifiedApproved")
	case approvals.Rejected:
		return i18n.T("approval.notice.rejected")
	default:
		return i18n.T("approval.notice.approved")
	}
}

// mirrorApprovalsLocked copies the pure inbox into the view state and updates
// the tray/notification count. The caller holds a.mu.
func (a *App) mirrorApprovalsLocked() {
	if a.inbox == nil {
		return
	}
	a.state.Approvals.Items = append([]hubclient.Approval(nil), a.inbox.Items...)
	a.state.Approvals.Filter = a.inbox.Filter
	a.state.Approvals.Selected = a.inbox.Selected
	a.state.Approvals.Notice = a.inbox.Notice
	a.state.Approvals.Pending = a.inbox.PendingCount()
	a.state.PendingApprovals = a.inbox.PendingCount()
	a.mirrorSessionApprovalsLocked()
}

// mirrorSessionApprovalsLocked links pending approvals to the focused
// session's blocks and checkpoints. The caller holds a.mu.
func (a *App) mirrorSessionApprovalsLocked() {
	if a.inbox == nil || a.session == nil || a.state.Session.SessionID == "" {
		return
	}
	pending := pendingApprovalItems(a.inbox.Items)
	a.session.LinkApprovals(pending)
	sessionID := a.state.Session.SessionID
	refs := make([]CheckpointRef, 0, 2+len(a.state.Session.CheckpointList))
	seen := map[string]bool{}
	// Listed checkpoints first (newest first from the Hub) ...
	if a.state.Session.CheckpointSessionID == sessionID {
		for _, cp := range a.state.Session.CheckpointList {
			if cp.ID == "" || seen[cp.ID] {
				continue
			}
			seen[cp.ID] = true
			refs = append(refs, cp)
		}
	}
	// ... then approval-pinned checkpoints the list did not already cover.
	for _, item := range pending {
		if item.SessionID != sessionID || item.CheckpointID == "" || seen[item.CheckpointID] {
			continue
		}
		seen[item.CheckpointID] = true
		label := item.ToolName
		if label == "" {
			label = i18n.T("approval.checkpoint.pending")
		}
		refs = append(refs, CheckpointRef{ID: item.CheckpointID, Label: label, FromApproval: true})
	}
	a.state.Session.Checkpoints = refs
	snapshot := a.session.Snapshot()
	if snapshot.SessionID != sessionID {
		// The view was seeded without a live store (tests, or a deep link
		// before FocusSession). Keep it and only link checkpoints.
		return
	}
	prev := a.state.Session
	a.state.Session = sessionStateFrom(snapshot, prev)
	a.state.Session.Checkpoints = refs
	a.state.Session.CheckpointList = prev.CheckpointList
	a.state.Session.CheckpointSessionID = prev.CheckpointSessionID
	a.state.Session.CheckpointsLoading = prev.CheckpointsLoading
	a.state.Session.CheckpointsErr = prev.CheckpointsErr
	a.state.Session.CheckpointsLoadedAt = prev.CheckpointsLoadedAt
	a.state.Session.Source = prev.Source
	a.state.Session.LastEventID = prev.LastEventID
	a.state.Session.FollowEnd = prev.FollowEnd
	a.state.Session.LoadedAt = prev.LoadedAt
	a.state.Session.Restore = prev.Restore
	a.state.Session.RestoreStatus = prev.RestoreStatus
	if prev.Err != "" && a.state.Session.Err == "" {
		a.state.Session.Err = prev.Err
	}
}
