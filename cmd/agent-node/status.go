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
	"strings"
	"time"
)

// loadEffectiveLocalConfig builds the effective runtime config for local
// commands (status/doctor) using the same flag/env/config/default precedence
// and derived path logic as LoadConfig, without requiring device secrets to be
// readable.
func loadEffectiveLocalConfig(configPath string, apply func(*Config)) (*Config, bool, error) {
	resolved, err := resolveNodeConfigPath(configPath)
	if err != nil {
		return nil, false, err
	}
	cfg := defaultConfig()
	cfg.ConfigPath = resolved
	fileCfg, found, err := loadNodeConfigFile(resolved)
	if err != nil {
		return nil, false, err
	}
	cfg.ConfigFileFound = found
	if found {
		applyNodeConfigFile(cfg, fileCfg, filepath.Dir(resolved))
	}
	_, _ = applyEnvOverrides(cfg)
	if apply != nil {
		apply(cfg)
	}
	if err := applyDerivedConfig(cfg, io.Discard); err != nil {
		return nil, found, err
	}
	return cfg, found, nil
}

func statusMode(cfg *Config, status map[string]any) string {
	if cfg.Daemon || mapInt(status, "max_sessions") > 0 {
		return "daemon"
	}
	if cfg.Follow {
		return "follow"
	}
	return "single-session"
}

func mapString(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func mapInt(m map[string]any, key string) int {
	if m == nil {
		return 0
	}
	switch v := m[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case json.Number:
		i, _ := v.Int64()
		return int(i)
	}
	return 0
}

type statusReport struct {
	ConfigPath     string         `json:"config_path"`
	Mode           string         `json:"mode"`
	HubURL         string         `json:"hub_url,omitempty"`
	Socket         string         `json:"socket"`
	State          string         `json:"state,omitempty"`
	NodeID         string         `json:"node_id,omitempty"`
	Version        string         `json:"version,omitempty"`
	MaxSessions    int            `json:"max_sessions,omitempty"`
	ActiveSessions int            `json:"active_sessions,omitempty"`
	Sessions       []any          `json:"sessions,omitempty"`
	LastError      string         `json:"last_error,omitempty"`
	Status         map[string]any `json:"status"`
}

func runStatus(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("agent-node status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: agent-node status [--config PATH] [--socket PATH] [--json]")
		fmt.Fprintln(stderr, "Reads config/token/socket and calls the local /v1/status endpoint (no secrets printed).")
		fs.PrintDefaults()
	}
	var (
		configPath string
		jsonOut    bool
		socketFlag string
		stateFlag  string
	)
	fs.StringVar(&configPath, "config", "", "Path to node config JSON (default $XDG_CONFIG_HOME/agent-mesh/node.json)")
	fs.BoolVar(&jsonOut, "json", false, "Output JSON")
	fs.StringVar(&socketFlag, "socket", "", "Override local socket/pipe path")
	fs.StringVar(&stateFlag, "state-dir", "", "Override state dir (for daemon-scoped local token path)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	cfg, found, err := loadEffectiveLocalConfig(configPath, func(c *Config) {
		if socketFlag != "" {
			c.SocketPath = socketFlag
		}
		if stateFlag != "" {
			c.StateDir = stateFlag
		}
	})
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("config file not found: %s (run: agent-node setup --hub <URL>)", cfg.ConfigPath)
	}
	if strings.TrimSpace(cfg.SocketPath) == "" {
		return errors.New("local service socket path is empty; set config.socket or --socket")
	}
	tokenBytes, err := os.ReadFile(cfg.TokenPath)
	if err != nil {
		return fmt.Errorf("read local service token %s: %w (is agent-node running? start it with: agent-node --config %s)", cfg.TokenPath, err, cfg.ConfigPath)
	}
	token := strings.TrimSpace(string(tokenBytes))
	if token == "" {
		return fmt.Errorf("local service token %s is empty", cfg.TokenPath)
	}
	client := newLocalHTTPClient(cfg.SocketPath, 5*time.Second)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://agent-node/v1/status", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("local node service is not reachable at %s: %w (is the daemon running? check: agent-node --config %s)", cfg.SocketPath, err, cfg.ConfigPath)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("local /v1/status returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var raw map[string]any
	dec := json.NewDecoder(resp.Body)
	dec.UseNumber()
	if err := dec.Decode(&raw); err != nil {
		return fmt.Errorf("decode local /v1/status: %w", err)
	}
	report := statusReport{
		ConfigPath:     cfg.ConfigPath,
		Mode:           statusMode(cfg, raw),
		HubURL:         cfg.HubURL,
		Socket:         cfg.SocketPath,
		State:          mapString(raw, "state"),
		NodeID:         mapString(raw, "node_id"),
		Version:        mapString(raw, "version"),
		MaxSessions:    mapInt(raw, "max_sessions"),
		ActiveSessions: mapInt(raw, "active_sessions"),
		LastError:      mapString(raw, "last_error"),
		Status:         raw,
	}
	if sessions, ok := raw["sessions"].([]any); ok {
		report.Sessions = sessions
	}
	if jsonOut {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(report)
	}
	renderStatusText(stdout, report)
	return nil
}

