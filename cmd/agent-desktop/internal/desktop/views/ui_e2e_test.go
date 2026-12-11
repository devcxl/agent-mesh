package views

// Real desktop UI gate: drive the actual MyGo login/board views with keyboard
// and pointer events through ui.NewTester, against a real in-process Hub backed
// by PostgreSQL (internal/testhub) and the real app.App + hubclient.Client.
//
// These tests are opt-in because they need a migrated PostgreSQL database and
// take several seconds per login round trip:
//
//	AGENT_MESH_DESKTOP_UI_E2E=1 DATABASE_URL=... \
//	  GOWORK=off go test -race ./internal/desktop/views/... -run UI -v
//
// They exist because the unit gates (rendering a fake app.State and checking a
// field survives two frames) could not catch the password field losing input
// once the real app re-rendered it on every keystroke. Everything below uses
// real RPCs; no Hub response is faked.

import (
	"context"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/internal/testhub"
)

// liveActions implements views.Actions by delegating to the real app.App, the
// same way cmd/agent-desktop's shellActions does in production.
type liveActions struct{ app *app.App }

func (a *liveActions) ConfigureHub(string) string { return "" }
func (a *liveActions) Login(email, password string) {
	a.app.LoginAsync(email, password)
}
func (a *liveActions) Logout()                   { a.app.LogoutAsync() }
func (a *liveActions) SelectWorkspace(id string) { a.app.SelectWorkspaceAsync(id) }
func (a *liveActions) SelectTab(tab app.Tab)     { a.app.SetTab(tab) }
func (a *liveActions) Refresh()                  { a.app.RefreshAsync() }

func (a *liveActions) RefreshBoard()                   { a.app.RefreshBoard() }
func (a *liveActions) SelectTask(id string)            { a.app.SelectTask(id) }
func (a *liveActions) CloseTaskDetail()                { a.app.CloseTaskDetail() }
func (a *liveActions) ToggleTagFilter(id string)       { a.app.ToggleTagFilter(id) }
func (a *liveActions) ToggleUnlabeledFilter()          { a.app.ToggleUnlabeledFilter() }
func (a *liveActions) ToggleColumnCollapsed(id string) { a.app.ToggleColumnCollapsed(id) }
func (a *liveActions) MoveTask(taskID, columnID, beforeID string) {
	a.app.MoveTask(taskID, columnID, beforeID)
}
func (a *liveActions) RequestRunTask(id string)     { a.app.RequestRunTask(id) }
func (a *liveActions) RequestArchiveTask(id string) { a.app.RequestArchiveTask(id) }
func (a *liveActions) ConfirmBoardDialog()          { a.app.ConfirmBoardDialog() }
func (a *liveActions) CancelBoardDialog()           { a.app.CancelBoardDialog() }
func (a *liveActions) RefreshTaskEvents(id string)  { a.app.RefreshTaskEventsAsync(id) }
func (a *liveActions) LoadMoreTaskEvents()          { a.app.LoadMoreTaskEvents() }
func (a *liveActions) CreateTask(columnID, title, description, priority string) {
	a.app.QuickCreateTask(columnID, title, description, priority)
}
func (a *liveActions) OpenSession(id string) { a.app.FocusSession(id) }

func (a *liveActions) RefreshTags() { a.app.RefreshTagsAsync() }
func (a *liveActions) AcceptTagSuggestion(taskID, classifierRunID, tagID, proposedName string) {
	a.app.AcceptTagSuggestion(hubclient.TagSuggestion{
		TaskID:          taskID,
		ClassifierRunID: classifierRunID,
		TagID:           tagID,
		ProposedName:    proposedName,
	})
}
func (a *liveActions) DismissTagSuggestion(taskID, classifierRunID, tagID, proposedName string) {
	a.app.DismissTagSuggestion(hubclient.TagSuggestion{
		TaskID:          taskID,
		ClassifierRunID: classifierRunID,
		TagID:           tagID,
		ProposedName:    proposedName,
	})
}
func (a *liveActions) SelectTag(tagID string) { a.app.SelectTag(tagID) }
func (a *liveActions) ToggleTagsArchived()    { a.app.ToggleTagsArchived() }
func (a *liveActions) UpsertTag(tagID, name, description, color, parentTagID string) {
	a.app.UpsertTag(tagID, name, description, color, parentTagID)
}
func (a *liveActions) ArchiveTag(tagID string, archive bool) { a.app.ArchiveTag(tagID, archive) }

