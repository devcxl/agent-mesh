package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
)

type stringListFlag []string

func (s *stringListFlag) String() string { return strings.Join(*s, ",") }
func (s *stringListFlag) Set(v string) error {
	*s = append(*s, v)
	return nil
}

type setupOptions struct {
	HubURL              string
	InternalURL         string
	Email               string
	EnrollToken         string
	Workspace           string
	Worktrees           []string
	NoWorktree          bool
	BaseBranch          string
	Name                string
	Fingerprint         string
	MaxSessions         int
	MaxSessionsExplicit bool
	ConfigPath          string
	NoRun               bool
	System              bool
	SystemRoot          string
	ForceRejoin         bool
	StateDir            string
	Socket              string
}

type setupArgumentError struct{ err error }

func (e *setupArgumentError) Error() string { return e.err.Error() }
func (e *setupArgumentError) Unwrap() error { return e.err }

func parseSetupOptions(args []string, stderr io.Writer) (*setupOptions, error) {
	host, _ := hostname()
	if strings.TrimSpace(host) == "" {
		host = "agent-node"
	}
	opts := &setupOptions{MaxSessions: defaultMaxSessions, Name: host, Fingerprint: "agent-node-" + host}
	var worktrees stringListFlag
	fs := flag.NewFlagSet("agent-node setup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(stderr, `Usage: agent-node setup [flags]

One-command onboarding: log in (or use --enroll-token), enroll this device,
generate WireGuard keys, register worktree(s), write a 0600 config + separate
0600 token/key files, and run the resident daemon.

Examples:
  agent-node setup --hub https://hub.example.com
  agent-node setup --hub http://127.0.0.1:8443 --internal-url http://127.0.0.1:7443
  agent-node setup --hub https://hub.example.com --enroll-token <token> --no-run
  sudo agent-node setup --hub https://hub.example.com --system

Flags:
`)
		fs.PrintDefaults()
	}
	fs.StringVar(&opts.HubURL, "hub", "", "Hub public/base URL (https required for remote; loopback http allowed for local development)")
	fs.StringVar(&opts.InternalURL, "internal-url", "", "Override internal Hub RPC URL (loopback default http://127.0.0.1:7443; remote default http://<mesh-hub-ip>:7443)")
	fs.StringVar(&opts.Email, "email", "", "Hub account email (password is prompted without echo or read from piped stdin)")
	fs.StringVar(&opts.EnrollToken, "enroll-token", "", "Non-interactive enrollment token; skips login/token creation")
	fs.StringVar(&opts.Workspace, "workspace", "", "Workspace UUID (auto-selected when the account/token has exactly one)")
	fs.Var(&worktrees, "worktree", "Git worktree root to register (repeatable; default: current directory's Git root)")
	fs.BoolVar(&opts.NoWorktree, "no-worktree", false, "Do not detect or register any worktree")
	fs.StringVar(&opts.BaseBranch, "base-branch", "", "Base branch recorded for registered worktrees (default: derive from origin/HEAD or main/master)")
	fs.StringVar(&opts.Name, "name", opts.Name, "Device name shown in the Hub")
	fs.StringVar(&opts.Fingerprint, "fingerprint", opts.Fingerprint, "Device fingerprint (default: agent-node-<hostname>)")
	fs.IntVar(&opts.MaxSessions, "max-sessions", defaultMaxSessions, "Maximum concurrent daemon sessions (1-64)")
	fs.StringVar(&opts.ConfigPath, "config", "", "Config file path (default: $XDG_CONFIG_HOME/agent-mesh/node.json; /etc/agent-node/node.json with --system)")
	fs.BoolVar(&opts.NoRun, "no-run", false, "Write config/credentials (and ensure service files with --system) but do not start the daemon")
	fs.BoolVar(&opts.System, "system", false, "Linux systemd: install binary/config/unit and enable/start the service (run via sudo)")
	fs.StringVar(&opts.SystemRoot, "system-root", "", "Test-only alternate filesystem root for --system generation/verification")
	fs.BoolVar(&opts.ForceRejoin, "force-rejoin", false, "Ignore an existing device token/config and log in/enroll again")
	fs.StringVar(&opts.StateDir, "state-dir", "", "Node state directory (default: user cache dir; /var/lib/agent-node with --system)")
	fs.StringVar(&opts.Socket, "socket", "", "Local service socket/pipe path (default: daemon-scoped; /run/agent-node/agent-node.sock with --system)")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "max-sessions" {
			opts.MaxSessionsExplicit = true
		}
	})
	if fs.NArg() > 0 {
		return nil, &setupArgumentError{err: fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))}
	}
	opts.Worktrees = append([]string(nil), worktrees...)
	if err := validateSetupOptions(opts); err != nil {
		return nil, &setupArgumentError{err: err}
	}
	return opts, nil
}

func validateSetupOptions(opts *setupOptions) error {
	if opts.MaxSessions < 1 || opts.MaxSessions > maxSessionsCeiling {
		return fmt.Errorf("--max-sessions must be between 1 and %d", maxSessionsCeiling)
	}
	if w := strings.TrimSpace(opts.Workspace); w != "" {
		id, err := uuid.Parse(w)
		if err != nil || id == uuid.Nil {
			return fmt.Errorf("--workspace must be a workspace UUID, got %q", opts.Workspace)
		}
	}
	if opts.NoWorktree && len(opts.Worktrees) > 0 {
		return errors.New("--no-worktree cannot be combined with --worktree")
	}
	for _, wt := range opts.Worktrees {
		if strings.TrimSpace(wt) == "" {
			return errors.New("--worktree path must not be empty")
		}
	}
	if strings.TrimSpace(opts.HubURL) != "" {
		if _, err := parseHubURL(opts.HubURL); err != nil {
			return err
		}
	}
	if strings.TrimSpace(opts.InternalURL) != "" {
		if _, err := parseInternalURL(opts.InternalURL); err != nil {
			return err
		}
	}
	if strings.TrimSpace(opts.SystemRoot) != "" {
		if strings.ContainsAny(opts.SystemRoot, "\x00\r\n") {
			return errors.New("--system-root contains control characters")
		}
	}
	return nil
}

func hostname() (string, error) { return os.Hostname() }

type reuseResult struct {
	token          string
	tokenInfo      deviceTokenInfo
	keyPair        wgKeyPair
	plan           connectivityPlan
	workspaceID    string
	deviceID       string
	tokenExpiresAt string
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return strings.TrimSpace(*p)
}

func derefBool(p *bool) bool { return p != nil && *p }

func sameBaseURL(a, b string) bool {
	na, _, errA := normalizeBaseURL(a)
	nb, _, errB := normalizeBaseURL(b)
	return errA == nil && errB == nil && na == nb
}

func existingHubMatches(file *NodeConfigFile, info hubURLInfo) bool {
	if file == nil {
		return false
	}
	for _, candidate := range []string{
		derefString(file.PublicHubURL),
		derefString(file.FallbackURL),
		derefString(file.HubURL),
	} {
		if candidate != "" && sameBaseURL(candidate, info.URL) {
			return true
		}
	}
	return false
}

func existingConnectivityPlan(file *NodeConfigFile, info hubURLInfo, opts *setupOptions) (connectivityPlan, error) {
	if file == nil {
		return connectivityPlan{}, errors.New("missing existing config")
	}
	plan := connectivityPlan{
		HubURL:         derefString(file.HubURL),
		WGEnabled:      derefBool(file.WGEnabled),
		WGHubPublicKey: derefString(file.WGHubPublicKey),
		WGHubEndpoint:  derefString(file.WGHubEndpoint),
		WGAssignedIP:   derefString(file.WGAssignedIP),
		WGMeshCIDR:     derefString(file.WGMeshCIDR),
		FallbackURL:    derefString(file.FallbackURL),
		FallbackPath:   derefString(file.FallbackPath),
		PublicHubURL:   info.URL,
	}
	if v := strings.TrimSpace(opts.InternalURL); v != "" {
		parsed, err := parseInternalURL(v)
		if err != nil {
			return connectivityPlan{}, err
		}
		plan.HubURL = parsed
	}
	if plan.HubURL == "" {
		if info.Loopback {
			plan.HubURL = "http://127.0.0.1:7443"
		} else if plan.WGEnabled {
			derived, err := meshHubInternalURL(plan.WGMeshCIDR)
			if err != nil {
				return connectivityPlan{}, err
			}
			plan.HubURL = derived
		} else {
			plan.HubURL = "http://127.0.0.1:7443"
		}
	}
	if plan.WGEnabled {
		if plan.WGHubPublicKey == "" || plan.WGHubEndpoint == "" || plan.WGAssignedIP == "" {
			return connectivityPlan{}, errors.New("existing config enables WireGuard but is missing hub public key/endpoint/assigned IP; rerun with --force-rejoin")
		}
		if plan.WGMeshCIDR == "" {
			plan.WGMeshCIDR = "10.66.0.0/16"
		}
		if plan.FallbackURL == "" {
			plan.FallbackURL = info.URL
		}
		if plan.FallbackPath == "" {
			plan.FallbackPath = defaultFallbackPath()
		}
	}
	return plan, nil
}

func defaultFallbackPath() string {
	// wgclient.TunnelDefaultPath without importing it into every caller.
	return "/v1/node/tunnel"
}

func tryReuseExistingSetup(
	ctx context.Context,
	opts *setupOptions,
	existing *NodeConfigFile,
	physicalTokenPath, physicalKeyPath string,
	info hubURLInfo,
) (*reuseResult, bool, error) {
	if existing == nil || !existingHubMatches(existing, info) {
		return nil, false, nil
	}
	rawToken, err := os.ReadFile(physicalTokenPath)
	if err != nil {
		return nil, false, nil
	}
	token := strings.TrimSpace(string(rawToken))
	if token == "" {
		return nil, false, nil
	}
	tokenInfo, err := inspectDeviceToken(token)
	if err != nil || deviceTokenExpired(tokenInfo, time.Now().UTC()) {
		return nil, false, nil
	}
	configuredDevice := derefString(existing.DeviceID)
	if configuredDevice != "" && tokenInfo.DeviceID != "" && configuredDevice != tokenInfo.DeviceID {
		return nil, false, nil
	}
	workspaceID := strings.TrimSpace(opts.Workspace)
	if workspaceID == "" {
		workspaceID = derefString(existing.WorkspaceID)
	}
	if _, err := uuid.Parse(workspaceID); err != nil {
		return nil, false, nil
	}
	plan, err := existingConnectivityPlan(existing, info, opts)
	if err != nil {
		return nil, false, nil
	}
	var keyPair wgKeyPair
	if rawKey, rerr := os.ReadFile(physicalKeyPath); rerr == nil && strings.TrimSpace(string(rawKey)) != "" {
		kp, kerr := loadOrGenerateWireGuardKeyPair(string(rawKey))
		if kerr != nil {
			return nil, false, nil
		}
		keyPair = kp
	} else if plan.WGEnabled {
		// A remote rejoin needs the enrolled private key to establish the
		// tunnel; treat a missing key as "not reusable" and re-enroll.
		return nil, false, nil
	} else {
		kp, kerr := generateWireGuardKeyPair()
		if kerr != nil {
			return nil, false, kerr
		}
		keyPair = kp
	}
	httpClient, closeClient, err := newSetupInternalHTTPClient(&plan, keyPair)
	if err != nil {
		return nil, false, fmt.Errorf("verify existing device config: %w", err)
	}
	defer closeClient()
	client := newSetupHubControlClient(httpClient, plan.HubURL, token, workspaceID)
	callCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	_, listErr := client.ListWorktrees(callCtx, connect.NewRequest(&hubv1.ListWorktreesRequest{}))
	cancel()
	if listErr != nil {
		code := connect.CodeOf(listErr)
		if code == connect.CodeUnauthenticated || code == connect.CodePermissionDenied || code == connect.CodeInvalidArgument {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("verify existing device token against Hub: %w", listErr)
	}
	deviceID := configuredDevice
	if deviceID == "" {
		deviceID = tokenInfo.DeviceID
	}
	if strings.TrimSpace(deviceID) == "" {
		return nil, false, nil
	}
	tokenExpires := derefString(existing.TokenExpiresAt)
	if tokenExpires == "" {
		tokenExpires = tokenInfo.ExpiresAt.Format(time.RFC3339)
	}
	return &reuseResult{
		token:          token,
		tokenInfo:      tokenInfo,
		keyPair:        keyPair,
		plan:           plan,
		workspaceID:    workspaceID,
		deviceID:       deviceID,
		tokenExpiresAt: tokenExpires,
	}, true, nil
}

func resolveJoinWorkspace(ids []string, requested string, p *setupPrompter) (string, error) {
	requested = strings.TrimSpace(requested)
	if requested != "" {
		if len(ids) > 0 && !containsString(ids, requested) {
			return "", fmt.Errorf("enrollment token/device does not grant workspace %s (granted: %s)", requested, strings.Join(ids, ", "))
		}
		return requested, nil
	}
	switch len(ids) {
	case 0:
		return "", errors.New("enrollment token has no workspace grants; pass --workspace with a token created for that workspace")
	case 1:
		if _, err := uuid.Parse(ids[0]); err != nil {
			return "", fmt.Errorf("Hub returned invalid workspace id %q", ids[0])
		}
		return ids[0], nil
	default:
		options := make([]workspaceOption, 0, len(ids))
		for _, id := range ids {
			options = append(options, workspaceOption{ID: id})
		}
		selected, err := p.selectWorkspace(options)
		if err != nil {
			return "", err
		}
		return selected.ID, nil
	}
}

func containsString(items []string, want string) bool {
	for _, item := range items {
		if item == want {
			return true
		}
	}
	return false
}

func runSetup(ctx context.Context, args []string, stdout, stderr io.Writer) (string, error) {
	opts, err := parseSetupOptions(args, stderr)
	if err != nil {
		return "", err
	}
	p := newSetupPrompter(os.Stdin, stdout, stderr)
	var sysCtx *systemContext
	if opts.System {
		sysCtx, err = prepareSystemContext(opts)
		if err != nil {
			return "", err
		}
	}

	var logicalConfigPath string
	if opts.System {
		if strings.TrimSpace(opts.ConfigPath) != "" {
			abs, absErr := filepath.Abs(opts.ConfigPath)
			if absErr != nil {
				return "", fmt.Errorf("resolve --config: %w", absErr)
			}
			logicalConfigPath = filepath.Clean(abs)
		} else {
			logicalConfigPath = defaultSystemConfigPath
		}
	} else {
		logicalConfigPath, err = resolveNodeConfigPath(opts.ConfigPath)
		if err != nil {
			return "", err
		}
	}
	physicalConfigPath := logicalConfigPath
	if sysCtx != nil {
		physicalConfigPath = sysCtx.physical(logicalConfigPath)
	}
	existing, found, err := loadNodeConfigFile(physicalConfigPath)
	if err != nil {
		return "", err
	}
	if !found {
		existing = nil
	}

	hubRaw := strings.TrimSpace(opts.HubURL)
	if hubRaw == "" && existing != nil {
		for _, candidate := range []string{
			derefString(existing.PublicHubURL),
			derefString(existing.FallbackURL),
			derefString(existing.HubURL),
		} {
			if candidate != "" {
				hubRaw = candidate
				break
			}
		}
	}
	if hubRaw == "" {
		return "", errors.New("--hub is required (example: --hub https://hub.example.com or --hub http://127.0.0.1:8443)")
	}
	info, err := parseHubURL(hubRaw)
	if err != nil {
		return "", err
	}
	if info.Warning != "" {
		fmt.Fprintln(stderr, info.Warning)
	}

	logicalTokenPath := filepath.Join(filepath.Dir(logicalConfigPath), "node.token")
	logicalKeyPath := filepath.Join(filepath.Dir(logicalConfigPath), "node.key")
	if existing != nil {
		if v := derefString(existing.TokenFile); v != "" {
			logicalTokenPath = resolveRelativeConfigPath(filepath.Dir(logicalConfigPath), v)
		}
		if v := derefString(existing.WGPrivateKeyFile); v != "" {
			logicalKeyPath = resolveRelativeConfigPath(filepath.Dir(logicalConfigPath), v)
		}
	}
	physicalTokenPath := logicalTokenPath
	physicalKeyPath := logicalKeyPath
	if sysCtx != nil {
		physicalTokenPath = sysCtx.physical(logicalTokenPath)
		physicalKeyPath = sysCtx.physical(logicalKeyPath)
	}

	var reused *reuseResult
	if existing != nil && !opts.ForceRejoin && strings.TrimSpace(opts.EnrollToken) == "" {
		var ok bool
		reused, ok, err = tryReuseExistingSetup(ctx, opts, existing, physicalTokenPath, physicalKeyPath, info)
		if err != nil {
			return "", err
		}
		if !ok {
			reused = nil
		}
	}

	var (
		sessionToken   string
		deviceID       string
		workspaceID    string
		tokenExpiresAt string
		keyPair        wgKeyPair
		plan           connectivityPlan
	)
	if reused != nil {
		sessionToken = reused.token
		deviceID = reused.deviceID
		workspaceID = reused.workspaceID
		tokenExpiresAt = reused.tokenExpiresAt
		keyPair = reused.keyPair
		plan = reused.plan
	} else {
		keyPair, err = generateWireGuardKeyPair()
		if err != nil {
			return "", err
		}
		var joinToken string
		var loginWorkspace string
		if strings.TrimSpace(opts.EnrollToken) != "" {
			joinToken = strings.TrimSpace(opts.EnrollToken)
		} else {
			accessToken, loginErr := setupLogin(ctx, info.URL, opts, p)
			if loginErr != nil {
				return "", loginErr
			}
			workspaces, listErr := setupListWorkspaces(ctx, info.URL, accessToken)
			if listErr != nil {
				return "", listErr
			}
			if requested := strings.TrimSpace(opts.Workspace); requested != "" {
				if _, parseErr := uuid.Parse(requested); parseErr != nil {
					return "", fmt.Errorf("--workspace must be a workspace UUID, got %q", requested)
				}
				if len(workspaces) > 0 && !workspaceOptionContains(workspaces, requested) {
					return "", fmt.Errorf("workspace %s is not accessible to this Hub account", requested)
				}
				loginWorkspace = requested
			} else {
				selected, selectErr := p.selectWorkspace(workspaces)
				if selectErr != nil {
					return "", selectErr
				}
				loginWorkspace = selected.ID
			}
			joinToken, err = setupCreateEnrollmentToken(ctx, info.URL, accessToken, loginWorkspace, setupDeviceName(opts))
			if err != nil {
				return "", err
			}
		}
		joinResp, joinErr := setupJoinMesh(ctx, info.URL, joinToken, opts, keyPair)
		if joinErr != nil {
			return "", joinErr
		}
		sessionToken = strings.TrimSpace(joinResp.GetSessionToken())
		deviceID = strings.TrimSpace(joinResp.GetDeviceId())
		if loginWorkspace != "" {
			if ids := joinResp.GetWorkspaceIds(); len(ids) > 0 && !containsString(ids, loginWorkspace) {
				return "", fmt.Errorf("join response does not grant selected workspace %s (granted: %s)", loginWorkspace, strings.Join(ids, ", "))
			}
			workspaceID = loginWorkspace
		} else {
			workspaceID, err = resolveJoinWorkspace(joinResp.GetWorkspaceIds(), opts.Workspace, p)
			if err != nil {
				return "", err
			}
		}
		if _, err := uuid.Parse(workspaceID); err != nil {
			return "", fmt.Errorf("invalid workspace id %q: %w", workspaceID, err)
		}
		tokenExpiresAt = tokenExpiresAtFromJoin(joinResp, sessionToken)
		plan, err = buildFreshConnectivity(info, opts, joinResp)
		if err != nil {
			return "", err
		}
	}

	existingWorktrees := []ConfigWorktree(nil)
	if existing != nil {
		for _, wt := range existing.Worktrees {
			wt.Path = resolveRelativeConfigPath(filepath.Dir(logicalConfigPath), wt.Path)
			existingWorktrees = append(existingWorktrees, wt)
		}
	}
	var registered []ConfigWorktree
	if !opts.NoWorktree {
		inferred, inferErr := inferWorktrees(opts.Worktrees, "", opts.BaseBranch)
		if inferErr != nil {
			return "", inferErr
		}
		httpClient, closeClient, clientErr := newSetupInternalHTTPClient(&plan, keyPair)
		if clientErr != nil {
			return "", clientErr
		}
		hubClient := newSetupHubControlClient(httpClient, plan.HubURL, sessionToken, workspaceID)
		registered, err = registerSetupWorktrees(ctx, hubClient, workspaceID, inferred)
		closeClient()
		if err != nil {
			return "", err
		}
	}
	mergedWorktrees := mergeWorktrees(existingWorktrees, registered)

	logicalStateDir := ""
	switch {
	case strings.TrimSpace(opts.StateDir) != "":
		logicalStateDir = strings.TrimSpace(opts.StateDir)
		if !opts.System {
			abs, absErr := filepath.Abs(logicalStateDir)
			if absErr != nil {
				return "", absErr
			}
			logicalStateDir = abs
		} else {
			logicalStateDir = filepath.Clean(logicalStateDir)
		}
	case opts.System:
		logicalStateDir = defaultSystemStateDir
	case existing != nil && derefString(existing.StateDir) != "":
		logicalStateDir = resolveRelativeConfigPath(filepath.Dir(logicalConfigPath), derefString(existing.StateDir))
	default:
		logicalStateDir = defaultStateDir()
	}
	logicalSocket := ""
	switch {
	case strings.TrimSpace(opts.Socket) != "":
		logicalSocket = strings.TrimSpace(opts.Socket)
		if !opts.System {
			abs, absErr := filepath.Abs(logicalSocket)
			if absErr != nil {
				return "", absErr
			}
			logicalSocket = abs
		} else {
			logicalSocket = filepath.Clean(logicalSocket)
		}
	case opts.System:
		logicalSocket = defaultSystemSocketPath
	case existing != nil && derefString(existing.Socket) != "":
		logicalSocket = resolveRelativeConfigPath(filepath.Dir(logicalConfigPath), derefString(existing.Socket))
	}

	cfgFile := buildSetupConfig(
		existing, opts, info, plan, deviceID, workspaceID,
		logicalTokenPath, logicalKeyPath, logicalStateDir, logicalSocket,
		tokenExpiresAt, mergedWorktrees,
	)
	physicalStateDir := logicalStateDir
	chown := (func(string) error)(nil)
	if sysCtx != nil {
		if err := sysCtx.ensureSystemDirs(logicalConfigPath, logicalStateDir, logicalSocket); err != nil {
			return "", err
		}
		physicalStateDir = sysCtx.physical(logicalStateDir)
		chown = sysCtx.chown
	}
	if err := writeSetupFiles(setupFileTargets{
		ConfigPath: physicalConfigPath,
		TokenPath:  physicalTokenPath,
		KeyPath:    physicalKeyPath,
		StateDir:   physicalStateDir,
	}, cfgFile, sessionToken, keyPair.PrivateKey, chown); err != nil {
		return "", err
	}

	var notes []string
	if opts.System {
		worktreePaths := make([]string, 0, len(mergedWorktrees))
		for _, wt := range mergedWorktrees {
			if strings.TrimSpace(wt.Path) != "" {
				worktreePaths = append(worktreePaths, wt.Path)
			}
		}
		notes, err = sysCtx.installService(systemFinalizeRequest{
			ConfigPathLogical: logicalConfigPath,
			StateDirLogical:   logicalStateDir,
			SocketPathLogical: logicalSocket,
			WorktreePaths:     worktreePaths,
			NoRun:             opts.NoRun,
		})
		if err != nil {
			printSetupSummary(stdout, opts, info, plan, deviceID, workspaceID, logicalConfigPath, logicalTokenPath, logicalKeyPath, mergedWorktrees, notes)
			return "", err
		}
	}
	printSetupSummary(stdout, opts, info, plan, deviceID, workspaceID, logicalConfigPath, logicalTokenPath, logicalKeyPath, mergedWorktrees, notes)
	if opts.System {
		if opts.NoRun {
			fmt.Fprintln(stdout, "Service not started (--no-run).")
		}
		return "", nil
	}
	if opts.NoRun {
		fmt.Fprintf(stdout, "Config written. Run the daemon with: agent-node --config %s\n", logicalConfigPath)
		return "", nil
	}
	fmt.Fprintln(stdout, "Starting agent-node daemon...")
	return logicalConfigPath, nil
}

func workspaceOptionContains(options []workspaceOption, id string) bool {
	for _, opt := range options {
		if opt.ID == id {
			return true
		}
	}
	return false
}

func printSetupSummary(stdout io.Writer, opts *setupOptions, info hubURLInfo, plan connectivityPlan, deviceID, workspaceID, configPath, tokenPath, keyPath string, worktrees []ConfigWorktree, notes []string) {
	fmt.Fprintln(stdout, "Agent-node setup complete.")
	fmt.Fprintf(stdout, "  Hub:        %s (public: %s)\n", plan.HubURL, info.URL)
	if plan.WGEnabled {
		fmt.Fprintln(stdout, "  Transport:  userspace WireGuard (wg_private_key_file is 0600)")
	} else {
		fmt.Fprintln(stdout, "  Transport:  direct internal URL (no WireGuard; loopback development Hub)")
	}
	fmt.Fprintf(stdout, "  Device ID:  %s\n", deviceID)
	fmt.Fprintf(stdout, "  Workspace:  %s\n", workspaceID)
	fmt.Fprintf(stdout, "  Config:     %s (0600, non-secret)\n", configPath)
	fmt.Fprintf(stdout, "  Token file: %s (0600; secret not displayed)\n", tokenPath)
	fmt.Fprintf(stdout, "  WG key:     %s (0600; private key not displayed)\n", keyPath)
	if len(worktrees) > 0 {
		fmt.Fprintln(stdout, "  Worktrees:")
		for _, wt := range worktrees {
			fmt.Fprintf(stdout, "    %s  %s  %s\n", wt.ID, wt.Path, wt.Branch)
		}
	}
	for _, note := range notes {
		fmt.Fprintf(stdout, "  %s\n", note)
	}
}
