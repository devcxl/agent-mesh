package app

import (
	"sync"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

// defaultGraphSyncDebounce coalesces a burst of dependency/review board deltas
// (e.g. one decompose yields several child upserts plus the task_decomposed
// delta) into a single TaskGraph reload.
const defaultGraphSyncDebounce = 200 * time.Millisecond

// graphSyncDebouncer delays a per-task graph refresh until the burst settles.
// A zero delay fires synchronously, which keeps unit tests deterministic.
type graphSyncDebouncer struct {
	delay time.Duration
	fire  func(taskID string)

	mu      sync.Mutex
	timer   *time.Timer
	taskID  string
	stopped bool
}

func newGraphSyncDebouncer(delay time.Duration, fire func(taskID string)) *graphSyncDebouncer {
	return &graphSyncDebouncer{delay: delay, fire: fire}
}

// Schedule replaces the pending task id and restarts the settle timer.
func (d *graphSyncDebouncer) Schedule(taskID string) {
	if d == nil || taskID == "" {
		return
	}
	d.mu.Lock()
	if d.stopped {
		d.mu.Unlock()
		return
	}
	d.taskID = taskID
	if d.timer != nil {
		d.timer.Stop()
		d.timer = nil
	}
	if d.delay <= 0 {
		id := d.taskID
		d.taskID = ""
		d.mu.Unlock()
		if d.fire != nil {
			d.fire(id)
		}
		return
	}
	d.timer = time.AfterFunc(d.delay, d.flush)
	d.mu.Unlock()
}

func (d *graphSyncDebouncer) flush() {
	d.mu.Lock()
	id := d.taskID
	d.taskID = ""
	d.timer = nil
	d.mu.Unlock()
	if id != "" && d.fire != nil {
		d.fire(id)
	}
}

// Reset re-enables a stopped debouncer. Logout stops it to drop pending
// refreshes; a later login in the same process must make it usable again.
func (d *graphSyncDebouncer) Reset() {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.stopped = false
	d.taskID = ""
	if d.timer != nil {
		d.timer.Stop()
		d.timer = nil
	}
	d.mu.Unlock()
}

// Stop cancels any pending refresh; safe to call multiple times.
func (d *graphSyncDebouncer) Stop() {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.stopped = true
	if d.timer != nil {
		d.timer.Stop()
		d.timer = nil
	}
	d.taskID = ""
	d.mu.Unlock()
}

// handleTaskGraphBoardEvent reconciles typed dependency/review board deltas:
// it patches the cached review/parent fields and schedules a graph reload for
// the selected task. Unknown kinds and stale cursors are ignored.
func (a *App) handleTaskGraphBoardEvent(event hubclient.BoardEvent) {
	deps := event.Deps
	if deps == nil {
		return
	}
	if deps.WorkspaceID != "" && deps.WorkspaceID != a.currentWorkspace() {
		return
	}
	if a.staleDepsEvent(event.EventID) {
		return
	}

	a.applyDepsPatch(*deps)

	a.mu.Lock()
	selected := a.state.Board.Kanban.Selected
	a.mu.Unlock()
	if !deps.Affects(selected) {
		return
	}
	a.scheduleGraphRefresh(selected)
}

// staleDepsEvent records the last applied dependency cursor and reports whether
// an event is a replay of one already seen. Non-cursor ids (tests, legacy
// senders) never mark the stream stale.
func (a *App) staleDepsEvent(eventID string) bool {
	if eventID == "" {
		return false
	}
	cursor, err := protocol.ParseCursor(eventID)
	if err != nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.depsCursor.IsZero() && cursor.Compare(a.depsCursor) <= 0 {
		return true
	}
	a.depsCursor = cursor
	return false
}

func (a *App) scheduleGraphRefresh(taskID string) {
	if a.graphSync == nil {
		a.RefreshTaskGraphAsync(taskID)
		return
	}
	a.graphSync.Schedule(taskID)
}

// applyDepsPatch merges review/parent fields into the cached board snapshot and
// kanban card so the task detail renders the new state without a refetch.
func (a *App) applyDepsPatch(deps hubclient.BoardDepsEvent) {
	if deps.TaskID == "" {
		return
	}
	a.update(func(s *State) {
		for i := range s.Board.Snapshot.Tasks {
			task := &s.Board.Snapshot.Tasks[i]
			if task.ID != deps.TaskID {
				continue
			}
			switch deps.Kind {
			case hubclient.BoardKindReviewRejected:
				task.ReviewNote = deps.ReviewNote
				if deps.ParentTaskID != "" {
					task.ParentTaskID = deps.ParentTaskID
				}
			case hubclient.BoardKindReviewResubmitted:
				task.ReviewNote = ""
			}
			break
		}
		if card := s.Board.Kanban.Cards[deps.TaskID]; card != nil {
			switch deps.Kind {
			case hubclient.BoardKindReviewRejected:
				card.ReviewNote = deps.ReviewNote
				if deps.ParentTaskID != "" {
					card.ParentTaskID = deps.ParentTaskID
				}
			case hubclient.BoardKindReviewResubmitted:
				card.ReviewNote = ""
			}
		}
		s.Board.Source = SourceLive
		s.Board.LoadedAt = a.now()
	})
}
