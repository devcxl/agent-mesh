package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/cache"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/nodeclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/platform"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/views"
	"github.com/devcxl/agent-mesh/internal/nodelocal"
)

// version is set at build time with MYGO_LDFLAGS="-X main.version=<version>";
// release builds inject the git tag.
var version = "dev"

func main() {
	if len(os.Args) == 2 {
		switch os.Args[1] {
		case "version", "--version", "-version":
			fmt.Println(version)
			return
		}
	}
	cfg := loadConfig()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	platform.SetAppName(i18n.T("app.name"))
	if err := platform.RegisterScheme(); err != nil {
		logger.Warn("deep link scheme registration failed", "err", err)
	}
	if !platform.RequestSingleInstanceLock() {
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		rt     *desktopRuntime
		mu     sync.Mutex
		queued []string
	)
	forward := func(url string) {
		mu.Lock()
		r := rt
		if r == nil {
			queued = append(queued, url)
			mu.Unlock()
			return
		}
		mu.Unlock()
		go func() {
			if err := r.app.HandleDeepLink(r.ctx, url); err != nil {
				logger.Warn("deep link failed", "url", url, "err", err)
			}
			// Show/Focus must run on the UI thread, not this goroutine.
			r.win.Update(func() {
				r.win.Show()
				r.win.Focus()
			})
		}()
	}

	platform.OnOpenURL(forward)
	platform.OnSecondInstance(func(args []string, _ string) {
		links := platform.ExtractDeepLinks(args)
		for _, url := range links {
			forward(url)
		}
		if len(links) == 0 {
			mu.Lock()
			r := rt
			mu.Unlock()
			if r != nil && r.win != nil {
				r.win.Update(func() {
					r.win.Show()
					r.win.Focus()
				})
			}
		}
	})

	platform.WhenReady(func() {
		r, err := build(cfg, logger, ctx)
		if err != nil {
			logger.Error("desktop startup failed", "err", err)
			platform.Quit()
			return
		}
		mu.Lock()
		rt = r
		queuedURLs := queued
		queued = nil
		mu.Unlock()
		r.win.OnCloseEvent(func(ev *mygo.CloseEvent) {
			if r.tray != nil && !r.quitting {
				ev.PreventDefault()
				r.win.Hide()
				return
			}
			r.shutdown(cancel)
		})

		r.app.Start(ctx)
		go func() {
			restoreCtx, cancelRestore := context.WithTimeout(ctx, 30*time.Second)
			defer cancelRestore()
			if err := r.app.Restore(restoreCtx); err != nil {
				logger.Warn("restore session failed", "err", err)
			}
			r.app.HandleArgs(restoreCtx, platform.ExtractDeepLinks(os.Args[1:]))
			for _, url := range queuedURLs {
				if err := r.app.HandleDeepLink(restoreCtx, url); err != nil {
					logger.Warn("queued deep link failed", "url", url, "err", err)
				}
			}
		}()
	})

	if err := platform.Run(); err != nil {
		log.Fatal(err)
	}
}

// desktopRuntime owns the window, tray, cache and app so every shutdown path
// (window close, tray Quit, startup failure) performs the same cleanup.
type desktopRuntime struct {
	app          *app.App
	win          *platform.Window
	tray         *platform.Tray
	cache        *cache.Store
	secrets      platform.SecretStore
	cfg          config
	logger       *slog.Logger
	ctx          context.Context
	quitting     bool
	shutdownOnce sync.Once
}

// shutdown stops streams and the managed node, closes SQLite and destroys the
// tray exactly once. It always requests the final platform quit.
func (r *desktopRuntime) shutdown(cancel context.CancelFunc) {
	r.shutdownOnce.Do(func() {
		if canvas := r.app; canvas != nil {
			canvas.Stop()
		}
		if cancel != nil {
			cancel()
		}
		if r.cache != nil {
			_ = r.cache.Close()
		}
		if r.tray != nil {
			r.tray.Destroy()
		}
		platform.Quit()
	})
}

func newHubClient(cfg config, secrets platform.SecretStore) (*hubclient.Client, error) {
	hub, err := hubclient.New(hubclient.Config{
		BaseURL:  cfg.HubURL,
		Store:    hubclient.NewJSONTokenStore(secrets),
		DeviceID: cfg.DeviceID,
	})
	if err != nil {
		return nil, err
	}
	loadCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := hub.Load(loadCtx); err != nil {
		return nil, err
	}
	return hub, nil
}

func withHub(opts *app.Options, hub *hubclient.Client) {
	opts.Auth = hub
	opts.Board = hub
	opts.BoardActions = hub
	opts.Approvals = hub
	opts.ApprovalActions = hub
	opts.Checkpoints = hub
	opts.Tagging = hub
	opts.TaskGraph = hub
	opts.Sessions = hub
	opts.Account = hub
	opts.Passkeys = hub
	opts.Admin = hub
	opts.Delegations = hub
	opts.Streams = hub
	opts.Files = hub
	opts.SessionHistory = hub
	opts.Composer = hub
	opts.Worktrees = hub
}