// renderStatusText formats the local status payload without ever printing
// secrets (device/local tokens stay in files only).
func renderStatusText(w io.Writer, report statusReport) {
	fmt.Fprintf(w, "Config:       %s\n", report.ConfigPath)
	fmt.Fprintf(w, "Mode:         %s\n", report.Mode)
	if report.HubURL != "" {
		fmt.Fprintf(w, "Hub:          %s\n", report.HubURL)
	}
	fmt.Fprintf(w, "Socket:       %s\n", report.Socket)
	s := report.Status
	state := report.State
	if state == "" {
		state = mapString(s, "state")
	}
	fmt.Fprintf(w, "State:        %s\n", state)
	if nodeID := firstNonEmpty(report.NodeID, mapString(s, "node_id")); nodeID != "" {
		fmt.Fprintf(w, "Node ID:      %s\n", nodeID)
	}
	if version := firstNonEmpty(report.Version, mapString(s, "version")); version != "" {
		fmt.Fprintf(w, "Version:      %s\n", version)
	}
	maxSessions := report.MaxSessions
	if maxSessions == 0 {
		maxSessions = mapInt(s, "max_sessions")
	}
	if maxSessions > 0 {
		active := report.ActiveSessions
		if active == 0 && s["active_sessions"] != nil {
			active = mapInt(s, "active_sessions")
		}
		fmt.Fprintf(w, "Sessions:     %d active / max %d\n", active, maxSessions)
	}
	if uptime := mapInt(s, "uptime_seconds"); uptime > 0 {
		fmt.Fprintf(w, "Uptime:       %s\n", (time.Duration(uptime) * time.Second).String())
	}
	if wg := mapString(s, "wg_handshake_at"); wg != "" {
		fmt.Fprintf(w, "WG handshake: %s\n", wg)
	}
	if lastErr := firstNonEmpty(report.LastError, mapString(s, "last_error")); lastErr != "" {
		fmt.Fprintf(w, "Last error:   %s\n", lastErr)
	}
	rawSessions := report.Sessions
	if len(rawSessions) == 0 {
		rawSessions, _ = s["sessions"].([]any)
	}
	if len(rawSessions) > 0 {
		fmt.Fprintln(w, "Sessions:")
		for _, raw := range rawSessions {
			entry, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			line := fmt.Sprintf("  - session=%s kind=%s state=%s", mapString(entry, "session_id"), mapString(entry, "kind"), mapString(entry, "state"))
			if wt := mapString(entry, "worktree_id"); wt != "" {
				line += " worktree=" + wt
			}
			if lastErr := mapString(entry, "last_error"); lastErr != "" {
				line += " error=" + lastErr
			}
			fmt.Fprintln(w, line)
		}
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
