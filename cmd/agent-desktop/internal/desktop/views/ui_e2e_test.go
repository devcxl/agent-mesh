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
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/nodeclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/sessions"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/node/worktreerestore"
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

func (a *liveActions) SetLocale(preference string) error {
	return a.app.SetLocalePreference(preference)
}
func (a *liveActions) SetTheme(preference string)     { a.app.SetTheme(preference) }
func (a *liveActions) SetNotifications(enabled bool)  { a.app.SetNotifications(enabled) }
func (a *liveActions) RefreshAccount()                { a.app.RefreshAccountAsync() }
func (a *liveActions) RefreshPasskeys()               { a.app.RefreshPasskeysAsync() }
func (a *liveActions) DeletePasskey(id string)        { a.app.DeletePasskeyAsync(id) }
func (a *liveActions) RefreshSessions()               { a.app.RefreshSessionsAsync() }
func (a *liveActions) SetSessionFilter(filter string) { a.app.SetSessionsFilter(filter) }
func (a *liveActions) SessionsPrevPage()              { a.app.SessionsPrevPage() }
func (a *liveActions) SessionsNextPage()              { a.app.SessionsNextPage() }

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
func (a *liveActions) UpdateTask(taskID, title, description, priority, dueDate, reviewNote string) {
	a.app.UpdateTask(taskID, title, description, priority, dueDate, reviewNote)
}
func (a *liveActions) AddTaskTag(taskID, tagID string)    { a.app.AddTaskTag(taskID, tagID) }
func (a *liveActions) RemoveTaskTag(taskID, tagID string) { a.app.RemoveTaskTag(taskID, tagID) }
func (a *liveActions) ReclassifyTask(taskID string)       { a.app.ReclassifyTask(taskID) }
func (a *liveActions) OpenSession(id string)              { a.app.FocusSession(id) }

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
func (a *liveActions) RefreshTaggingPolicy()                 { a.app.RefreshTaggingPolicy() }
func (a *liveActions) SaveTaggingPolicy(in hubclient.TaggingPolicyInput) {
	a.app.SaveTaggingPolicy(in)
}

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

func (a *liveActions) RefreshSession()               { a.app.RefreshSession() }
func (a *liveActions) ReconnectSession()             { a.app.ReconnectSession() }
func (a *liveActions) SetFollowEnd(follow bool)      { a.app.SetFollowEnd(follow) }
func (a *liveActions) ScrollSessionToEnd()           { a.app.ScrollSessionToEnd() }
func (a *liveActions) MarkSessionRead()              { a.app.MarkSessionRead() }
func (a *liveActions) LoadOlderMessages()            { a.app.LoadOlderMessages() }
func (a *liveActions) OpenCheckpointPicker()         { a.app.OpenCheckpointPicker() }
func (a *liveActions) RefreshCheckpoints()           { a.app.RefreshCheckpoints() }
func (a *liveActions) CreateCheckpoint(label string) { a.app.CreateCheckpoint(label) }
func (a *liveActions) SelectCheckpointForRestore(ref app.CheckpointRef) {
	a.app.SelectCheckpointForRestore(ref)
}
func (a *liveActions) RequestRestoreCheckpoint(id string) { a.app.RequestRestoreCheckpoint(id) }
func (a *liveActions) ConfirmRestoreCheckpoint()          { a.app.ConfirmRestoreCheckpoint() }
func (a *liveActions) RetryRestoreCheckpoint()            { a.app.RetryRestoreCheckpoint() }
func (a *liveActions) CancelRestoreCheckpoint()           { a.app.CancelRestoreCheckpoint() }

func (a *liveActions) SetSessionDraft(text string) { a.app.SetSessionDraft(text) }
func (a *liveActions) AddSessionAttachment()       { a.app.AddSessionAttachment() }
func (a *liveActions) AddSessionAttachmentFromPath(path string) {
	a.app.AddSessionAttachmentFromPath(path)
}
func (a *liveActions) RemoveSessionAttachment(id string) { a.app.RemoveSessionAttachment(id) }
func (a *liveActions) SendSessionMessage()               { a.app.SendSessionMessage() }
func (a *liveActions) CloseSession()                     { a.app.CloseSession() }
func (a *liveActions) RequestCloseSession()              { a.app.RequestCloseSession() }
func (a *liveActions) ConfirmCloseSession()              { a.app.ConfirmCloseSession() }
func (a *liveActions) CancelCloseSession()               { a.app.CancelCloseSession() }

func (a *liveActions) RefreshApprovals() { a.app.RefreshApprovalsAsync() }
func (a *liveActions) SelectApproval(id string) {
	a.app.SelectApproval(id)
}
func (a *liveActions) ResolveApproval(id, decision, modifiedArgs, note string) {
	a.app.ResolveApprovalAsync(id, decision, modifiedArgs, note)
}
func (a *liveActions) ToggleApprovalSessionFilter() { a.app.ToggleApprovalSessionFilter() }
func (a *liveActions) ClearApprovalFilter()         { a.app.ClearApprovalFilter() }

func (a *liveActions) RefreshFiles()                { a.app.RefreshFilesAsync() }
func (a *liveActions) UploadFile()                  { a.app.PickAndUploadFile() }
func (a *liveActions) UploadFileFromPath(p string)  { a.app.UploadFileFromPath(p) }
func (a *liveActions) SetFilesFilter(filter string) { a.app.SetFilesFilter(filter) }
func (a *liveActions) DownloadAttachment(id string) { a.app.DownloadAttachmentAsync(id) }
func (a *liveActions) RequestDeleteAttachment(id string) {
	a.app.RequestDeleteAttachment(id)
}
func (a *liveActions) ConfirmDeleteAttachment() { a.app.ConfirmDeleteAttachment() }
func (a *liveActions) CancelDeleteAttachment()  { a.app.CancelDeleteAttachment() }
func (a *liveActions) PreviewAttachment(id string) {
	a.app.PreviewAttachmentAsync(id)
}
func (a *liveActions) ClosePreview() { a.app.ClosePreview() }

func (a *liveActions) RestartNode() { a.app.RestartNode() }
func (a *liveActions) SetNodeSettings(settings app.NodeSettings) error {
	return a.app.SetNodeSettings(settings)
}

// Admin console (issue #123).
func (a *liveActions) RefreshAdmin() { a.app.RefreshAdmin() }
func (a *liveActions) SelectAdminSection(section app.AdminSection) {
	a.app.SelectAdminSection(section)
}
func (a *liveActions) AdminMemberSearch(query string) { a.app.SetAdminMemberSearch(query) }
func (a *liveActions) AdminDeviceFilter(status string, includeRevoked bool) {
	a.app.SetAdminDeviceFilter(status, includeRevoked)
}
func (a *liveActions) CreateWorkspace(in hubclient.CreateWorkspaceInput) {
	a.app.CreateWorkspace(in)
}
func (a *liveActions) UpdateWorkspace(in hubclient.UpdateWorkspaceInput) {
	a.app.UpdateWorkspace(in)
}
func (a *liveActions) RequestArchiveWorkspace(id string, archive bool) {
	a.app.RequestArchiveWorkspace(id, archive)
}
func (a *liveActions) ArchiveWorkspace(id string, archive bool) {
	a.app.ArchiveWorkspace(id, archive)
}
func (a *liveActions) AddMember(emailOrID, role string) { a.app.AddMember(emailOrID, role) }
func (a *liveActions) RequestRemoveMember(userID string) {
	a.app.RequestRemoveMember(userID)
}
func (a *liveActions) RemoveMember(userID string) { a.app.RemoveMember(userID) }
func (a *liveActions) GrantDevice(deviceID, accessMode string) {
	a.app.GrantDevice(deviceID, accessMode)
}
func (a *liveActions) RemoveDeviceGrant(deviceID string) {
	a.app.RemoveDeviceGrant(deviceID)
}
func (a *liveActions) RequestRevokeDevice(deviceID string) {
	a.app.RequestRevokeDevice(deviceID)
}
func (a *liveActions) RevokeDevice(deviceID string) { a.app.RevokeDevice(deviceID) }
func (a *liveActions) CreateEnrollmentToken(in hubclient.EnrollmentTokenInput) {
	a.app.CreateEnrollmentToken(in)
}
func (a *liveActions) CloseEnrollmentToken()          { a.app.CloseEnrollmentToken() }
func (a *liveActions) ConfirmAdmin()                  { a.app.ConfirmAdmin() }
func (a *liveActions) CancelAdmin()                   { a.app.CancelAdmin() }
func (a *liveActions) RefreshAgents()                 { a.app.RefreshAgents() }
func (a *liveActions) SwitchAdminWorkspace(id string) { a.app.SwitchAdminWorkspace(id) }
func (a *liveActions) UpsertModelProvider(in hubclient.UpsertModelProviderInput) {
	a.app.UpsertModelProvider(in)
}
func (a *liveActions) DeleteModelProvider(providerID string) {
	a.app.DeleteModelProvider(providerID)
}
func (a *liveActions) UpsertModel(in hubclient.UpsertModelInput) { a.app.UpsertModel(in) }
func (a *liveActions) DeleteModel(modelID string)                { a.app.DeleteModel(modelID) }
func (a *liveActions) CreateSecret(global bool, in hubclient.CreateSecretInput) {
	a.app.CreateSecret(global, in)
}
func (a *liveActions) DeleteSecret(secretID string, global bool) {
	a.app.DeleteSecret(secretID, global)
}
func (a *liveActions) CreateNotificationChannel(in hubclient.CreateNotificationChannelInput) {
	a.app.CreateNotificationChannel(in)
}
func (a *liveActions) DeleteNotificationChannel(channelID string) {
	a.app.DeleteNotificationChannel(channelID)
}
func (a *liveActions) TestNotificationChannel(channelID, title, body string) {
	a.app.TestNotificationChannel(channelID, title, body)
}
func (a *liveActions) RequestDeleteProvider(providerID string) {
	a.app.RequestDeleteProvider(providerID)
}
func (a *liveActions) RequestDeleteModel(modelID string) { a.app.RequestDeleteModel(modelID) }
func (a *liveActions) RequestDeleteSecret(secretID string, global bool) {
	a.app.RequestDeleteSecret(secretID, global)
}
func (a *liveActions) RequestDeleteChannel(channelID string) {
	a.app.RequestDeleteChannel(channelID)
}

// Phase B admin surfaces (issue #123).
func (a *liveActions) SetAdminUsageGroup(group string) { a.app.SetAdminUsageGroup(group) }
func (a *liveActions) SetAdminUsagePeriod(from, to string) {
	a.app.SetAdminUsagePeriod(from, to)
}
func (a *liveActions) SetAdminUsageKind(kind string) { a.app.SetAdminUsageKind(kind) }
func (a *liveActions) SetAdminUsagePage(delta int)   { a.app.SetAdminUsagePage(delta) }
func (a *liveActions) SetAdminUsageSnapshotFilter(from, to string) {
	a.app.SetAdminUsageSnapshotFilter(from, to)
}
func (a *liveActions) SetAdminUsageSnapshotPage(delta int) {
	a.app.SetAdminUsageSnapshotPage(delta)
}
func (a *liveActions) ViewAdminUsageSnapshot(start, end time.Time) {
	a.app.ViewAdminUsageSnapshot(start, end)
}
func (a *liveActions) SetAdminMemoryScope(scope string) {
	a.app.SetAdminMemoryScope(scope)
}
func (a *liveActions) SetAdminMemoryFilter(memoryType, trust string, includeSuperseded bool) {
	a.app.SetAdminMemoryFilter(memoryType, trust, includeSuperseded)
}
func (a *liveActions) SetAdminMemoryQuery(query string) { a.app.SetAdminMemoryQuery(query) }
func (a *liveActions) SetAdminMemoryPage(delta int)     { a.app.SetAdminMemoryPage(delta) }
func (a *liveActions) SearchAdminMemories(query string) { a.app.SearchAdminMemories(query) }
func (a *liveActions) ClearAdminMemorySearch()          { a.app.ClearAdminMemorySearch() }
func (a *liveActions) VerifyMemory(memoryID, trust string, global bool) {
	a.app.VerifyMemory(memoryID, trust, global)
}
func (a *liveActions) RequestDeleteMemory(memoryID string, global bool) {
	a.app.RequestDeleteMemory(memoryID, global)
}
func (a *liveActions) SetAdminMemoryReembedLimit(limit int32) {
	a.app.SetAdminMemoryReembedLimit(limit)
}
func (a *liveActions) RequestReembedMemories(limit int32) {
	a.app.RequestReembedMemories(limit)
}
func (a *liveActions) SetAdminNotificationFilter(channelID, status, from, to string) {
	a.app.SetAdminNotificationFilter(channelID, status, from, to)
}
func (a *liveActions) ResetAdminNotificationFilters() {
	a.app.ResetAdminNotificationFilters()
}
func (a *liveActions) SetAdminNotificationPage(delta int) {
	a.app.SetAdminNotificationPage(delta)
}
func (a *liveActions) SetAdminDelegationFilter(status, parent, target, from, to string) {
	a.app.SetAdminDelegationFilter(status, parent, target, from, to)
}
func (a *liveActions) SetAdminDelegationPage(delta int) { a.app.SetAdminDelegationPage(delta) }
func (a *liveActions) SelectDelegation(id string)       { a.app.SelectDelegation(id) }
func (a *liveActions) CloseDelegationDetail()           { a.app.CloseDelegationDetail() }
func (a *liveActions) SetAdminAuditFilter(source, eventType, actorUserID, actorDeviceID, from, to string) {
	a.app.SetAdminAuditFilter(source, eventType, actorUserID, actorDeviceID, from, to)
}
func (a *liveActions) ResetAdminAuditFilters()     { a.app.ResetAdminAuditFilters() }
func (a *liveActions) SetAdminAuditPage(delta int) { a.app.SetAdminAuditPage(delta) }

// uiFileDialogs is a headless app.FileDialogs for the UI gate. It never opens a
// native dialog: the test decides the upload path and the download directory.
type uiFileDialogs struct {
	mu      sync.Mutex
	pick    string
	dir     string
	saved   map[string][]byte
	pickErr error
	saveErr error
}

func newUIFileDialogs(t *testing.T) *uiFileDialogs {
	t.Helper()
	return &uiFileDialogs{dir: t.TempDir(), saved: map[string][]byte{}}
}

func (d *uiFileDialogs) setPick(path string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.pick = path
}

func (d *uiFileDialogs) PickUploadFile() (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.pick, d.pickErr
}

func (d *uiFileDialogs) SaveAttachment(name string, data []byte) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.saveErr != nil {
		return "", d.saveErr
	}
	if name == "" {
		name = "attachment"
	}
	path := filepath.Join(d.dir, filepath.Base(name))
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", err
	}
	d.saved[path] = append([]byte(nil), data...)
	return path, nil
}

func (d *uiFileDialogs) savedCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.saved)
}

func (d *uiFileDialogs) savedSnapshot() map[string][]byte {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make(map[string][]byte, len(d.saved))
	for path, data := range d.saved {
		out[path] = append([]byte(nil), data...)
	}
	return out
}

// uiCache is the disposable SQLite-cache stand-in for the real UI gate. It
// persists session cursors across focused sessions so the reopen scenario
// exercises the cached-cursor path.
type uiCache struct {
	mu      sync.Mutex
	cursors map[string]string
	boards  map[string]hubclient.BoardSnapshot
}

func newUICache() *uiCache {
	return &uiCache{cursors: map[string]string{}, boards: map[string]hubclient.BoardSnapshot{}}
}

func (c *uiCache) SaveBoard(_ context.Context, snap hubclient.BoardSnapshot) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.boards[snap.WorkspaceID] = snap
	return nil
}

func (c *uiCache) LoadBoard(_ context.Context, workspaceID string) (hubclient.BoardSnapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	snap, ok := c.boards[workspaceID]
	if !ok {
		return hubclient.BoardSnapshot{}, fmt.Errorf("ui cache: missing board")
	}
	return snap, nil
}

func (c *uiCache) ListWorkspaceIDs(context.Context) ([]string, error) { return nil, nil }

func (c *uiCache) SaveApprovals(context.Context, string, []hubclient.Approval) error { return nil }
func (c *uiCache) LoadApprovals(context.Context, string) ([]hubclient.Approval, error) {
	return nil, nil
}

func (c *uiCache) SaveSessionCursor(_ context.Context, sessionID, cursor string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cursors[sessionID] = cursor
	return nil
}

func (c *uiCache) LoadSessionCursor(_ context.Context, sessionID string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cursor, ok := c.cursors[sessionID]
	if !ok {
		return "", fmt.Errorf("ui cache: missing cursor")
	}
	return cursor, nil
}

func (c *uiCache) Clear(context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cursors = map[string]string{}
	c.boards = map[string]hubclient.BoardSnapshot{}
	return nil
}

// uiFixture is a real app + real Hub + headless MyGo window.
type uiFixture struct {
	hub     *testhub.Hub
	client  *hubclient.Client
	app     *app.App
	shell   *Shell
	actions *liveActions
	dialogs *uiFileDialogs
	tt      *ui.Tester
}

// newUIFixture wires app.Options exactly like main.withHub and mounts the real
// views.Shell in a MyGo tester. testhub.New skips when DATABASE_URL is unset.
func newUIFixture(t *testing.T) *uiFixture {
	t.Helper()
	if os.Getenv("AGENT_MESH_DESKTOP_UI_E2E") != "1" {
		t.Skip("set AGENT_MESH_DESKTOP_UI_E2E=1 to run the real desktop UI/Hub gate")
	}
	return newUIFixtureWithHub(t, testhub.New(t, testhub.Options{EnableEmbedder: true}))
}

// newUIFixtureWithOptions lets a scenario opt into Hub behaviour such as task
// dispatch (which persists queued sessions for offline devices).
func newUIFixtureWithOptions(t *testing.T, opts testhub.Options) *uiFixture {
	t.Helper()
	if os.Getenv("AGENT_MESH_DESKTOP_UI_E2E") != "1" {
		t.Skip("set AGENT_MESH_DESKTOP_UI_E2E=1 to run the real desktop UI/Hub gate")
	}
	return newUIFixtureWithHub(t, testhub.New(t, opts))
}

// newUIFixtureWithCache is newUIFixture with a cache that survives focused
// session changes, used by the reopen scenario.
func newUIFixtureWithCache(t *testing.T, cache *uiCache) *uiFixture {
	t.Helper()
	if os.Getenv("AGENT_MESH_DESKTOP_UI_E2E") != "1" {
		t.Skip("set AGENT_MESH_DESKTOP_UI_E2E=1 to run the real desktop UI/Hub gate")
	}
	return newUIFixtureWithHubCache(t, testhub.New(t, testhub.Options{}), cache)
}

// newUIFixtureWithHub mounts a second real app against an existing Hub. Each
// fixture gets a fresh device fingerprint, so a different user can sign in on
// a different desktop without tripping the Hub's fingerprint ownership check.
func newUIFixtureWithHub(t *testing.T, hub *testhub.Hub) *uiFixture {
	t.Helper()
	return newUIFixtureWithHubCache(t, hub, nil)
}

// newUIFixtureWithHubCache is the same fixture with a caller-supplied cache so
// a restart test can reuse the persisted cursors of a previous process.
func newUIFixtureWithHubCache(t *testing.T, hub *testhub.Hub, cache *uiCache) *uiFixture {
	t.Helper()
	return newUIFixtureWithHubCacheNodeRestore(t, hub, cache, nil)
}

func newUIFixtureWithNodeRestore(t *testing.T, nodeRestore app.NodeRestoreAPI) *uiFixture {
	t.Helper()
	if os.Getenv("AGENT_MESH_DESKTOP_UI_E2E") != "1" {
		t.Skip("set AGENT_MESH_DESKTOP_UI_E2E=1 to run the real desktop UI/Hub gate")
	}
	return newUIFixtureWithHubCacheNodeRestore(t, testhub.New(t, testhub.Options{}), nil, nodeRestore)
}

func newUIFixtureWithHubCacheNodeRestore(t *testing.T, hub *testhub.Hub, cache *uiCache, nodeRestore app.NodeRestoreAPI) *uiFixture {
	t.Helper()
	return newUIFixtureWithHubCacheNodeRestoreOptions(t, hub, cache, nodeRestore, nil)
}