func build(cfg config, logger *slog.Logger, ctx context.Context) (*desktopRuntime, error) {
	secrets := platform.NewSecretStore(filepath.Join(cfg.DataDir, "secrets.json"))

	node, err := nodeclient.New(nodeclient.Config{
		SocketPath: cfg.NodeSocket,
		TokenFile:  cfg.NodeTokenFile,
	})
	if err != nil {
		return nil, err
	}

	store, err := cache.OpenDefault(filepath.Join(cfg.DataDir, "cache"), cache.Options{})
	if err != nil {
		logger.Warn("cache unavailable; running without offline snapshots", "err", err)
		store = nil
	}

	rt := &desktopRuntime{
		cache:   store,
		secrets: secrets,
		cfg:     cfg,
		logger:  logger,
		ctx:     ctx,
	}
	nodeLaunch := app.NodeLaunchConfig{
		Enabled:     cfg.NodeAutostart,
		Path:        cfg.NodeBin,
		Args:        cfg.NodeArgs,
		Mode:        nodeMode(cfg.NodeDaemon),
		MaxSessions: cfg.NodeMaxSessions,
	}
	if cfg.NodeConfigPath != "" && cfg.NodeConfigSource != nodelocal.ConfigSourceSystem {
		nodeLaunch.ConfigPath = cfg.NodeConfigPath
	}
	if cfg.NodeDeviceID != "" {
		nodeLaunch.Env = append(nodeLaunch.Env, "AGENT_MESH_DEVICE_ID="+cfg.NodeDeviceID)
	}
	opts := app.Options{
		Node:                node,
		NodeRunner:          app.NewExecNodeRunner(),
		NodeLaunch:          nodeLaunch,
		NodeEndpointForMode: func(mode string) (string, string) { return desktopNodeEndpoints(cfg, mode) },
		NodeEndpointForWorktree: func(worktreeID string) (string, string) {
			return desktopNodeEndpointsForWorktree(cfg, worktreeID)
		},
		NodeConfigPath:   cfg.NodeConfigPath,
		NodeConfigSource: cfg.NodeConfigSource,
		SaveNodeSettings: func(settings app.NodeSettings) error {
			return app.WriteNodeSettingsFile(nodeSettingsPath(cfg.DataDir), settings)
		},
		Cache: storeAdapter(store),
		Notify: func() {
			if rt.win != nil {
				rt.win.Update(func() {})
			}
		},
		Notifier: func(title, body string) {
			if err := platform.Notify("agent-mesh", title, body); err != nil {
				logger.Warn("notification failed", "err", err)
			}
		},
		OnPendingApprovals: func(n int) {
			if rt.tray != nil {
				rt.tray.SetPendingApprovals(n)
			}
		},
		Logger:           logger,
		Theme:            cfg.Theme,
		LocalePreference: cfg.LocalePreference,
		BuildVersion:     version,
		Dialogs:          platform.FileDialogs{},
	}
	wireNodeRestore(&opts, node)
	notifications := cfg.Notifications
	opts.NotificationsEnabled = &notifications
	opts.HubURL = cfg.HubURL
	var startupErr error
	if cfg.HubURL != "" {
		hub, herr := newHubClient(cfg, secrets)
		if herr != nil {
			// A bad saved URL must not prevent the window from opening; fall
			// back to the setup screen with the error visible.
			logger.Warn("hub client unavailable; opening setup", "err", herr)
			startupErr = herr
			opts.HubURL = ""
			opts.NeedsHubSetup = true
		} else {
			withHub(&opts, hub)
		}
	} else {
		opts.NeedsHubSetup = true
	}

	rt.app = app.New(opts)
	shell := &views.Shell{}
	shell.State = rt.app.State
	shell.Actions = &shellActions{app: rt.app, configureHub: rt.configureHub, dataDir: cfg.DataDir}
	rt.win = platform.NewWindow(platform.WindowOptions{
		Title:     i18n.T("app.name"),
		Width:     1360,
		Height:    900,
		MinWidth:  1040,
		MinHeight: 640,
		StateKey:  "agent-desktop-main",
	}, shell.View)
	rt.app.SetNotify(func() { rt.win.Update(func() {}) })

	tray, terr := platform.NewTray([]platform.MenuItem{
		{ID: "show", Label: i18n.T("tray.show"), Enabled: true, OnSelect: func() {
			rt.win.Update(func() {
				rt.win.Show()
				rt.win.Focus()
			})
		}},
		{ID: "quit", Label: i18n.T("tray.quit"), Enabled: true, OnSelect: func() {
			rt.win.Update(func() {
				rt.quitting = true
				rt.shutdown(nil)
			})
		}},
	})
	if terr != nil {
		logger.Warn("tray unavailable", "err", terr)
		tray = nil
	}
	rt.tray = tray
	if startupErr != nil {
		rt.app.SetStartupError(i18n.T("setup.startupError", startupErr.Error()))
	}
	if cfg.nodeAutostartNotice != "" {
		rt.app.SetBanner(cfg.nodeAutostartNotice)
	}
	return rt, nil
}

// configureHub builds the Hub client after the first-run setup screen and
// persists the URL so the next launch skips the screen.
func (r *desktopRuntime) configureHub(raw string) string {
	url := strings.TrimRight(strings.TrimSpace(raw), "/")
	cfg := r.cfg
	cfg.HubURL = url
	hub, err := newHubClient(cfg, r.secrets)
	if err != nil {
		return i18n.T("setup.invalidURL", err.Error())
	}
	opts := app.Options{HubURL: url, Dialogs: platform.FileDialogs{}}
	withHub(&opts, hub)
	if err := r.app.Configure(url, opts); err != nil {
		return err.Error()
	}
	if err := saveHubURL(r.cfg.DataDir, url); err != nil {
		return i18n.T("setup.saveFailed", err.Error())
	}
	r.cfg.HubURL = url
	if hub.Authenticated() {
		go func() {
			restoreCtx, cancelRestore := context.WithTimeout(r.ctx, 30*time.Second)
			defer cancelRestore()
			if err := r.app.Restore(restoreCtx); err != nil {
				r.logger.Warn("restore after hub setup failed", "err", err)
			}
		}()
	}
	return ""
}

type shellActions struct {
	app          *app.App
	configureHub func(url string) string
	dataDir      string
}

func (s *shellActions) ConfigureHub(url string) string {
	if s.configureHub == nil {
		return i18n.T("setup.notReady")
	}
	return s.configureHub(url)
}
func (s *shellActions) OpenHubSetup()                { s.app.OpenHubSetup() }
func (s *shellActions) DismissBanner()               { s.app.DismissBanner() }
func (s *shellActions) Login(email, password string) { s.app.LoginAsync(email, password) }
func (s *shellActions) Logout()                      { s.app.LogoutAsync() }
func (s *shellActions) SelectWorkspace(id string)    { s.app.SelectWorkspaceAsync(id) }
func (s *shellActions) SelectTab(tab app.Tab)        { s.app.SetTab(tab) }
func (s *shellActions) Refresh()                     { s.app.RefreshAsync() }

func (s *shellActions) SetLocale(preference string) error {
	preference = strings.TrimSpace(preference)
	if err := s.app.SetLocalePreference(preference); err != nil {
		return err
	}
	saved := preference
	if strings.EqualFold(saved, "system") {
		saved = "system"
	}
	if err := saveLocale(s.dataDir, saved); err != nil {
		return err
	}
	return nil
}

func (s *shellActions) SetTheme(preference string) {
	s.app.SetTheme(preference)
	if err := saveTheme(s.dataDir, preference); err != nil {
		s.app.SetStartupError(i18n.T("settings.saveFailed", err.Error()))
	}
}

func (s *shellActions) SetNotifications(enabled bool) {
	s.app.SetNotifications(enabled)
	if err := saveNotifications(s.dataDir, enabled); err != nil {
		s.app.SetStartupError(i18n.T("settings.saveFailed", err.Error()))
	}
}

func (s *shellActions) RefreshAccount()           { s.app.RefreshAccountAsync() }
func (s *shellActions) RefreshPasskeys()          { s.app.RefreshPasskeysAsync() }
func (s *shellActions) DeletePasskey(id string)   { s.app.DeletePasskeyAsync(id) }
func (s *shellActions) RefreshSessions()          { s.app.RefreshSessionsAsync() }
func (s *shellActions) SetSessionFilter(f string) { s.app.SetSessionsFilter(f) }
func (s *shellActions) SessionsPrevPage()         { s.app.SessionsPrevPage() }
func (s *shellActions) SessionsNextPage()         { s.app.SessionsNextPage() }

