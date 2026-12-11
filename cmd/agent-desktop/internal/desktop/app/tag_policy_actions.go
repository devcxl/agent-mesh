package app

import (
	"strconv"
	"strings"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

// RefreshTaggingPolicy reloads the workspace classifier policy. A workspace
// without a policy is a normal state (Exists=false), not an error.
func (a *App) RefreshTaggingPolicy() {
	if a.tagging == nil {
		return
	}
	workspaceID := a.currentWorkspace()
	if workspaceID == "" {
		return
	}
	a.mu.Lock()
	offline := a.state.Offline
	a.mu.Unlock()
	if offline {
		a.update(func(s *State) { s.Tags.Policy.Err = i18n.T("tags.policy.offline") })
		return
	}
	a.update(func(s *State) {
		s.Tags.Policy.Loading = true
		s.Tags.Policy.Err = ""
	})
	go a.loadTaggingPolicy(workspaceID)
}

func (a *App) loadTaggingPolicy(workspaceID string) {
	ctx, cancel := a.actionContext(20 * time.Second)
	defer cancel()
	policy, err := a.tagging.GetTaggingPolicy(ctx, workspaceID)
	if err != nil {
		if hubclient.IsNotFound(err) {
			a.update(func(s *State) {
				if s.CurrentWorkspace != workspaceID {
					return
				}
				s.Tags.Policy = TaggingPolicyState{LoadedAt: a.now()}
			})
			return
		}
		a.update(func(s *State) {
			if s.CurrentWorkspace != workspaceID {
				return
			}
			s.Tags.Policy.Loading = false
			s.Tags.Policy.Err = i18n.T("tags.policy.loadFailed", describeActionError(err))
		})
		a.logger.Warn("load tagging policy failed", "workspace", workspaceID, "err", err)
		return
	}
	a.update(func(s *State) {
		if s.CurrentWorkspace != workspaceID {
			return
		}
		s.Tags.Policy.Policy = policy
		s.Tags.Policy.Exists = true
		s.Tags.Policy.Loading = false
		s.Tags.Policy.Err = ""
		s.Tags.Policy.LoadedAt = a.now()
	})
}

// SaveTaggingPolicy writes the workspace policy. The caller passes the whole
// form; a non-zero ExpectedVersion turns a concurrent edit into a reloadable
// conflict instead of a silent overwrite.
func (a *App) SaveTaggingPolicy(in hubclient.TaggingPolicyInput) {
	if a.tagging == nil {
		return
	}
	workspaceID := a.currentWorkspace()
	if workspaceID == "" {
		return
	}
	a.mu.Lock()
	offline := a.state.Offline
	existing := a.state.Tags.Policy
	a.mu.Unlock()
	if offline {
		a.update(func(s *State) { s.Tags.Policy.Notice = i18n.T("tags.policy.offline") })
		return
	}
	in.WorkspaceID = workspaceID
	in.MinConfidence = strings.TrimSpace(in.MinConfidence)
	if in.MinConfidence == "" {
		in.MinConfidence = "0.600"
	}
	confidence, err := strconv.ParseFloat(in.MinConfidence, 64)
	if err != nil || confidence < 0 || confidence > 1 {
		a.update(func(s *State) { s.Tags.Policy.Notice = i18n.T("tags.policy.invalidConfidence") })
		return
	}
	in.MinConfidence = strconv.FormatFloat(confidence, 'f', 3, 64)
	if in.MaxTags < 1 || in.MaxTags > 20 {
		a.update(func(s *State) { s.Tags.Policy.Notice = i18n.T("tags.policy.invalidMaxTags") })
		return
	}
	if in.ExpectedVersion == 0 && existing.Exists {
		in.ExpectedVersion = existing.Policy.Version
	}
	// The panel does not edit model binding; preserve the read-only values the
	// Hub derived so a save never silently unbinds the classifier.
	if in.ModelID == "" && existing.Exists {
		in.ModelID = existing.Policy.ModelID
		in.ModelProviderID = existing.Policy.ModelProviderID
	}
	if in.ClassifierKind == "" && existing.Exists {
		in.ClassifierKind = existing.Policy.ClassifierKind
	}
	if in.Strategy == "" && existing.Exists {
		in.Strategy = existing.Policy.Strategy
	}
	in.IdempotencyKey = newIdempotencyKey()
	go func() {
		ctx, cancel := a.actionContext(20 * time.Second)
		defer cancel()
		res, err := a.tagging.UpsertTaggingPolicy(ctx, in)
		if err != nil {
			if hubclient.IsPolicyConflict(err) {
				a.update(func(s *State) {
					s.Tags.Policy.Notice = i18n.T("tags.policy.conflict")
				})
				a.RefreshTaggingPolicy()
				return
			}
			a.update(func(s *State) {
				s.Tags.Policy.Notice = i18n.T("tags.policy.saveFailed", describeActionError(err))
			})
			a.logger.Warn("save tagging policy failed", "workspace", workspaceID, "err", err)
			return
		}
		a.update(func(s *State) {
			s.Tags.Policy.Policy = res.Policy
			s.Tags.Policy.Exists = true
			s.Tags.Policy.Loading = false
			s.Tags.Policy.Err = ""
			s.Tags.Policy.LoadedAt = a.now()
			s.Tags.Policy.Notice = i18n.T("tags.policy.saved", res.Policy.Version)
		})
	}()
}

// ReclassifyTask forces one classification run for the task. It is disabled
// unless the workspace policy is enabled and bound to a model.
func (a *App) ReclassifyTask(taskID string) {
	if a.tagging == nil || taskID == "" {
		return
	}
	workspaceID := a.currentWorkspace()
	if workspaceID == "" {
		return
	}
	a.mu.Lock()
	ready := a.state.PolicyReady()
	a.mu.Unlock()
	if !ready {
		a.update(func(s *State) { s.TaskGraph.Notice = i18n.T("tags.policy.reclassifyDisabled") })
		return
	}
	key := newIdempotencyKey()
	go func() {
		ctx, cancel := a.actionContext(30 * time.Second)
		defer cancel()
		res, err := a.tagging.ReclassifyTask(ctx, workspaceID, taskID, true, key)
		if err != nil {
			a.update(func(s *State) { s.TaskGraph.Notice = i18n.T("tags.policy.reclassifyFailed", describeActionError(err)) })
			a.logger.Warn("reclassify task failed", "task", taskID, "err", err)
			return
		}
		a.update(func(s *State) {
			if res.Queued {
				s.TaskGraph.Notice = i18n.T("tags.policy.reclassifyQueued", res.RunID)
				return
			}
			s.TaskGraph.Notice = i18n.T("tags.policy.reclassifyStatus", res.Status)
		})
	}()
}