func newUIFixtureWithHubCacheNodeRestoreOptions(
	t *testing.T,
	hub *testhub.Hub,
	cache *uiCache,
	nodeRestore app.NodeRestoreAPI,
	mutate func(*app.Options),
) *uiFixture {
	t.Helper()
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
	opts.Sessions = client
	opts.Account = client
	opts.Passkeys = client
	opts.Admin = client
	opts.Delegations = client
	opts.Streams = client
	opts.Files = client
	opts.SessionHistory = client
	opts.Composer = client
	if cache != nil {
		opts.Cache = cache
	}
	if nodeRestore != nil {
		opts.NodeRestore = nodeRestore
	}
	dialogs := newUIFileDialogs(t)
	opts.Dialogs = dialogs
	if mutate != nil {
		mutate(&opts)
	}

	application := app.New(opts)
	ctx, cancel := context.WithCancel(context.Background())
	application.Start(ctx)
	t.Cleanup(func() {
		application.Stop()
		cancel()
	})

	actions := &liveActions{app: application}
	shell := &Shell{State: application.State, Actions: actions}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()

	return &uiFixture{hub: hub, client: client, app: application, shell: shell, actions: actions, dialogs: dialogs, tt: tt}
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

// seedUISessions inserts real Hub session rows through the same PostgreSQL
// fixture the Hub uses. The session browser and live mesh read them back over
// the ListSessions RPC; nothing is faked in the client.
func seedUISessions(t *testing.T, f *uiFixture) (liveID, waitingID uuid.UUID) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	liveID, waitingID = uuid.New(), uuid.New()
	now := time.Now().UTC()
	if err := db.WithSystemTx(ctx, f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO sessions (
				id, workspace_id, agent_id, title, max_budget_usd, spent_usd,
				reserved_budget_usd, status, session_depth, call_chain,
				created_at, updated_at
			) VALUES
				($1, $3, $4, 'E2E Live Session', 5.000000, 1.250000, 0.500000, 'active', 0, '{}', $5, $6),
				($2, $3, $4, 'E2E Waiting Session', 2.000000, 0.000000, 0.000000, 'waiting_approval', 0, '{}', $7, $8)`,
			liveID, waitingID, f.hub.Bootstrap.WorkspaceID, f.hub.AgentID,
			now.Add(-2*time.Minute), now.Add(-time.Minute),
			now.Add(-3*time.Minute), now,
		)
		return err
	}); err != nil {
		t.Fatalf("seed UI sessions: %v", err)
	}
	return liveID, waitingID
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

	// Settings: real profile (GetMe), language and appearance preferences.
	if err := f.tt.Click("Settings"); err != nil {
		t.Fatalf("open settings: %v", err)
	}
	frameUntil(t, f.tt, 10*time.Second, "settings open", func() bool {
		return f.app.State().Tab == app.TabSettings
	})
	if !f.tt.HasText(f.hub.OwnerEmail) {
		t.Fatalf("settings missing account email %q; texts=%v", f.hub.OwnerEmail, f.tt.Texts())
	}
	if !f.tt.HasText("Language") || !f.tt.HasText("Appearance") || !f.tt.HasText("Passkeys") {
		t.Fatalf("settings sections missing; texts=%v", f.tt.Texts())
	}
	if err := f.tt.Click("Dark"); err != nil {
		t.Fatalf("switch theme to dark: %v", err)
	}
	frameUntil(t, f.tt, 10*time.Second, "dark theme applied", func() bool {
		return f.app.State().Theme == "dark"
	})
	if err := f.tt.Click("Light"); err != nil {
		t.Fatalf("switch theme to light: %v", err)
	}
	frameUntil(t, f.tt, 10*time.Second, "light theme applied", func() bool {
		return f.app.State().Theme == "light"
	})
	if err := f.tt.Click("中文"); err != nil {
		t.Fatalf("switch language to Chinese: %v", err)
	}
	frameUntil(t, f.tt, 10*time.Second, "Chinese locale applied", func() bool {
		return f.app.State().Locale == "zh-CN"
	})
	if !f.tt.HasText("语言") {
		t.Fatalf("Chinese settings labels missing; texts=%v", f.tt.Texts())
	}
	if err := f.tt.Click("English"); err != nil {
		t.Fatalf("switch language back to English: %v", err)
	}
	frameUntil(t, f.tt, 10*time.Second, "English locale applied", func() bool {
		return f.app.State().Locale == "en"
	})

	// Sessions browser: real ListSessions over the in-process Hub, then open
	// the transcript for one of the seeded sessions.
	liveSessionID, _ := seedUISessions(t, f)
	if err := f.tt.Click("Sessions"); err != nil {
		t.Fatalf("open sessions: %v", err)
	}
	frameUntil(t, f.tt, 20*time.Second, "live sessions listed", func() bool {
		for _, item := range f.app.State().Sessions.Items {
			if item.ID == liveSessionID.String() {
				return true
			}
		}
		return false
	})
	if !f.tt.HasText("E2E Live Session") || !f.tt.HasText("E2E Waiting Session") {
		t.Fatalf("sessions browser missing seeded rows; texts=%v", f.tt.Texts())
	}
	if err := f.tt.Click("E2E Live Session"); err != nil {
		t.Fatalf("open seeded session: %v", err)
	}
	frameUntil(t, f.tt, 20*time.Second, "session transcript opened", func() bool {
		return f.app.State().Session.SessionID == liveSessionID.String() && f.app.State().Tab == app.TabSessions
	})
	if !f.tt.HasText("Session " + liveSessionID.String()) {
		t.Fatalf("transcript header missing; texts=%v", f.tt.Texts())
	}
	if err := f.tt.Click("Waiting"); err != nil {
		t.Fatalf("filter waiting sessions: %v", err)
	}
	frameUntil(t, f.tt, 20*time.Second, "waiting filter applied", func() bool {
		return f.app.State().Sessions.Filter == hubclient.SessionFilterWaiting && !f.app.State().Sessions.Loading
	})

	// Command palette: Ctrl/Cmd+K, then navigate to Tags.
	f.tt.Key(ui.Cmd, ui.KeyK)
	f.tt.Frame()
	if !f.tt.HasText("Go to Tags") || !f.tt.HasText("Restart local node") {
		t.Fatalf("command palette items missing; texts=%v", f.tt.Texts())
	}
	if err := f.tt.Click("Go to Tags"); err != nil {
		t.Fatalf("navigate through palette: %v", err)
	}
	frameUntil(t, f.tt, 10*time.Second, "palette navigation to tags", func() bool {
		return f.app.State().Tab == app.TabTags
	})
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
	if err := f.tt.Click("Inbox"); err != nil {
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

// replaceField focuses a labeled text field, selects its current value and
// replaces it in one input event, so tests can rewrite prefilled edit forms.
func replaceField(t *testing.T, tt *ui.Tester, field, text string) {
	t.Helper()
	clickField(t, tt, field)
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Type(text)
	tt.Frame()
}

// clickRole clicks an accessible control by role and name. Visible "×" buttons
// carry their full intent in the accessibility label, not the label text.
func clickRole(t *testing.T, tt *ui.Tester, role ui.Role, name string) {
	t.Helper()
	info, ok := tt.AccessByRole(role, name)
	if !ok {
		t.Fatalf("control %q not rendered; accessible=%v", name, accessibleNames(tt))
	}
	tt.ClickAt(info.Bounds.X+info.Bounds.W/2, info.Bounds.Y+info.Bounds.H/2)
	tt.Frame()
}

// seedTaggingModelID reads the model the test Hub bound to its seeded agent, so
// the desktop policy save can round-trip a real model reference.
func seedTaggingModelID(t *testing.T, f *uiFixture) uuid.UUID {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var modelID uuid.UUID
	if err := db.WithSystemTx(ctx, f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT model_id FROM agents WHERE id = $1`, f.hub.AgentID).Scan(&modelID)
	}); err != nil {
		t.Fatalf("read seeded agent model: %v", err)
	}
	return modelID
}

// seedUICheckpointSession inserts a real session with a head message and a real
// worktree row. The transcript stream reads it back through the Hub's SSE
// snapshot; CreateCheckpoint then references the same message and worktree.
func seedUICheckpointSession(t *testing.T, f *uiFixture) (sessionID, messageID, worktreeID uuid.UUID) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	deviceID := uuid.New()
	sessionID, messageID, worktreeID = uuid.New(), uuid.New(), uuid.New()
	now := time.Now().UTC()
	if err := db.WithSystemTx(ctx, f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO devices (id, device_fingerprint, name, device_type, acl_role)
			VALUES ($1, $2, 'E2E checkpoint device', 'desktop', 'owner_device')`,
			deviceID, "ui-e2e-cp-"+deviceID.String()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO worktrees (id, workspace_id, device_id, name, local_path, branch_name, base_branch, base_commit_sha)
			VALUES ($1, $2, $3, 'e2e-cp-worktree', $4, 'main', 'main', '0000000000000000000000000000000000000000')`,
			worktreeID, f.hub.Bootstrap.WorkspaceID, deviceID, "/tmp/e2e-cp-"+worktreeID.String()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO sessions (
				id, workspace_id, worktree_id, agent_id, title, max_budget_usd, spent_usd,
				reserved_budget_usd, status, session_depth, call_chain, created_at, updated_at
			) VALUES ($1, $2, $3, $4, 'E2E Checkpoint Session', 5.000000, 0.000000, 0.000000, 'active', 0, '{}', $5, $5)`,
			sessionID, f.hub.Bootstrap.WorkspaceID, worktreeID, f.hub.AgentID, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO messages (id, session_id, role, status, created_at)
			VALUES ($1, $2, 'user', 'completed', $3)`, messageID, sessionID, now); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE sessions SET head_message_id = $2 WHERE id = $1`, sessionID, messageID)
		return err
	}); err != nil {
		t.Fatalf("seed checkpoint session: %v", err)
	}
	return sessionID, messageID, worktreeID
}

type uiFakeNodeRestore struct {
	mu            sync.Mutex
	calls         []worktreerestore.Request
	completeCalls []string
	lastResult    worktreerestore.Result
	err           error
	onRestore     func(worktreerestore.Request)
}

func (f *uiFakeNodeRestore) RestoreWorktree(_ context.Context, req worktreerestore.Request) (worktreerestore.Result, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	err := f.err
	onRestore := f.onRestore
	f.mu.Unlock()
	if onRestore != nil {
		onRestore(req)
	}
	if err != nil {
		return worktreerestore.Result{}, err
	}
	res := worktreerestore.Result{
		IdempotencyKey: req.IdempotencyKey,
		WorktreeID:     req.WorktreeID,
		SessionID:      req.SessionID,
		CheckpointID:   req.CheckpointID,
		Stage:          worktreerestore.StageAwaitingHub,
		DiskRestored:   true,
		HubPending:     true,
		SafetySnapshot: &worktreerestore.SafetySnapshot{RefName: "refs/agent-checkpoints/ui-safety", TreeSHA: "safety-tree"},
	}
	f.mu.Lock()
	f.lastResult = res
	f.mu.Unlock()
	return res, nil
}

func (f *uiFakeNodeRestore) CompleteWorktreeRestore(_ context.Context, key string) (worktreerestore.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.completeCalls = append(f.completeCalls, key)
	return worktreerestore.Result{IdempotencyKey: key, Stage: worktreerestore.StageDone, DiskRestored: true, HubCompleted: true}, nil
}

func (f *uiFakeNodeRestore) WorktreeRestoreStatus(_ context.Context, key string) (worktreerestore.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastResult, nil
}

func (f *uiFakeNodeRestore) snapshot() ([]worktreerestore.Request, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]worktreerestore.Request(nil), f.calls...), append([]string(nil), f.completeCalls...)
}

// seedWorktreeCheckpointSession inserts a real session + worktree + two-message
// branch + a Hub checkpoint carrying Git tree/head/branch metadata so the real
// desktop restore flow has a worktree target.
func seedWorktreeCheckpointSession(t *testing.T, f *uiFixture, title, firstContent, secondContent, status, label string) (sessionID, firstID, secondID, worktreeID, checkpointID uuid.UUID) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	sessionID, firstID, secondID, worktreeID, checkpointID = uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	now := time.Now().UTC()
	if err := db.WithSystemTx(ctx, f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO worktrees (id, workspace_id, device_id, name, local_path, branch_name, base_branch, base_commit_sha)
			VALUES ($1, $2, $3, $4, $5, 'main', 'main', '0000000000000000000000000000000000000000')`,
			worktreeID, f.hub.Bootstrap.WorkspaceID, f.hub.DeviceID,
			"ui-restore-wt-"+worktreeID.String(), filepath.Join(t.TempDir(), "worktree")); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO sessions (
				id, workspace_id, worktree_id, agent_id, title, max_budget_usd, spent_usd,
				reserved_budget_usd, status, session_depth, call_chain, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, 5.000000, 0.000000, 0.000000, $6, 0, '{}', $7, $7)`,
			sessionID, f.hub.Bootstrap.WorkspaceID, worktreeID, f.hub.AgentID, title, status, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO messages (id, session_id, parent_id, role, status, created_at)
			VALUES ($1, $3, NULL, 'user', 'completed', $4),
			       ($2, $3, $1, 'assistant', 'completed', $5)`,
			firstID, secondID, sessionID, now.Add(-4*time.Minute), now.Add(-3*time.Minute)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO message_blocks (id, message_id, seq_index, block_type, content, payload, created_at)
			VALUES ($1, $3, 0, 'text', $4, '{}'::jsonb, $5),
			       ($2, $6, 0, 'text', $7, '{}'::jsonb, $8)`,
			uuid.New(), uuid.New(), firstID, firstContent, now.Add(-4*time.Minute),
			secondID, secondContent, now.Add(-3*time.Minute)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE sessions SET head_message_id = $2 WHERE id = $1`, sessionID, secondID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO checkpoints (
				id, workspace_id, session_id, message_id, worktree_id, label,
				git_head_sha, git_tree_sha, git_branch_name, git_head_detached,
				agent_state, is_safety_snapshot, created_at
			) VALUES ($1, $2, $3, $4, $5, $6, 'head-target', 'tree-target', 'main', false, '{}'::jsonb, false, $7)`,
			checkpointID, f.hub.Bootstrap.WorkspaceID, sessionID, firstID, worktreeID, label, now)
		return err
	}); err != nil {
		t.Fatalf("seed worktree checkpoint session: %v", err)
	}
	return sessionID, firstID, secondID, worktreeID, checkpointID
}

// seedTwoMessageSession inserts an active session with a two-message branch
// (first -> second, head = second) and real text blocks, so a transcript
// reopen or a checkpoint restore has a branch to compare.
func seedTwoMessageSession(t *testing.T, f *uiFixture, title, firstContent, secondContent, summary string) (sessionID, firstID, secondID uuid.UUID) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	sessionID, firstID, secondID = uuid.New(), uuid.New(), uuid.New()
	now := time.Now().UTC()
	if err := db.WithSystemTx(ctx, f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO sessions (
				id, workspace_id, agent_id, title, summary, max_budget_usd, spent_usd,
				reserved_budget_usd, status, session_depth, call_chain, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, 5.000000, 0.000000, 0.000000, 'active', 0, '{}', $6, $6)`,
			sessionID, f.hub.Bootstrap.WorkspaceID, f.hub.AgentID, title, summary, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO messages (id, session_id, parent_id, role, status, created_at)
			VALUES ($1, $3, NULL, 'user', 'completed', $4),
			       ($2, $3, $1, 'assistant', 'completed', $5)`,
			firstID, secondID, sessionID, now.Add(-4*time.Minute), now.Add(-3*time.Minute)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO message_blocks (id, message_id, seq_index, block_type, content, payload, created_at)
			VALUES ($1, $3, 0, 'text', $4, '{}'::jsonb, $5),
			       ($2, $6, 0, 'text', $7, '{}'::jsonb, $8)`,
			uuid.New(), uuid.New(), firstID, firstContent, now.Add(-4*time.Minute),
			secondID, secondContent, now.Add(-3*time.Minute)); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE sessions SET head_message_id = $2 WHERE id = $1`, sessionID, secondID)
		return err
	}); err != nil {
		t.Fatalf("seed two-message session: %v", err)
	}
	return sessionID, firstID, secondID
}

func fetchBoardTask(t *testing.T, f *uiFixture, workspaceID, taskID string) (hubclient.BoardTask, bool) {
	t.Helper()
	board, err := f.client.FetchBoard(context.Background(), workspaceID)
	if err != nil {
		return hubclient.BoardTask{}, false
	}
	for _, task := range board.Tasks {
		if task.ID == taskID {
			return task, true
		}
	}
	return hubclient.BoardTask{}, false
}

func queuedClassificationRuns(t *testing.T, f *uiFixture, taskID string) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var n int
	if err := db.WithSystemTx(ctx, f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT count(*) FROM tag_classification_runs
			WHERE task_id = $1 AND status = 'queued'`, taskID).Scan(&n)
	}); err != nil {
		t.Fatalf("count classification runs: %v", err)
	}
	return n
}

// TestUIE2EDailyLoopEditsTagsPolicyCheckpoint drives the four remaining daily
// loop features through the real views against the real Hub:
//   - task editing (title + priority) from the detail drawer,
//   - adding and removing a manual tag from the vocabulary picker,
//   - saving the classifier policy and forcing a reclassification,
//   - creating a conversation checkpoint in a seeded session.
func TestUIE2EDailyLoopEditsTagsPolicyCheckpoint(t *testing.T) {
	f := newUIFixture(t)
	f.login(t, f.hub.OwnerEmail, f.hub.OwnerPassword)
	f.waitReady(t)
	f.waitBoardLoaded(t)
	workspaceID := f.hub.Bootstrap.WorkspaceID.String()
	ctx := context.Background()

	// Real RPC seed: a task to edit and a vocabulary tag to link manually.
	board, err := f.client.FetchBoard(ctx, workspaceID)
	if err != nil {
		t.Fatalf("FetchBoard: %v", err)
	}
	if len(board.Columns) == 0 {
		t.Fatal("seeded board has no columns")
	}
	const originalTitle = "UI edit target"
	created, err := f.client.CreateTask(ctx, hubclient.CreateTaskInput{
		WorkspaceID: workspaceID, ColumnID: board.Columns[0].ID,
		Title: originalTitle, Description: "draft description", Priority: "P2",
		IdempotencyKey: uuid.NewString(),
	})
	if err != nil {
		t.Fatalf("seed task: %v", err)
	}
	const tagName = "ui-manual-tag"
	tagResult, err := f.client.UpsertTag(ctx, hubclient.UpsertTagInput{
		WorkspaceID: workspaceID, Name: tagName, Color: "#e5484d", IdempotencyKey: uuid.NewString(),
	})
	if err != nil {
		t.Fatalf("seed tag: %v", err)
	}
	modelID := seedTaggingModelID(t, f)
	seededPolicy, err := f.client.UpsertTaggingPolicy(ctx, hubclient.TaggingPolicyInput{
		WorkspaceID: workspaceID, Enabled: true, ClassifyOnCreate: true, ClassifyOnUpdate: true,
		AllowNewTagSuggestions: true, AutoApply: false, MinConfidence: "0.600", MaxTags: 5,
		ModelID: modelID.String(), ClassifierKind: "llm_structured", Strategy: "json_multi_label",
		IdempotencyKey: uuid.NewString(),
	})
	if err != nil {
		t.Fatalf("seed tagging policy: %v", err)
	}
	checkpointSessionID, checkpointMessageID, checkpointWorktreeID := seedUICheckpointSession(t, f)

	f.app.RefreshBoard()
	frameUntil(t, f.tt, 20*time.Second, "seed task on the board", func() bool {
		_, ok := fetchBoardTask(t, f, workspaceID, created.ID)
		return ok && f.app.State().Board.Kanban.Card(created.ID) != nil
	})

	// Open the detail drawer. SelectTask also loads the vocabulary and policy
	// the manual tag picker and reclassify gate depend on.
	if err := f.tt.Click(originalTitle); err != nil {
		t.Fatalf("open task detail: %v", err)
	}
	frameUntil(t, f.tt, 20*time.Second, "detail selected", func() bool {
		return f.app.State().Board.Kanban.Selected == created.ID
	})
	frameUntil(t, f.tt, 20*time.Second, "tag context loaded", func() bool {
		st := f.app.State()
		hasTag := false
		for _, tag := range st.Tags.Vocabulary {
			if tag.ID == tagResult.Tag.ID {
				hasTag = true
			}
		}
		return hasTag && st.Tags.Policy.Exists && st.PolicyReady()
	})

	// 1. Edit title and priority through the real form.
	if err := f.tt.Click("Edit task"); err != nil {
		t.Fatalf("open edit form: %v", err)
	}
	f.tt.Frame()
	const editedTitle = "UI edited task"
	replaceField(t, f.tt, "Title", editedTitle)
	if err := f.tt.Click("Priority P1"); err != nil {
		t.Fatalf("choose priority: %v", err)
	}
	if err := f.tt.Click("Save changes"); err != nil {
		t.Fatalf("save task edit: %v", err)
	}
	frameUntil(t, f.tt, 20*time.Second, "task edited on the Hub", func() bool {
		task, ok := fetchBoardTask(t, f, workspaceID, created.ID)
		return ok && task.Title == editedTitle && task.Priority == "TASK_PRIORITY_P1"
	})
	frameUntil(t, f.tt, 20*time.Second, "edited title rendered", func() bool {
		card := f.app.State().Board.Kanban.Card(created.ID)
		return card != nil && card.Title == editedTitle && card.Priority == "TASK_PRIORITY_P1"
	})
	if !f.tt.HasText(editedTitle) {
		t.Fatalf("edited title missing from the UI; texts=%v", f.tt.Texts())
	}

	// 2. Add the manual tag from the picker and remove it again.
	if err := f.tt.Click("＋ " + tagName); err != nil {
		t.Fatalf("add manual tag: %v", err)
	}
	frameUntil(t, f.tt, 20*time.Second, "manual tag on the Hub", func() bool {
		task, ok := fetchBoardTask(t, f, workspaceID, created.ID)
		if !ok {
			return false
		}
		for _, tag := range task.Tags {
			if tag.Name == tagName && tag.Source == "TAG_SOURCE_USER" {
				return true
			}
		}
		return false
	})
	frameUntil(t, f.tt, 20*time.Second, "manual tag rendered", func() bool {
		card := f.app.State().Board.Kanban.Card(created.ID)
		if card == nil {
			return false
		}
		for _, tag := range card.Tags {
			if tag.Name == tagName {
				return true
			}
		}
		return false
	})
	clickRole(t, f.tt, ui.RoleButton, `Remove tag "`+tagName+`"`)
	frameUntil(t, f.tt, 20*time.Second, "manual tag removed on the Hub", func() bool {
		task, ok := fetchBoardTask(t, f, workspaceID, created.ID)
		if !ok {
			return false
		}
		for _, tag := range task.Tags {
			if tag.Name == tagName {
				return false
			}
		}
		return true
	})
	frameUntil(t, f.tt, 20*time.Second, "manual tag removed from the card", func() bool {
		card := f.app.State().Board.Kanban.Card(created.ID)
		if card == nil {
			return false
		}
		for _, tag := range card.Tags {
			if tag.Name == tagName {
				return false
			}
		}
		return true
	})

	// 3. Force a reclassification with the real policy.
	if err := f.tt.Click("Reclassify"); err != nil {
		t.Fatalf("reclassify task: %v", err)
	}
	frameUntil(t, f.tt, 20*time.Second, "reclassification queued", func() bool {
		return strings.Contains(f.app.State().TaskGraph.Notice, "queued")
	})
	if got := queuedClassificationRuns(t, f, created.ID); got == 0 {
		t.Fatal("reclassify did not enqueue a classification run")
	}
	if notice := f.app.State().TaskGraph.Notice; !f.tt.HasText(notice) {
		t.Fatalf("reclassify feedback %q missing; texts=%v", notice, f.tt.Texts())
	}

	// 4. Save the policy from the Tags view.
	f.tt.Key(ui.Cmd, ui.KeyK)
	f.tt.Frame()
	if err := f.tt.Click("Go to Tags"); err != nil {
		t.Fatalf("navigate to tags: %v", err)
	}
	frameUntil(t, f.tt, 20*time.Second, "policy loaded in tags", func() bool {
		st := f.app.State()
		return st.Tab == app.TabTags && st.Tags.Policy.Exists
	})
	if !f.tt.HasText("Classification policy") {
		t.Fatalf("policy panel missing; texts=%v", f.tt.Texts())
	}
	if err := f.tt.Click("Auto-apply: Off"); err != nil {
		t.Fatalf("toggle auto-apply: %v", err)
	}
	if err := f.tt.Click("Save policy"); err != nil {
		t.Fatalf("save policy: %v", err)
	}
	frameUntil(t, f.tt, 20*time.Second, "policy saved on the Hub", func() bool {
		policy, err := f.client.GetTaggingPolicy(ctx, workspaceID)
		return err == nil && policy.AutoApply && policy.Version > seededPolicy.Policy.Version
	})
	frameUntil(t, f.tt, 20*time.Second, "policy saved feedback", func() bool {
		return strings.Contains(f.app.State().Tags.Policy.Notice, "saved")
	})

	// 5. Create a checkpoint in the seeded session using its head message and
	// worktree. Worktree file restore stays out of scope (#84).
	if err := f.tt.Click("Sessions"); err != nil {
		t.Fatalf("open sessions: %v", err)
	}
	frameUntil(t, f.tt, 20*time.Second, "checkpoint session listed", func() bool {
		for _, item := range f.app.State().Sessions.Items {
			if item.ID == checkpointSessionID.String() {
				return true
			}
		}
		return false
	})
	if err := f.tt.Click("E2E Checkpoint Session"); err != nil {
		t.Fatalf("open checkpoint session: %v", err)
	}
	frameUntil(t, f.tt, 20*time.Second, "session head loaded", func() bool {
		st := f.app.State()
		return st.Session.SessionID == checkpointSessionID.String() && st.Session.HeadMessageID != ""
	})
	const checkpointLabel = "before e2e"
	typeInto(t, f.tt, "Checkpoint label", checkpointLabel)
	if err := f.tt.Click("Create checkpoint"); err != nil {
		t.Fatalf("create checkpoint: %v", err)
	}
	frameUntil(t, f.tt, 20*time.Second, "checkpoint on the Hub", func() bool {
		var messageID, worktreeID uuid.UUID
		if err := db.WithSystemTx(ctx, f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `
				SELECT message_id, worktree_id FROM checkpoints
				WHERE session_id = $1 AND label = $2`, checkpointSessionID, checkpointLabel).Scan(&messageID, &worktreeID)
		}); err != nil {
			return false
		}
		return messageID == checkpointMessageID && worktreeID == checkpointWorktreeID
	})
	frameUntil(t, f.tt, 20*time.Second, "checkpoint listed in the session view", func() bool {
		for _, ref := range f.app.State().Session.Checkpoints {
			if ref.Label == checkpointLabel {
				return true
			}
		}
		return false
	})
	if !f.tt.HasText(checkpointLabel) {
		t.Fatalf("created checkpoint %q missing from the UI; texts=%v", checkpointLabel, f.tt.Texts())
	}
}