func (s *shellActions) RefreshBoard()                   { s.app.RefreshBoard() }
func (s *shellActions) SelectTask(id string)            { s.app.SelectTask(id) }
func (s *shellActions) CloseTaskDetail()                { s.app.CloseTaskDetail() }
func (s *shellActions) ToggleTagFilter(id string)       { s.app.ToggleTagFilter(id) }
func (s *shellActions) ToggleUnlabeledFilter()          { s.app.ToggleUnlabeledFilter() }
func (s *shellActions) ToggleColumnCollapsed(id string) { s.app.ToggleColumnCollapsed(id) }
func (s *shellActions) MoveTask(taskID, columnID, beforeID string) {
	s.app.MoveTask(taskID, columnID, beforeID)
}
func (s *shellActions) RequestRunTask(id string)     { s.app.RequestRunTask(id) }
func (s *shellActions) RequestArchiveTask(id string) { s.app.RequestArchiveTask(id) }
func (s *shellActions) ConfirmBoardDialog()          { s.app.ConfirmBoardDialog() }
func (s *shellActions) CancelBoardDialog()           { s.app.CancelBoardDialog() }
func (s *shellActions) RefreshTaskEvents(id string)  { s.app.RefreshTaskEventsAsync(id) }
func (s *shellActions) LoadMoreTaskEvents()          { s.app.LoadMoreTaskEvents() }
func (s *shellActions) CreateTask(columnID, title, description, priority string) {
	s.app.QuickCreateTask(columnID, title, description, priority)
}
func (s *shellActions) UpdateTask(taskID, title, description, priority, dueDate, reviewNote string) {
	s.app.UpdateTask(taskID, title, description, priority, dueDate, reviewNote)
}
func (s *shellActions) AddTaskTag(taskID, tagID string)    { s.app.AddTaskTag(taskID, tagID) }
func (s *shellActions) RemoveTaskTag(taskID, tagID string) { s.app.RemoveTaskTag(taskID, tagID) }
func (s *shellActions) ReclassifyTask(taskID string)       { s.app.ReclassifyTask(taskID) }
func (s *shellActions) OpenSession(id string)              { s.app.FocusSession(id) }

func (s *shellActions) RefreshTags() { s.app.RefreshTagsAsync() }
func (s *shellActions) AcceptTagSuggestion(taskID, classifierRunID, tagID, proposedName string) {
	s.app.AcceptTagSuggestion(hubclient.TagSuggestion{
		TaskID:          taskID,
		ClassifierRunID: classifierRunID,
		TagID:           tagID,
		ProposedName:    proposedName,
	})
}
func (s *shellActions) DismissTagSuggestion(taskID, classifierRunID, tagID, proposedName string) {
	s.app.DismissTagSuggestion(hubclient.TagSuggestion{
		TaskID:          taskID,
		ClassifierRunID: classifierRunID,
		TagID:           tagID,
		ProposedName:    proposedName,
	})
}
func (s *shellActions) SelectTag(tagID string) { s.app.SelectTag(tagID) }
func (s *shellActions) ToggleTagsArchived()    { s.app.ToggleTagsArchived() }
func (s *shellActions) UpsertTag(tagID, name, description, color, parentTagID string) {
	s.app.UpsertTag(tagID, name, description, color, parentTagID)
}
func (s *shellActions) ArchiveTag(tagID string, archive bool) { s.app.ArchiveTag(tagID, archive) }
func (s *shellActions) RefreshTaggingPolicy()                 { s.app.RefreshTaggingPolicy() }
func (s *shellActions) SaveTaggingPolicy(in hubclient.TaggingPolicyInput) {
	s.app.SaveTaggingPolicy(in)
}

func (s *shellActions) RefreshTaskGraph(taskID string) { s.app.RefreshTaskGraphAsync(taskID) }
func (s *shellActions) AddDependency(taskID, dependsOnTaskID string) {
	s.app.AddDependency(taskID, dependsOnTaskID)
}
func (s *shellActions) RemoveDependency(taskID, dependsOnTaskID string) {
	s.app.RemoveDependency(taskID, dependsOnTaskID)
}
func (s *shellActions) DecomposeTask(taskID string, specs []hubclient.SubtaskInput) {
	s.app.DecomposeTask(taskID, specs)
}
func (s *shellActions) RejectReview(taskID, note string) { s.app.RejectReview(taskID, note) }
func (s *shellActions) ResubmitReview(taskID string)     { s.app.ResubmitReview(taskID) }
func (s *shellActions) RequestStartOverride(taskID, note string) {
	s.app.RequestStartOverride(taskID, note)
}

func (s *shellActions) RefreshSession()               { s.app.RefreshSession() }
func (s *shellActions) ReconnectSession()             { s.app.ReconnectSession() }
func (s *shellActions) SetFollowEnd(follow bool)      { s.app.SetFollowEnd(follow) }
func (s *shellActions) ScrollSessionToEnd()           { s.app.ScrollSessionToEnd() }
func (s *shellActions) MarkSessionRead()              { s.app.MarkSessionRead() }
func (s *shellActions) LoadOlderMessages()            { s.app.LoadOlderMessages() }
func (s *shellActions) OpenCheckpointPicker()         { s.app.OpenCheckpointPicker() }
func (s *shellActions) RefreshCheckpoints()           { s.app.RefreshCheckpoints() }
func (s *shellActions) CreateCheckpoint(label string) { s.app.CreateCheckpoint(label) }
func (s *shellActions) SelectCheckpointForRestore(ref app.CheckpointRef) {
	s.app.SelectCheckpointForRestore(ref)
}
func (s *shellActions) RequestRestoreCheckpoint(id string) { s.app.RequestRestoreCheckpoint(id) }
func (s *shellActions) ConfirmRestoreCheckpoint()          { s.app.ConfirmRestoreCheckpoint() }
func (s *shellActions) RetryRestoreCheckpoint()            { s.app.RetryRestoreCheckpoint() }
func (s *shellActions) CancelRestoreCheckpoint()           { s.app.CancelRestoreCheckpoint() }

func (s *shellActions) SetSessionDraft(text string) { s.app.SetSessionDraft(text) }
func (s *shellActions) AddSessionAttachment()       { s.app.AddSessionAttachment() }
func (s *shellActions) AddSessionAttachmentFromPath(path string) {
	s.app.AddSessionAttachmentFromPath(path)
}
func (s *shellActions) RemoveSessionAttachment(id string) { s.app.RemoveSessionAttachment(id) }
func (s *shellActions) SendSessionMessage()               { s.app.SendSessionMessage() }
func (s *shellActions) CloseSession()                     { s.app.CloseSession() }
func (s *shellActions) RequestCloseSession()              { s.app.RequestCloseSession() }
func (s *shellActions) ConfirmCloseSession()              { s.app.ConfirmCloseSession() }
func (s *shellActions) CancelCloseSession()               { s.app.CancelCloseSession() }

func (s *shellActions) RefreshApprovals() { s.app.RefreshApprovalsAsync() }
func (s *shellActions) SelectApproval(id string) {
	s.app.SelectApproval(id)
}
func (s *shellActions) ResolveApproval(id, decision, modifiedArgs, note string) {
	s.app.ResolveApprovalAsync(id, decision, modifiedArgs, note)
}
func (s *shellActions) ToggleApprovalSessionFilter() { s.app.ToggleApprovalSessionFilter() }
func (s *shellActions) ClearApprovalFilter()         { s.app.ClearApprovalFilter() }

