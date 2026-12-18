package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// NodeSettingsVersion is the persisted node-settings file format version.
	NodeSettingsVersion = 1
	// DefaultNodeMaxSessions is the daemon worker cap used when none is set.
	DefaultNodeMaxSessions = 4
	// MaxNodeSessions is the upper bound accepted by agent-node --max-sessions.
	MaxNodeSessions = 64

	// RestartReasonExternal marks persisted settings that differ from an
	// externally started node which the desktop refuses to stop.
	RestartReasonExternal = "external"
	// RestartReasonApplyFailed marks a settings change that could not be
	// applied to the managed child (for example a failed live restart).
	RestartReasonApplyFailed = "apply-failed"
)

// NodeSettings is the durable, user-editable local agent-node intent stored
// in the desktop settings file. It contains no secrets.
type NodeSettings struct {
	Autostart   bool   `json:"autostart"`
	Mode        string `json:"mode"`
	MaxSessions int    `json:"max_sessions"`
}

// NodeSettingsFromLaunch derives the initial settings from a launch config.
func NodeSettingsFromLaunch(c NodeLaunchConfig) NodeSettings {
	return NodeSettings{
		Autostart:   c.Enabled,
		Mode:        c.Mode,
		MaxSessions: c.MaxSessions,
	}
}

// NormalizeNodeSettings maps empty/legacy values to the defaults used by the
// desktop UI. Validation still rejects unknown modes on explicit writes.
func NormalizeNodeSettings(s NodeSettings) NodeSettings {
	if s.Mode != NodeModeSingle {
		s.Mode = NodeModeDaemon
	}
	if s.MaxSessions < 1 || s.MaxSessions > MaxNodeSessions {
		s.MaxSessions = DefaultNodeMaxSessions
	}
	return s
}

// ValidateNodeSettings checks the persisted/file-safe fields.
func ValidateNodeSettings(s NodeSettings) error {
	switch s.Mode {
	case NodeModeSingle, NodeModeDaemon:
	default:
		return fmt.Errorf("app: unsupported node mode %q", s.Mode)
	}
	if s.MaxSessions < 1 || s.MaxSessions > MaxNodeSessions {
		return fmt.Errorf("app: max sessions must be between 1 and %d", MaxNodeSessions)
	}
	return nil
}

type nodeSettingsDisk struct {
	Version     int    `json:"version"`
	Autostart   bool   `json:"autostart"`
	Mode        string `json:"mode"`
	MaxSessions int    `json:"max_sessions"`
}

type nodeSettingsRead struct {
	Version     int     `json:"version"`
	Autostart   *bool   `json:"autostart"`
	Mode        *string `json:"mode"`
	MaxSessions *int    `json:"max_sessions"`
}

// ReadNodeSettingsFile reads a persisted node settings file. A missing file is
// reported as found=false with no error.
func ReadNodeSettingsFile(path string) (NodeSettings, bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return NodeSettings{}, false, nil
	}
	if err != nil {
		return NodeSettings{}, false, fmt.Errorf("app: read node settings: %w", err)
	}
	var raw nodeSettingsRead
	if err := json.Unmarshal(data, &raw); err != nil {
		return NodeSettings{}, false, fmt.Errorf("app: parse node settings: %w", err)
	}
	if raw.Version > NodeSettingsVersion {
		return NodeSettings{}, false, fmt.Errorf("app: node settings version %d is newer than supported %d", raw.Version, NodeSettingsVersion)
	}
	s := NodeSettings{Mode: NodeModeDaemon, MaxSessions: DefaultNodeMaxSessions}
	if raw.Autostart != nil {
		s.Autostart = *raw.Autostart
	}
	if raw.Mode != nil {
		s.Mode = strings.TrimSpace(*raw.Mode)
	}
	if raw.MaxSessions != nil {
		s.MaxSessions = *raw.MaxSessions
	}
	if err := ValidateNodeSettings(s); err != nil {
		return NodeSettings{}, false, err
	}
	return s, true, nil
}