// e2ePNG builds a tiny valid PNG so the Files list can decode a real image.
func e2ePNG(t *testing.T, width, height int, fill color.NRGBA) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.SetNRGBA(x, y, fill)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

// seedEmptySession inserts a real session row so storage uploads can attach to
// it. Messages and blocks are added after the attachment exists.
func seedEmptySession(t *testing.T, f *uiFixture, title string) uuid.UUID {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	sessionID := uuid.New()
	if err := db.WithSystemTx(ctx, f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO sessions (
				id, workspace_id, agent_id, title, max_budget_usd, spent_usd,
				reserved_budget_usd, status, session_depth, call_chain,
				created_at, updated_at
			) VALUES ($1, $2, $3, $4, 5.000000, 0.000000, 0.000000, 'active', 0, '{}', $5, $5)`,
			sessionID, f.hub.Bootstrap.WorkspaceID, f.hub.AgentID, title, time.Now().UTC())
		return err
	}); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	return sessionID
}

// seedAttachmentSessionMessages writes a user text message and an assistant
// attachment block pointing at the real uploaded attachment, then makes the
// assistant message the session head.
func seedAttachmentSessionMessages(t *testing.T, f *uiFixture, sessionID, attachmentID uuid.UUID) (textMessageID, attachmentMessageID uuid.UUID) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	textMessageID, attachmentMessageID = uuid.New(), uuid.New()
	now := time.Now().UTC()
	if err := db.WithSystemTx(ctx, f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO messages (id, session_id, parent_id, role, status, created_at)
			VALUES ($1, $3, NULL, 'user', 'completed', $4),
			       ($2, $3, $1, 'assistant', 'completed', $5)`,
			textMessageID, attachmentMessageID, sessionID, now.Add(-2*time.Minute), now.Add(-time.Minute)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO message_blocks (id, message_id, seq_index, block_type, content, payload, created_at)
			VALUES ($1, $2, 0, 'text', 'E2E seed prompt', '{}'::jsonb, $3)`,
			uuid.New(), textMessageID, now.Add(-2*time.Minute)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO message_blocks (id, message_id, seq_index, block_type, content, payload, attachment_id, created_at)
			VALUES ($1, $2, 0, 'attachment', '', '{}'::jsonb, $3, $4)`,
			uuid.New(), attachmentMessageID, attachmentID, now.Add(-time.Minute)); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE sessions SET head_message_id = $2 WHERE id = $1`, sessionID, attachmentMessageID)
		return err
	}); err != nil {
		t.Fatalf("seed session messages: %v", err)
	}
	return textMessageID, attachmentMessageID
}

// seedOlderBranchMessage inserts a message before the client's snapshot and
// reparents the previous oldest message under it. The Hub branch now has one
// more message than the transcript already loaded, which is exactly what the
// backward ListMessages pager must fetch.
func seedOlderBranchMessage(t *testing.T, f *uiFixture, sessionID, previousOldest uuid.UUID, content string) uuid.UUID {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	olderID := uuid.New()
	if err := db.WithSystemTx(ctx, f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO messages (id, session_id, parent_id, role, status, created_at)
			VALUES ($1, $2, NULL, 'user', 'completed', $3)`,
			olderID, sessionID, time.Now().UTC().Add(-5*time.Minute)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO message_blocks (id, message_id, seq_index, block_type, content, payload, created_at)
			VALUES ($1, $2, 0, 'text', $3, '{}'::jsonb, $4)`,
			uuid.New(), olderID, content, time.Now().UTC().Add(-5*time.Minute)); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE messages SET parent_id = $2 WHERE id = $1`, previousOldest, olderID)
		return err
	}); err != nil {
		t.Fatalf("seed older branch message: %v", err)
	}
	return olderID
}

func uploadRealAttachment(t *testing.T, f *uiFixture, sessionID string, filename string, data []byte) hubclient.Attachment {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	ticket, err := f.client.CreateUploadURL(ctx, hubclient.CreateUploadInput{
		WorkspaceID:    f.hub.Bootstrap.WorkspaceID.String(),
		SessionID:      sessionID,
		Filename:       filename,
		MimeType:       "image/png",
		SizeBytes:      int64(len(data)),
		SHA256:         sha,
		Kind:           hubclient.AttachmentKindUserUpload,
		IdempotencyKey: uuid.NewString(),
	})
	if err != nil {
		t.Fatalf("CreateUploadURL(%s): %v", filename, err)
	}
	if err := f.client.PutObject(ctx, ticket.URL, ticket.Headers, data); err != nil {
		t.Fatalf("PutObject(%s): %v", filename, err)
	}
	att, err := f.client.ConfirmUpload(ctx, f.hub.Bootstrap.WorkspaceID.String(), ticket.AttachmentID, uuid.NewString())
	if err != nil {
		t.Fatalf("ConfirmUpload(%s): %v", filename, err)
	}
	if !strings.EqualFold(att.SHA256, sha) || att.SizeBytes != int64(len(data)) {
		t.Fatalf("confirmed attachment = %+v, want sha %s size %d", att, sha, len(data))
	}
	return att
}

// listWorkspaceAttachments lists every live attachment in the fixture
// workspace, including workspace-level uploads without a session.
func listWorkspaceAttachments(t *testing.T, f *uiFixture) []hubclient.Attachment {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	page, err := f.client.ListAttachments(ctx, hubclient.ListAttachmentsInput{
		WorkspaceID: f.hub.Bootstrap.WorkspaceID.String(),
		PageSize:    100,
	})
	if err != nil {
		t.Fatalf("ListAttachments: %v", err)
	}
	return page.Attachments
}

// TestUIE2EFilesAndSessionHistory drives the real Files and session-history
// surfaces against the real Hub: seed a real attachment and message block,
// assert list/quota metadata, download bytes, preview an image, upload through
// the toolbar path with a fake (non-native) file picker, delete the attachment
// and page older history back in. Nothing is faked except the native file
// dialog, which cannot run under Xvfb.
func TestUIE2EFilesAndSessionHistory(t *testing.T) {
	f := newUIFixture(t)
	f.login(t, f.hub.OwnerEmail, f.hub.OwnerPassword)
	f.waitReady(t)
	f.waitBoardLoaded(t)

	const title = "E2E Files Session"
	sessionID := seedEmptySession(t, f, title)
	pngData := e2ePNG(t, 4, 4, color.NRGBA{R: 0x22, G: 0x88, B: 0xee, A: 0xff})
	att := uploadRealAttachment(t, f, sessionID.String(), "pixel.png", pngData)
	textMessageID, _ := seedAttachmentSessionMessages(t, f, sessionID, mustUUID(t, att.ID))

	// A second workspace-level attachment has no live message block, so the
	// Hub's integrity check allows the UI delete path to tombstone it.
	draftData := e2ePNG(t, 5, 5, color.NRGBA{B: 0xdd, A: 0xff})
	draft := uploadRealAttachment(t, f, "", "draft.png", draftData)

	// Refresh the session browser so the Files row can resolve its session
	// association (the session was inserted after login).
	if err := f.tt.Click("Sessions"); err != nil {
		t.Fatalf("open Sessions: %v", err)
	}
	frameUntil(t, f.tt, 20*time.Second, "seeded session listed", func() bool {
		for _, item := range f.app.State().Sessions.Items {
			if item.ID == sessionID.String() {
				return true
			}
		}
		return false
	})

	// 1. Files: the real list, MIME/size and quota render.
	if err := f.tt.Click("Files"); err != nil {
		t.Fatalf("open Files: %v", err)
	}
	frameUntil(t, f.tt, 30*time.Second, "files list loaded", func() bool {
		st := f.app.State()
		return st.Tab == app.TabFiles && len(st.Files.Items) == 2 && st.Files.UsageLoaded
	})
	st := f.app.State()
	foundSeeded := false
	for _, item := range st.Files.Items {
		if item.ID == att.ID {
			foundSeeded = true
		}
	}
	if !foundSeeded {
		t.Fatalf("files = %+v", st.Files.Items)
	}
	wantUsage := int64(len(pngData) + len(draftData))
	if st.Files.Usage.TotalBytes != wantUsage || st.Files.Usage.VerifiedCount != 2 {
		t.Fatalf("usage = %+v, want %d bytes/2 verified", st.Files.Usage, wantUsage)
	}
	for _, want := range []string{"pixel.png", "draft.png", "image/png", "Verified", "Upload file"} {
		if !f.tt.HasText(want) {
			t.Fatalf("files UI missing %q; texts=%v", want, f.tt.Texts())
		}
	}
	if !f.tt.HasText(title) {
		t.Fatalf("file row missing its session association %q; texts=%v", title, f.tt.Texts())
	}

	// 2. Download through the row action: bytes must match the upload.
	clickRole(t, f.tt, ui.RoleButton, "Download pixel.png")
	frameUntil(t, f.tt, 30*time.Second, "attachment downloaded", func() bool {
		return f.app.State().Files.DownloadingID == "" && f.dialogs.savedCount() == 1
	})
	var saved []byte
	for _, data := range f.dialogs.savedSnapshot() {
		saved = data
	}
	if !bytes.Equal(saved, pngData) {
		t.Fatalf("downloaded bytes differ (got %d bytes)", len(saved))
	}

	// 3. Preview the image in the modal.
	clickRole(t, f.tt, ui.RoleButton, "Preview pixel.png")
	frameUntil(t, f.tt, 30*time.Second, "image preview loaded", func() bool {
		p := f.app.State().Preview
		return p != nil && p.Image && p.Err == ""
	})
	if !f.tt.HasText("Close") {
		t.Fatalf("preview modal missing; texts=%v", f.tt.Texts())
	}
	if err := f.tt.Click("Close"); err != nil {
		t.Fatalf("close preview: %v", err)
	}
	frameUntil(t, f.tt, 10*time.Second, "preview closed", func() bool {
		return f.app.State().Preview == nil
	})

	// 4. Upload through the toolbar button; the fake dialog supplies the path
	// instead of a native picker, so the same Actions path runs end to end.
	uploadPath := filepath.Join(t.TempDir(), "toolbar.png")
	uploadData := e2ePNG(t, 3, 3, color.NRGBA{G: 0xcc, A: 0xff})
	if err := os.WriteFile(uploadPath, uploadData, 0o600); err != nil {
		t.Fatalf("write upload file: %v", err)
	}
	f.dialogs.setPick(uploadPath)
	if err := f.tt.Click("Upload file"); err != nil {
		t.Fatalf("click upload: %v", err)
	}
	frameUntil(t, f.tt, 40*time.Second, "toolbar upload confirmed", func() bool {
		st := f.app.State()
		return !st.Files.Uploading && len(st.Files.Items) == 3
	})
	if st := f.app.State(); st.Files.Err != "" {
		t.Fatalf("upload error: %s", st.Files.Err)
	}
	attachments := listWorkspaceAttachments(t, f)
	if len(attachments) != 3 {
		t.Fatalf("Hub attachments = %d, want 3", len(attachments))
	}
	var toolbarAttachment hubclient.Attachment
	for _, item := range attachments {
		if item.Filename == "toolbar.png" {
			toolbarAttachment = item
		}
	}
	if toolbarAttachment.ID == "" {
		t.Fatalf("uploaded attachment missing from the Hub: %+v", attachments)
	}
	if want := int64(len(pngData) + len(draftData) + len(uploadData)); f.app.State().Files.Usage.TotalBytes != want {
		t.Fatalf("usage total = %d, want %d", f.app.State().Files.Usage.TotalBytes, want)
	}

	// 5. Session: open the transcript and prove the attachment block maps to
	// real metadata from ListAttachments.
	if err := f.tt.Click("Sessions"); err != nil {
		t.Fatalf("open Sessions: %v", err)
	}
	frameUntil(t, f.tt, 20*time.Second, "seeded session listed", func() bool {
		for _, item := range f.app.State().Sessions.Items {
			if item.ID == sessionID.String() {
				return true
			}
		}
		return false
	})
	if err := f.tt.Click(title); err != nil {
		t.Fatalf("open seeded session: %v", err)
	}
	frameUntil(t, f.tt, 30*time.Second, "session attachment metadata loaded", func() bool {
		st := f.app.State()
		return st.Session.SessionID == sessionID.String() &&
			st.Session.Attachments[att.ID].Filename == "pixel.png" &&
			len(st.Session.Blocks) >= 2
	})
	if !f.tt.HasText("pixel.png") {
		t.Fatalf("attachment block missing filename; texts=%v", f.tt.Texts())
	}
	if !f.tt.HasText("Preview pixel.png") {
		// Accessible label, visible text is just "Preview"; the assert above
		// already renders the block. Keep an explicit control check.
		if _, ok := f.tt.AccessByRole(ui.RoleButton, "Preview pixel.png"); !ok {
			t.Fatalf("attachment preview action missing; accessible=%v", accessibleNames(f.tt))
		}
	}

	// 6. "Load older" must fetch a message seeded after the snapshot loaded.
	olderID := seedOlderBranchMessage(t, f, sessionID, textMessageID, "E2E oldest note")
	if err := f.tt.Click("Load older messages"); err != nil {
		t.Fatalf("click load older: %v", err)
	}
	frameUntil(t, f.tt, 30*time.Second, "older message merged", func() bool {
		st := f.app.State()
		return !st.Session.HistoryLoading && len(st.Session.Messages) == 3
	})
	st = f.app.State()
	if len(st.Session.Messages) == 0 || st.Session.Messages[0].ID != olderID.String() {
		t.Fatalf("older message not at the head of the transcript: %+v", st.Session.Messages)
	}
	foundOlder := false
	for _, block := range st.Session.Blocks {
		if block.Content == "E2E oldest note" {
			foundOlder = true
		}
	}
	if !foundOlder {
		t.Fatalf("older block missing from the merged transcript: %+v", st.Session.Blocks)
	}
	if st.Session.HistoryErr != "" {
		t.Fatalf("history error: %s", st.Session.HistoryErr)
	}
	if !f.tt.HasText("No older messages") {
		t.Fatalf("exhausted history state missing; texts=%v", f.tt.Texts())
	}

	// 7. Delete the unreferenced attachment through the UI confirmation; the
	// live list and the Hub both drop it. The session attachment stays because
	// the Hub refuses to tombstone an object a live block still references.
	if err := f.tt.Click("Files"); err != nil {
		t.Fatalf("return to Files: %v", err)
	}
	frameUntil(t, f.tt, 20*time.Second, "files relisted", func() bool {
		return f.app.State().Tab == app.TabFiles && len(f.app.State().Files.Items) == 3
	})
	clickRole(t, f.tt, ui.RoleButton, "Delete draft.png")
	frameUntil(t, f.tt, 10*time.Second, "delete confirmation", func() bool {
		return f.app.State().Files.DeleteConfirm == draft.ID
	})
	clickRole(t, f.tt, ui.RoleButton, "Delete file draft.png")
	frameUntil(t, f.tt, 30*time.Second, "attachment deleted", func() bool {
		st := f.app.State()
		if st.Files.Err != "" {
			return true
		}
		for _, item := range st.Files.Items {
			if item.ID == draft.ID {
				return false
			}
		}
		return !st.Files.Loading
	})
	if msg := f.app.State().Files.Err; msg != "" {
		t.Fatalf("delete failed: %s", msg)
	}
	remaining := listWorkspaceAttachments(t, f)
	if len(remaining) != 2 {
		t.Fatalf("Hub attachments after delete = %+v", remaining)
	}
	seen := map[string]bool{}
	for _, item := range remaining {
		seen[item.ID] = true
	}
	if !seen[att.ID] || !seen[toolbarAttachment.ID] || seen[draft.ID] {
		t.Fatalf("Hub attachments after delete = %+v", remaining)
	}
	if want := int64(len(pngData) + len(uploadData)); f.app.State().Files.Usage.TotalBytes != want {
		t.Fatalf("usage after delete = %d, want %d", f.app.State().Files.Usage.TotalBytes, want)
	}
}

// seedWaitingInputSession inserts an idle interactive session with a user and
// an assistant message, so the desktop composer has a real transcript branch to
// follow up on.
func seedWaitingInputSession(t *testing.T, f *uiFixture, title string) (sessionID, assistantMessageID uuid.UUID) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	sessionID, userMessageID, assistantMessageID := uuid.New(), uuid.New(), uuid.New()
	now := time.Now().UTC()
	if err := db.WithSystemTx(ctx, f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO sessions (
				id, workspace_id, agent_id, title, max_budget_usd, spent_usd,
				reserved_budget_usd, status, head_message_id, session_depth, call_chain,
				created_at, updated_at
			) VALUES ($1, $2, $3, $4, 5.000000, 0.250000, 0.000000, 'waiting_input', NULL, 0, '{}', $5, $5)`,
			sessionID, f.hub.Bootstrap.WorkspaceID, f.hub.AgentID, title, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO messages (id, session_id, parent_id, role, status, created_at)
			VALUES ($1, $3, NULL, 'user', 'completed', $4),
			       ($2, $3, $1, 'assistant', 'completed', $5)`,
			userMessageID, assistantMessageID, sessionID, now.Add(-2*time.Minute), now.Add(-time.Minute)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO message_blocks (id, message_id, seq_index, block_type, content, payload, created_at)
			VALUES ($1, $2, 0, 'text', 'E2E compose prompt', '{}'::jsonb, $3),
			       ($4, $5, 0, 'text', 'E2E assistant reply', '{}'::jsonb, $6)`,
			uuid.New(), userMessageID, now.Add(-2*time.Minute),
			uuid.New(), assistantMessageID, now.Add(-time.Minute)); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE sessions SET head_message_id = $2 WHERE id = $1`, sessionID, assistantMessageID)
		return err
	}); err != nil {
		t.Fatalf("seed waiting_input session: %v", err)
	}
	return sessionID, assistantMessageID
}

// seedStatusSession inserts a session with an arbitrary lifecycle status.
func seedStatusSession(t *testing.T, f *uiFixture, title, status string) uuid.UUID {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	sessionID := uuid.New()
	if err := db.WithSystemTx(ctx, f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO sessions (
				id, workspace_id, agent_id, title, max_budget_usd, spent_usd,
				reserved_budget_usd, status, session_depth, call_chain,
				created_at, updated_at
			) VALUES ($1, $2, $3, $4, 5.000000, 0.000000, 0.000000, $5, 0, '{}', $6, $6)`,
			sessionID, f.hub.Bootstrap.WorkspaceID, f.hub.AgentID, title, status, time.Now().UTC())
		return err
	}); err != nil {
		t.Fatalf("seed %s session: %v", status, err)
	}
	return sessionID
}

type persistedBlock struct {
	SeqIndex     int32
	BlockType    string
	Content      string
	AttachmentID string
}

func persistedMessageBlocks(t *testing.T, f *uiFixture, sessionID, messageID uuid.UUID) []persistedBlock {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var out []persistedBlock
	if err := db.WithSystemTx(ctx, f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT seq_index, block_type, COALESCE(content, ''), COALESCE(attachment_id::text, '')
			FROM message_blocks WHERE session_id = $1 AND message_id = $2 ORDER BY seq_index`,
			sessionID, messageID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var b persistedBlock
			if err := rows.Scan(&b.SeqIndex, &b.BlockType, &b.Content, &b.AttachmentID); err != nil {
				return err
			}
			out = append(out, b)
		}
		return rows.Err()
	}); err != nil {
		t.Fatalf("read persisted blocks: %v", err)
	}
	return out
}