func (s *shellActions) RefreshFiles()                  { s.app.RefreshFilesAsync() }
func (s *shellActions) UploadFile()                    { s.app.PickAndUploadFile() }
func (s *shellActions) UploadFileFromPath(path string) { s.app.UploadFileFromPath(path) }
func (s *shellActions) SetFilesFilter(filter string)   { s.app.SetFilesFilter(filter) }
func (s *shellActions) DownloadAttachment(id string)   { s.app.DownloadAttachmentAsync(id) }
func (s *shellActions) RequestDeleteAttachment(id string) {
	s.app.RequestDeleteAttachment(id)
}
func (s *shellActions) ConfirmDeleteAttachment() { s.app.ConfirmDeleteAttachment() }
func (s *shellActions) CancelDeleteAttachment()  { s.app.CancelDeleteAttachment() }
func (s *shellActions) PreviewAttachment(id string) {
	s.app.PreviewAttachmentAsync(id)
}
func (s *shellActions) ClosePreview() { s.app.ClosePreview() }

func (s *shellActions) RestartNode()                  { s.app.RestartNode() }
func (s *shellActions) RetryHandoff(sessionID string) { s.app.RetryHandoff(sessionID) }
func (s *shellActions) SetNodeSettings(settings app.NodeSettings) error {
	return s.app.SetNodeSettings(settings)
}
func (s *shellActions) NodeBin() string { return s.app.NodeBin() }
func (s *shellActions) SetNodeBin(path string) error {
	if err := s.app.SetNodeBin(path); err != nil {
		return err
	}
	if strings.TrimSpace(s.dataDir) != "" {
		return saveNodeBin(s.dataDir, path)
	}
	return nil
}
func (s *shellActions) DetectNodeBin() string { return detectAgentNodeBinary() }
func (s *shellActions) SetupLocalNode() error {
	return s.app.SetupLocalNode(detectAgentNodeBinary())
}

// Admin console.
func (s *shellActions) RefreshAdmin() { s.app.RefreshAdmin() }
func (s *shellActions) SelectAdminSection(section app.AdminSection) {
	s.app.SelectAdminSection(section)
}
func (s *shellActions) AdminMemberSearch(query string) { s.app.SetAdminMemberSearch(query) }
func (s *shellActions) AdminDeviceFilter(status string, includeRevoked bool) {
	s.app.SetAdminDeviceFilter(status, includeRevoked)
}
func (s *shellActions) CreateWorkspace(in hubclient.CreateWorkspaceInput) {
	s.app.CreateWorkspace(in)
}
func (s *shellActions) UpdateWorkspace(in hubclient.UpdateWorkspaceInput) {
	s.app.UpdateWorkspace(in)
}
func (s *shellActions) RequestArchiveWorkspace(id string, archive bool) {
	s.app.RequestArchiveWorkspace(id, archive)
}
func (s *shellActions) ArchiveWorkspace(id string, archive bool) {
	s.app.ArchiveWorkspace(id, archive)
}
func (s *shellActions) AddMember(emailOrID, role string) {
	s.app.AddMember(emailOrID, role)
}
func (s *shellActions) RequestRemoveMember(userID string) {
	s.app.RequestRemoveMember(userID)
}
func (s *shellActions) RemoveMember(userID string) { s.app.RemoveMember(userID) }
func (s *shellActions) GrantDevice(deviceID, accessMode string) {
	s.app.GrantDevice(deviceID, accessMode)
}
func (s *shellActions) RemoveDeviceGrant(deviceID string) {
	s.app.RemoveDeviceGrant(deviceID)
}
func (s *shellActions) RequestRevokeDevice(deviceID string) {
	s.app.RequestRevokeDevice(deviceID)
}
func (s *shellActions) RevokeDevice(deviceID string) { s.app.RevokeDevice(deviceID) }
func (s *shellActions) CreateEnrollmentToken(in hubclient.EnrollmentTokenInput) {
	s.app.CreateEnrollmentToken(in)
}
func (s *shellActions) CloseEnrollmentToken() { s.app.CloseEnrollmentToken() }
func (s *shellActions) ConfirmAdmin()         { s.app.ConfirmAdmin() }
func (s *shellActions) CancelAdmin()          { s.app.CancelAdmin() }
func (s *shellActions) RefreshAgents()        { s.app.RefreshAgents() }
func (s *shellActions) SwitchAdminWorkspace(id string) {
	s.app.SwitchAdminWorkspace(id)
}
func (s *shellActions) UpsertModelProvider(in hubclient.UpsertModelProviderInput) {
	s.app.UpsertModelProvider(in)
}
func (s *shellActions) DeleteModelProvider(providerID string) {
	s.app.DeleteModelProvider(providerID)
}
func (s *shellActions) UpsertModel(in hubclient.UpsertModelInput) { s.app.UpsertModel(in) }
func (s *shellActions) DeleteModel(modelID string)                { s.app.DeleteModel(modelID) }
func (s *shellActions) LoadAgent(agentID string)                  { s.app.LoadAgent(agentID) }
func (s *shellActions) SaveAgent(agentID string, in hubclient.CreateAgentInput) {
	s.app.SaveAgent(agentID, in)
}
func (s *shellActions) DeleteAgent(agentID string)        { s.app.DeleteAgent(agentID) }
func (s *shellActions) RequestDeleteAgent(agentID string) { s.app.RequestDeleteAgent(agentID) }
func (s *shellActions) CreateSecret(global bool, in hubclient.CreateSecretInput) {
	s.app.CreateSecret(global, in)
}
func (s *shellActions) DeleteSecret(secretID string, global bool) {
	s.app.DeleteSecret(secretID, global)
}
func (s *shellActions) CreateNotificationChannel(in hubclient.CreateNotificationChannelInput) {
	s.app.CreateNotificationChannel(in)
}
func (s *shellActions) DeleteNotificationChannel(channelID string) {
	s.app.DeleteNotificationChannel(channelID)
}
func (s *shellActions) TestNotificationChannel(channelID, title, body string) {
	s.app.TestNotificationChannel(channelID, title, body)
}
func (s *shellActions) RequestDeleteProvider(providerID string) {
	s.app.RequestDeleteProvider(providerID)
}
func (s *shellActions) RequestDeleteModel(modelID string) { s.app.RequestDeleteModel(modelID) }
func (s *shellActions) RequestDeleteSecret(secretID string, global bool) {
	s.app.RequestDeleteSecret(secretID, global)
}
func (s *shellActions) RequestDeleteChannel(channelID string) {
	s.app.RequestDeleteChannel(channelID)
}