func (a *liveActions) RefreshTaskGraph(taskID string) { a.app.RefreshTaskGraphAsync(taskID) }
func (a *liveActions) AddDependency(taskID, dependsOnTaskID string) {
	a.app.AddDependency(taskID, dependsOnTaskID)
}
func (a *liveActions) RemoveDependency(taskID, dependsOnTaskID string) {
	a.app.RemoveDependency(taskID, dependsOnTaskID)
}
func (a *liveActions) DecomposeTask(taskID string, specs []hubclient.SubtaskInput) {
	a.app.DecomposeTask(taskID, specs)
}
func (a *liveActions) RejectReview(taskID, note string) { a.app.RejectReview(taskID, note) }
func (a *liveActions) ResubmitReview(taskID string)     { a.app.ResubmitReview(taskID) }
func (a *liveActions) RequestStartOverride(taskID, note string) {
	a.app.RequestStartOverride(taskID, note)
}

func (a *liveActions) RefreshSession()          { a.app.RefreshSession() }
func (a *liveActions) ReconnectSession()        { a.app.ReconnectSession() }
func (a *liveActions) SetFollowEnd(follow bool) { a.app.SetFollowEnd(follow) }
func (a *liveActions) ScrollSessionToEnd()      { a.app.ScrollSessionToEnd() }
func (a *liveActions) MarkSessionRead()         { a.app.MarkSessionRead() }
func (a *liveActions) OpenCheckpointPicker()    { a.app.OpenCheckpointPicker() }
func (a *liveActions) RefreshCheckpoints()      { a.app.RefreshCheckpoints() }
func (a *liveActions) SelectCheckpointForRestore(ref app.CheckpointRef) {
	a.app.SelectCheckpointForRestore(ref)
}
func (a *liveActions) RequestRestoreCheckpoint(id string) { a.app.RequestRestoreCheckpoint(id) }
func (a *liveActions) ConfirmRestoreCheckpoint()          { a.app.ConfirmRestoreCheckpoint() }
func (a *liveActions) CancelRestoreCheckpoint()           { a.app.CancelRestoreCheckpoint() }

func (a *liveActions) RefreshApprovals() { a.app.RefreshApprovalsAsync() }
func (a *liveActions) SelectApproval(id string) {
	a.app.SelectApproval(id)
}
func (a *liveActions) ResolveApproval(id, decision, modifiedArgs, note string) {
	a.app.ResolveApprovalAsync(id, decision, modifiedArgs, note)
}
func (a *liveActions) ToggleApprovalSessionFilter() { a.app.ToggleApprovalSessionFilter() }
func (a *liveActions) ClearApprovalFilter()         { a.app.ClearApprovalFilter() }
func (a *liveActions) RestartNode()                 { a.app.RestartNode() }

// uiFixture is a real app + real Hub + headless MyGo window.
type uiFixture struct {
	hub    *testhub.Hub
	client *hubclient.Client
	app    *app.App
	shell  *Shell
	tt     *ui.Tester
}