func sessionStatus(t *testing.T, f *uiFixture, sessionID uuid.UUID) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var status string
	if err := db.WithSystemTx(ctx, f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT status FROM sessions WHERE id = $1`, sessionID).Scan(&status)
	}); err != nil {
		t.Fatalf("read session status: %v", err)
	}
	return status
}

// openSeededSession refreshes the browser and opens one seeded session.
func openSeededSession(t *testing.T, f *uiFixture, sessionID uuid.UUID, title string) {
	t.Helper()
	if f.app.State().Tab != app.TabSessions {
		if err := f.tt.Click("Sessions"); err != nil {
			t.Fatalf("open Sessions: %v", err)
		}
	}
	if err := f.tt.Click("Refresh sessions"); err != nil {
		t.Fatalf("refresh sessions: %v", err)
	}
	frameUntil(t, f.tt, 20*time.Second, "seeded session listed", func() bool {
		for _, item := range f.app.State().Sessions.Items {
			if item.ID == sessionID.String() {
				return true
			}
		}
		return false
	})
	deadline := time.Now().Add(10 * time.Second)
	for {
		f.tt.Frame()
		if _, ok := f.tt.AccessByRole(ui.RoleButton, title); ok {
			break
		}
		if time.Now().After(deadline) {
			titles := make([]string, 0, len(f.app.State().Sessions.Items))
			for _, item := range f.app.State().Sessions.Items {
				titles = append(titles, item.Title)
			}
			t.Fatalf("session row %q not rendered; titles=%v accessible=%v texts=%v", title, titles, accessibleNames(f.tt), f.tt.Texts())
		}
		time.Sleep(10 * time.Millisecond)
	}
	clickRole(t, f.tt, ui.RoleButton, title)
	frameUntil(t, f.tt, 30*time.Second, "session transcript loaded", func() bool {
		st := f.app.State()
		return st.Session.SessionID == sessionID.String() && st.Session.Source == app.SourceLive
	})
}

// TestUIE2EMultiTurnComposerWaitingInput drives the real composer against the
// real Hub: type a follow-up, attach a file through the app upload action,
// assert the optimistic and then persisted user message, and complete the
// session with confirmation.
func TestUIE2EMultiTurnComposerWaitingInput(t *testing.T) {
	f := newUIFixture(t)
	f.login(t, f.hub.OwnerEmail, f.hub.OwnerPassword)
	f.waitReady(t)
	f.waitBoardLoaded(t)

	const title = "E2E Multi-turn Composer"
	sessionID, assistantID := seedWaitingInputSession(t, f, title)
	openSeededSession(t, f, sessionID, title)

	if !f.tt.HasText("Ready for your next message") {
		t.Fatalf("ready status missing; texts=%v", f.tt.Texts())
	}
	if st := f.app.State(); !st.SessionCanCompose() || !st.SessionCanClose() {
		t.Fatalf("waiting_input composer should be enabled: %+v", st.Session)
	}

	// Attach through the real action; the fake dialog only supplies the path.
	pngData := e2ePNG(t, 6, 6, color.NRGBA{R: 0xcc, G: 0x44, A: 0xff})
	path := filepath.Join(t.TempDir(), "follow-up.png")
	if err := os.WriteFile(path, pngData, 0o600); err != nil {
		t.Fatalf("write attachment: %v", err)
	}
	f.dialogs.setPick(path)
	clickRole(t, f.tt, ui.RoleButton, "Attach file")
	frameUntil(t, f.tt, 45*time.Second, "attachment staged", func() bool {
		st := f.app.State()
		return !st.Session.Composer.Uploading && len(st.Session.Composer.Attachments) == 1
	})
	if st := f.app.State(); st.Session.Composer.Err != "" {
		t.Fatalf("attach error: %s", st.Session.Composer.Err)
	}
	if !f.tt.HasText("follow-up.png") {
		t.Fatalf("attachment chip missing; texts=%v", f.tt.Texts())
	}

	typeInto(t, f.tt, "Follow-up message", "E2E follow-up text")
	preTail := f.app.State().Session.Messages[len(f.app.State().Session.Messages)-1]
	if preTail.ID != assistantID.String() || preTail.Role != "assistant" {
		t.Fatalf("seeded transcript tail = %+v", preTail)
	}
	if err := f.tt.Click("Send message"); err != nil {
		t.Fatalf("send follow-up: %v", err)
	}

	// Optimistic insert: the user message appears at the tail before the Hub
	// confirms it.
	optimisticLocal := ""
	deadline := time.Now().Add(20 * time.Second)
	for {
		f.tt.Frame()
		st := f.app.State()
		if len(st.Session.Messages) > 0 {
			last := st.Session.Messages[len(st.Session.Messages)-1]
			optimisticLocal = last.ID
			if last.Role == "user" {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("optimistic user message missing: draft=%q canSend=%v sending=%v pending=%+v err=%q messages=%+v",
				st.Session.Composer.Draft, st.SessionCanSend(), st.Session.Composer.Sending,
				st.Session.Composer.Pending, st.Session.Composer.Err, st.Session.Messages)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if optimisticLocal == assistantID.String() {
		t.Fatalf("optimistic message did not append: %q", optimisticLocal)
	}

	frameUntil(t, f.tt, 45*time.Second, "follow-up persisted", func() bool {
		st := f.app.State()
		p := st.Session.Composer.Pending
		return p != nil && p.MessageID != "" && !st.Session.Composer.Sending
	})
	st := f.app.State()
	pending := st.Session.Composer.Pending
	userMessageID := pending.MessageID
	if optimisticLocal != userMessageID && !strings.HasPrefix(optimisticLocal, "local-") {
		t.Fatalf("optimistic id %q not reconciled to %q", optimisticLocal, userMessageID)
	}
	if st.Session.HeadMessageID != userMessageID {
		t.Fatalf("head = %q, want %q", st.Session.HeadMessageID, userMessageID)
	}
	if mode := st.SessionComposerMode(); mode != app.ComposerModeWaiting {
		t.Fatalf("mode after send = %q", mode)
	}

	// Refreshing reconnects the real stream and the snapshot must still show
	// the persisted user message once, in the correct role and order.
	if err := f.tt.Click("Refresh session"); err != nil {
		t.Fatalf("refresh session: %v", err)
	}
	frameUntil(t, f.tt, 30*time.Second, "persisted follow-up after refresh", func() bool {
		st := f.app.State()
		var matches int
		for _, m := range st.Session.Messages {
			if m.ID == userMessageID {
				matches++
			}
		}
		return matches == 1
	})
	// The reconnected stream sends a fresh snapshot; wait for it to replace the
	// delta-built block (the delta form carries no attachment_id column).
	frameUntil(t, f.tt, 30*time.Second, "snapshot attachment block", func() bool {
		for _, b := range f.app.State().Session.Blocks {
			if b.MessageID == userMessageID && b.Type == sessions.BlockAttachment && b.AttachmentID != "" {
				return true
			}
		}
		return false
	})
	st = f.app.State()
	last := st.Session.Messages[len(st.Session.Messages)-1]
	if last.ID != userMessageID || last.Role != "user" {
		t.Fatalf("tail message = %+v, want the persisted user follow-up", last)
	}
	var attachmentID string
	for _, b := range st.Session.Blocks {
		if b.MessageID == userMessageID && b.Type == sessions.BlockAttachment {
			attachmentID = b.AttachmentID
		}
	}
	if attachmentID == "" {
		t.Fatalf("attachment block missing from persisted message %q (head %q): %+v", userMessageID, st.Session.HeadMessageID, st.Session.Blocks)
	}
	if st.Session.Attachments[attachmentID].Filename != "follow-up.png" {
		frameUntil(t, f.tt, 20*time.Second, "attachment metadata", func() bool {
			return f.app.State().Session.Attachments[attachmentID].Filename == "follow-up.png"
		})
	}
	if !f.tt.HasText("follow-up.png") {
		t.Fatalf("attachment filename missing from the transcript; texts=%v", f.tt.Texts())
	}
	// The Hub persisted the user message with both blocks, in order.
	persisted := persistedMessageBlocks(t, f, sessionID, mustUUID(t, userMessageID))
	if len(persisted) != 2 || persisted[0].BlockType != "text" || persisted[0].Content != "E2E follow-up text" {
		t.Fatalf("persisted blocks = %+v", persisted)
	}
	if persisted[1].BlockType != "attachment" || persisted[1].AttachmentID != attachmentID || persisted[1].Content != "follow-up.png" {
		t.Fatalf("persisted attachment block = %+v (block id %q)", persisted[1], attachmentID)
	}

	// Complete the session through the confirmation; the Hub enforces the
	// terminal transition and the composer becomes read-only.
	clickRole(t, f.tt, ui.RoleButton, "Complete session")
	frameUntil(t, f.tt, 10*time.Second, "close confirmation", func() bool {
		return f.app.State().Session.Composer.CloseConfirm
	})
	clickRole(t, f.tt, ui.RoleButton, "Confirm complete session")
	frameUntil(t, f.tt, 45*time.Second, "session completed", func() bool {
		return f.app.State().SessionStatusName() == "completed"
	})
	frameUntil(t, f.tt, 20*time.Second, "terminal composer state", func() bool {
		st := f.app.State()
		return !st.SessionCanCompose() && !st.SessionCanClose() && st.SessionComposerMode() == app.ComposerModeTerminal
	})
	if got := sessionStatus(t, f, sessionID); got != "completed" {
		t.Fatalf("Hub session status = %q, want completed", got)
	}
	if !f.tt.HasText("Completed") {
		t.Fatalf("completed status missing; texts=%v", f.tt.Texts())
	}
}

// TestUIE2EMultiTurnComposerDisabledStates proves the composer is disabled for
// sessions the Hub would reject: active (a turn is running) and
// waiting_approval (the agent is blocked on a tool decision).
func TestUIE2EMultiTurnComposerDisabledStates(t *testing.T) {
	f := newUIFixture(t)
	f.login(t, f.hub.OwnerEmail, f.hub.OwnerPassword)
	f.waitReady(t)
	f.waitBoardLoaded(t)

	activeTitle := "E2E Active Composer"
	activeID := seedStatusSession(t, f, activeTitle, "active")
	openSeededSession(t, f, activeID, activeTitle)
	frameUntil(t, f.tt, 20*time.Second, "active status rendered", func() bool {
		return f.tt.HasText("Agent is working")
	})
	st := f.app.State()
	if st.SessionCanCompose() || st.SessionCanAttach() || st.SessionCanClose() {
		t.Fatalf("active session composer enabled: %+v", st.Session)
	}
	for _, name := range []string{"Send message", "Attach file", "Complete session"} {
		access, ok := f.tt.AccessByRole(ui.RoleButton, name)
		if !ok {
			t.Fatalf("button %q missing; accessible=%v", name, accessibleNames(f.tt))
		}
		if !access.Disabled {
			t.Fatalf("button %q should be disabled for an active session", name)
		}
	}

	approvalTitle := "E2E Approval Composer"
	approvalID := seedStatusSession(t, f, approvalTitle, "waiting_approval")
	openSeededSession(t, f, approvalID, approvalTitle)
	frameUntil(t, f.tt, 20*time.Second, "approval status rendered", func() bool {
		st := f.app.State()
		return st.Session.SessionID == approvalID.String() && !st.SessionCanCompose()
	})
	st = f.app.State()
	if st.SessionStatusName() != "waiting_approval" {
		t.Fatalf("status = %q", st.SessionStatusName())
	}
	if st.SessionCanClose() {
		t.Fatal("waiting_approval session must not offer Complete session")
	}
}

// seedUIAdminUser inserts a real user that is not a workspace member yet, so
// the admin console can add and remove them through the real RPCs.
func seedUIAdminUser(t *testing.T, f *uiFixture) (uuid.UUID, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	userID := uuid.New()
	email := "ui-admin-" + uuid.NewString() + "@example.invalid"
	if err := db.WithSystemTx(ctx, f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO users (id, email, display_name, system_role, status, auth_provider, password_hash)
			VALUES ($1, $2, 'UI Added Member', 'member', 'active', 'local', 'x')`,
			userID, email)
		return err
	}); err != nil {
		t.Fatalf("seed admin user: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = db.WithSystemTx(cleanCtx, f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM workspace_members WHERE user_id = $1`, userID)
			_, _ = tx.Exec(ctx, `DELETE FROM devices WHERE owner_user_id = $1`, userID)
			_, _ = tx.Exec(ctx, `DELETE FROM users WHERE id = $1`, userID)
			return nil
		})
	})
	return userID, email
}