// admin surfaces.
func (s *shellActions) SetAdminUsageGroup(group string) { s.app.SetAdminUsageGroup(group) }
func (s *shellActions) SetAdminUsagePeriod(from, to string) {
	s.app.SetAdminUsagePeriod(from, to)
}
func (s *shellActions) SetAdminUsageKind(kind string) { s.app.SetAdminUsageKind(kind) }
func (s *shellActions) SetAdminUsagePage(delta int)   { s.app.SetAdminUsagePage(delta) }
func (s *shellActions) SetAdminUsageSnapshotFilter(from, to string) {
	s.app.SetAdminUsageSnapshotFilter(from, to)
}
func (s *shellActions) SetAdminUsageSnapshotPage(delta int) { s.app.SetAdminUsageSnapshotPage(delta) }
func (s *shellActions) ViewAdminUsageSnapshot(start, end time.Time) {
	s.app.ViewAdminUsageSnapshot(start, end)
}
func (s *shellActions) SetAdminMemoryScope(scope string) {
	s.app.SetAdminMemoryScope(scope)
}
func (s *shellActions) SetAdminMemoryFilter(memoryType, trust string, includeSuperseded bool) {
	s.app.SetAdminMemoryFilter(memoryType, trust, includeSuperseded)
}
func (s *shellActions) SetAdminMemoryQuery(query string) { s.app.SetAdminMemoryQuery(query) }
func (s *shellActions) SetAdminMemoryPage(delta int)     { s.app.SetAdminMemoryPage(delta) }
func (s *shellActions) SearchAdminMemories(query string) { s.app.SearchAdminMemories(query) }
func (s *shellActions) ClearAdminMemorySearch()          { s.app.ClearAdminMemorySearch() }
func (s *shellActions) VerifyMemory(memoryID, trust string, global bool) {
	s.app.VerifyMemory(memoryID, trust, global)
}
func (s *shellActions) RequestDeleteMemory(memoryID string, global bool) {
	s.app.RequestDeleteMemory(memoryID, global)
}
func (s *shellActions) SetAdminMemoryReembedLimit(limit int32) {
	s.app.SetAdminMemoryReembedLimit(limit)
}
func (s *shellActions) RequestReembedMemories(limit int32) {
	s.app.RequestReembedMemories(limit)
}
func (s *shellActions) SetAdminNotificationFilter(channelID, status, from, to string) {
	s.app.SetAdminNotificationFilter(channelID, status, from, to)
}
func (s *shellActions) ResetAdminNotificationFilters() { s.app.ResetAdminNotificationFilters() }
func (s *shellActions) SetAdminNotificationPage(delta int) {
	s.app.SetAdminNotificationPage(delta)
}
func (s *shellActions) SetAdminDelegationFilter(status, parent, target, from, to string) {
	s.app.SetAdminDelegationFilter(status, parent, target, from, to)
}
func (s *shellActions) SetAdminDelegationPage(delta int) { s.app.SetAdminDelegationPage(delta) }
func (s *shellActions) SelectDelegation(id string)       { s.app.SelectDelegation(id) }
func (s *shellActions) CloseDelegationDetail()           { s.app.CloseDelegationDetail() }
func (s *shellActions) SetAdminAuditFilter(source, eventType, actorUserID, actorDeviceID, from, to string) {
	s.app.SetAdminAuditFilter(source, eventType, actorUserID, actorDeviceID, from, to)
}
func (s *shellActions) ResetAdminAuditFilters()     { s.app.ResetAdminAuditFilters() }
func (s *shellActions) SetAdminAuditPage(delta int) { s.app.SetAdminAuditPage(delta) }

type cacheAdapter struct{ store *cache.Store }

func storeAdapter(store *cache.Store) app.CacheAPI {
	if store == nil {
		return nil
	}
	return &cacheAdapter{store: store}
}

func (c *cacheAdapter) SaveBoard(ctx context.Context, snap hubclient.BoardSnapshot) error {
	return c.store.SaveBoard(ctx, snap)
}
func (c *cacheAdapter) LoadBoard(ctx context.Context, workspaceID string) (hubclient.BoardSnapshot, error) {
	return c.store.LoadBoard(ctx, workspaceID)
}
func (c *cacheAdapter) ListWorkspaceIDs(ctx context.Context) ([]string, error) {
	return c.store.ListWorkspaceIDs(ctx)
}
func (c *cacheAdapter) SaveApprovals(ctx context.Context, workspaceID string, items []hubclient.Approval) error {
	return c.store.SaveApprovals(ctx, workspaceID, items)
}
func (c *cacheAdapter) LoadApprovals(ctx context.Context, workspaceID string) ([]hubclient.Approval, error) {
	return c.store.LoadApprovals(ctx, workspaceID)
}
func (c *cacheAdapter) SaveSessionCursor(ctx context.Context, sessionID, lastEventID string) error {
	return c.store.SaveSessionCursor(ctx, sessionID, lastEventID)
}
func (c *cacheAdapter) LoadSessionCursor(ctx context.Context, sessionID string) (string, error) {
	return c.store.LoadSessionCursor(ctx, sessionID)
}
func (c *cacheAdapter) Clear(ctx context.Context) error {
	return c.store.Clear(ctx)
}

func nodeMode(daemon bool) string {
	if daemon {
		return app.NodeModeDaemon
	}
	return app.NodeModeSingle
}

// nodeSettingOverrides carries explicit startup env/flag values for the
// local-node settings. Nil fields are not overridden.
type nodeSettingOverrides struct {
	Autostart   *bool
	Daemon      *bool
	MaxSessions *int
}

// resolveNodeSettings merges persisted intent with explicit env and flag
// overrides in order env then flags. Explicitly requesting daemon mode keeps
// the historical "daemon implies autostart" CLI/environment behavior.
func resolveNodeSettings(base app.NodeSettings, env, flags nodeSettingOverrides) app.NodeSettings {
	s := app.NormalizeNodeSettings(base)
	daemonExplicit := false
	apply := func(o nodeSettingOverrides) {
		if o.Autostart != nil {
			s.Autostart = *o.Autostart
		}
		if o.Daemon != nil {
			if *o.Daemon {
				s.Mode = app.NodeModeDaemon
			} else {
				s.Mode = app.NodeModeSingle
			}
			daemonExplicit = true
		}
		if o.MaxSessions != nil {
			s.MaxSessions = *o.MaxSessions
		}
	}
	apply(env)
	apply(flags)
	if daemonExplicit && s.Mode == app.NodeModeDaemon {
		s.Autostart = true
	}
	return s
}

// resolveDesktopDataDir isolates mutable desktop state per device when a
// device identity was explicitly configured. The historical flat layout is
// preserved for default (auto-generated identity) installs and for an existing
// install whose root device-id file already names the explicit identity.
func resolveDesktopDataDir(baseDir, deviceID string, explicit bool) string {
	id := strings.TrimSpace(deviceID)
	if !explicit || id == "" {
		return baseDir
	}
	if data, err := os.ReadFile(filepath.Join(baseDir, "device-id")); err == nil {
		if strings.TrimSpace(string(data)) == id {
			return baseDir
		}
	}
	return filepath.Join(baseDir, "devices", nodelocal.DeviceScope(id))
}

func nodeSettingsPath(dataDir string) string {
	return filepath.Join(dataDir, "node-settings.json")
}

func nodeStateDir() string {
	if dir := strings.TrimSpace(os.Getenv("AGENT_MESH_STATE_DIR")); dir != "" {
		return dir
	}
	if dir, err := os.UserCacheDir(); err == nil && dir != "" {
		return filepath.Join(dir, "agent-node")
	}
	return filepath.Join(os.TempDir(), "agent-node")
}

func defaultDesktopNodeSocket(mode, deviceID string) string {
	base := nodeclient.DefaultSocketPath()
	if mode == app.NodeModeDaemon {
		return nodelocal.DaemonSocketPath(base, deviceID)
	}
	return base
}

