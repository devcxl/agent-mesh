package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/cache"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/nodeclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/platform"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/views"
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

	platform.SetAppName("Agent Mesh")
	if err := platform.RegisterScheme(); err != nil {
		logger.Warn("deep link scheme registration failed", "err", err)
	}
	if !platform.RequestSingleInstanceLock() {
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		desktop *app.App
		win     *platform.Window
		mu      sync.Mutex
		queued  []string
	)
	forward := func(url string) {
		mu.Lock()
		if desktop == nil {
			queued = append(queued, url)
			mu.Unlock()
			return
		}
		a := desktop
		w := win
		mu.Unlock()
		go func() {
			if err := a.HandleDeepLink(ctx, url); err != nil {
				logger.Warn("deep link failed", "url", url, "err", err)
			}
			if w != nil {
				w.Show()
				w.Focus()
			}
		}()
	}

	platform.OnOpenURL(forward)
	platform.OnSecondInstance(func(args []string, _ string) {
		for _, url := range platform.ExtractDeepLinks(args) {
			forward(url)
		}
	})

	platform.WhenReady(func() {
		var err error
		desktop, win, err = build(cfg, logger)
		if err != nil {
			logger.Error("desktop startup failed", "err", err)
			platform.Quit()
			return
		}
		win.OnClose(func() {
			desktop.Stop()
			cancel()
			platform.Quit()
		})
		mu.Lock()
		desktopRef := desktop
		queuedURLs := queued
		queued = nil
		mu.Unlock()

		desktopRef.Start(ctx)
		go func() {
			restoreCtx, cancelRestore := context.WithTimeout(ctx, 30*time.Second)
			defer cancelRestore()
			if err := desktopRef.Restore(restoreCtx); err != nil {
				logger.Warn("restore session failed", "err", err)
			}
			desktopRef.HandleArgs(restoreCtx, platform.ExtractDeepLinks(os.Args[1:]))
			for _, url := range queuedURLs {
				if err := desktopRef.HandleDeepLink(restoreCtx, url); err != nil {
					logger.Warn("queued deep link failed", "url", url, "err", err)
				}
			}
		}()
	})

	if err := platform.Run(); err != nil {
		log.Fatal(err)
	}
}

func build(cfg config, logger *slog.Logger) (*app.App, *platform.Window, error) {
	dataDir := cfg.DataDir
	secrets := platform.NewSecretStore(filepath.Join(dataDir, "secrets.json"))
	hub, err := hubclient.New(hubclient.Config{
		BaseURL:  cfg.HubURL,
		Store:    hubclient.NewJSONTokenStore(secrets),
		DeviceID: cfg.DeviceID,
	})
	if err != nil {
		return nil, nil, err
	}
	loadCtx, cancelLoad := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelLoad()
	if err := hub.Load(loadCtx); err != nil {
		logger.Warn("stored token load failed", "err", err)
	}

	node, err := nodeclient.New(nodeclient.Config{
		SocketPath: cfg.NodeSocket,
		TokenFile:  cfg.NodeTokenFile,
	})
	if err != nil {
		return nil, nil, err
	}

	store, err := cache.OpenDefault(filepath.Join(dataDir, "cache"), cache.Options{})
	if err != nil {
		logger.Warn("cache unavailable; running without offline snapshots", "err", err)
		store = nil
	}

	var win *platform.Window
	var tray *platform.Tray
	shell := &views.Shell{}
	desktop := app.New(app.Options{
		Auth:            hub,
		Board:           hub,
		BoardActions:    hub,
		Approvals:       hub,
		ApprovalActions: hub,
		Checkpoints:     hub,
		Tagging:         hub,
		TaskGraph:       hub,
		Streams:         hub,
		Node:            node,
		NodeRunner:      app.NewExecNodeRunner(),
		NodeLaunch: app.NodeLaunchConfig{
			Enabled: cfg.NodeAutostart,
			Path:    cfg.NodeBin,
			Args:    cfg.NodeArgs,
		},
		Cache: storeAdapter(store),
		Notify: func() {
			if win != nil {
				win.Update(func() {})
			}
		},
		Notifier: func(title, body string) {
			if err := platform.Notify("agent-mesh", title, body); err != nil {
				logger.Warn("notification failed", "err", err)
			}
		},
		OnPendingApprovals: func(n int) {
			if tray != nil {
				tray.SetPendingApprovals(n)
			}
		},
		Logger: logger,
	})
	shell.State = desktop.State
	shell.Actions = &shellActions{app: desktop}

	win = platform.NewWindow(platform.WindowOptions{
		Title:     "Agent Mesh",
		Width:     1360,
		Height:    900,
		MinWidth:  1040,
		MinHeight: 640,
		StateKey:  "agent-desktop-main",
	}, shell.View)
	desktop.SetNotify(func() { win.Update(func() {}) })

	tray, err = platform.NewTray([]platform.MenuItem{
		{ID: "show", Label: "显示 Agent Mesh", Enabled: true, OnSelect: func() {
			win.Show()
			win.Focus()
		}},
		{ID: "quit", Label: "退出", Enabled: true, OnSelect: platform.Quit},
	})
	if err != nil {
		logger.Warn("tray unavailable", "err", err)
		tray = nil
	}
	return desktop, win, nil
}

type shellActions struct{ app *app.App }

func (s *shellActions) Login(email, password string) { s.app.LoginAsync(email, password) }
func (s *shellActions) Logout()                      { s.app.LogoutAsync() }
func (s *shellActions) SelectWorkspace(id string)    { s.app.SelectWorkspaceAsync(id) }
func (s *shellActions) SelectTab(tab app.Tab)        { s.app.SetTab(tab) }
func (s *shellActions) Refresh()                     { s.app.RefreshAsync() }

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
func (s *shellActions) OpenSession(id string) { s.app.FocusSession(id) }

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