// TestUIE2EAdminConsole drives the real admin console against the real Hub:
// roster/device/agent reads, workspace edit, member add/remove, device grant
// removal/re-grant, one-time enrollment token, and the non-admin denial path.
func TestUIE2EAdminConsole(t *testing.T) {
	f := newUIFixture(t)
	f.login(t, f.hub.OwnerEmail, f.hub.OwnerPassword)
	f.waitReady(t)
	f.waitBoardLoaded(t)
	workspaceID := f.hub.Bootstrap.WorkspaceID.String()
	ctx := context.Background()
	// Logging in as the second user creates a device owned by them; the Hub's
	// tenant cleanup only removes devices owned by the bootstrap user.
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = db.WithSystemTx(cleanCtx, f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `DELETE FROM devices WHERE owner_user_id = $1`, f.hub.SecondUserID)
			return err
		})
	})

	// Open Admin from the rail and wait for all sections to load.
	if err := f.tt.Click("Admin"); err != nil {
		t.Fatalf("open admin: %v", err)
	}
	frameUntil(t, f.tt, 30*time.Second, "admin console loaded", func() bool {
		st := f.app.State()
		return st.Tab == app.TabAdmin && st.Admin.Enabled && st.Admin.Err == "" &&
			!st.Admin.WorkspacesLoading && len(st.Admin.Workspaces) > 0 &&
			!st.Admin.MembersLoading && len(st.Admin.Members) > 0 &&
			!st.Admin.DevicesLoading && len(st.Admin.Devices) > 0 &&
			!st.Admin.AgentsLoading && len(st.Admin.Agents) > 0
	})
	if !f.tt.HasText("E2E Workspace") {
		t.Fatalf("workspaces section missing the seeded workspace; texts=%v", f.tt.Texts())
	}

	// Edit the current workspace's name through the real form.
	clickRole(t, f.tt, ui.RoleButton, "Edit workspace E2E Workspace")
	const renamed = "E2E Workspace Renamed"
	replaceField(t, f.tt, "Workspace name", renamed)
	if err := f.tt.Click("Save workspace"); err != nil {
		t.Fatalf("save workspace: %v", err)
	}
	frameUntil(t, f.tt, 30*time.Second, "workspace renamed on the Hub", func() bool {
		workspaces, err := f.client.ListAdminWorkspaces(ctx)
		if err != nil {
			return false
		}
		for _, ws := range workspaces {
			if ws.ID == workspaceID {
				return ws.Name == renamed
			}
		}
		return false
	})

	// Members: the seeded roster renders; add a fresh user, then remove them.
	clickRole(t, f.tt, ui.RoleTab, "Members")
	frameUntil(t, f.tt, 20*time.Second, "members section", func() bool {
		return f.app.State().Admin.Section == app.AdminSectionMembers
	})
	if !f.tt.HasText(f.hub.SecondUserEmail) || !f.tt.HasText(f.hub.OwnerEmail) {
		t.Fatalf("member roster missing seeded users; texts=%v", f.tt.Texts())
	}
	memberID, memberEmail := seedUIAdminUser(t, f)
	typeInto(t, f.tt, "Email or user ID", memberEmail)
	if err := f.tt.Click("Add member"); err != nil {
		t.Fatalf("add member: %v", err)
	}
	frameUntil(t, f.tt, 30*time.Second, "member added on the Hub", func() bool {
		page, err := f.client.ListWorkspaceMembers(ctx, workspaceID, "", 200, 0)
		if err != nil {
			return false
		}
		for _, member := range page.Members {
			if member.UserID == memberID.String() {
				return true
			}
		}
		return false
	})
	frameUntil(t, f.tt, 20*time.Second, "member rendered", func() bool {
		if f.app.State().Admin.MembersLoading {
			return false
		}
		for _, member := range f.app.State().Admin.Members {
			if member.UserID == memberID.String() {
				return true
			}
		}
		return false
	})
	clickRole(t, f.tt, ui.RoleButton, "Remove member UI Added Member")
	frameUntil(t, f.tt, 10*time.Second, "remove member confirmation", func() bool {
		confirm := f.app.State().Admin.Confirm
		return confirm != nil && confirm.Kind == app.AdminConfirmRemove && confirm.UserID == memberID.String()
	})
	clickRole(t, f.tt, ui.RoleButton, "Remove")
	frameUntil(t, f.tt, 30*time.Second, "member removed on the Hub", func() bool {
		page, err := f.client.ListWorkspaceMembers(ctx, workspaceID, "", 200, 0)
		if err != nil {
			return false
		}
		for _, member := range page.Members {
			if member.UserID == memberID.String() {
				return false
			}
		}
		return true
	})

	// Devices: seeded device with its endpoint; remove then re-grant access.
	clickRole(t, f.tt, ui.RoleTab, "Devices")
	frameUntil(t, f.tt, 20*time.Second, "devices section", func() bool {
		return f.app.State().Admin.Section == app.AdminSectionDevices
	})
	if !f.tt.HasText("e2e-granted-device") {
		t.Fatalf("devices section missing seeded device; texts=%v", f.tt.Texts())
	}
	// Flip the seeded grant to read-only directly, then prove Grant access
	// upserts it back to execute through ManageDeviceWorkspace.
	if err := db.WithSystemTx(ctx, f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE device_workspaces SET access_mode = 'read_only' WHERE device_id = $1 AND workspace_id = $2`,
			f.hub.DeviceID, workspaceID)
		return err
	}); err != nil {
		t.Fatalf("seed read-only grant: %v", err)
	}
	f.app.RefreshAdmin()
	frameUntil(t, f.tt, 20*time.Second, "read-only grant rendered", func() bool {
		for _, device := range f.app.State().Admin.Devices {
			if device.ID != f.hub.DeviceID.String() {
				continue
			}
			for _, grant := range device.Grants {
				if grant.WorkspaceID == workspaceID && grant.AccessMode == "read_only" {
					return true
				}
			}
		}
		return false
	})
	clickRole(t, f.tt, ui.RoleButton, "Grant access for e2e-granted-device")
	frameUntil(t, f.tt, 30*time.Second, "device grant upgraded on the Hub", func() bool {
		page, err := f.client.ListDevices(ctx, hubclient.ListDevicesInput{WorkspaceID: workspaceID, IncludeRevoked: true})
		if err != nil {
			return false
		}
		for _, device := range page.Devices {
			if device.ID != f.hub.DeviceID.String() {
				continue
			}
			for _, grant := range device.Grants {
				if grant.WorkspaceID == workspaceID && grant.AccessMode == "execute" {
					return true
				}
			}
		}
		return false
	})
	frameUntil(t, f.tt, 20*time.Second, "upgraded grant rendered", func() bool {
		if f.app.State().Admin.DevicesLoading {
			return false
		}
		for _, device := range f.app.State().Admin.Devices {
			if device.ID != f.hub.DeviceID.String() {
				continue
			}
			for _, grant := range device.Grants {
				if grant.WorkspaceID == workspaceID && grant.AccessMode == "execute" {
					return true
				}
			}
		}
		return false
	})
	// Revocation confirmation shows the blast-radius copy and cancel is safe.
	clickRole(t, f.tt, ui.RoleButton, "Revoke device e2e-granted-device")
	frameUntil(t, f.tt, 10*time.Second, "revoke confirmation", func() bool {
		confirm := f.app.State().Admin.Confirm
		return confirm != nil && confirm.Kind == app.AdminConfirmRevoke
	})
	if !f.tt.HasText("This revokes the device everywhere") {
		t.Fatalf("revoke confirmation missing blast-radius copy; texts=%v", f.tt.Texts())
	}
	clickRole(t, f.tt, ui.RoleButton, "Cancel")
	frameUntil(t, f.tt, 10*time.Second, "revoke cancelled", func() bool {
		return f.app.State().Admin.Confirm == nil
	})

	clickRole(t, f.tt, ui.RoleButton, "Remove access for e2e-granted-device")
	frameUntil(t, f.tt, 30*time.Second, "device grant removed on the Hub", func() bool {
		page, err := f.client.ListDevices(ctx, hubclient.ListDevicesInput{WorkspaceID: workspaceID, IncludeRevoked: true})
		if err != nil {
			return false
		}
		for _, device := range page.Devices {
			if device.ID == f.hub.DeviceID.String() {
				for _, grant := range device.Grants {
					if grant.WorkspaceID == workspaceID {
						return false
					}
				}
			}
		}
		return true
	})

	// Enrollment token: shown once, then gone after Done and never restored.
	if err := f.tt.Click("Create enrollment token"); err != nil {
		t.Fatalf("create enrollment token: %v", err)
	}
	frameUntil(t, f.tt, 30*time.Second, "token dialog", func() bool {
		return f.app.State().Admin.EnrollmentToken != nil
	})
	token := f.app.State().Admin.EnrollmentToken
	if token == nil || token.Plaintext == "" || token.JoinCommand == "" {
		t.Fatalf("token = %+v", token)
	}
	if !f.tt.HasText(token.Plaintext) || !f.tt.HasText(token.JoinCommand) {
		t.Fatalf("token dialog missing plaintext/command; texts=%v", f.tt.Texts())
	}
	if err := f.tt.Click("Done"); err != nil {
		t.Fatalf("close token dialog: %v", err)
	}
	frameUntil(t, f.tt, 10*time.Second, "token dialog closed", func() bool {
		return f.app.State().Admin.EnrollmentToken == nil
	})
	f.tt.Frame()
	if f.tt.HasText(token.Plaintext) {
		t.Fatalf("plaintext token still rendered after close; texts=%v", f.tt.Texts())
	}
	f.app.RefreshAdmin()
	frameUntil(t, f.tt, 20*time.Second, "admin refresh after token", func() bool {
		return !f.app.State().Admin.WorkspacesLoading && f.app.State().Admin.EnrollmentToken == nil
	})

	// Agents: read-only inventory from AdminService.ListAgents.
	clickRole(t, f.tt, ui.RoleTab, "Agents")
	frameUntil(t, f.tt, 20*time.Second, "agents section", func() bool {
		return f.app.State().Admin.Section == app.AdminSectionAgents
	})
	if !f.tt.HasText("e2e-agent") || !f.tt.HasText("E2E Model") {
		t.Fatalf("agents section missing seeded agent; texts=%v", f.tt.Texts())
	}

	// Non-admin: a second desktop signs in as the seeded member and proves both
	// the UI permission state and the Hub's own denial.
	secondary := newUIFixtureWithHub(t, f.hub)
	secondary.login(t, f.hub.SecondUserEmail, f.hub.SecondUserPassword)
	frameUntil(t, secondary.tt, 45*time.Second, "member login attempted", func() bool {
		st := secondary.app.State()
		return st.Phase == app.PhaseReady || st.LastError != ""
	})
	if st := secondary.app.State(); st.Phase != app.PhaseReady {
		t.Fatalf("member login failed: phase=%q err=%q texts=%v", st.Phase, st.LastError, secondary.tt.Texts())
	}
	frameUntil(t, secondary.tt, 20*time.Second, "member workspace ready", func() bool {
		return secondary.app.State().CurrentWorkspace == workspaceID
	})
	if err := secondary.tt.Click("Admin"); err != nil {
		t.Fatalf("open admin as member: %v", err)
	}
	frameUntil(t, secondary.tt, 20*time.Second, "member permission state", func() bool {
		st := secondary.app.State()
		return st.Tab == app.TabAdmin && !st.Admin.Enabled && st.Admin.Err != ""
	})
	if !secondary.tt.HasText("Workspace administrator access required") {
		t.Fatalf("permission state missing; texts=%v", secondary.tt.Texts())
	}
	if secondary.tt.HasText("New workspace") {
		t.Fatalf("member sees admin write controls; texts=%v", secondary.tt.Texts())
	}

	denied, err := hubclient.New(hubclient.Config{
		BaseURL:  f.hub.PublicURL,
		Store:    &hubclient.MemoryTokenStore{},
		DeviceID: "desktop-ui-denied-" + uuid.NewString(),
	})
	if err != nil {
		t.Fatalf("denied client: %v", err)
	}
	if err := denied.Load(ctx); err != nil {
		t.Fatalf("denied load: %v", err)
	}
	if _, err := denied.LoginLocal(ctx, f.hub.SecondUserEmail, f.hub.SecondUserPassword); err != nil {
		t.Fatalf("member login: %v", err)
	}
	if _, err := denied.ListWorkspaceMembers(ctx, workspaceID, "", 10, 0); !hubclient.IsPermissionDenied(err) {
		t.Fatalf("member ListWorkspaceMembers = %v, want PermissionDenied", err)
	}
}

// TestUIE2EAdminCatalog drives the Phase A remainder: model providers/models,
// vault secret metadata plus write-only creation, and notification channels,
// all against the real Hub and PostgreSQL. It also proves a workspace admin can
// manage workspace-scoped secrets/channels but cannot write the global catalog.
func TestUIE2EAdminCatalog(t *testing.T) {
	f := newUIFixture(t)
	f.login(t, f.hub.OwnerEmail, f.hub.OwnerPassword)
	f.waitReady(t)
	f.waitBoardLoaded(t)
	workspaceID := f.hub.Bootstrap.WorkspaceID.String()
	ctx := context.Background()

	providerName := "ui-provider-" + uuid.NewString()
	modelCode := "ui-model-" + uuid.NewString()
	secretName := "ui-secret-" + uuid.NewString()
	channelName := "ui-channel-" + uuid.NewString()
	workspaceAdminSecret := "ui-ws-admin-secret-" + uuid.NewString()
	// Deliberately distinctive so any retained copy is easy to detect.
	const secretPlaintext = "ui-plaintext-do-not-render-7c1f"
	const channelSecret = "ui-channel-secret-do-not-render"

	globals, err := f.client.ListSecretsMetadata(ctx, "")
	if err != nil {
		t.Fatalf("list global secrets: %v", err)
	}
	var globalSecretName string
	for _, secret := range globals {
		if secret.ID == f.hub.GlobalSecretID.String() {
			globalSecretName = secret.Name
			break
		}
	}
	if globalSecretName == "" {
		t.Fatalf("seeded global secret %s not listed", f.hub.GlobalSecretID)
	}

	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = db.WithSystemTx(cleanCtx, f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM model_providers WHERE name = $1`, providerName)
			_, _ = tx.Exec(ctx, `DELETE FROM notification_channels WHERE name = $1`, channelName)
			_, _ = tx.Exec(ctx, `DELETE FROM secrets WHERE name = ANY($1::text[])`,
				[]string{secretName, workspaceAdminSecret})
			_, _ = tx.Exec(ctx, `DELETE FROM devices WHERE owner_user_id = $1`, f.hub.WorkspaceAdminUserID)
			return nil
		})
	})

	if err := f.tt.Click("Admin"); err != nil {
		t.Fatalf("open admin: %v", err)
	}
	frameUntil(t, f.tt, 40*time.Second, "catalog sections loaded", func() bool {
		st := f.app.State()
		return st.Tab == app.TabAdmin && st.Admin.Enabled && st.Admin.Err == "" &&
			!st.Admin.ProvidersLoading && !st.Admin.ModelsLoading &&
			!st.Admin.SecretsLoading && !st.Admin.ChannelsLoading
	})

	// Models: seeded provider/model are visible; create both through the form.
	clickRole(t, f.tt, ui.RoleTab, "Models")
	frameUntil(t, f.tt, 20*time.Second, "models section", func() bool {
		return f.app.State().Admin.Section == app.AdminSectionModels
	})
	if !f.tt.HasText("E2E Model") {
		t.Fatalf("models section missing seeded model; texts=%v", f.tt.Texts())
	}

	clickRole(t, f.tt, ui.RoleButton, "New provider")
	typeInto(t, f.tt, "Provider name", providerName)
	typeInto(t, f.tt, "Base URL", "https://provider.example.invalid")
	typeInto(t, f.tt, "Extra headers JSON", `{"x-ui-test":"1"}`)
	clickRole(t, f.tt, ui.RoleButton, "Save")
	frameUntil(t, f.tt, 30*time.Second, "provider saved on the Hub", func() bool {
		if f.app.State().Admin.Err != "" {
			return false
		}
		providers, err := f.client.ListModelProviders(ctx, workspaceID, false)
		if err != nil {
			return false
		}
		for _, provider := range providers {
			if provider.Name == providerName {
				return provider.ProviderType == "openai_compatible" && provider.IsEnabled &&
					strings.Contains(provider.ExtraHeadersJSON, "x-ui-test")
			}
		}
		return false
	})

	clickRole(t, f.tt, ui.RoleButton, "New model")
	typeInto(t, f.tt, "Model code", modelCode)
	typeInto(t, f.tt, "Display name", "UI Model")
	typeInto(t, f.tt, "Context window", "4096")
	typeInto(t, f.tt, "Max output tokens", "1024")
	typeInto(t, f.tt, "Capabilities JSON", `{"tools":true}`)
	typeInto(t, f.tt, "Input USD / 1M", "0.1")
	typeInto(t, f.tt, "Output USD / 1M", "0.2")
	clickRole(t, f.tt, ui.RoleButton, "Save")
	frameUntil(t, f.tt, 30*time.Second, "model saved on the Hub", func() bool {
		models, err := f.client.ListModels(ctx, workspaceID, "", false)
		if err != nil {
			return false
		}
		for _, model := range models {
			if model.ModelCode == modelCode {
				return model.ContextWindow == 4096 && model.MaxOutputTokens == 1024 &&
					model.Pricing.InputUSD == "0.100000" && model.Pricing.OutputUSD != ""
			}
		}
		return false
	})
	frameUntil(t, f.tt, 20*time.Second, "model rendered", func() bool { return f.tt.HasText("UI Model") })

	// Secrets: metadata lists both scopes, and a workspace secret is write-only.
	clickRole(t, f.tt, ui.RoleTab, "Secrets")
	frameUntil(t, f.tt, 20*time.Second, "secrets section", func() bool {
		return f.app.State().Admin.Section == app.AdminSectionSecrets
	})
	if !f.tt.HasText(globalSecretName) {
		t.Fatalf("secrets section missing seeded global secret; texts=%v", f.tt.Texts())
	}

	clickRole(t, f.tt, ui.RoleButton, "New secret")
	typeInto(t, f.tt, "Secret name", secretName)
	typeInto(t, f.tt, "Secret value", secretPlaintext)
	clickRole(t, f.tt, ui.RoleButton, "Create")
	frameUntil(t, f.tt, 30*time.Second, "workspace secret created on the Hub", func() bool {
		secrets, err := f.client.ListSecretsMetadata(ctx, workspaceID)
		if err != nil {
			return false
		}
		for _, secret := range secrets {
			if secret.Name == secretName {
				return true
			}
		}
		return false
	})
	frameUntil(t, f.tt, 20*time.Second, "workspace secret rendered", func() bool {
		st := f.app.State()
		if st.Admin.SecretsLoading {
			return false
		}
		for _, secret := range st.Admin.Secrets {
			if secret.Name == secretName {
				return true
			}
		}
		return false
	})
	if f.tt.HasText(secretPlaintext) || strings.Contains(fmt.Sprintf("%+v", f.app.State()), secretPlaintext) {
		t.Fatalf("plaintext secret was rendered or retained")
	}

	clickRole(t, f.tt, ui.RoleButton, "Delete secret "+secretName)
	frameUntil(t, f.tt, 10*time.Second, "secret delete confirmation", func() bool {
		confirm := f.app.State().Admin.Confirm
		return confirm != nil && confirm.Kind == app.AdminConfirmDeleteSecret && confirm.SecretID != ""
	})
	clickRole(t, f.tt, ui.RoleButton, "Delete")
	frameUntil(t, f.tt, 30*time.Second, "workspace secret deleted on the Hub", func() bool {
		secrets, err := f.client.ListSecretsMetadata(ctx, workspaceID)
		if err != nil {
			return false
		}
		for _, secret := range secrets {
			if secret.Name == secretName {
				return false
			}
		}
		return true
	})

	// Deleting the referenced global secret must warn about dependents, then
	// actually detach it from the seeded provider.
	clickRole(t, f.tt, ui.RoleButton, "Delete secret "+globalSecretName)
	frameUntil(t, f.tt, 10*time.Second, "global secret confirmation", func() bool {
		confirm := f.app.State().Admin.Confirm
		return confirm != nil && confirm.Kind == app.AdminConfirmDeleteSecret && confirm.SecretGlobal
	})
	if !f.tt.HasText("reference this secret") {
		t.Fatalf("secret delete warning missing dependents; texts=%v", f.tt.Texts())
	}
	clickRole(t, f.tt, ui.RoleButton, "Delete")
	frameUntil(t, f.tt, 30*time.Second, "global secret deleted on the Hub", func() bool {
		secrets, err := f.client.ListSecretsMetadata(ctx, "")
		if err != nil {
			return false
		}
		for _, secret := range secrets {
			if secret.ID == f.hub.GlobalSecretID.String() {
				return false
			}
		}
		return true
	})
	frameUntil(t, f.tt, 20*time.Second, "provider secret detached", func() bool {
		providers, err := f.client.ListModelProviders(ctx, workspaceID, false)
		if err != nil {
			return false
		}
		for _, provider := range providers {
			if provider.ID == f.hub.SecretProviderID.String() {
				return provider.SecretID == ""
			}
		}
		return false
	})

	// Notifications: seed channel listed; create, test and delete a channel.
	clickRole(t, f.tt, ui.RoleTab, "Notifications")
	frameUntil(t, f.tt, 20*time.Second, "notifications section", func() bool {
		st := f.app.State()
		return st.Admin.Section == app.AdminSectionNotifications && !st.Admin.ChannelsLoading
	})
	if !f.tt.HasText("e2e-notify") {
		t.Fatalf("notifications section missing seeded channel; texts=%v", f.tt.Texts())
	}

	clickRole(t, f.tt, ui.RoleButton, "New channel")
	typeInto(t, f.tt, "Channel name", channelName)
	typeInto(t, f.tt, "Config JSON", `{"url":"https://example.invalid/ui-hook"}`)
	typeInto(t, f.tt, "Secret (write-only)", channelSecret)
	clickRole(t, f.tt, ui.RoleButton, "Create")
	frameUntil(t, f.tt, 30*time.Second, "channel created on the Hub", func() bool {
		channels, err := f.client.ListNotificationChannels(ctx, workspaceID)
		if err != nil {
			return false
		}
		for _, channel := range channels {
			if channel.Name == channelName {
				return channel.ChannelType == "webhook"
			}
		}
		return false
	})
	frameUntil(t, f.tt, 20*time.Second, "channel rendered", func() bool {
		st := f.app.State()
		if st.Admin.ChannelsLoading {
			return false
		}
		for _, channel := range st.Admin.Channels {
			if channel.Name == channelName {
				return true
			}
		}
		return false
	})
	if f.tt.HasText(channelSecret) {
		t.Fatalf("write-only channel secret was rendered")
	}

	typeInto(t, f.tt, "Test title", "UI test")
	typeInto(t, f.tt, "Test body", "hello from the catalog test")
	clickRole(t, f.tt, ui.RoleButton, "Send test to "+channelName)
	frameUntil(t, f.tt, 20*time.Second, "notification test delivered", func() bool {
		test := f.app.State().Admin.NotificationTest
		return test != nil && test.Delivered
	})
	if !f.tt.HasText("Test delivered.") {
		t.Fatalf("delivery result not surfaced; texts=%v", f.tt.Texts())
	}

	clickRole(t, f.tt, ui.RoleButton, "Delete channel "+channelName)
	frameUntil(t, f.tt, 10*time.Second, "channel delete confirmation", func() bool {
		confirm := f.app.State().Admin.Confirm
		return confirm != nil && confirm.Kind == app.AdminConfirmDeleteChannel
	})
	clickRole(t, f.tt, ui.RoleButton, "Delete")
	frameUntil(t, f.tt, 30*time.Second, "channel deleted on the Hub", func() bool {
		channels, err := f.client.ListNotificationChannels(ctx, workspaceID)
		if err != nil {
			return false
		}
		for _, channel := range channels {
			if channel.Name == channelName {
				return false
			}
		}
		return true
	})

	// Workspace admin (no system role): catalog is read-only, but workspace
	// secrets and channels are within RBAC.
	secondary := newUIFixtureWithHub(t, f.hub)
	secondary.login(t, f.hub.WorkspaceAdminEmail, f.hub.WorkspaceAdminPassword)
	frameUntil(t, secondary.tt, 45*time.Second, "workspace admin ready", func() bool {
		st := secondary.app.State()
		return st.Phase == app.PhaseReady || st.LastError != ""
	})
	if st := secondary.app.State(); st.Phase != app.PhaseReady {
		t.Fatalf("workspace admin login failed: phase=%q err=%q", st.Phase, st.LastError)
	}
	frameUntil(t, secondary.tt, 20*time.Second, "workspace admin workspace ready", func() bool {
		return secondary.app.State().CurrentWorkspace == workspaceID
	})
	if err := secondary.tt.Click("Admin"); err != nil {
		t.Fatalf("open admin as workspace admin: %v", err)
	}
	frameUntil(t, secondary.tt, 30*time.Second, "workspace admin console", func() bool {
		st := secondary.app.State()
		return st.Tab == app.TabAdmin && st.Admin.Enabled && !st.Admin.ProvidersLoading
	})
	clickRole(t, secondary.tt, ui.RoleTab, "Models")
	frameUntil(t, secondary.tt, 20*time.Second, "workspace admin models", func() bool {
		st := secondary.app.State()
		return st.Admin.Section == app.AdminSectionModels && !st.Admin.ProvidersLoading
	})
	if !secondary.tt.HasText("Read-only: a system owner/admin") {
		t.Fatalf("workspace admin missing read-only notice; texts=%v", secondary.tt.Texts())
	}
	if _, ok := secondary.tt.AccessByRole(ui.RoleButton, "New provider"); ok {
		t.Fatalf("workspace admin sees catalog write controls")
	}

	clickRole(t, secondary.tt, ui.RoleTab, "Secrets")
	frameUntil(t, secondary.tt, 20*time.Second, "workspace admin secrets", func() bool {
		st := secondary.app.State()
		return st.Admin.Section == app.AdminSectionSecrets && !st.Admin.SecretsLoading
	})
	clickRole(t, secondary.tt, ui.RoleButton, "New secret")
	typeInto(t, secondary.tt, "Secret name", workspaceAdminSecret)
	typeInto(t, secondary.tt, "Secret value", "ws-admin-plaintext")
	clickRole(t, secondary.tt, ui.RoleButton, "Create")
	frameUntil(t, secondary.tt, 30*time.Second, "workspace admin secret created", func() bool {
		secrets, err := f.client.ListSecretsMetadata(ctx, workspaceID)
		if err != nil {
			return false
		}
		for _, secret := range secrets {
			if secret.Name == workspaceAdminSecret {
				return true
			}
		}
		return false
	})

	clickRole(t, secondary.tt, ui.RoleTab, "Notifications")
	frameUntil(t, secondary.tt, 20*time.Second, "workspace admin notifications", func() bool {
		st := secondary.app.State()
		return st.Admin.Section == app.AdminSectionNotifications && !st.Admin.ChannelsLoading
	})
	if _, ok := secondary.tt.AccessByRole(ui.RoleButton, "New channel"); !ok {
		t.Fatalf("workspace admin cannot create workspace channels")
	}

	// The Hub itself rejects catalog writes for a workspace admin.
	denied, err := hubclient.New(hubclient.Config{
		BaseURL:  f.hub.PublicURL,
		Store:    &hubclient.MemoryTokenStore{},
		DeviceID: "desktop-ui-catalog-denied-" + uuid.NewString(),
	})
	if err != nil {
		t.Fatalf("denied client: %v", err)
	}
	if err := denied.Load(ctx); err != nil {
		t.Fatalf("denied load: %v", err)
	}
	if _, err := denied.LoginLocal(ctx, f.hub.WorkspaceAdminEmail, f.hub.WorkspaceAdminPassword); err != nil {
		t.Fatalf("workspace admin login: %v", err)
	}
	if _, err := denied.UpsertModelProvider(ctx, workspaceID, hubclient.UpsertModelProviderInput{
		Name: providerName + "-denied", ProviderType: "openai_compatible", BaseURL: "https://denied.example.invalid",
	}); !hubclient.IsPermissionDenied(err) {
		t.Fatalf("workspace admin UpsertModelProvider = %v, want PermissionDenied", err)
	}
}