func defaultDesktopNodeTokenFile(mode, deviceID string) string {
	stateDir := nodeStateDir()
	if mode == app.NodeModeDaemon {
		return nodelocal.DaemonTokenPath(stateDir, deviceID)
	}
	return filepath.Join(stateDir, nodelocal.TokenFileName(""))
}

func desktopNodeEndpoints(cfg config, mode string) (string, string) {
	socket := cfg.NodeSocket
	tokenFile := cfg.NodeTokenFile
	effectiveDeviceID := cfg.NodeDeviceID
	if effectiveDeviceID == "" {
		effectiveDeviceID = cfg.NodeConfigDeviceID
	}
	if !cfg.nodeSocketExplicit {
		if cfg.NodeConfigSocket != "" {
			socket = cfg.NodeConfigSocket
		} else {
			socket = defaultDesktopNodeSocket(mode, effectiveDeviceID)
		}
	}
	if !cfg.nodeTokenExplicit {
		if cfg.NodeConfigStateDir != "" {
			if mode == app.NodeModeDaemon {
				tokenFile = nodelocal.DaemonTokenPath(cfg.NodeConfigStateDir, effectiveDeviceID)
			} else {
				tokenFile = filepath.Join(cfg.NodeConfigStateDir, nodelocal.TokenFileName(""))
			}
		} else if cfg.NodeConfigTokenFile != "" && cfg.NodeConfigSource == nodelocal.ConfigSourceSystem {
			tokenFile = cfg.NodeConfigTokenFile
		} else {
			tokenFile = defaultDesktopNodeTokenFile(mode, effectiveDeviceID)
		}
	}
	return socket, tokenFile
}

// desktopNodeEndpointsForWorktree mirrors the single-session node's derived
// worktree-scoped socket and local-service token paths so handoff phases can
// be observed through the same node client.
func desktopNodeEndpointsForWorktree(cfg config, worktreeID string) (string, string) {
	stateDir := strings.TrimSpace(cfg.NodeConfigStateDir)
	if stateDir == "" {
		stateDir = nodeStateDir()
	}
	socket := strings.TrimSpace(cfg.NodeConfigSocket)
	if socket == "" {
		socket = nodelocal.ScopedSocketPath(nodeclient.DefaultSocketPath(), worktreeID)
	}
	tokenFile := filepath.Join(stateDir, nodelocal.TokenFileName(worktreeID))
	return socket, tokenFile
}

type config struct {
	HubURL        string
	DeviceID      string
	NodeSocket    string
	NodeTokenFile string
	DataDir       string
	// Locale is the resolved UI locale ("zh-CN" or "en"). It comes from
	// AGENT_MESH_LANG, --lang, the persisted locale file, or LANG/LC_ALL.
	Locale string
	// LocalePreference is what Settings persists: "system", "zh-CN" or "en".
	LocalePreference string
	// Theme is the persisted appearance preference: system, light or dark.
	Theme string
	// Notifications gates OS notifications; default on.
	Notifications bool

	// Optional agent-node autostart. Disabled unless NodeAutostart is set; the
	// binary path must be configured explicitly (no PATH lookups).
	NodeAutostart bool
	NodeBin       string
	NodeArgs      []string
	// NodeDaemon runs the supervised node in resident daemon mode (implies
	// autostart). NodeMaxSessions bounds its concurrent workers.
	NodeDaemon      bool
	NodeMaxSessions int
	// NodeDeviceID is the explicit device scope forwarded to the supervised
	// node (empty for the default single-device layout).
	NodeDeviceID        string
	NodeConfigPath      string
	NodeConfigSource    string
	NodeConfigSocket    string
	NodeConfigStateDir  string
	NodeConfigDeviceID  string
	NodeConfigTokenFile string
	nodeSocketExplicit  bool
	nodeTokenExplicit   bool
	nodeAutostartNotice string
}

