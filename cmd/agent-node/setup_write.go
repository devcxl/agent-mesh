package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

func setupStrPtr(v string) *string { return &v }
func setupBoolPtr(v bool) *bool    { return &v }
func setupIntPtr(v int) *int       { return &v }
func setupInt32Ptr(v int32) *int32 { return &v }

func mergeWorktrees(existing []ConfigWorktree, fresh []ConfigWorktree) []ConfigWorktree {
	order := make([]string, 0, len(existing)+len(fresh))
	byPath := make(map[string]ConfigWorktree, len(existing)+len(fresh))
	add := func(wt ConfigWorktree) {
		if wt.Path == "" {
			return
		}
		if _, ok := byPath[wt.Path]; !ok {
			order = append(order, wt.Path)
		}
		byPath[wt.Path] = wt
	}
	for _, wt := range existing {
		add(wt)
	}
	for _, wt := range fresh {
		add(wt)
	}
	out := make([]ConfigWorktree, 0, len(order))
	for _, path := range order {
		out = append(out, byPath[path])
	}
	return out
}

// buildSetupConfig merges setup-owned fields onto any existing config so
// custom runtime options survive a re-run. Secrets are never copied.
func buildSetupConfig(
	existing *NodeConfigFile,
	opts *setupOptions,
	info hubURLInfo,
	plan connectivityPlan,
	deviceID, workspaceID string,
	logicalTokenPath, logicalKeyPath, logicalStateDir, logicalSocket, tokenExpiresAt string,
	worktrees []ConfigWorktree,
) *NodeConfigFile {
	out := &NodeConfigFile{}
	if existing != nil {
		copied := *existing
		out = &copied
	}
	out.HubURL = setupStrPtr(plan.HubURL)
	out.PublicHubURL = setupStrPtr(info.URL)
	out.TokenFile = setupStrPtr(logicalTokenPath)
	out.WorkspaceID = setupStrPtr(workspaceID)
	out.DeviceID = setupStrPtr(deviceID)
	out.Daemon = setupBoolPtr(true)
	if opts.MaxSessionsExplicit || out.MaxSessions == nil {
		out.MaxSessions = setupIntPtr(opts.MaxSessions)
	}
	out.StateDir = setupStrPtr(logicalStateDir)
	if logicalSocket != "" {
		out.Socket = setupStrPtr(logicalSocket)
	} else {
		out.Socket = nil
	}
	out.WGEnabled = setupBoolPtr(plan.WGEnabled)
	out.WGPrivateKeyFile = setupStrPtr(logicalKeyPath)
	if plan.WGEnabled {
		out.WGHubPublicKey = setupStrPtr(plan.WGHubPublicKey)
		out.WGHubEndpoint = setupStrPtr(plan.WGHubEndpoint)
		out.WGAssignedIP = setupStrPtr(plan.WGAssignedIP)
		out.WGMeshCIDR = setupStrPtr(plan.WGMeshCIDR)
		out.FallbackURL = setupStrPtr(plan.FallbackURL)
		if plan.FallbackPath != "" {
			out.FallbackPath = setupStrPtr(plan.FallbackPath)
		}
		out.FallbackAllowInsecureHTTP = setupBoolPtr(false)
	} else {
		out.WGHubPublicKey = nil
		out.WGHubEndpoint = nil
		out.WGAssignedIP = nil
		out.WGMeshCIDR = nil
		out.WGInterfaceName = nil
		out.FallbackURL = nil
		out.FallbackAllowInsecureHTTP = nil
	}
	if tokenExpiresAt != "" {
		out.TokenExpiresAt = setupStrPtr(tokenExpiresAt)
	} else {
		out.TokenExpiresAt = nil
	}
	if len(worktrees) > 0 {
		out.Worktrees = worktrees
	} else {
		out.Worktrees = nil
	}
	return out
}

type setupFileTargets struct {
	ConfigPath string
	TokenPath  string
	KeyPath    string
	StateDir   string
}

// writeSetupFiles stages the token, WireGuard key and config in their target
// directories, applies 0600/chown to the temp files, then renames token/key
// before the config. The config is written last so a failure never leaves a
// half-written config that points at missing credentials.
func writeSetupFiles(
	targets setupFileTargets,
	cfg *NodeConfigFile,
	sessionToken, wgPrivateKey string,
	chown func(path string) error,
) error {
	if cfg == nil {
		return errors.New("agent-node: nil config")
	}
	if targets.ConfigPath == "" || targets.TokenPath == "" || targets.KeyPath == "" {
		return errors.New("agent-node: setup file paths are required")
	}
	if err := os.MkdirAll(targets.StateDir, 0o700); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(targets.ConfigPath), 0o700); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	if chown == nil {
		// User-scope setup: keep the containing config and state directories
		// private (0700) even if they pre-existed with looser permissions.
		_ = os.Chmod(filepath.Dir(targets.ConfigPath), 0o700)
		_ = os.Chmod(targets.StateDir, 0o700)
	}
	cfgData, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	cfgData = append(cfgData, '\n')

	type staged struct {
		path    string
		tmpName string
	}
	files := []struct {
		path string
		data []byte
	}{
		{targets.TokenPath, []byte(sessionToken + "\n")},
		{targets.KeyPath, []byte(wgPrivateKey + "\n")},
		{targets.ConfigPath, cfgData},
	}
	stagedFiles := make([]staged, 0, len(files))
	cleanup := func() {
		for _, sf := range stagedFiles {
			_ = os.Remove(sf.tmpName)
		}
	}
	for _, f := range files {
		if err := os.MkdirAll(filepath.Dir(f.path), 0o700); err != nil {
			cleanup()
			return fmt.Errorf("create directory for %s: %w", f.path, err)
		}
		tmp, err := os.CreateTemp(filepath.Dir(f.path), "."+filepath.Base(f.path)+".setup-*")
		if err != nil {
			cleanup()
			return fmt.Errorf("create temp file for %s: %w", f.path, err)
		}
		tmpName := tmp.Name()
		stagedFiles = append(stagedFiles, staged{path: f.path, tmpName: tmpName})
		if err := tmp.Chmod(0o600); err != nil {
			_ = tmp.Close()
			cleanup()
			return fmt.Errorf("chmod %s: %w", f.path, err)
		}
		if _, err := tmp.Write(f.data); err != nil {
			_ = tmp.Close()
			cleanup()
			return fmt.Errorf("write %s: %w", f.path, err)
		}
		if err := tmp.Sync(); err != nil {
			_ = tmp.Close()
			cleanup()
			return fmt.Errorf("sync %s: %w", f.path, err)
		}
		if err := tmp.Close(); err != nil {
			cleanup()
			return fmt.Errorf("close %s: %w", f.path, err)
		}
		if chown != nil {
			if err := chown(tmpName); err != nil {
				cleanup()
				return fmt.Errorf("set ownership for %s: %w", f.path, err)
			}
		}
	}
	for i, sf := range stagedFiles {
		if err := os.Rename(sf.tmpName, sf.path); err != nil {
			for _, rest := range stagedFiles[i:] {
				_ = os.Remove(rest.tmpName)
			}
			return fmt.Errorf("replace %s: %w", sf.path, err)
		}
		// Renamed entry keeps the staged 0600 mode; reassert for filesystems
		// that ignore chmod on temp creation.
		if err := os.Chmod(sf.path, 0o600); err != nil {
			return fmt.Errorf("chmod %s: %w", sf.path, err)
		}
	}
	return nil
}