// TestUIE2EAdminUsageMemoryA2A drives Phase B1/B2 against the real Hub: usage
// totals/series, memory list/search/verify/delete, the read-only A2A monitor,
// and the member read-only RBAC boundary.
func TestUIE2EAdminUsageMemoryA2A(t *testing.T) {
	f := newUIFixture(t)
	f.login(t, f.hub.OwnerEmail, f.hub.OwnerPassword)
	f.waitReady(t)
	f.waitBoardLoaded(t)
	workspaceID := f.hub.Bootstrap.WorkspaceID.String()
	ctx := context.Background()

	if err := f.tt.Click("Admin"); err != nil {
		t.Fatalf("open admin: %v", err)
	}
	frameUntil(t, f.tt, 40*time.Second, "admin phase B loaded", func() bool {
		st := f.app.State()
		return st.Tab == app.TabAdmin && st.Admin.Enabled && st.Admin.Err == "" &&
			!st.Admin.UsageSummaryLoading && !st.Admin.UsageRecordsLoading &&
			!st.Admin.MemoryLoading && !st.Admin.DelegationsLoading
	})

	// Usage: the seeded session is the only spend in the current window.
	clickRole(t, f.tt, ui.RoleTab, "Usage")
	frameUntil(t, f.tt, 20*time.Second, "usage section", func() bool {
		return f.app.State().Admin.Section == app.AdminSectionUsage
	})
	summary := f.app.State().Admin.UsageSummary
	if summary.TotalSpentUSD != "2.500000" || summary.ReservedUSD != "0.250000" {
		t.Fatalf("summary spend = %+v", summary)
	}
	if summary.SessionCount != 1 || summary.MessageCount != 2 {
		t.Fatalf("summary counts = sessions %d messages %d", summary.SessionCount, summary.MessageCount)
	}
	if summary.DelegationSpentUSD != "0.300000" || summary.DelegationReservedUSD != "0.050000" {
		t.Fatalf("delegation spend = %q/%q", summary.DelegationSpentUSD, summary.DelegationReservedUSD)
	}
	if !f.tt.HasText("2.500000") || !f.tt.HasText("0.300000") || !f.tt.HasText(f.hub.UsageMessageID.String()) {
		t.Fatalf("usage section missing real rows; texts=%v", f.tt.Texts())
	}

	// Group-by Day reads settled message cost and keys on the UTC date.
	clickRole(t, f.tt, ui.RoleRadio, "Day")
	frameUntil(t, f.tt, 20*time.Second, "day series", func() bool {
		st := f.app.State()
		return st.Admin.UsageGroupBy == hubclient.UsageGroupDay && !st.Admin.UsageSummaryLoading &&
			len(st.Admin.UsageSummary.Series) == 1
	})
	series := f.app.State().Admin.UsageSummary.Series[0]
	if len(series.Key) != len("2006-01-02") || series.SpentUSD != "2.000000" ||
		series.InputTokens != 110 || series.OutputTokens != 55 {
		t.Fatalf("day series = %+v", series)
	}
	if !f.tt.HasText(series.Key) || !f.tt.HasText("2.000000") {
		t.Fatalf("day series not rendered; texts=%v", f.tt.Texts())
	}

	// Memory: workspace rows, hybrid search, verify and delete.
	clickRole(t, f.tt, ui.RoleTab, "Memory")
	frameUntil(t, f.tt, 20*time.Second, "memory section", func() bool {
		st := f.app.State()
		return st.Admin.Section == app.AdminSectionMemory && !st.Admin.MemoryLoading
	})
	page, err := f.client.ListMemories(ctx, hubclient.ListMemoriesInput{
		WorkspaceID: workspaceID, Scope: hubclient.MemoryScopeWorkspace,
	})
	if err != nil {
		t.Fatalf("ListMemories: %v", err)
	}
	var runbook, note hubclient.Memory
	for _, memory := range page.Memories {
		switch memory.ID {
		case f.hub.MemoryVerifiedID.String():
			runbook = memory
		case f.hub.MemoryUnverifiedID.String():
			note = memory
		}
	}
	if runbook.ID == "" || note.ID == "" {
		t.Fatalf("seeded memories missing from %+v", page.Memories)
	}
	if !f.tt.HasText(runbook.Content) || !f.tt.HasText(note.Content) {
		t.Fatalf("memory section missing seeded content; texts=%v", f.tt.Texts())
	}

	typeInto(t, f.tt, "Search memories", "runbook")
	clickRole(t, f.tt, ui.RoleButton, "Search")
	frameUntil(t, f.tt, 25*time.Second, "memory search", func() bool {
		st := f.app.State().Admin
		return st.MemorySearchActive && !st.MemorySearchLoading && st.MemorySearchErr == ""
	})
	if !f.tt.HasText(runbook.Content) || !f.tt.HasText("score") {
		t.Fatalf("search results missing runbook/score; texts=%v", f.tt.Texts())
	}
	clickRole(t, f.tt, ui.RoleButton, "Clear search")
	frameUntil(t, f.tt, 10*time.Second, "search cleared", func() bool {
		return !f.app.State().Admin.MemorySearchActive
	})

	clickRole(t, f.tt, ui.RoleButton, "Verify memory "+adminMemoryTitle(note))
	frameUntil(t, f.tt, 30*time.Second, "memory verified on the Hub", func() bool {
		page, err := f.client.ListMemories(ctx, hubclient.ListMemoriesInput{
			WorkspaceID: workspaceID, Scope: hubclient.MemoryScopeWorkspace,
		})
		if err != nil {
			return false
		}
		for _, memory := range page.Memories {
			if memory.ID == note.ID {
				return memory.TrustLevel == hubclient.MemoryTrustVerified
			}
		}
		return false
	})

	clickRole(t, f.tt, ui.RoleButton, "Delete memory "+adminMemoryTitle(runbook))
	frameUntil(t, f.tt, 10*time.Second, "memory delete confirmation", func() bool {
		confirm := f.app.State().Admin.Confirm
		return confirm != nil && confirm.Kind == app.AdminConfirmDeleteMemory && confirm.MemoryID == runbook.ID
	})
	if !f.tt.HasText("expires the memory") {
		t.Fatalf("delete confirmation missing explanation; texts=%v", f.tt.Texts())
	}
	clickRole(t, f.tt, ui.RoleButton, "Delete")
	frameUntil(t, f.tt, 30*time.Second, "memory expired on the Hub", func() bool {
		page, err := f.client.ListMemories(ctx, hubclient.ListMemoriesInput{
			WorkspaceID: workspaceID, Scope: hubclient.MemoryScopeWorkspace,
		})
		if err != nil {
			return false
		}
		for _, memory := range page.Memories {
			if memory.ID == runbook.ID {
				return false
			}
		}
		return true
	})

	// A2A: seeded delegation list and detail, never ticket material.
	clickRole(t, f.tt, ui.RoleTab, "A2A")
	frameUntil(t, f.tt, 20*time.Second, "A2A section", func() bool {
		st := f.app.State()
		return st.Admin.Section == app.AdminSectionA2A && !st.Admin.DelegationsLoading
	})
	var delegationID string
	for _, delegation := range f.app.State().Admin.Delegations {
		if delegation.ID == f.hub.UsageDelegationID.String() {
			delegationID = delegation.ID
		}
	}
	if delegationID == "" {
		st := f.app.State().Admin
		t.Fatalf("seeded delegation missing: err=%q total=%d rows=%+v", st.DelegationsErr, st.DelegationTotal, st.Delegations)
	}
	if !f.tt.HasText("Completed") || !f.tt.HasText("0.300000") {
		t.Fatalf("A2A list missing seeded delegation; texts=%v", f.tt.Texts())
	}
	clickRole(t, f.tt, ui.RoleButton, "Open delegation "+shortID(delegationID))
	frameUntil(t, f.tt, 25*time.Second, "delegation detail", func() bool {
		st := f.app.State().Admin
		return st.DelegationDetailID == delegationID && st.DelegationDetail != nil && !st.DelegationDetailLoading
	})
	if !f.tt.HasText("No return artifact registered.") || !f.tt.HasText("Timeline") {
		t.Fatalf("detail missing artifact/timeline; texts=%v", f.tt.Texts())
	}
	for _, text := range f.tt.Texts() {
		if strings.Contains(text, "eyJ") || strings.Contains(text, "ticket_jti") {
			t.Fatalf("ticket material rendered: %q", text)
		}
	}
	clickRole(t, f.tt, ui.RoleButton, "Close")
	frameUntil(t, f.tt, 10*time.Second, "detail closed", func() bool {
		return f.app.State().Admin.DelegationDetailID == ""
	})

	// Members can read usage/memory/delegations but cannot verify or delete.
	member, err := hubclient.New(hubclient.Config{
		BaseURL:  f.hub.PublicURL,
		Store:    &hubclient.MemoryTokenStore{},
		DeviceID: "desktop-ui-member-phaseb-" + uuid.NewString(),
	})
	if err != nil {
		t.Fatalf("member client: %v", err)
	}
	if err := member.Load(ctx); err != nil {
		t.Fatalf("member load: %v", err)
	}
	if _, err := member.LoginLocal(ctx, f.hub.SecondUserEmail, f.hub.SecondUserPassword); err != nil {
		t.Fatalf("member login: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = db.WithSystemTx(cleanCtx, f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `DELETE FROM devices WHERE owner_user_id = $1`, f.hub.SecondUserID)
			return err
		})
	})
	if _, err := member.GetUsageSummary(ctx, hubclient.UsageSummaryInput{WorkspaceID: workspaceID}); err != nil {
		t.Fatalf("member GetUsageSummary: %v", err)
	}
	if _, err := member.ListMemories(ctx, hubclient.ListMemoriesInput{WorkspaceID: workspaceID}); err != nil {
		t.Fatalf("member ListMemories: %v", err)
	}
	if _, err := member.ListDelegations(ctx, hubclient.ListDelegationsInput{WorkspaceID: workspaceID}); err != nil {
		t.Fatalf("member ListDelegations: %v", err)
	}
	if _, err := member.VerifyMemory(ctx, workspaceID, note.ID, hubclient.MemoryTrustUnverified, ""); !hubclient.IsPermissionDenied(err) {
		t.Fatalf("member VerifyMemory = %v, want PermissionDenied", err)
	}
	if _, err := member.DeleteMemory(ctx, workspaceID, note.ID, ""); !hubclient.IsPermissionDenied(err) {
		t.Fatalf("member DeleteMemory = %v, want PermissionDenied", err)
	}
}

func mustUUID(t *testing.T, raw string) uuid.UUID {
	t.Helper()
	id, err := uuid.Parse(raw)
	if err != nil {
		t.Fatalf("uuid.Parse(%q): %v", raw, err)
	}
	return id
}