func loadConfig() config {
	envDeviceID := strings.TrimSpace(os.Getenv("AGENT_MESH_DEVICE_ID"))
	envAutostartSet := strings.TrimSpace(os.Getenv("AGENT_MESH_NODE_AUTOSTART")) != ""
	envDaemonSet := strings.TrimSpace(os.Getenv("AGENT_MESH_NODE_DAEMON")) != ""
	envMaxSessionsSet := strings.TrimSpace(os.Getenv("AGENT_MESH_NODE_MAX_SESSIONS")) != ""
	envNodeSocketSet := strings.TrimSpace(os.Getenv("AGENT_MESH_NODE_SOCKET")) != ""
	envNodeTokenSet := strings.TrimSpace(os.Getenv("AGENT_MESH_NODE_TOKEN_FILE")) != ""
	cfg := config{
		HubURL:             envOr("AGENT_MESH_HUB_URL", ""),
		DeviceID:           envDeviceID,
		NodeSocket:         strings.TrimSpace(os.Getenv("AGENT_MESH_NODE_SOCKET")),
		NodeTokenFile:      strings.TrimSpace(os.Getenv("AGENT_MESH_NODE_TOKEN_FILE")),
		DataDir:            envOr("AGENT_MESH_DESKTOP_DATA", ""),
		Theme:              "system",
		Notifications:      true,
		NodeAutostart:      envBool("AGENT_MESH_NODE_AUTOSTART", false),
		NodeBin:            envOr("AGENT_MESH_NODE_BIN", ""),
		NodeArgs:           strings.Fields(envOr("AGENT_MESH_NODE_ARGS", "")),
		NodeDaemon:         envBool("AGENT_MESH_NODE_DAEMON", false),
		NodeMaxSessions:    envInt("AGENT_MESH_NODE_MAX_SESSIONS", app.DefaultNodeMaxSessions),
		nodeSocketExplicit: envNodeSocketSet,
		nodeTokenExplicit:  envNodeTokenSet,
	}
	flag.StringVar(&cfg.HubURL, "hub-url", cfg.HubURL, "Hub control-plane origin, e.g. https://hub.example.com")
	flag.StringVar(&cfg.DeviceID, "device-id", cfg.DeviceID, "Stable device identifier for this desktop install")
	flag.StringVar(&cfg.NodeSocket, "node-socket", cfg.NodeSocket, "agent-node local UDS or named pipe")
	flag.StringVar(&cfg.NodeTokenFile, "node-token-file", cfg.NodeTokenFile, "agent-node local-service token file (0600)")
	flag.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "Desktop state directory (default: user config dir/agent-mesh)")
	flagLocale := flag.String("lang", "", "UI language: zh-CN or en (also AGENT_MESH_LANG)")
	flag.BoolVar(&cfg.NodeAutostart, "node-autostart", cfg.NodeAutostart, "Start and supervise the local agent-node (explicit opt-in)")
	flag.StringVar(&cfg.NodeBin, "node-bin", cfg.NodeBin, "Absolute path to the agent-node binary (required with --node-autostart)")
	flag.Func("node-arg", "Extra agent-node argument (repeatable)", func(v string) error {
		cfg.NodeArgs = append(cfg.NodeArgs, v)
		return nil
	})
	flag.BoolVar(&cfg.NodeDaemon, "node-daemon", cfg.NodeDaemon, "Run the supervised agent-node as a resident daemon (implies --node-autostart)")
	flag.IntVar(&cfg.NodeMaxSessions, "node-max-sessions", cfg.NodeMaxSessions, "Daemon concurrent session cap (1-64, default 4)")
	flag.Parse()
	visited := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { visited[f.Name] = true })
	if visited["node-socket"] {
		cfg.nodeSocketExplicit = true
	}
	if visited["node-token-file"] {
		cfg.nodeTokenExplicit = true
	}

	dir, err := platform.DataDir()
	if err != nil {
		fmt.Fprintf(os.Stderr, "agent-desktop: %v\n", err)
		os.Exit(1)
	}
	if cfg.DataDir == "" {
		cfg.DataDir = dir
	}
	explicitDeviceID := envDeviceID != "" || (visited["device-id"] && strings.TrimSpace(cfg.DeviceID) != "")
	baseDataDir := cfg.DataDir
	cfg.DataDir = resolveDesktopDataDir(baseDataDir, cfg.DeviceID, explicitDeviceID)
	if explicitDeviceID && filepath.Clean(cfg.DataDir) != filepath.Clean(baseDataDir) {
		cfg.NodeDeviceID = strings.TrimSpace(cfg.DeviceID)
	}

	if cfg.NodeBin == "" {
		if savedBin, err := readNodeBin(cfg.DataDir); err == nil && savedBin != "" {
			cfg.NodeBin = savedBin
		}
	}
	if discovered, found, derr := nodelocal.DiscoverNodeConfig(""); derr != nil {
		fmt.Fprintf(os.Stderr, "agent-desktop: warning: ignoring node config: %v\n", derr)
	} else if found {
		cfg.NodeConfigPath = discovered.Path
		cfg.NodeConfigSource = discovered.Source
		cfg.NodeConfigSocket = discovered.Socket
		cfg.NodeConfigStateDir = discovered.StateDir
		if cfg.NodeDeviceID == "" {
			cfg.NodeConfigDeviceID = discovered.DeviceID
		}
		cfg.NodeConfigTokenFile = discovered.TokenFile
	}

	// Persisted node intent is merged over defaults, then explicit environment
	// and CLI overrides win for this launch: CLI flag > env > persisted > defaults.
	baseSettings := app.NodeSettings{Mode: app.NodeModeDaemon, MaxSessions: app.DefaultNodeMaxSessions}
	if cfg.NodeConfigPath != "" && cfg.NodeConfigSource != nodelocal.ConfigSourceSystem {
		// Mirror non-secret node.json settings when no local settings file has overridden them.
		if cfg.NodeConfigSocket != "" || cfg.NodeConfigStateDir != "" || cfg.NodeConfigSource != "" {
			summary, _, _ := nodelocal.DiscoverNodeConfig("")
			if summary.MaxSessions >= 1 && summary.MaxSessions <= app.MaxNodeSessions {
				baseSettings.MaxSessions = summary.MaxSessions
			}
			if !summary.Daemon && app.DaemonArgConflict(cfg.NodeArgs) != nil {
				baseSettings.Mode = app.NodeModeSingle
			}
		}
	}
	if !envDaemonSet && !visited["node-daemon"] && app.DaemonArgConflict(cfg.NodeArgs) != nil {
		baseSettings.Mode = app.NodeModeSingle
	}
	if persisted, ok, rerr := app.ReadNodeSettingsFile(nodeSettingsPath(cfg.DataDir)); rerr != nil {
		fmt.Fprintf(os.Stderr, "agent-desktop: warning: ignoring node settings: %v\n", rerr)
	} else if ok {
		baseSettings = persisted
	} else if cfg.NodeConfigSource == nodelocal.ConfigSourceSystem {
		// System systemd daemon (/etc/agent-node/node.json) owns its lifecycle; do not spawn a conflicting child by default.
		baseSettings.Autostart = false
	}
	var envOverrides, flagOverrides nodeSettingOverrides
	if envAutostartSet {
		v := envBool("AGENT_MESH_NODE_AUTOSTART", false)
		envOverrides.Autostart = &v
	}
	if envDaemonSet {
		v := envBool("AGENT_MESH_NODE_DAEMON", false)
		envOverrides.Daemon = &v
	}
	if envMaxSessionsSet {
		v := envInt("AGENT_MESH_NODE_MAX_SESSIONS", app.DefaultNodeMaxSessions)
		envOverrides.MaxSessions = &v
	}
	if visited["node-autostart"] {
		v := cfg.NodeAutostart
		flagOverrides.Autostart = &v
	}
	if visited["node-daemon"] {
		v := cfg.NodeDaemon
		flagOverrides.Daemon = &v
	}
	if visited["node-max-sessions"] {
		v := cfg.NodeMaxSessions
		flagOverrides.MaxSessions = &v
	}
	resolvedSettings := resolveNodeSettings(baseSettings, envOverrides, flagOverrides)
	cfg.NodeAutostart = resolvedSettings.Autostart
	cfg.NodeDaemon = resolvedSettings.Mode == app.NodeModeDaemon
	cfg.NodeMaxSessions = resolvedSettings.MaxSessions

	if cfg.NodeMaxSessions < 1 || cfg.NodeMaxSessions > app.MaxNodeSessions {
		fmt.Fprintf(os.Stderr, "agent-desktop: --node-max-sessions must be between 1 and %d, got %d\n", app.MaxNodeSessions, cfg.NodeMaxSessions)
		os.Exit(2)
	}
	if cfg.NodeDaemon {
		if err := app.DaemonArgConflict(cfg.NodeArgs); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
	}
	explicitAutostart := envAutostartSet || envDaemonSet || visited["node-autostart"] || visited["node-daemon"]
	if cfg.NodeAutostart {
		if cfg.NodeBin == "" {
			if explicitAutostart {
				fmt.Fprintln(os.Stderr, "agent-desktop: --node-autostart requires AGENT_MESH_NODE_BIN or --node-bin")
				os.Exit(2)
			}
			// Persisted autostart without a configured binary path must not
			// abort a GUI launch before opening a window.
			cfg.NodeAutostart = false
			cfg.nodeAutostartNotice = "agent-desktop: local node autostart skipped because --node-bin / AGENT_MESH_NODE_BIN is not set"
			fmt.Fprintln(os.Stderr, cfg.nodeAutostartNotice)
		} else if !filepath.IsAbs(cfg.NodeBin) {
			if explicitAutostart {
				fmt.Fprintf(os.Stderr, "agent-desktop: --node-bin must be an absolute path, got %q\n", cfg.NodeBin)
				os.Exit(2)
			}
			cfg.NodeAutostart = false
			cfg.nodeAutostartNotice = fmt.Sprintf("agent-desktop: local node autostart skipped because --node-bin %q is not an absolute path", cfg.NodeBin)
			fmt.Fprintln(os.Stderr, cfg.nodeAutostartNotice)
		}
	}
	resolvedSocket, resolvedToken := desktopNodeEndpoints(cfg, nodeMode(cfg.NodeDaemon))
	if cfg.NodeSocket == "" {
		cfg.NodeSocket = resolvedSocket
	}
	if cfg.NodeTokenFile == "" {
		cfg.NodeTokenFile = resolvedToken
	}
	// Locale resolution: AGENT_MESH_LANG wins (tests rely on it), then --lang,
	// then the persisted locale file, then LANG/LC_ALL, then English. The
	// persisted value may be the literal "system" from the Settings screen.
	explicitLocale := strings.TrimSpace(os.Getenv("AGENT_MESH_LANG")) != "" || strings.TrimSpace(*flagLocale) != ""
	if explicit := firstNonEmpty(strings.TrimSpace(*flagLocale), strings.TrimSpace(os.Getenv("AGENT_MESH_LANG"))); explicit != "" && !i18n.Supported(explicit) {
		fmt.Fprintf(os.Stderr, "agent-desktop: unsupported UI language %q (supported: %s, %s)\n", explicit, i18n.ZhCN, i18n.En)
		os.Exit(2)
	}
	savedLocale := strings.TrimSpace(*flagLocale)
	if savedLocale == "" {
		if saved, err := readLocale(cfg.DataDir); err == nil {
			savedLocale = saved
		}
	}
	persistedLocale := savedLocale
	if strings.EqualFold(persistedLocale, "system") {
		persistedLocale = ""
	}
	cfg.Locale = i18n.Detect(persistedLocale)
	cfg.LocalePreference = cfg.Locale
	if !explicitLocale && (savedLocale == "" || strings.EqualFold(savedLocale, "system")) {
		cfg.LocalePreference = "system"
	}
	if err := i18n.SetLocale(cfg.Locale); err != nil {
		fmt.Fprintf(os.Stderr, "agent-desktop: %v\n", err)
		os.Exit(2)
	}
	if explicitLocale {
		if err := saveLocale(cfg.DataDir, cfg.Locale); err != nil {
			fmt.Fprintf(os.Stderr, "agent-desktop: save locale: %v\n", err)
		}
	}

	if saved, err := readTheme(cfg.DataDir); err == nil {
		switch saved {
		case "light", "dark":
			cfg.Theme = saved
		case "system":
			cfg.Theme = "system"
		}
	}
	if saved, err := readNotifications(cfg.DataDir); err == nil {
		cfg.Notifications = saved
	}
	// Persist the Hub URL so the next double-click launch does not need the
	// flag. Without one the app opens the setup screen instead of exiting.
	cfg.HubURL = strings.TrimRight(strings.TrimSpace(cfg.HubURL), "/")
	if cfg.HubURL == "" {
		if saved, err := readHubURL(cfg.DataDir); err == nil {
			cfg.HubURL = saved
		}
	}
	if cfg.HubURL != "" {
		if err := saveHubURL(cfg.DataDir, cfg.HubURL); err != nil {
			fmt.Fprintf(os.Stderr, "agent-desktop: save hub url: %v\n", err)
		}
	}
	if cfg.DeviceID == "" {
		cfg.DeviceID, err = loadOrCreateDeviceID(cfg.DataDir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "agent-desktop: device id: %v\n", err)
			os.Exit(1)
		}
	}
	return cfg
}

