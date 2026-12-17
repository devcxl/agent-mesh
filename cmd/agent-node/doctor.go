package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/node/wgclient"
	"github.com/devcxl/agent-mesh/internal/node/worktreerestore"
)

type doctorCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"` // ok | warn | fail
	Detail string `json:"detail"`
}

var errDoctorFailed = errors.New("doctor found actionable failures")

func checkPrivateFileMode(path string) *doctorCheck {
	if runtime.GOOS == "windows" {
		return nil
	}
	info, err := os.Stat(path)
	if err != nil {
		return &doctorCheck{Name: "mode", Status: "fail", Detail: fmt.Sprintf("stat %s: %v", path, err)}
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		return &doctorCheck{Name: "mode", Status: "fail", Detail: fmt.Sprintf("%s has mode %04o, expected 0600 (run: chmod 0600 %s)", path, perm, path)}
	}
	return nil
}

var forbiddenConfigSecretKeys = []string{
	"token", "access_token", "refresh_token", "session_token", "password", "passwd",
	"secret", "enrollment_token", "enroll_token", "wg_private_key", "private_key",
}

func checkConfigHasNoSecrets(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("parse config JSON: %w", err)
	}
	for _, key := range forbiddenConfigSecretKeys {
		if _, exists := raw[key]; exists {
			return fmt.Errorf("config contains forbidden secret field %q", key)
		}
	}
	return nil
}

func doctorHubChecks(ctx context.Context, cfg *Config) []doctorCheck {
	var checks []doctorCheck
	if strings.TrimSpace(cfg.HubURL) == "" {
		return []doctorCheck{{Name: "hub_reachability", Status: "fail", Detail: "hub_url is empty"}}
	}
	add := func(c doctorCheck) { checks = append(checks, c) }
	var (
		httpClient *http.Client
		closeFn    func()
	)
	if cfg.WGEnabled {
		client, closeClient, err := newWireGuardHTTPClient(cfg)
		if err != nil {
			add(doctorCheck{Name: "hub_reachability", Status: "fail", Detail: fmt.Sprintf("userspace WireGuard tunnel failed: %v", err)})
			return checks
		}
		httpClient = client
		closeFn = closeClient
	} else {
		httpClient = &http.Client{Timeout: 15 * time.Second}
		closeFn = func() {}
	}
	defer closeFn()

	healthClient := &http.Client{Timeout: 5 * time.Second, Transport: httpClient.Transport}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(cfg.HubURL, "/")+"/healthz", nil)
	if err != nil {
		add(doctorCheck{Name: "hub_reachability", Status: "fail", Detail: err.Error()})
		return checks
	}
	resp, err := healthClient.Do(req)
	if err != nil {
		add(doctorCheck{Name: "hub_reachability", Status: "fail", Detail: fmt.Sprintf("GET %s/healthz: %v", strings.TrimRight(cfg.HubURL, "/"), err)})
		if cfg.WGEnabled && strings.TrimSpace(cfg.FallbackURL) != "" {
			fbClient := &http.Client{Timeout: 5 * time.Second}
			fbURL := strings.TrimRight(cfg.FallbackURL, "/") + "/healthz"
			if fbReq, fbErr := http.NewRequestWithContext(ctx, http.MethodGet, fbURL, nil); fbErr == nil {
				if fbResp, fbDoErr := fbClient.Do(fbReq); fbDoErr != nil {
					add(doctorCheck{Name: "hub_wss_fallback", Status: "fail", Detail: fmt.Sprintf("GET %s: %v", fbURL, fbDoErr)})
				} else {
					_ = fbResp.Body.Close()
					if fbResp.StatusCode == http.StatusOK {
						add(doctorCheck{Name: "hub_wss_fallback", Status: "ok", Detail: fmt.Sprintf("GET %s returned 200 (443/TCP WSS fallback reachable)", fbURL)})
					} else {
						add(doctorCheck{Name: "hub_wss_fallback", Status: "fail", Detail: fmt.Sprintf("GET %s returned HTTP %d", fbURL, fbResp.StatusCode)})
					}
				}
			}
		}
	} else {
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			add(doctorCheck{Name: "hub_reachability", Status: "fail", Detail: fmt.Sprintf("GET /healthz returned HTTP %d", resp.StatusCode)})
		} else {
			add(doctorCheck{Name: "hub_reachability", Status: "ok", Detail: fmt.Sprintf("GET %s/healthz returned 200", strings.TrimRight(cfg.HubURL, "/"))})
		}
	}

	if strings.TrimSpace(cfg.Token) == "" {
		add(doctorCheck{Name: "hub_auth", Status: "fail", Detail: "device token unavailable"})
		return checks
	}
	if strings.TrimSpace(cfg.Workspace) == "" {
		add(doctorCheck{Name: "hub_auth", Status: "fail", Detail: "workspace_id missing from config"})
		return checks
	}
	if _, err := uuid.Parse(strings.TrimSpace(cfg.Workspace)); err != nil {
		add(doctorCheck{Name: "hub_auth", Status: "fail", Detail: "workspace_id is not a valid UUID"})
		return checks
	}
	client := newSetupHubControlClient(httpClient, cfg.HubURL, cfg.Token, cfg.Workspace)
	callCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	respList, listErr := client.ListWorktrees(callCtx, connect.NewRequest(&hubv1.ListWorktreesRequest{}))
	if listErr != nil {
		add(doctorCheck{Name: "hub_auth", Status: "fail", Detail: fmt.Sprintf("device token rejected or RPC failed: %v", listErr)})
	} else {
		add(doctorCheck{Name: "hub_auth", Status: "ok", Detail: fmt.Sprintf("device token accepted for workspace %s (%d active worktree(s))", cfg.Workspace, len(respList.Msg.GetWorktrees()))})
	}
	return checks
}

