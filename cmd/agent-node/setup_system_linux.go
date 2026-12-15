//go:build linux

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func prepareSystemContext(opts *setupOptions) (*systemContext, error) {
	root := strings.TrimSpace(opts.SystemRoot)
	if root != "" {
		abs, err := filepath.Abs(root)
		if err != nil {
			return nil, fmt.Errorf("invalid --system-root: %w", err)
		}
		root = filepath.Clean(abs)
		if root == string(filepath.Separator) {
			root = ""
		}
	}
	isRoot := os.Geteuid() == 0
	if root == "" && !isRoot {
		return nil, errors.New("--system requires root (run with sudo) to install files, ownership and a systemd unit")
	}
	sudoUser := strings.TrimSpace(os.Getenv("SUDO_USER"))
	serviceUsername := ""
	dedicated := false
	allowCreate := false
	switch {
	case sudoUser != "" && sudoUser != "root":
		serviceUsername = sudoUser
	case isRoot && root == "":
		serviceUsername = defaultSystemUser
		dedicated = true
		allowCreate = true
	default:
		// Test-only --system-root without SUDO_USER (or root without sudo):
		// plan with the dedicated account but never mutate the host account DB
		// unless this is a real root install.
		serviceUsername = defaultSystemUser
		dedicated = true
	}
	svcUser, err := lookupSystemServiceUser(serviceUsername, dedicated, allowCreate, root != "" && !isRoot)
	if err != nil {
		return nil, err
	}
	return &systemContext{
		Root:        root,
		ServiceName: defaultSystemService,
		UnitPath:    defaultSystemUnitPath,
		BinaryPath:  defaultSystemBinaryPath,
		ServiceUser: svcUser,
	}, nil
}

func lookupSystemServiceUser(username string, dedicated, allowCreate, allowSynthetic bool) (systemServiceUser, error) {
	u, err := user.Lookup(username)
	if err != nil && dedicated && allowCreate {
		if createErr := createDedicatedServiceAccount(); createErr != nil {
			return systemServiceUser{}, createErr
		}
		u, err = user.Lookup(username)
	}
	if err != nil {
		if allowSynthetic {
			return systemServiceUser{Username: username, Group: username, UID: -1, GID: -1, Dedicated: dedicated}, nil
		}
		return systemServiceUser{}, fmt.Errorf("look up service user %q: %w", username, err)
	}
	groupName := username
	if u.Gid != "" {
		if g, gerr := user.LookupGroupId(u.Gid); gerr == nil && strings.TrimSpace(g.Name) != "" {
			groupName = g.Name
		}
	}
	uid, uerr := strconv.Atoi(u.Uid)
	gid, gerr := strconv.Atoi(u.Gid)
	if uerr != nil || gerr != nil {
		uid, gid = -1, -1
	}
	return systemServiceUser{
		Username:  u.Username,
		Group:     groupName,
		UID:       uid,
		GID:       gid,
		Dedicated: dedicated,
	}, nil
}