// newUIFixture wires app.Options exactly like main.withHub and mounts the real
// views.Shell in a MyGo tester. testhub.New skips when DATABASE_URL is unset.
func newUIFixture(t *testing.T) *uiFixture {
	t.Helper()
	if os.Getenv("AGENT_MESH_DESKTOP_UI_E2E") != "1" {
		t.Skip("set AGENT_MESH_DESKTOP_UI_E2E=1 to run the real desktop UI/Hub gate")
	}

	hub := testhub.New(t, testhub.Options{})

	client, err := hubclient.New(hubclient.Config{
		BaseURL:  hub.PublicURL,
		Store:    &hubclient.MemoryTokenStore{},
		DeviceID: "desktop-ui-e2e-" + uuid.NewString(),
	})
	if err != nil {
		t.Fatalf("hubclient.New: %v", err)
	}
	if err := client.Load(context.Background()); err != nil {
		t.Fatalf("hubclient.Load: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
	opts := app.Options{
		HubURL: hub.PublicURL,
		Logger: logger,
	}
	// Same service wiring as cmd/agent-desktop/main.withHub.
	opts.Auth = client
	opts.Board = client
	opts.BoardActions = client
	opts.Approvals = client
	opts.ApprovalActions = client
	opts.Checkpoints = client
	opts.Tagging = client
	opts.TaskGraph = client
	opts.Streams = client

	application := app.New(opts)
	ctx, cancel := context.WithCancel(context.Background())
	application.Start(ctx)
	t.Cleanup(func() {
		application.Stop()
		cancel()
	})

	shell := &Shell{State: application.State, Actions: &liveActions{app: application}}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()

	return &uiFixture{hub: hub, client: client, app: application, shell: shell, tt: tt}
}

// frameUntil pumps real frames (each is a full build/layout/paint of the view)
// until cond holds or the timeout expires. The app mutates state from background
// goroutines, so the UI must be redrawn over time rather than once.
func frameUntil(t *testing.T, tt *ui.Tester, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		tt.Frame()
		if cond() {
			// The state can flip after a frame painted but before cond ran.
			// Render once more so assertions inspect the frame that matches
			// the state which satisfied cond.
			tt.Frame()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func textField(t *testing.T, tt *ui.Tester, name string) ui.Rect {
	t.Helper()
	info, ok := tt.AccessByRole(ui.RoleTextField, name)
	if !ok {
		t.Fatalf("text field %q not rendered; accessible=%v", name, accessibleNames(tt))
	}
	return info.Bounds
}

func clickField(t *testing.T, tt *ui.Tester, name string) {
	t.Helper()
	f := textField(t, tt, name)
	tt.ClickAt(f.X+f.W/2, f.Y+f.H/2)
}

func accessibleNames(tt *ui.Tester) []string {
	var out []string
	for _, a := range tt.AccessAll() {
		out = append(out, a.Name)
	}
	return out
}

// typeInto focuses a labeled field and types text one text event at a time. Each
// event re-renders the view (the Tester settles after every input), so this
// exercises the per-keystroke re-render that dropped the login password.
func typeInto(t *testing.T, tt *ui.Tester, field, text string) {
	t.Helper()
	clickField(t, tt, field)
	for _, r := range text {
		tt.Type(string(r))
	}
}

func (f *uiFixture) waitReady(t *testing.T) {
	t.Helper()
	frameUntil(t, f.tt, 45*time.Second, "app ready", func() bool {
		return f.app.State().Phase == app.PhaseReady
	})
}

func (f *uiFixture) waitBoardLoaded(t *testing.T) {
	t.Helper()
	frameUntil(t, f.tt, 30*time.Second, "live board loaded", func() bool {
		st := f.app.State()
		return st.Board.Source == app.SourceLive && len(st.Board.Kanban.Order) > 0
	})
}

func (f *uiFixture) login(t *testing.T, email, password string) {
	t.Helper()
	typeInto(t, f.tt, "Email", email)
	typeInto(t, f.tt, "Password", password)
	if err := f.tt.Click("Sign in"); err != nil {
		t.Fatalf("click Sign in: %v", err)
	}
}

// TestUIE2ELoginBoardCreateMoveTagsApprovals drives the real login form, board,
// task creation/move, tag creation and the approvals/tags panels against the
// real Hub.
func TestUIE2ELoginBoardCreateMoveTagsApprovals(t *testing.T) {
	f := newUIFixture(t)

	// The password must survive the per-keystroke re-renders of the real view.
	f.login(t, f.hub.OwnerEmail, f.hub.OwnerPassword)
	if got := f.shell.loginPassword; got != f.hub.OwnerPassword {
		t.Fatalf("password lost while typing: %q", got)
	}

	f.waitReady(t)
	f.waitBoardLoaded(t)

	// Successful login clears the buffered secret.
	if got := f.shell.loginPassword; got != "" {
		t.Fatalf("password retained after successful login: %q", got)
	}

	// Owner workspace and the real seeded board columns render.
	workspaceID := f.hub.Bootstrap.WorkspaceID.String()
	st := f.app.State()
	if st.CurrentWorkspace != workspaceID {
		t.Fatalf("current workspace = %q, want owner workspace %q", st.CurrentWorkspace, workspaceID)
	}
	if !f.tt.HasText("E2E Workspace") {
		t.Fatalf("owner workspace name missing; texts=%v", f.tt.Texts())
	}
	for _, col := range []string{"Backlog", "Ready", "In Progress", "Review", "Done"} {
		if !f.tt.HasText(col) {
			t.Fatalf("board column %q missing; texts=%v", col, f.tt.Texts())
		}
	}

	// Create a task through the toolbar dialog and prove it reached the Hub.
	const title = "UI E2E real hub task"
	if err := f.tt.Click("New task"); err != nil {
		t.Fatalf("open create dialog: %v", err)
	}
	f.tt.Frame()
	typeInto(t, f.tt, "Title", title)
	if err := f.tt.Click("Create"); err != nil {
		t.Fatalf("create task: %v", err)
	}
	var created hubclient.BoardTask
	frameUntil(t, f.tt, 20*time.Second, "task created on the Hub", func() bool {
		board, err := f.client.FetchBoard(context.Background(), workspaceID)
		if err != nil {
			return false
		}
		for _, task := range board.Tasks {
			if task.Title == title {
				created = task
				return true
			}
		}
		return false
	})
	// The RPC response is applied to the UI state asynchronously; wait for the
	// rendered board to include the card before asserting it.
	frameUntil(t, f.tt, 20*time.Second, "task rendered in the board UI", func() bool {
		for _, task := range f.app.State().Board.Snapshot.Tasks {
			if task.Title == title {
				return true
			}
		}
		return false
	})
	if !f.tt.HasText(title) {
		t.Fatalf("created task missing from the board UI; texts=%v", f.tt.Texts())
	}

	// Move it to another column by dragging the real card. The target is the
	// empty area of the "In Progress" column's list.
	board, err := f.client.FetchBoard(context.Background(), workspaceID)
	if err != nil {
		t.Fatalf("FetchBoard before move: %v", err)
	}
	var targetColumn string
	for _, col := range board.Columns {
		if col.Name == "In Progress" {
			targetColumn = col.ID
		}
	}
	if targetColumn == "" {
		t.Fatal("In Progress column not found")
	}
	from, ok := f.tt.Find(title)
	if !ok {
		t.Fatalf("created card not found by text")
	}
	header, ok := f.tt.Find("In Progress")
	if !ok {
		t.Fatal("target column header not found")
	}
	dropX, dropY := header.X+header.W/2, header.Y+header.H+120
	f.tt.Press(from.X+from.W/2, from.Y+from.H/2)
	f.tt.Move(dropX, dropY)
	f.tt.Release(dropX, dropY)
	f.tt.Frame()
	frameUntil(t, f.tt, 20*time.Second, "task moved on the Hub", func() bool {
		b, err := f.client.FetchBoard(context.Background(), workspaceID)
		if err != nil {
			return false
		}
		for _, task := range b.Tasks {
			if task.ID == created.ID {
				return task.ColumnID == targetColumn
			}
		}
		return false
	})

	// Open the card's detail drawer: SelectTask loads the event timeline and
	// task graph over the real RPCs.
	if err := f.tt.Click(title); err != nil {
		t.Fatalf("open task detail: %v", err)
	}
	frameUntil(t, f.tt, 20*time.Second, "task detail opened", func() bool {
		return f.app.State().Board.Kanban.Selected == created.ID
	})
	frameUntil(t, f.tt, 20*time.Second, "task graph loaded", func() bool {
		st := f.app.State()
		return st.TaskGraph.TaskID == created.ID && !st.TaskGraph.Loading
	})
	if graphErr := f.app.State().TaskGraph.Err; graphErr != "" {
		t.Fatalf("task graph RPC failed: %s", graphErr)
	}
	if !f.tt.HasText("Dependency graph") {
		t.Fatalf("task detail drawer missing dependency graph; texts=%v", f.tt.Texts())
	}

	// Tags panel: switch tabs, wait for the real vocabulary RPC, then create a
	// tag through the form and confirm the Hub stored it.
	if err := f.tt.Click("Tags"); err != nil {
		t.Fatalf("open tags tab: %v", err)
	}
	frameUntil(t, f.tt, 20*time.Second, "tags panel loaded", func() bool {
		st := f.app.State()
		return st.Tags.Source == app.SourceLive || st.Tags.Err != ""
	})
	if st := f.app.State(); st.Tags.Source != app.SourceLive {
		t.Fatalf("tags refresh failed: tab=%q err=%q", st.Tab, st.Tags.Err)
	}
	if !f.tt.HasText("Tag library") {
		t.Fatalf("tags panel missing; texts=%v", f.tt.Texts())
	}
	if err := f.tt.Click("New tag"); err != nil {
		t.Fatalf("open tag form: %v", err)
	}
	f.tt.Frame()
	const tagName = "ui-e2e-tag"
	typeInto(t, f.tt, "Name", tagName)
	if err := f.tt.Click("Save tag"); err != nil {
		t.Fatalf("save tag: %v", err)
	}
	frameUntil(t, f.tt, 20*time.Second, "tag created on the Hub", func() bool {
		tags, err := f.client.ListTags(context.Background(), workspaceID, false)
		if err != nil {
			return false
		}
		for _, tag := range tags {
			if tag.Name == tagName {
				return true
			}
		}
		return false
	})
	// As with task creation, the write response reaches app state after the RPC
	// completes; wait for the vocabulary to include it before reading the UI.
	frameUntil(t, f.tt, 20*time.Second, "tag rendered in the tags UI", func() bool {
		for _, tag := range f.app.State().Tags.Vocabulary {
			if tag.Name == tagName {
				return true
			}
		}
		return false
	})
	if !f.tt.HasText(tagName) {
		t.Fatalf("created tag missing from the tags UI; texts=%v", f.tt.Texts())
	}

	// Approvals panel: opening it must not crash and must show the inbox.
	if err := f.tt.Click("Approvals"); err != nil {
		t.Fatalf("open approvals tab: %v", err)
	}
	f.tt.Frame()
	if !f.tt.HasText("Approval inbox") {
		t.Fatalf("approvals panel missing; texts=%v", f.tt.Texts())
	}

	// Logout through the header button: back to the form with a clean password.
	if err := f.tt.Click("Sign out"); err != nil {
		t.Fatalf("click Sign out: %v", err)
	}
	frameUntil(t, f.tt, 20*time.Second, "logged out", func() bool {
		return f.app.State().Phase == app.PhaseLoggedOut
	})
	f.tt.Frame()
	if got := f.shell.loginPassword; got != "" {
		t.Fatalf("password retained after logout: %q", got)
	}
	if _, ok := f.tt.AccessByRole(ui.RoleTextField, "Password"); !ok {
		t.Fatal("login form did not return after logout")
	}
}

// TestUIE2ELoginFailureKeepsPassword proves a rejected login returns to the form
// with the typed password intact and the Hub error visible.
func TestUIE2ELoginFailureKeepsPassword(t *testing.T) {
	f := newUIFixture(t)

	const wrong = "definitely-not-the-password"
	f.login(t, f.hub.OwnerEmail, wrong)

	frameUntil(t, f.tt, 30*time.Second, "failed login returned to the form", func() bool {
		st := f.app.State()
		return st.Phase == app.PhaseLoggedOut && st.LastError != ""
	})
	// The view keeps the field for correction; clearing it mid-error was the
	// original bug.
	if got := f.shell.loginPassword; got != wrong {
		t.Fatalf("failed login lost the typed password: %q", got)
	}
	f.tt.Frame()
	if got := f.shell.loginPassword; got != wrong {
		t.Fatalf("re-render after failure lost the password: %q", got)
	}
	st := f.app.State()
	if !f.tt.HasText(st.LastError) {
		t.Fatalf("login error %q not visible; texts=%v", st.LastError, f.tt.Texts())
	}
	info, ok := f.tt.AccessByRole(ui.RoleTextField, "Password")
	if !ok || !info.Password {
		t.Fatalf("password field missing or not masked after failure: %+v", info)
	}
}