func runDoctor(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("agent-node doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: agent-node doctor [--config PATH] [--json]")
		fmt.Fprintln(stderr, "Checks config/token/WG key modes, worktree paths/git, Hub reachability/auth, sandbox posture, restore quarantine and systemd state. No secrets are printed.")
		fs.PrintDefaults()
	}
	var (
		configPath string
		jsonOut    bool
	)
	fs.StringVar(&configPath, "config", "", "Path to node config JSON (default $XDG_CONFIG_HOME/agent-mesh/node.json)")
	fs.BoolVar(&jsonOut, "json", false, "Output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	cfg, found, err := loadEffectiveLocalConfig(configPath, nil)
	if err != nil {
		return err
	}
	checks := make([]doctorCheck, 0, 16)
	add := func(c doctorCheck) { checks = append(checks, c) }

	// 1. Config file presence, mode, and no embedded secrets.
	configRaw, readCfgErr := os.ReadFile(cfg.ConfigPath)
	switch {
	case !found:
		add(doctorCheck{Name: "config", Status: "fail", Detail: fmt.Sprintf("config file not found: %s (run: agent-node setup --hub <URL>)", cfg.ConfigPath)})
	case readCfgErr != nil:
		add(doctorCheck{Name: "config", Status: "fail", Detail: fmt.Sprintf("read config: %v", readCfgErr)})
	default:
		configOK := true
		if modeCheck := checkPrivateFileMode(cfg.ConfigPath); modeCheck != nil {
			modeCheck.Name = "config_mode"
			add(*modeCheck)
			configOK = false
		} else if runtime.GOOS != "windows" {
			add(doctorCheck{Name: "config_mode", Status: "ok", Detail: fmt.Sprintf("%s mode 0600", cfg.ConfigPath)})
		}
		if secretErr := checkConfigHasNoSecrets(configRaw); secretErr != nil {
			add(doctorCheck{Name: "config_secrets", Status: "fail", Detail: secretErr.Error()})
			configOK = false
		} else {
			add(doctorCheck{Name: "config_secrets", Status: "ok", Detail: "no embedded secrets (token/key referenced by file path)"})
		}
		if configOK {
			add(doctorCheck{Name: "config", Status: "ok", Detail: cfg.ConfigPath})
		}
	}

	// 2. Device token file + expiry decode (never print token).
	var tokenText string
	if strings.TrimSpace(cfg.TokenFile) == "" {
		add(doctorCheck{Name: "device_token", Status: "fail", Detail: "token_file is not configured"})
	} else {
		data, readErr := os.ReadFile(cfg.TokenFile)
		tokenOK := true
		if readErr != nil {
			add(doctorCheck{Name: "device_token", Status: "fail", Detail: fmt.Sprintf("read token file %s: %v", cfg.TokenFile, readErr)})
			tokenOK = false
		} else {
			tokenText = strings.TrimSpace(string(data))
			if tokenText == "" {
				add(doctorCheck{Name: "device_token", Status: "fail", Detail: fmt.Sprintf("token file %s is empty", cfg.TokenFile)})
				tokenOK = false
			}
		}
		if modeCheck := checkPrivateFileMode(cfg.TokenFile); modeCheck != nil {
			modeCheck.Name = "device_token_mode"
			add(*modeCheck)
			tokenOK = false
		} else if runtime.GOOS != "windows" && tokenOK {
			add(doctorCheck{Name: "device_token_mode", Status: "ok", Detail: fmt.Sprintf("%s mode 0600", cfg.TokenFile)})
		}
		if tokenText != "" {
			info, inspectErr := inspectDeviceToken(tokenText)
			switch {
			case inspectErr != nil:
				add(doctorCheck{Name: "device_token_expiry", Status: "fail", Detail: "token file is not a decodable device JWT"})
				tokenOK = false
			case deviceTokenExpired(info, time.Now().UTC()):
				setupHint := "agent-node setup --force-rejoin"
				if cfg.ConfigPath == systemNodeConfigPath {
					setupHint = "sudo agent-node setup --system --force-rejoin"
				}
				add(doctorCheck{Name: "device_token_expiry", Status: "fail", Detail: fmt.Sprintf("device token expired at %s; re-run %s or enroll a new token", info.ExpiresAt.Format(time.RFC3339), setupHint)})
				tokenOK = false
			case time.Until(info.ExpiresAt) < 7*24*time.Hour:
				add(doctorCheck{Name: "device_token_expiry", Status: "warn", Detail: fmt.Sprintf("device token expires soon (%s)", info.ExpiresAt.Format(time.RFC3339))})
				if configured := strings.TrimSpace(cfg.DeviceID); configured != "" && info.DeviceID != "" && configured != info.DeviceID {
					add(doctorCheck{Name: "device_token_identity", Status: "fail", Detail: fmt.Sprintf("token device id %s does not match config device_id %s", info.DeviceID, configured)})
					tokenOK = false
				}
			default:
				add(doctorCheck{Name: "device_token_expiry", Status: "ok", Detail: fmt.Sprintf("device token valid until %s", info.ExpiresAt.Format(time.RFC3339))})
				if configured := strings.TrimSpace(cfg.DeviceID); configured != "" && info.DeviceID != "" && configured != info.DeviceID {
					add(doctorCheck{Name: "device_token_identity", Status: "fail", Detail: fmt.Sprintf("token device id %s does not match config device_id %s", info.DeviceID, configured)})
					tokenOK = false
				}
			}
		}
		if tokenOK {
			add(doctorCheck{Name: "device_token", Status: "ok", Detail: cfg.TokenFile})
		}
	}

	// 3. WireGuard key material + parameters.
	var wgKeyText string
	if strings.TrimSpace(cfg.WGPrivateKeyFile) == "" {
		if cfg.WGEnabled {
			add(doctorCheck{Name: "wg_key", Status: "fail", Detail: "wg_private_key_file is required when wg_enabled=true"})
		} else {
			add(doctorCheck{Name: "wg_key", Status: "ok", Detail: "WireGuard not enabled (direct internal URL)"})
		}
	} else {
		wgOK := true
		data, readErr := os.ReadFile(cfg.WGPrivateKeyFile)
		if readErr != nil {
			add(doctorCheck{Name: "wg_key", Status: "fail", Detail: fmt.Sprintf("read WireGuard key file %s: %v", cfg.WGPrivateKeyFile, readErr)})
			wgOK = false
		} else {
			wgKeyText = strings.TrimSpace(string(data))
			if wgKeyText == "" {
				add(doctorCheck{Name: "wg_key", Status: "fail", Detail: fmt.Sprintf("WireGuard key file %s is empty", cfg.WGPrivateKeyFile)})
				wgOK = false
			} else if _, err := wgclient.PublicKeyFromPrivate(wgKeyText); err != nil {
				add(doctorCheck{Name: "wg_key", Status: "fail", Detail: fmt.Sprintf("WireGuard key file %s is not a valid private key", cfg.WGPrivateKeyFile)})
				wgOK = false
			}
		}
		if modeCheck := checkPrivateFileMode(cfg.WGPrivateKeyFile); modeCheck != nil {
			modeCheck.Name = "wg_key_mode"
			add(*modeCheck)
			wgOK = false
		} else if runtime.GOOS != "windows" && wgOK {
			add(doctorCheck{Name: "wg_key_mode", Status: "ok", Detail: fmt.Sprintf("%s mode 0600", cfg.WGPrivateKeyFile)})
		}
		if wgOK {
			add(doctorCheck{Name: "wg_key", Status: "ok", Detail: fmt.Sprintf("%s contains a valid X25519 key", cfg.WGPrivateKeyFile)})
		}
	}
	if cfg.WGEnabled {
		wgFieldsOK := true
		if err := wgclient.ValidatePublicKey(cfg.WGHubPublicKey); err != nil {
			add(doctorCheck{Name: "wg_params", Status: "fail", Detail: "wg_hub_public_key is missing or invalid"})
			wgFieldsOK = false
		}
		if strings.TrimSpace(cfg.WGHubEndpoint) == "" {
			add(doctorCheck{Name: "wg_params", Status: "fail", Detail: "wg_hub_endpoint is required"})
			wgFieldsOK = false
		}
		if strings.TrimSpace(cfg.WGAssignedIP) == "" {
			add(doctorCheck{Name: "wg_params", Status: "fail", Detail: "wg_assigned_ip is required"})
			wgFieldsOK = false
		}
		if !wgFieldsOK {
			// individual failures already recorded
		} else {
			add(doctorCheck{Name: "wg_params", Status: "ok", Detail: fmt.Sprintf("endpoint=%s assigned_ip=%s mesh_cidr=%s fallback=%s", cfg.WGHubEndpoint, cfg.WGAssignedIP, cfg.WGMeshCIDR, cfg.FallbackURL)})
		}
	}

	// 4. Worktree paths and git validity (read-only).
	if len(cfg.Worktrees) == 0 {
		add(doctorCheck{Name: "worktrees", Status: "warn", Detail: "no worktrees recorded in config (setup may have used --no-worktree)"})
	}
	for _, wt := range cfg.Worktrees {
		path := strings.TrimSpace(wt.Path)
		if path == "" {
			add(doctorCheck{Name: "worktree", Status: "fail", Detail: "worktree entry has an empty path"})
			continue
		}
		canonical, err := canonicalExistingPath(path)
		if err != nil {
			add(doctorCheck{Name: "worktree", Status: "fail", Detail: fmt.Sprintf("%s is missing or unreadable: %v", path, err)})
			continue
		}
		info, err := os.Stat(canonical)
		if err != nil || !info.IsDir() {
			add(doctorCheck{Name: "worktree", Status: "fail", Detail: fmt.Sprintf("%s is not a directory", canonical)})
			continue
		}
		root, gitErr := gitWorktreeRoot(canonical)
		if gitErr != nil {
			add(doctorCheck{Name: "worktree", Status: "fail", Detail: fmt.Sprintf("%s is not a valid Git worktree: %v", canonical, gitErr)})
			continue
		}
		if root != canonical {
			add(doctorCheck{Name: "worktree", Status: "fail", Detail: fmt.Sprintf("%s is not the Git worktree root (root is %s)", canonical, root)})
			continue
		}
		branch := deriveWorktreeBranch(canonical)
		if wt.Branch != "" && branch != wt.Branch {
			add(doctorCheck{Name: "worktree", Status: "warn", Detail: fmt.Sprintf("%s is on branch %q (registered as %q)", canonical, branch, wt.Branch)})
		} else {
			add(doctorCheck{Name: "worktree", Status: "ok", Detail: fmt.Sprintf("%s branch=%s", canonical, branch)})
		}
	}

	// 5. Hub reachability + device-token authentication (proves internal plane).
	hubCfg := *cfg
	if tokenText != "" {
		hubCfg.Token = tokenText
	}
	if wgKeyText != "" {
		hubCfg.WGPrivateKey = wgKeyText
	}
	checks = append(checks, doctorHubChecks(ctx, &hubCfg)...)

	// 6. Sandbox / platform posture.
	checks = append(checks, doctorSandboxChecks(cfg)...)

	// 7. Restore quarantine state (fail closed; never instruct deletion).
	inspection := worktreerestore.InspectState(filepath.Join(cfg.StateDir, "restore-state"))
	if inspection.HasBlocking() {
		add(doctorCheck{Name: "restore_state", Status: "fail", Detail: inspection.ActionableSummary()})
	} else {
		add(doctorCheck{Name: "restore_state", Status: "ok", Detail: fmt.Sprintf("%s clean", filepath.Join(cfg.StateDir, "restore-state"))})
	}

	// 8. systemd service state for system configs (Linux only), or daemon socket probe.
	sysChecks := doctorSystemdChecks(cfg.ConfigPath)
	checks = append(checks, sysChecks...)
	if len(sysChecks) == 0 && cfg.Daemon && strings.TrimSpace(cfg.SocketPath) != "" {
		if _, sockErr := os.Stat(cfg.SocketPath); sockErr != nil && runtime.GOOS != "windows" {
			add(doctorCheck{Name: "daemon_socket", Status: "warn", Detail: fmt.Sprintf("daemon socket %s not found (daemon may not be running; start with: agent-node --config %s)", cfg.SocketPath, cfg.ConfigPath)})
		} else if tokenBytes, tokErr := os.ReadFile(cfg.TokenPath); tokErr == nil && strings.TrimSpace(string(tokenBytes)) != "" {
			probeClient := newLocalHTTPClient(cfg.SocketPath, 2*time.Second)
			if probeReq, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, "http://agent-node/v1/status", nil); reqErr == nil {
				probeReq.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tokenBytes)))
				if probeResp, doErr := probeClient.Do(probeReq); doErr != nil {
					add(doctorCheck{Name: "daemon_socket", Status: "warn", Detail: fmt.Sprintf("local daemon unreachable at %s: %v", cfg.SocketPath, doErr)})
				} else {
					_ = probeResp.Body.Close()
					add(doctorCheck{Name: "daemon_socket", Status: "ok", Detail: fmt.Sprintf("local daemon reachable at %s", cfg.SocketPath)})
				}
			}
		}
	}

	ok := true
	warns := 0
	for _, check := range checks {
		switch check.Status {
		case "fail":
			ok = false
		case "warn":
			warns++
		}
	}
	if jsonOut {
		payload := struct {
			OK     bool          `json:"ok"`
			Warns  int           `json:"warns,omitempty"`
			Checks []doctorCheck `json:"checks"`
		}{OK: ok, Warns: warns, Checks: checks}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(payload); err != nil {
			return err
		}
	} else {
		for _, check := range checks {
			label := "OK"
			switch check.Status {
			case "warn":
				label = "WARN"
			case "fail":
				label = "FAIL"
			}
			fmt.Fprintf(stdout, "[%s] %s: %s\n", label, check.Name, check.Detail)
		}
		if !ok {
			fmt.Fprintln(stdout, "doctor: one or more actionable checks failed")
		} else if warns > 0 {
			fmt.Fprintf(stdout, "doctor: passed with %d warning(s)\n", warns)
		} else {
			fmt.Fprintln(stdout, "doctor: all checks passed")
		}
	}
	if !ok {
		return errDoctorFailed
	}
	return nil
}
