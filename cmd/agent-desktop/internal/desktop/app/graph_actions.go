package app

import (
	"context"
	"strings"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

// RefreshTaskGraphAsync reloads the dependency/review snapshot for taskID.
func (a *App) RefreshTaskGraphAsync(taskID string) {
	if a.taskGraph == nil || taskID == "" {
		return
	}
	workspaceID := a.currentWorkspace()
	if workspaceID == "" {
		return
	}
	a.update(func(s *State) {
		if s.TaskGraph.TaskID != taskID {
			s.TaskGraph.TaskID = taskID
			s.TaskGraph.Graph = hubclient.TaskGraph{}
			s.TaskGraph.Err = ""
			s.TaskGraph.LoadedAt = time.Time{}
			s.TaskGraph.ReviewNote = ""
			s.TaskGraph.OverrideNote = ""
		}
		s.TaskGraph.Loading = true
		s.TaskGraph.Err = ""
	})
	go func() {
		ctx, cancel := a.actionContext(20 * time.Second)
		defer cancel()
		graph, err := a.taskGraph.GetTaskGraph(ctx, workspaceID, taskID)
		if err != nil {
			a.update(func(s *State) {
				if s.TaskGraph.TaskID == taskID {
					s.TaskGraph.Loading = false
					s.TaskGraph.Err = describeActionError(err)
				}
			})
			return
		}
		a.update(func(s *State) {
			if s.TaskGraph.TaskID != taskID {
				return
			}
			s.TaskGraph.Graph = graph
			s.TaskGraph.Loading = false
			s.TaskGraph.Err = ""
			s.TaskGraph.LoadedAt = a.now()
			if !graph.OverrideNeeded && graph.StartAllowed {
				s.TaskGraph.OverrideNote = ""
			}
		})
	}()
}

// SetTaskGraphReviewNote stores the review feedback draft. Reject requires a
// non-empty note, matching the Hub's validation.
func (a *App) SetTaskGraphReviewNote(note string) {
	a.update(func(s *State) { s.TaskGraph.ReviewNote = note })
}

// SetTaskGraphOverrideNote stores the dependency-override justification draft.
func (a *App) SetTaskGraphOverrideNote(note string) {
	a.update(func(s *State) { s.TaskGraph.OverrideNote = note })
}

// AddDependency links one prerequisite task and refreshes the graph.
func (a *App) AddDependency(taskID, dependsOnTaskID string) {
	a.mutateGraph(taskID, func(ctx context.Context, workspaceID string) (hubclient.TaskGraph, string, error) {
		graph, added, skipped, err := a.taskGraph.AddTaskDependencies(ctx, workspaceID, taskID, []string{dependsOnTaskID}, newIdempotencyKey())
		if err != nil {
			return hubclient.TaskGraph{}, "", err
		}
		switch {
		case len(added) > 0:
			return graph, i18n.T("graph.notice.added"), nil
		case len(skipped) > 0:
			return graph, i18n.T("graph.notice.exists"), nil
		default:
			return graph, i18n.T("graph.notice.unchanged"), nil
		}
	})
}

// RemoveDependency deletes one prerequisite edge.
func (a *App) RemoveDependency(taskID, dependsOnTaskID string) {
	a.mutateGraph(taskID, func(ctx context.Context, workspaceID string) (hubclient.TaskGraph, string, error) {
		graph, err := a.taskGraph.RemoveTaskDependency(ctx, workspaceID, taskID, dependsOnTaskID, newIdempotencyKey())
		if err != nil {
			return hubclient.TaskGraph{}, "", err
		}
		return graph, i18n.T("graph.notice.removed"), nil
	})
}

// DecomposeTask creates subtasks from the planner draft (titles plus optional
// intra-batch dependencies).
func (a *App) DecomposeTask(taskID string, specs []hubclient.SubtaskInput) {
	if len(specs) == 0 {
		a.update(func(s *State) { s.TaskGraph.Notice = i18n.T("graph.notice.needSubtask") })
		return
	}
	for _, spec := range specs {
		if strings.TrimSpace(spec.Title) == "" {
			a.update(func(s *State) { s.TaskGraph.Notice = i18n.T("graph.notice.emptySubtask") })
			return
		}
	}
	a.mutateGraph(taskID, func(ctx context.Context, workspaceID string) (hubclient.TaskGraph, string, error) {
		graph, created, err := a.taskGraph.DecomposeTask(ctx, hubclient.DecomposeInput{
			WorkspaceID:    workspaceID,
			TaskID:         taskID,
			Subtasks:       specs,
			IdempotencyKey: newIdempotencyKey(),
		})
		if err != nil {
			return hubclient.TaskGraph{}, "", err
		}
		return graph, i18n.T("graph.notice.created", len(created)), nil
	})
}

// RejectReview records the review note and sends the task back for rework.
func (a *App) RejectReview(taskID, note string) {
	if a.taskGraph == nil {
		return
	}
	note = strings.TrimSpace(note)
	a.mu.Lock()
	readOnly := a.state.TaskGraphReadOnly()
	a.mu.Unlock()
	if readOnly {
		a.update(func(s *State) { s.TaskGraph.Notice = i18n.T("graph.notice.offlineReview") })
		return
	}
	if note == "" {
		a.update(func(s *State) { s.TaskGraph.Notice = i18n.T("graph.notice.reasonRequired") })
		return
	}
	workspaceID := a.currentWorkspace()
	a.update(func(s *State) { s.TaskGraph.ReviewNote = note; s.TaskGraph.Loading = true })
	go func() {
		ctx, cancel := a.actionContext(20 * time.Second)
		defer cancel()
		res, err := a.taskGraph.RejectReview(ctx, workspaceID, taskID, note, newIdempotencyKey())
		if err != nil {
			a.update(func(s *State) {
				s.TaskGraph.Loading = false
				s.TaskGraph.Notice = i18n.T("graph.notice.rejectFailed", describeActionError(err))
			})
			return
		}
		a.update(func(s *State) {
			s.TaskGraph.Loading = false
			s.TaskGraph.ReviewNote = ""
			s.TaskGraph.Notice = i18n.T("graph.notice.rejected")
			if res.Task.ID == "" {
				return
			}
			s.Board.Kanban.ApplyTask(res.Task)
			upsertSnapshotTask(&s.Board.Snapshot, res.Task)
		})
		a.RefreshBoard()
		a.RefreshTaskGraphAsync(taskID)
	}()
}

// ResubmitReview clears a rejection and returns the task to review.
func (a *App) ResubmitReview(taskID string) {
	if a.taskGraph == nil {
		return
	}
	a.mu.Lock()
	readOnly := a.state.TaskGraphReadOnly()
	a.mu.Unlock()
	if readOnly {
		a.update(func(s *State) { s.TaskGraph.Notice = i18n.T("graph.notice.offlineReview") })
		return
	}
	workspaceID := a.currentWorkspace()
	go func() {
		ctx, cancel := a.actionContext(20 * time.Second)
		defer cancel()
		task, err := a.taskGraph.ResubmitReview(ctx, workspaceID, taskID, newIdempotencyKey())
		if err != nil {
			a.update(func(s *State) { s.TaskGraph.Notice = i18n.T("graph.notice.resubmitFailed", describeActionError(err)) })
			return
		}
		a.update(func(s *State) {
			s.TaskGraph.Notice = i18n.T("graph.notice.resubmitted")
			if task.ID == "" {
				return
			}
			s.Board.Kanban.ApplyTask(task)
			upsertSnapshotTask(&s.Board.Snapshot, task)
		})
		a.RefreshBoard()
		a.RefreshTaskGraphAsync(taskID)
	}()
}

// RequestStartOverride opens the start-blocked confirmation with the graph's
// override token. When the gate already allows the start it falls through to
// the plain run confirmation.
func (a *App) RequestStartOverride(taskID, note string) {
	a.mu.Lock()
	graph := a.state.TaskGraph.Graph
	card := a.state.Board.Kanban.Card(taskID)
	a.mu.Unlock()
	note = strings.TrimSpace(note)
	a.update(func(s *State) { s.TaskGraph.OverrideNote = note })
	if card == nil {
		return
	}
	if graph.TaskID != taskID || !graph.Blocked() || graph.OverrideToken == "" {
		a.RequestRunTask(taskID)
		return
	}
	a.update(func(s *State) {
		s.Board.Dialog = &BoardDialog{
			Kind:              DialogStartOverride,
			TaskID:            taskID,
			TaskTitle:         card.Title,
			AgentID:           card.AssigneeAgentID,
			WorktreeID:        card.WorktreeID,
			PreferredDeviceID: card.PreferredDeviceID,
			OverrideToken:     graph.OverrideToken,
			OverrideNote:      strings.TrimSpace(note),
		}
	})
}

// mutateGraph runs one graph write with the shared offline/permission guards,
// then refreshes the board, graph and timeline on success.
func (a *App) mutateGraph(taskID string, fn func(ctx context.Context, workspaceID string) (hubclient.TaskGraph, string, error)) {
	if a.taskGraph == nil {
		return
	}
	workspaceID := a.currentWorkspace()
	a.mu.Lock()
	readOnly := a.state.TaskGraphReadOnly()
	a.mu.Unlock()
	if workspaceID == "" {
		return
	}
	if readOnly {
		a.update(func(s *State) { s.TaskGraph.Notice = i18n.T("graph.notice.offlineDeps") })
		return
	}
	go func() {
		ctx, cancel := a.actionContext(20 * time.Second)
		defer cancel()
		graph, notice, err := fn(ctx, workspaceID)
		if err != nil {
			a.update(func(s *State) {
				s.TaskGraph.Loading = false
				s.TaskGraph.Notice = i18n.T("graph.notice.opFailed", describeActionError(err))
			})
			a.logger.Warn("task graph write failed", "task", taskID, "err", err)
			return
		}
		a.update(func(s *State) {
			if s.TaskGraph.TaskID == taskID {
				s.TaskGraph.Graph = graph
				s.TaskGraph.Loading = false
				s.TaskGraph.Err = ""
				s.TaskGraph.LoadedAt = a.now()
			}
			s.TaskGraph.Notice = notice
		})
		a.RefreshBoard()
	}()
}