func (s *shellActions) RefreshSession()          { s.app.RefreshSession() }
func (s *shellActions) ReconnectSession()        { s.app.ReconnectSession() }
func (s *shellActions) SetFollowEnd(follow bool) { s.app.SetFollowEnd(follow) }
func (s *shellActions) ScrollSessionToEnd()      { s.app.ScrollSessionToEnd() }
func (s *shellActions) MarkSessionRead()         { s.app.MarkSessionRead() }
func (s *shellActions) OpenCheckpointPicker()    { s.app.OpenCheckpointPicker() }
func (s *shellActions) RefreshCheckpoints()      { s.app.RefreshCheckpoints() }
func (s *shellActions) SelectCheckpointForRestore(ref app.CheckpointRef) {
	s.app.SelectCheckpointForRestore(ref)
}
func (s *shellActions) RequestRestoreCheckpoint(id string) { s.app.RequestRestoreCheckpoint(id) }
func (s *shellActions) ConfirmRestoreCheckpoint()          { s.app.ConfirmRestoreCheckpoint() }
func (s *shellActions) CancelRestoreCheckpoint()           { s.app.CancelRestoreCheckpoint() }

func (s *shellActions) RefreshApprovals() { s.app.RefreshApprovalsAsync() }
func (s *shellActions) SelectApproval(id string) {
	s.app.SelectApproval(id)
}
func (s *shellActions) ResolveApproval(id, decision, modifiedArgs, note string) {
	s.app.ResolveApprovalAsync(id, decision, modifiedArgs, note)
}
func (s *shellActions) ToggleApprovalSessionFilter() { s.app.ToggleApprovalSessionFilter() }
func (s *shellActions) ClearApprovalFilter()         { s.app.ClearApprovalFilter() }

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

type config struct {
	HubURL        string
	DeviceID      string
	NodeSocket    string
	NodeTokenFile string
	DataDir       string

	// Optional agent-node autostart. Disabled unless NodeAutostart is set; the
	// binary path must be configured explicitly (no PATH lookups).
	NodeAutostart bool
	NodeBin       string
	NodeArgs      []string
}

func loadConfig() config {
	cfg := config{
		HubURL:        envOr("AGENT_MESH_HUB_URL", ""),
		DeviceID:      envOr("AGENT_MESH_DEVICE_ID", ""),
		NodeSocket:    envOr("AGENT_MESH_NODE_SOCKET", nodeclient.DefaultSocketPath()),
		NodeTokenFile: envOr("AGENT_MESH_NODE_TOKEN_FILE", defaultNodeTokenFile()),
		DataDir:       envOr("AGENT_MESH_DESKTOP_DATA", ""),
		NodeAutostart: envBool("AGENT_MESH_NODE_AUTOSTART", false),
		NodeBin:       envOr("AGENT_MESH_NODE_BIN", ""),
		NodeArgs:      strings.Fields(envOr("AGENT_MESH_NODE_ARGS", "")),
	}
	flag.StringVar(&cfg.HubURL, "hub-url", cfg.HubURL, "Hub control-plane origin, e.g. https://hub.example.com")
	flag.StringVar(&cfg.DeviceID, "device-id", cfg.DeviceID, "Stable device identifier for this desktop install")
	flag.StringVar(&cfg.NodeSocket, "node-socket", cfg.NodeSocket, "agent-node local UDS or named pipe")
	flag.StringVar(&cfg.NodeTokenFile, "node-token-file", cfg.NodeTokenFile, "agent-node local-service token file (0600)")
	flag.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "Desktop state directory (default: user config dir/agent-mesh)")
	flag.BoolVar(&cfg.NodeAutostart, "node-autostart", cfg.NodeAutostart, "Start and supervise the local agent-node (explicit opt-in)")
	flag.StringVar(&cfg.NodeBin, "node-bin", cfg.NodeBin, "Absolute path to the agent-node binary (required with --node-autostart)")
	flag.Func("node-arg", "Extra agent-node argument (repeatable)", func(v string) error {
		cfg.NodeArgs = append(cfg.NodeArgs, v)
		return nil
	})
	flag.Parse()

	if cfg.HubURL == "" {
		fmt.Fprintln(os.Stderr, "agent-desktop: AGENT_MESH_HUB_URL or --hub-url is required")
		os.Exit(2)
	}
	if cfg.NodeAutostart {
		if cfg.NodeBin == "" {
			fmt.Fprintln(os.Stderr, "agent-desktop: --node-autostart requires AGENT_MESH_NODE_BIN or --node-bin")
			os.Exit(2)
		}
		if !filepath.IsAbs(cfg.NodeBin) {
			fmt.Fprintf(os.Stderr, "agent-desktop: --node-bin must be an absolute path, got %q\n", cfg.NodeBin)
			os.Exit(2)
		}
	}
	dir, err := platform.DataDir()
	if err != nil {
		fmt.Fprintf(os.Stderr, "agent-desktop: %v\n", err)
		os.Exit(1)
	}
	if cfg.DataDir == "" {
		cfg.DataDir = dir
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

func defaultNodeTokenFile() string {
	if dir, err := os.UserCacheDir(); err == nil && dir != "" {
		return filepath.Join(dir, "agent-node", "local-service.token")
	}
	return filepath.Join(os.TempDir(), "agent-node", "local-service.token")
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

func trimSpace(s string) string { return strings.TrimSpace(s) }