// seedAuditFixture creates real task events through the board RPCs and then
// adds deterministic audit rows straight into the source tables: a bounded set
// of task updates (enough for a second page), one redaction-proof payload, and
// one decided approval carrying arguments and a decision note that the audit
// projection must never expose.
func seedAuditFixture(t *testing.T, f *uiFixture, workspaceID string, taskID uuid.UUID) (approvalID, redactionID uuid.UUID, secrets []string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	approvalID = uuid.New()
	redactionID = uuid.New()
	secret := "sk-proj-audit-test-SECRETSECRETSECRETSECRETSECRET"
	decisionNote := "DECISION-NOTE-MUST-NOT-APPEAR"
	command := "cat /etc/audit-shadow-fixture"
	secrets = []string{secret, decisionNote, command, "ticket_jti"}

	sessionID := f.hub.UsageSessionID
	messageID := f.hub.UsageMessageID
	blockID := uuid.New()
	ownerID := f.hub.Bootstrap.UserID

	err := db.WithSystemTx(ctx, f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO message_blocks (id, session_id, workspace_id, message_id, seq_index, block_type, payload, created_at)
			VALUES ($1, $2, $3, $4, 91, 'tool_use', '{}', now() - interval '3 minutes')`,
			blockID, sessionID, workspaceID, messageID); err != nil {
			return fmt.Errorf("seed audit message block: %w", err)
		}
		arguments := fmt.Sprintf(`{"command":%q,"token":%q}`, command, "ticket_jti="+uuid.NewString())
		modified := fmt.Sprintf(`{"command":%q}`, command+" --modified")
		if _, err := tx.Exec(ctx, `
			INSERT INTO tool_approvals (
				id, workspace_id, session_id, message_block_id, tool_name, arguments_snapshot,
				risk_reason, status, modified_arguments, decision_note,
				requested_by_user_id, decided_by_user_id, decided_by_device_id,
				expires_at, created_at, decided_at
			) VALUES (
				$1, $2, $3, $4, 'bash', $5::jsonb,
				'reads environment variables', 'approved', $6::jsonb, $7,
				$8, $8, $9,
				now() + interval '10 minutes', now() - interval '3 minutes', now() - interval '30 seconds'
			)`, approvalID, workspaceID, sessionID, blockID, arguments, modified, decisionNote,
			ownerID, f.hub.DeviceID); err != nil {
			return fmt.Errorf("seed audit approval: %w", err)
		}
		for i := 0; i < 22; i++ {
			id := uuid.New()
			payload := fmt.Sprintf(`{"step":%d}`, i)
			minutes := i + 1
			if i == 0 {
				id = redactionID
				payload = fmt.Sprintf(`{"api_key":%q,"note":"bounded audit payload"}`, secret)
				minutes = 0
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO task_events (id, workspace_id, task_id, actor_type, actor_user_id, event_type, payload, created_at)
				VALUES ($1, $2, $3, 'user', $4, 'updated', $5::jsonb, now() - ($6 || ' minutes')::interval)`,
				id, workspaceID, taskID, ownerID, payload, fmt.Sprint(minutes)); err != nil {
				return fmt.Errorf("seed audit task event %d: %w", i, err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed audit fixture: %v", err)
	}
	return approvalID, redactionID, secrets
}

// TestUIE2EAdminAudit drives the Phase B3 audit tab against the real Hub and
// PostgreSQL: seeded task/approval rows, source and event-type filters, paging,
// payload redaction, and the member read boundary.
func TestUIE2EAdminAudit(t *testing.T) {
	f := newUIFixture(t)
	f.login(t, f.hub.OwnerEmail, f.hub.OwnerPassword)
	f.waitReady(t)
	f.waitBoardLoaded(t)
	workspaceID := f.hub.Bootstrap.WorkspaceID.String()
	ctx := context.Background()

	board, err := f.client.FetchBoard(ctx, workspaceID)
	if err != nil {
		t.Fatalf("FetchBoard: %v", err)
	}
	if len(board.Columns) < 2 {
		t.Fatalf("board columns = %d, want at least 2", len(board.Columns))
	}
	created, err := f.client.CreateTask(ctx, hubclient.CreateTaskInput{
		WorkspaceID:    workspaceID,
		ColumnID:       board.Columns[0].ID,
		Title:          "E2E audit task",
		IdempotencyKey: uuid.NewString(),
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if _, err := f.client.MoveTask(ctx, workspaceID, created.ID, board.Columns[1].ID, "", false, uuid.NewString()); err != nil {
		t.Fatalf("MoveTask: %v", err)
	}
	approvalID, redactionID, secrets := seedAuditFixture(t, f, workspaceID, mustUUID(t, created.ID))

	if err := f.tt.Click("Admin"); err != nil {
		t.Fatalf("open admin: %v", err)
	}
	frameUntil(t, f.tt, 40*time.Second, "admin audit loaded", func() bool {
		st := f.app.State()
		return st.Tab == app.TabAdmin && st.Admin.Enabled && st.Admin.Err == "" &&
			!st.Admin.AuditLoading
	})
	clickRole(t, f.tt, ui.RoleTab, "Audit")
	frameUntil(t, f.tt, 25*time.Second, "audit section", func() bool {
		st := f.app.State()
		return st.Admin.Section == app.AdminSectionAudit && !st.Admin.AuditLoading
	})

	st := f.app.State().Admin
	if st.AuditTotal < 25 {
		t.Fatalf("audit total = %d, want at least 25 seeded rows", st.AuditTotal)
	}
	if len(st.AuditEvents) != adminAuditPageSize {
		t.Fatalf("first audit page = %d rows, want %d", len(st.AuditEvents), adminAuditPageSize)
	}
	var approvalEvent, createdEvent, movedEvent *hubclient.AuditEvent
	for i := range st.AuditEvents {
		event := &st.AuditEvents[i]
		switch {
		case event.ApprovalID == approvalID.String():
			approvalEvent = event
		case event.EventType == "created" && event.TaskID == created.ID:
			createdEvent = event
		case event.EventType == "moved" && event.TaskID == created.ID:
			movedEvent = event
		}
	}
	if approvalEvent == nil || createdEvent == nil || movedEvent == nil {
		t.Fatalf("seeded audit rows missing: approval=%v created=%v moved=%v rows=%+v",
			approvalEvent != nil, createdEvent != nil, movedEvent != nil, st.AuditEvents)
	}
	if approvalEvent.Source != hubclient.AuditSourceApproval ||
		approvalEvent.Summary != "bash: reads environment variables" {
		t.Fatalf("approval row = %+v", approvalEvent)
	}
	if approvalEvent.PayloadJSON != "" {
		t.Fatalf("approval payload must be empty: %q", approvalEvent.PayloadJSON)
	}
	if !f.tt.HasText("Audit events") || !f.tt.HasText("bash: reads environment variables") ||
		!f.tt.HasText("Approval "+shortID(approvalID.String())) {
		t.Fatalf("audit rows missing; texts=%v", f.tt.Texts())
	}
	if !f.tt.HasText("created in") || !f.tt.HasText("moved from") {
		t.Fatalf("task summaries missing; texts=%v", f.tt.Texts())
	}
	if !f.tt.HasText("user " + shortID(f.hub.Bootstrap.UserID.String())) {
		t.Fatalf("actor user missing; texts=%v", f.tt.Texts())
	}

	// Payload detail: the seeded secret was redacted by the Hub, and the
	// approval's arguments/note are not in the feed at all.
	showLabel := "Show payload " + shortID(redactionID.String())
	clickRole(t, f.tt, ui.RoleButton, showLabel)
	f.tt.Frame()
	payloadTexts := strings.Join(f.tt.Texts(), "\n")
	if !strings.Contains(payloadTexts, "[REDACTED]") {
		t.Fatalf("redacted payload not rendered; texts=%v", f.tt.Texts())
	}
	for _, event := range st.AuditEvents {
		if strings.Contains(event.Summary, secrets[1]) || strings.Contains(event.PayloadJSON, secrets[1]) {
			t.Fatalf("decision note leaked in event %+v", event)
		}
	}
	for _, text := range f.tt.Texts() {
		for _, secret := range secrets {
			if strings.Contains(text, secret) {
				t.Fatalf("sensitive value %q rendered in audit UI: %q", secret, text)
			}
		}
	}
	if f.tt.HasText(secrets[2]) || f.tt.HasText(secrets[1]) || f.tt.HasText("ticket_jti") {
		t.Fatalf("arguments/note/ticket leaked; texts=%v", f.tt.Texts())
	}

	// Source filter: approvals only.
	clickRole(t, f.tt, ui.RoleRadio, "Approval")
	frameUntil(t, f.tt, 20*time.Second, "audit approval filter", func() bool {
		st := f.app.State().Admin
		return st.AuditSource == hubclient.AuditSourceApproval && !st.AuditLoading && st.AuditTotal == 1
	})
	if ev := f.app.State().Admin.AuditEvents; len(ev) != 1 || ev[0].Source != hubclient.AuditSourceApproval ||
		ev[0].ApprovalID != approvalID.String() {
		t.Fatalf("approval source rows = %+v", ev)
	}

	// Event-type filter through the free-text field and Apply.
	clickRole(t, f.tt, ui.RoleButton, "Reset filters")
	frameUntil(t, f.tt, 20*time.Second, "audit reset before type filter", func() bool {
		st := f.app.State().Admin
		return st.AuditSource == hubclient.AuditSourceAll && !st.AuditLoading && st.AuditTotal >= 25
	})
	typeInto(t, f.tt, "Event type", "approval.approved")
	clickRole(t, f.tt, ui.RoleButton, "Apply filters")
	frameUntil(t, f.tt, 20*time.Second, "audit type filter", func() bool {
		st := f.app.State().Admin
		return st.AuditEventType == "approval.approved" && !st.AuditLoading && st.AuditTotal == 1
	})
	if ev := f.app.State().Admin.AuditEvents; len(ev) != 1 || ev[0].EventType != "approval.approved" {
		t.Fatalf("event-type rows = %+v", ev)
	}

	// Paging: page one is full, page two holds the rest.
	clickRole(t, f.tt, ui.RoleButton, "Reset filters")
	frameUntil(t, f.tt, 20*time.Second, "audit reset before paging", func() bool {
		st := f.app.State().Admin
		return st.AuditSource == hubclient.AuditSourceAll && !st.AuditLoading && st.AuditOffset == 0
	})
	total := f.app.State().Admin.AuditTotal
	clickRole(t, f.tt, ui.RoleButton, "Next page")
	frameUntil(t, f.tt, 20*time.Second, "audit second page", func() bool {
		st := f.app.State().Admin
		return !st.AuditLoading && st.AuditOffset == adminAuditPageSize
	})
	if got := len(f.app.State().Admin.AuditEvents); got != int(total)-adminAuditPageSize {
		t.Fatalf("second page rows = %d, want %d", got, int(total)-adminAuditPageSize)
	}
	if !f.tt.HasText("Page 2 of") {
		t.Fatalf("page label missing; texts=%v", f.tt.Texts())
	}
	clickRole(t, f.tt, ui.RoleButton, "Previous page")
	frameUntil(t, f.tt, 20*time.Second, "audit first page", func() bool {
		st := f.app.State().Admin
		return !st.AuditLoading && st.AuditOffset == 0
	})

	// Explicit refresh stays read-only and reloads the same feed.
	clickRole(t, f.tt, ui.RoleButton, "Refresh audit")
	frameUntil(t, f.tt, 20*time.Second, "audit refreshed", func() bool {
		st := f.app.State().Admin
		return !st.AuditLoading && st.AuditErr == "" && len(st.AuditEvents) > 0
	})
	for _, name := range []string{"Approve", "Reject", "Delete", "Save"} {
		if _, ok := f.tt.AccessByRole(ui.RoleButton, name); ok {
			t.Fatalf("audit feed exposes mutation control %q", name)
		}
	}

	// A workspace member can read the same feed over the real Hub.
	member, err := hubclient.New(hubclient.Config{
		BaseURL:  f.hub.PublicURL,
		Store:    &hubclient.MemoryTokenStore{},
		DeviceID: "desktop-ui-audit-member-" + uuid.NewString(),
	})
	if err != nil {
		t.Fatalf("member client: %v", err)
	}
	if err := member.Load(ctx); err != nil {
		t.Fatalf("member load: %v", err)
	}
	if _, err := member.LoginLocal(ctx, f.hub.SecondUserEmail, f.hub.SecondUserPassword); err != nil {
		t.Fatalf("member login: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = db.WithSystemTx(cleanCtx, f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `DELETE FROM devices WHERE owner_user_id = $1`, f.hub.SecondUserID)
			return err
		})
	})
	page, err := member.ListAuditEvents(ctx, hubclient.ListAuditEventsInput{
		WorkspaceID: workspaceID, Limit: 5,
	})
	if err != nil {
		t.Fatalf("member ListAuditEvents: %v", err)
	}
	if page.Total < total || len(page.Events) != 5 {
		t.Fatalf("member audit page = total %d rows %d", page.Total, len(page.Events))
	}
}

// TestUIE2ESessionReopenKeepsTranscript drives the real restore path that
// regressed: open session A (the Hub streams a snapshot and the cached cursor
// is persisted), open B, then reopen A. The fresh view must request a snapshot
// instead of resuming from A's cached cursor, so both messages remain visible.
func TestUIE2ESessionReopenKeepsTranscript(t *testing.T) {
	f := newUIFixtureWithCache(t, newUICache())
	f.login(t, f.hub.OwnerEmail, f.hub.OwnerPassword)
	f.waitReady(t)
	f.waitBoardLoaded(t)

	const (
		titleA = "E2E Reopen A"
		titleB = "E2E Reopen B"
	)
	aID, _, _ := seedTwoMessageSession(t, f, titleA, "reopen A first", "reopen A second", "")
	bID, _, _ := seedTwoMessageSession(t, f, titleB, "reopen B first", "reopen B second", "")

	openSeededSession(t, f, aID, titleA)
	frameUntil(t, f.tt, 30*time.Second, "A transcript", func() bool {
		st := f.app.State()
		return st.Session.SessionID == aID.String() && len(st.Session.Messages) == 2
	})
	f.tt.Advance(2 * time.Second)
	frameUntil(t, f.tt, 10*time.Second, "A second message rendered", func() bool {
		return f.tt.HasText("reopen A second")
	})

	openSeededSession(t, f, bID, titleB)
	frameUntil(t, f.tt, 30*time.Second, "B transcript", func() bool {
		st := f.app.State()
		return st.Session.SessionID == bID.String() && len(st.Session.Messages) == 2
	})

	openSeededSession(t, f, aID, titleA)
	frameUntil(t, f.tt, 30*time.Second, "A transcript after reopen", func() bool {
		st := f.app.State()
		return st.Session.SessionID == aID.String() && len(st.Session.Messages) == 2 &&
			st.Session.Source == app.SourceLive
	})
	f.tt.Advance(2 * time.Second)
	f.tt.Frame()
	if !f.tt.HasText("reopen A first") || !f.tt.HasText("reopen A second") {
		t.Fatalf("reopened transcript lost messages; blocks=%+v texts=%v", f.app.State().Session.Blocks, f.tt.Texts())
	}
	st := f.app.State()
	for _, block := range st.Session.Blocks {
		if block.Content == "reopen B second" {
			t.Fatalf("B branch leaked into the reopened A transcript: %+v", st.Session.Blocks)
		}
	}
}

// TestUIE2ECheckpointWorktreeRestore drives the combined Desktop restore over
// the real Hub and UI: the agent-node worktree restore is confirmed before the
// Hub conversation branch switch, and a Hub-side rejection leaves an explicit
// retriable "disk restored, conversation branch pending" state in the UI
// instead of claiming full success.
func TestUIE2ECheckpointWorktreeRestore(t *testing.T) {
	nodeRestore := &uiFakeNodeRestore{}
	f := newUIFixtureWithNodeRestore(t, nodeRestore)
	f.login(t, f.hub.OwnerEmail, f.hub.OwnerPassword)
	f.waitReady(t)
	f.waitBoardLoaded(t)
	ctx := context.Background()

	const title = "E2E Combined Restore"
	sessionID, firstID, _, worktreeID, checkpointID := seedWorktreeCheckpointSession(
		t, f, title, "restore branch one", "restore branch two", "waiting_input", "worktree target")
	openSeededSession(t, f, sessionID, title)
	frameUntil(t, f.tt, 30*time.Second, "mutated branch loaded", func() bool {
		st := f.app.State()
		return st.Session.SessionID == sessionID.String() && st.Session.HeadMessageID != firstID.String()
	})

	// Open the real picker, select the checkpoint, and run both confirmations.
	if err := f.tt.Click("Choose checkpoint"); err != nil {
		t.Fatalf("open checkpoint picker: %v", err)
	}
	frameUntil(t, f.tt, 20*time.Second, "checkpoint listed", func() bool {
		for _, ref := range f.app.State().Session.Checkpoints {
			if ref.ID == checkpointID.String() {
				return true
			}
		}
		return false
	})
	if err := f.tt.Click("worktree target"); err != nil {
		t.Fatalf("select checkpoint row: %v", err)
	}
	frameUntil(t, f.tt, 10*time.Second, "restore warning", func() bool {
		d := f.app.State().Session.Restore
		return d != nil && d.Step == app.RestoreStepWarn && d.CheckpointID == checkpointID.String()
	})
	if err := f.tt.Click("Continue"); err != nil {
		t.Fatalf("continue restore warning: %v", err)
	}
	frameUntil(t, f.tt, 10*time.Second, "restore final confirmation", func() bool {
		d := f.app.State().Session.Restore
		return d != nil && d.Step == app.RestoreStepConfirm
	})
	if err := f.tt.Click("Confirm restore"); err != nil {
		t.Fatalf("confirm restore: %v", err)
	}
	frameUntil(t, f.tt, 30*time.Second, "combined restore complete", func() bool {
		st := f.app.State()
		return st.Session.RestoreStatus != nil && st.Session.RestoreStatus.Complete &&
			!st.Session.RestoreStatus.InProgress && st.Session.HeadMessageID == firstID.String()
	})
	if !strings.Contains(f.app.State().Banner, "Restored checkpoint") {
		t.Fatalf("combined restore banner = %q", f.app.State().Banner)
	}
	f.tt.Advance(500 * time.Millisecond)
	f.tt.Frame()
	if !f.tt.HasText("Restored checkpoint worktree target: worktree files, Git state, and conversation branch.") {
		t.Fatalf("combined success status card not rendered; texts=%v", f.tt.Texts())
	}
	if f.tt.HasText("Disk restored to checkpoint") && !f.tt.HasText("Restored checkpoint") {
		t.Fatalf("combined success rendered as partial: %v", f.tt.Texts())
	}
	nodeCalls, completeCalls := nodeRestore.snapshot()
	if len(nodeCalls) != 1 || len(completeCalls) != 1 || completeCalls[0] != nodeCalls[0].IdempotencyKey {
		t.Fatalf("node restore calls/complete = %d/%v", len(nodeCalls), completeCalls)
	}
	req := nodeCalls[0]
	if req.WorktreeID != worktreeID.String() || req.SessionID != sessionID.String() ||
		req.CheckpointID != checkpointID.String() || req.TargetTreeSHA != "tree-target" ||
		req.TargetHeadSHA != "head-target" || req.TargetBranchName != "main" || req.IdempotencyKey == "" {
		t.Fatalf("node restore request = %+v", req)
	}
	// Real Hub truth: the active branch head is the checkpoint message.
	var hubHead uuid.UUID
	if err := db.WithSystemTx(ctx, f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT head_message_id FROM sessions WHERE id = $1`, sessionID).Scan(&hubHead)
	}); err != nil {
		t.Fatalf("read restored head: %v", err)
	}
	if hubHead != firstID {
		t.Fatalf("Hub head after combined restore = %s, want %s", hubHead, firstID)
	}
	f.tt.Advance(2 * time.Second)
	f.tt.Frame()
	if !f.tt.HasText("restore branch one") {
		t.Fatalf("restored branch not rendered; texts=%v", f.tt.Texts())
	}

	// Partial failure: the session becomes terminal between the Hub preflight
	// and the Hub RestoreCheckpoint RPC, so the real Hub rejects after the node
	// already restored disk. The UI must show the explicit pending-conversation
	// state and a Retry action.
	partialTitle := "E2E Partial Restore"
	partialSession, partialFirst, _, _, partialCP := seedWorktreeCheckpointSession(
		t, f, partialTitle, "partial branch one", "partial branch two", "waiting_input", "partial target")
	previousOnRestore := nodeRestore.onRestore
	nodeRestore.mu.Lock()
	nodeRestore.onRestore = func(req worktreerestore.Request) {
		if req.SessionID != partialSession.String() {
			return
		}
		if err := db.WithSystemTx(ctx, f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE sessions SET status = 'completed' WHERE id = $1`, partialSession)
			return err
		}); err != nil {
			t.Errorf("mark partial session terminal: %v", err)
		}
	}
	nodeRestore.mu.Unlock()
	defer func() {
		nodeRestore.mu.Lock()
		nodeRestore.onRestore = previousOnRestore
		nodeRestore.mu.Unlock()
	}()
	openSeededSession(t, f, partialSession, partialTitle)
	frameUntil(t, f.tt, 30*time.Second, "terminal branch loaded", func() bool {
		st := f.app.State()
		return st.Session.SessionID == partialSession.String() && st.Session.Source == app.SourceLive
	})
	if err := f.tt.Click("Choose checkpoint"); err != nil {
		t.Fatalf("open partial checkpoint picker: %v", err)
	}
	frameUntil(t, f.tt, 20*time.Second, "partial checkpoint listed", func() bool {
		for _, ref := range f.app.State().Session.Checkpoints {
			if ref.ID == partialCP.String() {
				return true
			}
		}
		return false
	})
	if err := f.tt.Click("partial target"); err != nil {
		t.Fatalf("select partial checkpoint: %v", err)
	}
	frameUntil(t, f.tt, 10*time.Second, "partial restore warning", func() bool {
		d := f.app.State().Session.Restore
		return d != nil && d.Step == app.RestoreStepWarn
	})
	if err := f.tt.Click("Continue"); err != nil {
		t.Fatalf("continue partial restore: %v", err)
	}
	frameUntil(t, f.tt, 10*time.Second, "partial restore confirmation", func() bool {
		d := f.app.State().Session.Restore
		return d != nil && d.Step == app.RestoreStepConfirm
	})
	if err := f.tt.Click("Confirm restore"); err != nil {
		t.Fatalf("confirm partial restore: %v", err)
	}
	frameUntil(t, f.tt, 30*time.Second, "partial restore pending visible", func() bool {
		st := f.app.State()
		return st.Session.SessionID == partialSession.String() &&
			st.Session.RestoreStatus != nil && st.Session.RestoreStatus.Partial &&
			st.Session.RestoreStatus.Retryable && !st.Session.RestoreStatus.InProgress
	})
	f.tt.Advance(time.Second)
	f.tt.Frame()
	partialTexts := strings.Join(f.tt.Texts(), " | ")
	if !strings.Contains(partialTexts, "Disk restored to checkpoint partial target; conversation branch pending") {
		t.Fatalf("partial pending message not visible: %v", f.tt.Texts())
	}
	if _, ok := f.tt.AccessByRole(ui.RoleButton, "Retry restore"); !ok {
		t.Fatalf("retry button missing in partial state; accessible=%v", accessibleNames(f.tt))
	}
	if strings.Contains(f.app.State().Banner, "Restored checkpoint") {
		t.Fatalf("partial failure showed full success banner: %q", f.app.State().Banner)
	}
	var partialHead uuid.UUID
	if err := db.WithSystemTx(ctx, f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT head_message_id FROM sessions WHERE id = $1`, partialSession).Scan(&partialHead)
	}); err != nil {
		t.Fatalf("read partial head: %v", err)
	}
	if partialHead == partialFirst {
		t.Fatal("terminal session conversation head unexpectedly changed")
	}
}

// TestUIE2EPeerCheckpointRestoreSwitchesBranch restores a checkpoint through
// the real Hub while the desktop is viewing the newer branch. The peer status
// event must clear the old transcript and refetch the restored snapshot.
func TestUIE2EPeerCheckpointRestoreSwitchesBranch(t *testing.T) {
	f := newUIFixture(t)
	f.login(t, f.hub.OwnerEmail, f.hub.OwnerPassword)
	f.waitReady(t)
	f.waitBoardLoaded(t)
	ctx := context.Background()
	workspaceID := f.hub.Bootstrap.WorkspaceID.String()

	const title = "E2E Peer Restore"
	sessionID, firstID, secondID := seedTwoMessageSession(t, f, title, "peer branch one", "peer branch two", "")
	cp, err := f.client.CreateCheckpoint(ctx, hubclient.CreateCheckpointInput{
		WorkspaceID:    workspaceID,
		SessionID:      sessionID.String(),
		MessageID:      firstID.String(),
		Label:          "peer restore target",
		IdempotencyKey: uuid.NewString(),
	})
	if err != nil {
		t.Fatalf("CreateCheckpoint: %v", err)
	}

	openSeededSession(t, f, sessionID, title)
	frameUntil(t, f.tt, 30*time.Second, "newer branch loaded", func() bool {
		st := f.app.State()
		return st.Session.SessionID == sessionID.String() && len(st.Session.Messages) == 2 &&
			st.Session.HeadMessageID == secondID.String()
	})
	f.tt.Advance(2 * time.Second)
	f.tt.Frame()
	if !f.tt.HasText("peer branch two") {
		t.Fatalf("newer branch missing; blocks=%+v texts=%v", f.app.State().Session.Blocks, f.tt.Texts())
	}

	// A peer (the same real client, bypassing the app's restore dialog) switches
	// the branch back to the checkpoint while the view keeps its stream open.
	if _, err := f.client.RestoreCheckpoint(ctx, workspaceID, sessionID.String(), cp.ID, 0, false, uuid.NewString()); err != nil {
		t.Fatalf("RestoreCheckpoint: %v", err)
	}
	frameUntil(t, f.tt, 30*time.Second, "restored branch loaded", func() bool {
		st := f.app.State()
		return st.Session.SessionID == sessionID.String() &&
			st.Session.HeadMessageID == firstID.String() &&
			len(st.Session.Messages) == 1 &&
			st.Session.Source == app.SourceLive
	})
	st := f.app.State()
	if st.Session.Messages[0].ID != firstID.String() {
		t.Fatalf("restored branch messages = %+v", st.Session.Messages)
	}
	for _, block := range st.Session.Blocks {
		if block.Content == "peer branch two" {
			t.Fatalf("old branch block survived the peer restore: %+v", st.Session.Blocks)
		}
	}
	f.tt.Advance(2 * time.Second)
	f.tt.Frame()
	if !f.tt.HasText("peer branch one") {
		t.Fatalf("restored branch not rendered; texts=%v", f.tt.Texts())
	}
}

// TestUIE2EQueuedRunOfflineDevice drives the real board against a real Hub with
// task dispatch enabled: starting a task routed to an offline device must say
// "queued", badge the card, and reuse the queued session on a repeat start
// instead of claiming it started.
func TestUIE2EQueuedRunOfflineDevice(t *testing.T) {
	f := newUIFixtureWithOptions(t, testhub.Options{EnableTaskDispatch: true})
	f.login(t, f.hub.OwnerEmail, f.hub.OwnerPassword)
	f.waitReady(t)
	f.waitBoardLoaded(t)
	ctx := context.Background()
	workspaceID := f.hub.Bootstrap.WorkspaceID.String()

	// The real Hub's dispatch routes to this device only while it is online.
	if err := db.WithSystemTx(ctx, f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE devices SET status = 'offline', last_seen_at = now() - interval '10 minutes'
			WHERE id = $1`, f.hub.DeviceID)
		return err
	}); err != nil {
		t.Fatalf("mark device offline: %v", err)
	}

	board, err := f.client.FetchBoard(ctx, workspaceID)
	if err != nil {
		t.Fatalf("FetchBoard: %v", err)
	}
	const title = "UI E2E queued offline device"
	created, err := f.client.CreateTask(ctx, hubclient.CreateTaskInput{
		WorkspaceID:       workspaceID,
		ColumnID:          board.Columns[0].ID,
		Title:             title,
		PreferredDeviceID: f.hub.DeviceID.String(),
		IdempotencyKey:    uuid.NewString(),
	})
	if err != nil {
		t.Fatalf("seed task: %v", err)
	}
	f.app.RefreshBoard()
	frameUntil(t, f.tt, 20*time.Second, "queued task rendered", func() bool {
		return f.app.State().Board.Kanban.Card(created.ID) != nil
	})

	// Run it through the real detail drawer + confirmation dialog.
	if err := f.tt.Click(title); err != nil {
		t.Fatalf("open task detail: %v", err)
	}
	frameUntil(t, f.tt, 20*time.Second, "task detail selected", func() bool {
		return f.app.State().Board.Kanban.Selected == created.ID
	})
	if err := f.tt.Click("Run with Agent"); err != nil {
		t.Fatalf("request run: %v", err)
	}
	frameUntil(t, f.tt, 10*time.Second, "run confirmation open", func() bool {
		d := f.app.State().Board.Dialog
		return d != nil && d.Kind == app.DialogRunTask
	})
	clickRole(t, f.tt, ui.RoleButton, "Start")

	frameUntil(t, f.tt, 20*time.Second, "queued banner", func() bool {
		return strings.Contains(f.app.State().Banner, "Queued for a worker")
	})
	if banner := f.app.State().Banner; strings.Contains(banner, "Started session") {
		t.Fatalf("offline run claimed a start: %q", banner)
	}
	if !f.tt.HasText("Queued for a worker") {
		t.Fatalf("queued banner not rendered; texts=%v", f.tt.Texts())
	}
	frameUntil(t, f.tt, 10*time.Second, "queued card badge", func() bool {
		return f.app.State().Board.Queued[created.ID] != ""
	})
	if !f.tt.HasText("● Queued") {
		t.Fatalf("queued card badge missing; texts=%v", f.tt.Texts())
	}

	// Hub truth: exactly one queued session for the task and no active one.
	var queuedCount, activeCount int
	var queuedID string
	if err := db.WithSystemTx(ctx, f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			SELECT count(*), COALESCE(min(id::text), '')
			FROM sessions WHERE task_id = $1 AND status = 'queued'`, created.ID).Scan(&queuedCount, &queuedID); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `
			SELECT count(*) FROM sessions WHERE task_id = $1 AND status = 'active'`, created.ID).Scan(&activeCount)
	}); err != nil {
		t.Fatalf("read queued session: %v", err)
	}
	if queuedCount != 1 || queuedID == "" {
		t.Fatalf("queued sessions = %d (%q), want 1", queuedCount, queuedID)
	}
	if activeCount != 0 {
		t.Fatalf("active sessions = %d, want 0 for an offline device", activeCount)
	}

	// A repeat start reuses the same queued session instead of creating a new
	// one or claiming a start.
	if err := f.tt.Click("Run with Agent"); err != nil {
		t.Fatalf("request repeat run: %v", err)
	}
	frameUntil(t, f.tt, 10*time.Second, "repeat run confirmation", func() bool {
		d := f.app.State().Board.Dialog
		return d != nil && d.Kind == app.DialogRunTask
	})
	clickRole(t, f.tt, ui.RoleButton, "Start")
	frameUntil(t, f.tt, 20*time.Second, "reused banner", func() bool {
		return strings.Contains(f.app.State().Banner, "Reusing existing session")
	})
	if !strings.Contains(f.app.State().Banner, queuedID) {
		t.Fatalf("reused banner %q does not name queued session %s", f.app.State().Banner, queuedID)
	}
	var afterCount int
	if err := db.WithSystemTx(ctx, f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT count(*) FROM sessions WHERE task_id = $1`, created.ID).Scan(&afterCount)
	}); err != nil {
		t.Fatalf("count sessions after reuse: %v", err)
	}
	if afterCount != 1 {
		t.Fatalf("sessions after repeat start = %d, want the queued session reused", afterCount)
	}
}

// uiFakeNode is a controllable local-node API for the real-UI settings
// scenario. The fake runner flips it between modes when a child starts, so the
// supervisor observes realistic /healthz + /v1/status transitions over the
// real app state machine.
type uiFakeNode struct {
	mu            sync.Mutex
	reachable     bool
	daemon        bool
	maxSessions   int
	activeSession int
	endpoints     []string
}

func (n *uiFakeNode) configure(reachable, daemon bool, maxSessions int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.reachable = reachable
	n.daemon = daemon
	n.maxSessions = maxSessions
	if !daemon {
		n.maxSessions = 0
	}
}

func (n *uiFakeNode) snapshot() (reachable, daemon bool, maxSessions int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.reachable, n.daemon, n.maxSessions
}

func (n *uiFakeNode) endpointsSnapshot() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.endpoints...)
}

func (n *uiFakeNode) Health(context.Context) (nodeclient.Health, error) {
	n.mu.Lock()
	reachable := n.reachable
	n.mu.Unlock()
	if !reachable {
		return nodeclient.Health{}, fmt.Errorf("ui fake node offline")
	}
	return nodeclient.Health{Status: "ok"}, nil
}

func (n *uiFakeNode) Status(context.Context) (nodeclient.Status, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if !n.reachable {
		return nodeclient.Status{}, fmt.Errorf("ui fake node offline")
	}
	status := nodeclient.Status{State: "running", Protocol: "v1", NodeID: "ui-fake-node"}
	if n.daemon {
		status.MaxSessions = n.maxSessions
		status.ActiveSessions = n.activeSession
	}
	return status, nil
}

func (n *uiFakeNode) SetEndpoint(socketPath, tokenFile string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.endpoints = append(n.endpoints, socketPath+"|"+tokenFile)
	return nil
}

type uiFakeProc struct {
	pid  int
	node *uiFakeNode
	mu   sync.Mutex
	exit chan struct{}
	done bool
	stop int
}

func (p *uiFakeProc) Pid() int { return p.pid }

func (p *uiFakeProc) Wait() error {
	<-p.exit
	return nil
}

func (p *uiFakeProc) Stop() error {
	p.mu.Lock()
	if !p.done {
		p.done = true
		p.stop++
		close(p.exit)
	}
	p.mu.Unlock()
	p.node.configure(false, false, 0)
	return nil
}

func (p *uiFakeProc) stopCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stop
}

type uiFakeRunner struct {
	mu    sync.Mutex
	node  *uiFakeNode
	procs []*uiFakeProc
	args  [][]string
}

func (r *uiFakeRunner) Start(_ context.Context, _ string, args, _ []string) (app.NodeProcess, error) {
	proc := &uiFakeProc{pid: 400 + len(r.procs), node: r.node, exit: make(chan struct{})}
	daemon := false
	maxSessions := 0
	for _, arg := range args {
		if arg == "--daemon" {
			daemon = true
		}
		if strings.HasPrefix(arg, "--max-sessions=") {
			_, _ = fmt.Sscanf(strings.TrimPrefix(arg, "--max-sessions="), "%d", &maxSessions)
		}
	}
	r.mu.Lock()
	r.procs = append(r.procs, proc)
	r.args = append(r.args, append([]string(nil), args...))
	r.mu.Unlock()
	r.node.configure(true, daemon, maxSessions)
	return proc, nil
}

func (r *uiFakeRunner) snapshot() (started int, lastArgs []string, procs []*uiFakeProc) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.args) > 0 {
		lastArgs = append([]string(nil), r.args[len(r.args)-1]...)
	}
	return len(r.procs), lastArgs, append([]*uiFakeProc(nil), r.procs...)
}