func hubURLPath(dataDir string) string {
	return filepath.Join(dataDir, "hub-url")
}

func readHubURL(dataDir string) (string, error) {
	data, err := os.ReadFile(hubURLPath(dataDir))
	if err != nil {
		return "", err
	}
	return strings.TrimRight(strings.TrimSpace(string(data)), "/"), nil
}

func saveHubURL(dataDir, raw string) error {
	url := strings.TrimRight(strings.TrimSpace(raw), "/")
	if url == "" {
		return errors.New("empty hub url")
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	tmp := hubURLPath(dataDir) + ".tmp"
	if err := os.WriteFile(tmp, []byte(url+"\n"), 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, hubURLPath(dataDir))
}

func localePath(dataDir string) string {
	return filepath.Join(dataDir, "locale")
}

func readLocale(dataDir string) (string, error) {
	data, err := os.ReadFile(localePath(dataDir))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

func saveLocale(dataDir, locale string) error {
	locale = strings.TrimSpace(locale)
	if !strings.EqualFold(locale, "system") && !i18n.Supported(locale) {
		return errors.New("unsupported locale")
	}
	return writePreference(localePath(dataDir), locale)
}

func themePath(dataDir string) string {
	return filepath.Join(dataDir, "theme")
}

func readTheme(dataDir string) (string, error) {
	data, err := os.ReadFile(themePath(dataDir))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

func saveTheme(dataDir, preference string) error {
	preference = strings.TrimSpace(preference)
	switch preference {
	case "light", "dark", "system":
	default:
		return errors.New("unsupported theme")
	}
	return writePreference(themePath(dataDir), preference)
}

func notificationsPath(dataDir string) string {
	return filepath.Join(dataDir, "notifications")
}

func readNotifications(dataDir string) (bool, error) {
	data, err := os.ReadFile(notificationsPath(dataDir))
	if err != nil {
		return true, err
	}
	switch strings.ToLower(strings.TrimSpace(string(data))) {
	case "on", "true", "1":
		return true, nil
	case "off", "false", "0":
		return false, nil
	default:
		return true, nil
	}
}

func saveNotifications(dataDir string, enabled bool) error {
	value := "off"
	if enabled {
		value = "on"
	}
	return writePreference(notificationsPath(dataDir), value)
}

func nodeBinPath(dataDir string) string {
	return filepath.Join(dataDir, "node-bin")
}

func readNodeBin(dataDir string) (string, error) {
	data, err := os.ReadFile(nodeBinPath(dataDir))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

func saveNodeBin(dataDir, path string) error {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		if err := os.Remove(nodeBinPath(dataDir)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	return writePreference(nodeBinPath(dataDir), trimmed)
}

func detectAgentNodeBinary() string {
	name := "agent-node"
	if runtime.GOOS == "windows" {
		name = "agent-node.exe"
	}
	if exe, err := os.Executable(); err == nil {
		sibling := filepath.Join(filepath.Dir(exe), name)
		if info, statErr := os.Stat(sibling); statErr == nil && !info.IsDir() {
			if abs, absErr := filepath.Abs(sibling); absErr == nil {
				return abs
			}
			return sibling
		}
	}
	if found, err := exec.LookPath(name); err == nil {
		if abs, absErr := filepath.Abs(found); absErr == nil {
			return abs
		}
		return found
	}
	return ""
}

func writePreference(path, value string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(value+"\n"), 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func loadOrCreateDeviceID(dir string) (string, error) {
	path := filepath.Join(dir, "device-id")
	if data, err := os.ReadFile(path); err == nil {
		if id := string(data); id != "" {
			return trimSpace(id), nil
		}
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	id := "desktop-" + hex.EncodeToString(raw[:])
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, []byte(id+"\n"), 0o600); err != nil {
		return "", err
	}
	return id, nil
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envBool(key string, fallback bool) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}

func envInt(key string, fallback int) int {
	if raw := strings.TrimSpace(os.Getenv(key)); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil {
			return parsed
		}
	}
	return fallback
}

func trimSpace(s string) string { return strings.TrimSpace(s) }