func createDedicatedServiceAccount() error {
	if _, err := user.Lookup(defaultSystemUser); err == nil {
		return nil
	}
	if _, err := user.LookupGroup(defaultSystemUser); err != nil {
		cmd := exec.Command("groupadd", "--system", defaultSystemUser)
		if out, err := cmd.CombinedOutput(); err != nil {
			// A concurrent install may have created it.
			if _, lookupErr := user.LookupGroup(defaultSystemUser); lookupErr != nil {
				return fmt.Errorf("create group %s: %v: %s", defaultSystemUser, err, strings.TrimSpace(string(out)))
			}
		}
	}
	cmd := exec.Command("useradd", "--system", "--gid", defaultSystemUser,
		"--home-dir", defaultSystemStateDir, "--no-create-home",
		"--shell", "/usr/sbin/nologin", defaultSystemUser)
	if out, err := cmd.CombinedOutput(); err != nil {
		if _, lookupErr := user.Lookup(defaultSystemUser); lookupErr == nil {
			return nil
		}
		return fmt.Errorf("create service user %s: %v: %s", defaultSystemUser, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (sc *systemContext) physical(logical string) string {
	logical = filepath.Clean(logical)
	if sc.Root == "" {
		return logical
	}
	if !filepath.IsAbs(logical) {
		return filepath.Join(sc.Root, logical)
	}
	return filepath.Join(sc.Root, strings.TrimPrefix(logical, string(filepath.Separator)))
}

func (sc *systemContext) chown(path string) error {
	if sc == nil || sc.ServiceUser.UID < 0 || sc.ServiceUser.GID < 0 || os.Geteuid() != 0 {
		return nil
	}
	return os.Chown(path, sc.ServiceUser.UID, sc.ServiceUser.GID)
}

func (sc *systemContext) chownRoot(path string) error {
	if sc == nil || os.Geteuid() != 0 {
		return nil
	}
	return os.Chown(path, 0, 0)
}

func (sc *systemContext) ensureSystemDirs(logicalConfigPath, logicalStateDir, logicalSocketPath string) error {
	configDir := filepath.Dir(filepath.Clean(logicalConfigPath))
	physicalConfigDir := sc.physical(configDir)
	if configDir == "/etc/agent-node" {
		if err := os.MkdirAll(physicalConfigDir, 0o750); err != nil {
			return fmt.Errorf("create config dir %s: %w", physicalConfigDir, err)
		}
		_ = os.Chmod(physicalConfigDir, 0o750)
		if os.Geteuid() == 0 && sc.ServiceUser.GID >= 0 {
			_ = os.Chown(physicalConfigDir, 0, sc.ServiceUser.GID)
		}
	} else {
		if err := os.MkdirAll(physicalConfigDir, 0o755); err != nil {
			return fmt.Errorf("create config dir %s: %w", physicalConfigDir, err)
		}
	}
	physicalStateDir := sc.physical(logicalStateDir)
	if err := os.MkdirAll(physicalStateDir, 0o700); err != nil {
		return fmt.Errorf("create state dir %s: %w", physicalStateDir, err)
	}
	_ = os.Chmod(physicalStateDir, 0o700)
	if err := sc.chown(physicalStateDir); err != nil {
		return fmt.Errorf("chown state dir: %w", err)
	}
	runtimeLogical := defaultSystemRuntimeDir
	if strings.TrimSpace(logicalSocketPath) != "" {
		runtimeLogical = filepath.Dir(filepath.Clean(logicalSocketPath))
	}
	physicalRuntimeDir := sc.physical(runtimeLogical)
	if err := os.MkdirAll(physicalRuntimeDir, 0o700); err != nil {
		return fmt.Errorf("create runtime dir %s: %w", physicalRuntimeDir, err)
	}
	_ = os.Chmod(physicalRuntimeDir, 0o700)
	if err := sc.chown(physicalRuntimeDir); err != nil {
		return fmt.Errorf("chown runtime dir: %w", err)
	}
	return nil
}

func copySystemBinary(sc *systemContext, destLogical string) error {
	source, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate current agent-node binary: %w", err)
	}
	if resolved, rerr := filepath.EvalSymlinks(source); rerr == nil {
		source = resolved
	}
	destPhysical := sc.physical(destLogical)
	if sc.Root == "" {
		destResolved := destPhysical
		if resolved, rerr := filepath.EvalSymlinks(destPhysical); rerr == nil {
			destResolved = resolved
		}
		if source == destResolved {
			return nil
		}
		if srcInfo, serr := os.Stat(source); serr == nil {
			if dstInfo, derr := os.Stat(destPhysical); derr == nil && os.SameFile(srcInfo, dstInfo) {
				return nil
			}
		}
	}
	data, err := os.ReadFile(source)
	if err != nil {
		return fmt.Errorf("read current agent-node binary: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(destPhysical), 0o755); err != nil {
		return fmt.Errorf("create binary dir: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(destPhysical), ".agent-node.bin-*")
	if err != nil {
		return fmt.Errorf("create temp binary: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(0o755); err != nil {
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := sc.chownRoot(tmpName); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("chown binary: %w", err)
	}
	if err := os.Rename(tmpName, destPhysical); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("install binary %s: %w", destPhysical, err)
	}
	_ = os.Chmod(destPhysical, 0o755)
	return nil
}

func writeSystemFileAtomic(sc *systemContext, path string, data []byte, mode os.FileMode, owner func(string) error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(mode); err != nil {
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if owner != nil {
		if err := owner(tmpName); err != nil {
			_ = os.Remove(tmpName)
			return err
		}
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return os.Chmod(path, mode)
}

func runSystemctl(args ...string) (string, error) {
	cmd := exec.Command("systemctl", args...)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func (sc *systemContext) installService(req systemFinalizeRequest) ([]string, error) {
	var notes []string
	if err := copySystemBinary(sc, sc.BinaryPath); err != nil {
		return nil, err
	}
	stateDir := strings.TrimSpace(req.StateDirLogical)
	if stateDir == "" {
		stateDir = defaultSystemStateDir
	}
	runtimeDir := defaultSystemRuntimeDir
	if strings.TrimSpace(req.SocketPathLogical) != "" {
		runtimeDir = filepath.Dir(filepath.Clean(req.SocketPathLogical))
	}
	unit := renderSystemdUnit(systemdUnitParams{
		ServiceName:   sc.ServiceName,
		User:          sc.ServiceUser.Username,
		Group:         sc.ServiceUser.Group,
		BinaryPath:    sc.BinaryPath,
		ConfigPath:    req.ConfigPathLogical,
		StateDir:      stateDir,
		RuntimeDir:    runtimeDir,
		WorktreePaths: req.WorktreePaths,
	})
	unitPhysical := sc.physical(sc.UnitPath)
	if existing, err := os.ReadFile(unitPhysical); err == nil {
		if string(existing) != unit {
			backup := unitPhysical + ".bak"
			if berr := os.WriteFile(backup, existing, 0o644); berr != nil {
				return nil, fmt.Errorf("backup existing unit %s: %w", unitPhysical, berr)
			}
			notes = append(notes, fmt.Sprintf("backed up previous systemd unit to %s", backup))
		}
	}
	if err := writeSystemFileAtomic(sc, unitPhysical, []byte(unit), 0o644, sc.chownRoot); err != nil {
		return nil, fmt.Errorf("write systemd unit %s: %w", unitPhysical, err)
	}
	notes = append(notes, fmt.Sprintf("installed systemd unit %s (User=%s, Group=%s)", unitPhysical, sc.ServiceUser.Username, sc.ServiceUser.Group))
	if sc.ServiceUser.Dedicated {
		notes = append(notes, fmt.Sprintf("service runs as dedicated account %s; ensure registered worktree paths are readable/writable by %s (for example: sudo chown -R %s:%s <worktree>)", sc.ServiceUser.Username, sc.ServiceUser.Username, sc.ServiceUser.Username, sc.ServiceUser.Group))
		for _, wt := range req.WorktreePaths {
			notes = append(notes, fmt.Sprintf("  worktree permission check: %s", wt))
		}
	} else {
		notes = append(notes, fmt.Sprintf("service runs as invoking user %s", sc.ServiceUser.Username))
	}
	if sc.Root != "" {
		notes = append(notes, "skipped systemctl actions (--system-root test root)")
		return notes, nil
	}
	if out, err := runSystemctl("daemon-reload"); err != nil {
		return notes, fmt.Errorf("systemctl daemon-reload: %v: %s", err, out)
	}
	if out, err := runSystemctl("enable", sc.ServiceName+".service"); err != nil {
		return notes, fmt.Errorf("systemctl enable %s.service: %v: %s", sc.ServiceName, err, out)
	}
	if req.NoRun {
		notes = append(notes, "service installed and enabled but NOT started (--no-run)")
		return notes, nil
	}
	if out, err := runSystemctl("restart", sc.ServiceName+".service"); err != nil {
		return notes, fmt.Errorf("systemctl restart %s.service: %v: %s", sc.ServiceName, err, out)
	}
	var lastActiveErr error
	for i := 0; i < 10; i++ {
		if _, err := runSystemctl("is-active", "--quiet", sc.ServiceName+".service"); err == nil {
			notes = append(notes, fmt.Sprintf("service %s.service is active", sc.ServiceName))
			return notes, nil
		} else {
			lastActiveErr = err
		}
		if i < 9 {
			time.Sleep(500 * time.Millisecond)
		}
	}
	return notes, fmt.Errorf("service %s.service did not become active: %v; inspect with journalctl -u %s -n 50 --no-pager", sc.ServiceName, lastActiveErr, sc.ServiceName)
}