// TestUIE2EDaemonSettingsLiveApplyAndRestartBanner drives the real Settings
// screen against the real Hub and real app supervisor:
//   - a desktop-owned single node is switched to daemon mode live (old child
//     stopped, new child started with daemon args, persisted 0600 file updated);
//   - max-sessions changes live through the accessible stepper;
//   - an externally started node is never stopped, persists the intent, and
//     shows an explicit restart-required banner with what will apply (EN + ZH).
func TestUIE2EDaemonSettingsLiveApplyAndRestartBanner(t *testing.T) {
	t.Cleanup(func() { _ = i18n.SetLocale(i18n.En) })
	hub := testhub.New(t, testhub.Options{})
	settingsPath := filepath.Join(t.TempDir(), "node-settings.json")
	node := &uiFakeNode{}
	runner := &uiFakeRunner{node: node}
	launch := app.NodeLaunchConfig{
		Enabled:      true,
		Path:         "/opt/agent-mesh/agent-node",
		Args:         []string{"--workspace-id", "ws-1"},
		Mode:         app.NodeModeSingle,
		MaxSessions:  4,
		BackoffMin:   10 * time.Millisecond,
		BackoffMax:   50 * time.Millisecond,
		MaxAttempts:  3,
		StartupGrace: time.Second,
		StableHealth: 50 * time.Millisecond,
	}
	f := newUIFixtureWithHubCacheNodeRestoreOptions(t, hub, nil, nil, func(opts *app.Options) {
		opts.Node = node
		opts.NodeRunner = runner
		opts.NodeLaunch = launch
		opts.PollInterval = 20 * time.Millisecond
		opts.NodeEndpointForMode = func(mode string) (string, string) {
			return "ui-node-" + mode + ".sock", "ui-node-" + mode + ".token"
		}
		opts.SaveNodeSettings = func(settings app.NodeSettings) error {
			return app.WriteNodeSettingsFile(settingsPath, settings)
		}
	})
	f.login(t, hub.OwnerEmail, hub.OwnerPassword)
	f.waitReady(t)
	f.waitBoardLoaded(t)

	frameUntil(t, f.tt, 10*time.Second, "managed single node healthy", func() bool {
		started, lastArgs, _ := runner.snapshot()
		st := f.app.State()
		return started >= 1 && len(lastArgs) >= 2 && lastArgs[0] == "--workspace-id" &&
			st.Node.Reachable && st.Node.SupervisorPhase == "running"
	})

	if err := f.tt.Click("Settings"); err != nil {
		t.Fatalf("open settings: %v", err)
	}
	frameUntil(t, f.tt, 10*time.Second, "settings open", func() bool {
		return f.app.State().Tab == app.TabSettings
	})
	for _, want := range []string{
		"Local node mode", "Single session", "Running node", "Max daemon sessions",
		"Start agent-node automatically", "Single session mode", "Daemon mode",
	} {
		if !f.tt.HasText(want) {
			t.Fatalf("settings missing %q; texts=%v", want, f.tt.Texts())
		}
	}
	stepper, ok := f.tt.AccessByRole(ui.RoleStepper, "Max daemon sessions")
	if !ok || stepper.Now != 4 {
		t.Fatalf("max-sessions stepper = %+v (found=%v), want value 4", stepper, ok)
	}

	// Live apply: single -> daemon. The old desktop-owned child is stopped and
	// a new daemon child starts with the new args; the persisted file matches.
	if err := f.tt.Click("Daemon mode"); err != nil {
		t.Fatalf("click daemon mode: %v", err)
	}
	frameUntil(t, f.tt, 15*time.Second, "live daemon restart complete", func() bool {
		started, lastArgs, _ := runner.snapshot()
		st := f.app.State()
		return started >= 2 && len(lastArgs) > 0 && lastArgs[0] == "--daemon" &&
			lastArgs[1] == "--max-sessions=4" &&
			st.Node.Reachable && st.Node.Daemon && st.Node.MaxSessions == 4 &&
			st.Node.SupervisorPhase == "running" && !st.Node.RestartRequired
	})
	_, _, procs := runner.snapshot()
	if len(procs) < 2 || procs[0].stopCount() != 1 {
		t.Fatalf("old child stops = %d (procs=%d), want 1", procs[0].stopCount(), len(procs))
	}
	persisted, found, err := app.ReadNodeSettingsFile(settingsPath)
	if err != nil || !found {
		t.Fatalf("read persisted settings: found=%v err=%v", found, err)
	}
	if persisted.Mode != app.NodeModeDaemon || persisted.MaxSessions != 4 || !persisted.Autostart {
		t.Fatalf("persisted settings = %+v", persisted)
	}
	if !f.tt.HasText("Resident daemon · max 4 sessions") {
		t.Fatalf("settings did not show running daemon mode; texts=%v", f.tt.Texts())
	}
	if f.tt.HasText("Restart required") {
		t.Fatalf("live apply should not show restart-required; texts=%v", f.tt.Texts())
	}

	// Change max sessions through the accessible stepper (4 -> 5), causing a
	// second live restart with --max-sessions=5.
	stepper, ok = f.tt.AccessByRole(ui.RoleStepper, "Max daemon sessions")
	if !ok {
		t.Fatalf("stepper missing; accessible=%v", accessibleNames(f.tt))
	}
	f.tt.ClickAt(stepper.Bounds.X+stepper.Bounds.W/2, stepper.Bounds.Y+stepper.Bounds.H/4)
	frameUntil(t, f.tt, 15*time.Second, "max sessions live apply", func() bool {
		started, lastArgs, _ := runner.snapshot()
		st := f.app.State()
		return started >= 3 && len(lastArgs) >= 2 && lastArgs[1] == "--max-sessions=5" &&
			st.Node.Reachable && st.Node.Daemon && st.Node.MaxSessions == 5 &&
			st.Node.SupervisorPhase == "running" && !st.Node.RestartRequired
	})
	persisted, _, _ = app.ReadNodeSettingsFile(settingsPath)
	if persisted.MaxSessions != 5 || persisted.Mode != app.NodeModeDaemon {
		t.Fatalf("persisted after stepper = %+v", persisted)
	}
	if !f.tt.HasText("Resident daemon · max 5 sessions") {
		t.Fatalf("settings did not show max 5; texts=%v", f.tt.Texts())
	}

	// External node scenario: changing settings must persist intent, show the
	// restart-required banner, and never stop/replace the external node.
	externalSettingsPath := filepath.Join(t.TempDir(), "external-node-settings.json")
	externalNode := &uiFakeNode{}
	externalNode.configure(true, false, 0)
	externalRunner := &uiFakeRunner{node: externalNode}
	f2 := newUIFixtureWithHubCacheNodeRestoreOptions(t, hub, nil, nil, func(opts *app.Options) {
		opts.Node = externalNode
		opts.NodeRunner = externalRunner
		opts.NodeLaunch = launch
		opts.PollInterval = 20 * time.Millisecond
		opts.NodeEndpointForMode = func(mode string) (string, string) {
			return "external-" + mode + ".sock", "external-" + mode + ".token"
		}
		opts.SaveNodeSettings = func(settings app.NodeSettings) error {
			return app.WriteNodeSettingsFile(externalSettingsPath, settings)
		}
	})
	f2.login(t, hub.OwnerEmail, hub.OwnerPassword)
	f2.waitReady(t)
	f2.waitBoardLoaded(t)
	frameUntil(t, f2.tt, 10*time.Second, "external node observed", func() bool {
		st := f2.app.State()
		return st.Node.Reachable && !st.Node.Supervised && st.Node.SupervisorPhase == ""
	})
	if err := f2.tt.Click("Settings"); err != nil {
		t.Fatalf("open settings (external): %v", err)
	}
	frameUntil(t, f2.tt, 10*time.Second, "settings open (external)", func() bool {
		return f2.app.State().Tab == app.TabSettings
	})
	if err := f2.tt.Click("Daemon mode"); err != nil {
		t.Fatalf("click daemon mode (external): %v", err)
	}
	frameUntil(t, f2.tt, 10*time.Second, "external restart-required state", func() bool {
		st := f2.app.State()
		return st.Node.RestartRequired && st.Node.RestartReason == app.RestartReasonExternal &&
			st.Node.DesiredMode == app.NodeModeDaemon && !st.Node.Daemon
	})
	started, _, _ := externalRunner.snapshot()
	if started != 0 {
		t.Fatalf("external node was replaced: runner started %d children", started)
	}
	if got := externalNode.endpointsSnapshot(); len(got) != 0 {
		t.Fatalf("external node endpoint switched: %v", got)
	}
	extPersisted, found, err := app.ReadNodeSettingsFile(externalSettingsPath)
	if err != nil || !found || extPersisted.Mode != app.NodeModeDaemon {
		t.Fatalf("external persisted = %+v found=%v err=%v", extPersisted, found, err)
	}
	if !f2.tt.HasText("Restart required") ||
		!f2.tt.HasText("An externally started agent-node is running with different settings") ||
		!f2.tt.HasText("Will apply: Resident daemon · max 4 sessions") {
		t.Fatalf("restart-required banner missing; texts=%v", f2.tt.Texts())
	}
	// Chinese labels for the same state.
	if err := f2.tt.Click("中文"); err != nil {
		t.Fatalf("switch to Chinese: %v", err)
	}
	frameUntil(t, f2.tt, 10*time.Second, "Chinese settings", func() bool {
		return f2.app.State().Locale == "zh-CN"
	})
	for _, want := range []string{"需要重启", "外部启动的 agent-node 正在以不同设置运行", "将应用：常驻守护进程 · 最多 4 个会话"} {
		if !f2.tt.HasText(want) {
			t.Fatalf("Chinese restart banner missing %q; texts=%v", want, f2.tt.Texts())
		}
	}
	if err := f2.tt.Click("English"); err != nil {
		t.Fatalf("switch back to English: %v", err)
	}
	frameUntil(t, f2.tt, 10*time.Second, "English settings restored", func() bool {
		return f2.app.State().Locale == "en"
	})
}

// clickAccessPrefix clicks the first accessible control whose name starts with
// prefix. Snapshot view buttons include the formatted period in their label,
// so the exact text is not known before the frame.
func clickAccessPrefix(t *testing.T, tt *ui.Tester, role ui.Role, prefix string) {
	t.Helper()
	for _, info := range tt.AccessAll() {
		if info.Role == role && strings.HasPrefix(info.Name, prefix) {
			tt.ClickAt(info.Bounds.X+info.Bounds.W/2, info.Bounds.Y+info.Bounds.H/2)
			tt.Frame()
			return
		}
	}
	t.Fatalf("control with prefix %q not rendered; accessible=%v", prefix, accessibleNames(tt))
}

// TestUIE2EAdminHistoryEmbedding drives the #141 history/embedding surfaces
// against the real Hub and PostgreSQL: durable delivery rows and filters, the
// expanded audit sources, closed-period usage snapshots versus live aggregation,
// memory embedding status and search mode, an idempotent re-embed batch, and
// the member RBAC boundary.
func TestUIE2EAdminHistoryEmbedding(t *testing.T) {
	f := newUIFixture(t)
	f.login(t, f.hub.OwnerEmail, f.hub.OwnerPassword)
	f.waitReady(t)
	f.waitBoardLoaded(t)
	workspaceID := f.hub.Bootstrap.WorkspaceID.String()
	ctx := context.Background()

	// Real delivery attempts: one delivered through the seeded channel, one
	// failed through a channel whose host the e2e notifier rejects.
	if _, err := f.client.TestNotificationChannel(ctx, workspaceID, f.hub.NotificationChannelID.String(),
		"history title", "history body"); err != nil {
		t.Fatalf("TestNotificationChannel delivered: %v", err)
	}
	failing, err := f.client.CreateNotificationChannel(ctx, workspaceID, hubclient.CreateNotificationChannelInput{
		ChannelType: "webhook",
		Name:        "e2e-failing",
		ConfigJSON:  `{"url":"https://fail.invalid/hook"}`,
		IsEnabled:   true,
	})
	if err != nil {
		t.Fatalf("CreateNotificationChannel: %v", err)
	}
	if _, err := f.client.TestNotificationChannel(ctx, workspaceID, failing.ID, "history title", "history body"); err != nil {
		t.Fatalf("TestNotificationChannel failing: %v", err)
	}

	if err := f.tt.Click("Admin"); err != nil {
		t.Fatalf("open admin: %v", err)
	}
	frameUntil(t, f.tt, 40*time.Second, "admin history loaded", func() bool {
		st := f.app.State()
		return st.Tab == app.TabAdmin && st.Admin.Enabled && st.Admin.Err == "" &&
			!st.Admin.NotificationsLoading && !st.Admin.UsageSnapshotsLoading &&
			!st.Admin.MemoryLoading && !st.Admin.UsageSummaryLoading
	})

	// Notifications: delivery history rows and the status filter.
	clickRole(t, f.tt, ui.RoleTab, "Notifications")
	frameUntil(t, f.tt, 20*time.Second, "notifications section", func() bool {
		return f.app.State().Admin.Section == app.AdminSectionNotifications &&
			!f.app.State().Admin.NotificationsLoading
	})
	st := f.app.State().Admin
	if st.NotificationTotal < 2 {
		t.Fatalf("delivery total = %d, want at least 2", st.NotificationTotal)
	}
	if !f.tt.HasText("Delivery history") || !f.tt.HasText("e2e-notify") ||
		!f.tt.HasText("e2e-failing") || !f.tt.HasText("notification.test") ||
		!f.tt.HasText("webhook/e2e-notify") {
		t.Fatalf("delivery rows missing; texts=%v", f.tt.Texts())
	}
	if !f.tt.HasText("Delivered") || !f.tt.HasText("Failed") {
		t.Fatalf("delivery statuses missing; texts=%v", f.tt.Texts())
	}
	for _, text := range f.tt.Texts() {
		if strings.Contains(text, "history body") {
			t.Fatalf("notification body rendered: %q", text)
		}
	}

	clickRole(t, f.tt, ui.RoleRadio, "Failed")
	frameUntil(t, f.tt, 20*time.Second, "failed deliveries", func() bool {
		st := f.app.State().Admin
		return st.NotificationStatus == hubclient.DeliveryStatusFailed && !st.NotificationsLoading &&
			st.NotificationTotal == 1
	})
	if rows := f.app.State().Admin.Notifications; len(rows) != 1 || rows[0].Status != hubclient.DeliveryStatusFailed {
		t.Fatalf("failed delivery rows = %+v", rows)
	}
	clickRole(t, f.tt, ui.RoleRadio, "All")
	frameUntil(t, f.tt, 20*time.Second, "deliveries reset", func() bool {
		st := f.app.State().Admin
		return st.NotificationStatus == hubclient.DeliveryStatusAll && !st.NotificationsLoading &&
			st.NotificationTotal >= 2
	})

	// Audit: the durable notification source appears without payload secrets.
	clickRole(t, f.tt, ui.RoleTab, "Audit")
	frameUntil(t, f.tt, 20*time.Second, "audit section", func() bool {
		return f.app.State().Admin.Section == app.AdminSectionAudit && !f.app.State().Admin.AuditLoading
	})
	clickRole(t, f.tt, ui.RoleRadio, "Notification")
	frameUntil(t, f.tt, 20*time.Second, "notification audit source", func() bool {
		st := f.app.State().Admin
		return st.AuditSource == hubclient.AuditSourceNotification && !st.AuditLoading && st.AuditTotal >= 1
	})
	auditEvents := f.app.State().Admin.AuditEvents
	if len(auditEvents) == 0 || auditEvents[0].Source != hubclient.AuditSourceNotification {
		t.Fatalf("notification audit rows = %+v", auditEvents)
	}
	var sawChannel bool
	for _, event := range auditEvents {
		if event.EventType == "notification.channel_created" {
			sawChannel = true
		}
	}
	if !sawChannel {
		t.Fatalf("notification audit channel event missing: rows=%+v", auditEvents)
	}
	if !f.tt.HasText("Notification") || !f.tt.HasText("notification.channel_created") ||
		!f.tt.HasText("notification_channel") {
		t.Fatalf("notification audit UI missing; texts=%v", f.tt.Texts())
	}
	for _, text := range f.tt.Texts() {
		if strings.Contains(text, "fail.invalid") || strings.Contains(text, "history body") {
			t.Fatalf("audit leaked delivery/config detail: %q", text)
		}
	}

	// Usage: closed-period snapshot rows and historical summary source.
	clickRole(t, f.tt, ui.RoleTab, "Usage")
	frameUntil(t, f.tt, 20*time.Second, "usage section", func() bool {
		st := f.app.State()
		return st.Admin.Section == app.AdminSectionUsage && !st.Admin.UsageSummaryLoading &&
			!st.Admin.UsageSnapshotsLoading
	})
	st = f.app.State().Admin
	if st.UsageSnapshotTotal < 1 || len(st.UsageSnapshots) == 0 {
		t.Fatalf("usage snapshots = total %d rows %+v err=%q", st.UsageSnapshotTotal, st.UsageSnapshots, st.UsageSnapshotsErr)
	}
	var snapshot hubclient.UsageSnapshot
	for _, row := range st.UsageSnapshots {
		if row.ID == f.hub.UsageSnapshotID.String() {
			snapshot = row
		}
	}
	if snapshot.ID == "" || snapshot.TotalSpentUSD != "1.750000" {
		t.Fatalf("seeded snapshot missing: %+v", st.UsageSnapshots)
	}
	if !f.tt.HasText("Usage snapshots") || !f.tt.HasText("1.750000") || !f.tt.HasText("Budget period") {
		t.Fatalf("snapshot rows missing; texts=%v", f.tt.Texts())
	}
	clickAccessPrefix(t, f.tt, ui.RoleButton, "View summary")
	frameUntil(t, f.tt, 20*time.Second, "snapshot summary", func() bool {
		st := f.app.State().Admin
		return !st.UsageSummaryLoading && st.UsageSummary.Source == hubclient.UsageSourceSnapshot &&
			st.UsageSummary.TotalSpentUSD == "1.750000"
	})
	if !f.tt.HasText("Snapshot") {
		t.Fatalf("snapshot source badge missing; texts=%v", f.tt.Texts())
	}
	clickRole(t, f.tt, ui.RoleButton, "Current period (live)")
	frameUntil(t, f.tt, 20*time.Second, "live summary", func() bool {
		st := f.app.State().Admin
		return !st.UsageSummaryLoading && st.UsageSummary.Source == hubclient.UsageSourceLive &&
			st.UsageSummary.TotalSpentUSD == "2.500000"
	})
	if !f.tt.HasText("Live") || !f.tt.HasText("2.500000") {
		t.Fatalf("live summary missing; texts=%v", f.tt.Texts())
	}

	// Memory: durable embedding status, hybrid search, explicit text fallback.
	clickRole(t, f.tt, ui.RoleTab, "Memory")
	frameUntil(t, f.tt, 20*time.Second, "memory section", func() bool {
		st := f.app.State()
		return st.Admin.Section == app.AdminSectionMemory && !st.Admin.MemoryLoading
	})
	if !f.tt.HasText("ready") || !f.tt.HasText("failed") || !f.tt.HasText("provider 503") {
		t.Fatalf("embedding statuses missing; texts=%v", f.tt.Texts())
	}

	typeInto(t, f.tt, "Search memories", "runbook")
	clickRole(t, f.tt, ui.RoleButton, "Search")
	frameUntil(t, f.tt, 25*time.Second, "hybrid search", func() bool {
		st := f.app.State().Admin
		return st.MemorySearchActive && !st.MemorySearchLoading && st.MemorySearchMode == hubclient.MemorySearchModeHybrid
	})
	if !f.tt.HasText("Hybrid search") {
		t.Fatalf("hybrid search mode missing; texts=%v", f.tt.Texts())
	}
	clickRole(t, f.tt, ui.RoleButton, "Clear search")
	frameUntil(t, f.tt, 10*time.Second, "search cleared", func() bool {
		return !f.app.State().Admin.MemorySearchActive
	})
	typeInto(t, f.tt, "Search memories", "force-text-fallback")
	clickRole(t, f.tt, ui.RoleButton, "Search")
	frameUntil(t, f.tt, 25*time.Second, "text fallback search", func() bool {
		st := f.app.State().Admin
		return st.MemorySearchActive && !st.MemorySearchLoading &&
			st.MemorySearchMode == hubclient.MemorySearchModeText && st.MemorySearchDegraded != ""
	})
	if !f.tt.HasText("Text search") || !f.tt.HasText("Text fallback") {
		t.Fatalf("text fallback not visible; texts=%v", f.tt.Texts())
	}
	clickRole(t, f.tt, ui.RoleButton, "Clear search")
	frameUntil(t, f.tt, 10*time.Second, "search cleared before reembed", func() bool {
		return !f.app.State().Admin.MemorySearchActive
	})

	// Re-embed: confirmed, bounded, idempotent, and reflected in the DB.
	clickRole(t, f.tt, ui.RoleButton, "Re-embed memories")
	frameUntil(t, f.tt, 10*time.Second, "reembed confirmation", func() bool {
		confirm := f.app.State().Admin.Confirm
		return confirm != nil && confirm.Kind == app.AdminConfirmReembed
	})
	if !f.tt.HasText("Re-embed workspace memories?") {
		t.Fatalf("reembed confirmation text missing; texts=%v", f.tt.Texts())
	}
	clickRole(t, f.tt, ui.RoleButton, "Re-embed")
	frameUntil(t, f.tt, 60*time.Second, "reembed batch", func() bool {
		st := f.app.State().Admin
		return !st.MemoryReembedLoading && st.MemoryReembedResult != nil
	})
	result := f.app.State().Admin.MemoryReembedResult
	if result.Processed < 1 || result.Ready < 1 || result.Failed != 0 {
		t.Fatalf("reembed result = %+v", result)
	}
	if !f.tt.HasText("Processed") {
		t.Fatalf("reembed result missing; texts=%v", f.tt.Texts())
	}
	var status string
	var hasVector bool
	if err := db.WithSystemTx(ctx, f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT embedding_status, embedding IS NOT NULL
			FROM memories WHERE id = $1`, f.hub.MemoryUnverifiedID).Scan(&status, &hasVector)
	}); err != nil {
		t.Fatalf("read reembedded memory: %v", err)
	}
	if status != "ready" || !hasVector {
		t.Fatalf("reembedded memory status=%q vector=%v", status, hasVector)
	}

	clickRole(t, f.tt, ui.RoleButton, "Re-embed memories")
	clickRole(t, f.tt, ui.RoleButton, "Re-embed")
	frameUntil(t, f.tt, 60*time.Second, "idempotent reembed", func() bool {
		st := f.app.State().Admin
		return !st.MemoryReembedLoading && st.MemoryReembedResult != nil && st.MemoryReembedResult.Processed == 0
	})
	if result := f.app.State().Admin.MemoryReembedResult; result.Ready != 0 || result.Failed != 0 {
		t.Fatalf("idempotent reembed result = %+v", result)
	}

	// Members may read history/status but cannot re-embed.
	member, err := hubclient.New(hubclient.Config{
		BaseURL:  f.hub.PublicURL,
		Store:    &hubclient.MemoryTokenStore{},
		DeviceID: "desktop-ui-history-member-" + uuid.NewString(),
	})
	if err != nil {
		t.Fatalf("member client: %v", err)
	}
	if err := member.Load(ctx); err != nil {
		t.Fatalf("member load: %v", err)
	}
	if _, err := member.LoginLocal(ctx, f.hub.SecondUserEmail, f.hub.SecondUserPassword); err != nil {
		t.Fatalf("member login: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = db.WithSystemTx(cleanCtx, f.hub.SysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `DELETE FROM devices WHERE owner_user_id = $1`, f.hub.SecondUserID)
			return err
		})
	})
	if _, err := member.ListNotificationDeliveries(ctx, hubclient.ListNotificationDeliveriesInput{
		WorkspaceID: workspaceID, Limit: 5,
	}); err != nil {
		t.Fatalf("member ListNotificationDeliveries: %v", err)
	}
	if _, err := member.ListUsageSnapshots(ctx, hubclient.ListUsageSnapshotsInput{
		WorkspaceID: workspaceID, Limit: 5,
	}); err != nil {
		t.Fatalf("member ListUsageSnapshots: %v", err)
	}
	if _, err := member.ReembedMemories(ctx, workspaceID, 50); !hubclient.IsPermissionDenied(err) {
		t.Fatalf("member ReembedMemories = %v, want PermissionDenied", err)
	}
}