// WriteNodeSettingsFile atomically persists settings with mode 0600.
func WriteNodeSettingsFile(path string, settings NodeSettings) error {
	if err := ValidateNodeSettings(settings); err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("app: create node settings dir: %w", err)
	}
	raw, err := json.MarshalIndent(nodeSettingsDisk{
		Version:     NodeSettingsVersion,
		Autostart:   settings.Autostart,
		Mode:        settings.Mode,
		MaxSessions: settings.MaxSessions,
	}, "", "  ")
	if err != nil {
		return fmt.Errorf("app: encode node settings: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o600); err != nil {
		return fmt.Errorf("app: write node settings: %w", err)
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("app: chmod node settings: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("app: replace node settings: %w", err)
	}
	return nil
}

// SetNodeSettings validates, persists (through Options.SaveNodeSettings), and
// applies the requested local-node policy. Managed children are restarted
// live; an externally started node is never stopped, and the state surfaces an
// explicit restart-required banner instead.
func (a *App) SetNodeSettings(settings NodeSettings) error {
	a.nodeSettingsMu.Lock()
	defer a.nodeSettingsMu.Unlock()

	if err := ValidateNodeSettings(settings); err != nil {
		return err
	}
	a.mu.Lock()
	launch := a.nodeLaunch
	save := a.saveNodeSettings
	if settings == a.nodeDesired {
		a.mu.Unlock()
		return nil
	}
	a.mu.Unlock()

	if err := validateNodeSettingsAgainst(settings, launch); err != nil {
		return err
	}
	if save != nil {
		if err := save(settings); err != nil {
			return err
		}
	}

	a.mu.Lock()
	prevLaunch := a.nodeLaunch
	argsChanged := nodeLaunchArgsDiffer(prevLaunch, nodeLaunchWithSettings(prevLaunch, settings))
	a.nodeDesired = settings
	a.nodeLaunch.Enabled = settings.Autostart
	a.nodeLaunch.Mode = settings.Mode
	a.nodeLaunch.MaxSessions = settings.MaxSessions
	proc := a.nodeRun.proc
	if proc != nil && nodeLaunchArgsDiffer(a.nodeRun.launch, a.nodeLaunch) {
		a.nodeRun.restartFailed = false
		a.nodeRun.restartPending = true
	}
	if proc == nil && !a.nodeRun.authFailed {
		clearRetry := argsChanged || settings.Autostart
		if clearRetry && (a.nodeRun.phase == supervisorBackoff || a.nodeRun.phase == supervisorGaveUp) {
			a.nodeRun.attempts = 0
			a.nodeRun.gaveUp = false
			a.nodeRun.nextRetry = time.Time{}
			a.nodeRun.phase = ""
			a.nodeRun.lastError = ""
		}
		if !settings.Autostart && (a.nodeRun.phase == supervisorBackoff || a.nodeRun.phase == supervisorExited) {
			a.nodeRun.nextRetry = time.Time{}
			a.nodeRun.phase = ""
			a.nodeRun.lastError = ""
		}
	}
	a.mu.Unlock()

	a.publishNodePolicy()
	a.signalNodeWake()
	return nil
}

func nodeLaunchWithSettings(launch NodeLaunchConfig, settings NodeSettings) NodeLaunchConfig {
	launch.Enabled = settings.Autostart
	launch.Mode = settings.Mode
	launch.MaxSessions = settings.MaxSessions
	return launch
}

func validateNodeSettingsAgainst(settings NodeSettings, launch NodeLaunchConfig) error {
	if err := ValidateNodeSettings(settings); err != nil {
		return err
	}
	if settings.Autostart {
		if strings.TrimSpace(launch.Path) == "" {
			return errors.New("app: an agent-node binary path is required to enable autostart")
		}
		if !filepath.IsAbs(launch.Path) {
			return fmt.Errorf("app: agent-node binary path must be absolute, got %q", launch.Path)
		}
	}
	if settings.Autostart && settings.Mode == NodeModeSingle && len(launch.Args) == 0 {
		return errors.New("app: single-session autostart requires --node-arg (--session-id/--worktree-id) or daemon mode")
	}
	if settings.Mode == NodeModeDaemon {
		if err := DaemonArgConflict(launch.Args); err != nil {
			return err
		}
	}
	return nil
}

func nodeLaunchArgsDiffer(a, b NodeLaunchConfig) bool {
	return a.Mode != b.Mode || a.MaxSessions != b.MaxSessions
}

// publishNodePolicy re-publishes the current node state after a settings
// change so the UI updates without waiting for the next health poll.
func (a *App) publishNodePolicy() {
	a.mu.Lock()
	next := a.state.Node
	a.mu.Unlock()
	a.applyNode(next)
}

func (a *App) signalNodeWake() {
	ch := a.nodeWakeCh
	if ch == nil {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

// decorateNodeLocked fills the configured/desired/restart-required fields
// from the current app policy. Callers must hold a.mu.
func (a *App) decorateNodeLocked(next *NodeState) {
	next.AutostartEnabled = a.nodeLaunch.Enabled
	next.DaemonConfigured = a.nodeLaunch.Mode == NodeModeDaemon
	next.ConfiguredMode = a.nodeLaunch.Mode
	next.ConfiguredMaxSessions = daemonMaxFor(a.nodeLaunch)
	next.DesiredAutostart = a.nodeDesired.Autostart
	next.DesiredMode = a.nodeDesired.Mode
	next.DesiredMaxSessions = a.nodeDesired.MaxSessions
	next.RestartRequired = false
	next.RestartReason = ""

	if next.Reachable && !next.Supervised {
		// An externally started node is observed, never stopped. Settings that
		// disagree with it stay pending until the node exits or the desktop
		// restarts.
		if !nodeSettingsMatchNode(a.nodeDesired, *next) {
			next.RestartRequired = true
			next.RestartReason = RestartReasonExternal
		}
		return
	}
	if a.nodeRun.proc != nil && !a.nodeRun.restarting && !a.nodeRun.stopping && !a.nodeRun.restartPending &&
		nodeLaunchArgsDiffer(a.nodeRun.launch, a.nodeLaunch) {
		next.RestartRequired = true
		next.RestartReason = RestartReasonApplyFailed
		return
	}
	if next.Reachable && next.Supervised && !a.nodeRun.restarting && !a.nodeRun.stopping &&
		a.nodeRun.phase != supervisorRestarting && a.nodeRun.phase != supervisorStarting &&
		!nodeSettingsMatchNode(a.nodeDesired, *next) {
		next.RestartRequired = true
		next.RestartReason = RestartReasonApplyFailed
	}
}

func nodeSettingsMatchNode(settings NodeSettings, node NodeState) bool {
	if !node.Reachable {
		return true
	}
	actualDaemon := node.Daemon
	actualMax := 0
	if actualDaemon {
		actualMax = node.MaxSessions
	}
	wantDaemon := settings.Mode == NodeModeDaemon
	if actualDaemon != wantDaemon {
		return false
	}
	if !wantDaemon {
		return true
	}
	return actualMax == settings.MaxSessions
}
