package app

import (
	"bytes"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
	"github.com/devcxl/agent-mesh/internal/nodelocal"
)

// SetupLocalNode enrolls the local machine as a node using an admin-minted
// one-time enrollment token and writes the user node.json configuration without
// starting a competing daemon when systemd already owns /etc/agent-node/node.json.
func (a *App) SetupLocalNode(fallbackBin string) error {
	a.mu.Lock()
	if a.state.Node.SetupBusy {
		a.mu.Unlock()
		return nil
	}
	if a.state.Node.ConfigSource == nodelocal.ConfigSourceSystem {
		a.mu.Unlock()
		return errors.New(i18n.T("settings.node.setupSystemReadOnly"))
	}
	hubURL := strings.TrimSpace(a.state.HubURL)
	workspaceID := strings.TrimSpace(a.state.CurrentWorkspace)
	systemAdmin := a.state.SystemAdmin()
	wsAdmin := a.state.AdminWorkspaceAdmin()
	binPath := strings.TrimSpace(a.nodeLaunch.Path)
	if binPath == "" {
		binPath = strings.TrimSpace(fallbackBin)
	}
	admin := a.admin
	mode := a.nodeLaunch.Mode
	autostart := a.nodeLaunch.Enabled
	a.mu.Unlock()

	switch {
	case hubURL == "":
		return errors.New(i18n.T("settings.node.setupNeedsHub"))
	case workspaceID == "" || (!systemAdmin && !wsAdmin) || admin == nil:
		return errors.New(i18n.T("settings.node.setupNeedsAdmin"))
	case binPath == "":
		return errors.New(i18n.T("settings.node.binNotFound"))
	case !filepath.IsAbs(binPath):
		return fmt.Errorf("agent-desktop: agent-node binary path must be absolute, got %q", binPath)
	}

	a.update(func(s *State) {
		s.Node.SetupBusy = true
		s.Node.SetupErr = ""
		s.Node.SetupNotice = ""
	})

	go func() {
		ctx, cancel := a.actionContext(60 * time.Second)
		defer cancel()

		token, err := admin.CreateEnrollmentToken(ctx, hubclient.EnrollmentTokenInput{
			ACLRole:        "owner",
			WorkspaceIDs:   []string{workspaceID},
			Note:           "desktop-local-node",
			TTLSeconds:     900,
			IdempotencyKey: newIdempotencyKey(),
		})
		if err != nil {
			a.update(func(s *State) {
				s.Node.SetupBusy = false
				s.Node.SetupErr = i18n.T("settings.node.setupFailed", hubclient.DescribeError(err))
			})
			return
		}
		if strings.TrimSpace(token.Plaintext) == "" {
			a.update(func(s *State) {
				s.Node.SetupBusy = false
				s.Node.SetupErr = i18n.T("settings.node.setupFailed", "empty enrollment token")
			})
			return
		}

		args := []string{
			"setup",
			"--hub", hubURL,
			"--workspace", workspaceID,
			"--enroll-token", token.Plaintext,
			"--no-worktree",
			"--no-run",
		}
		var out bytes.Buffer
		cmd := exec.CommandContext(ctx, binPath, args...)
		cmd.Stdout = &out
		cmd.Stderr = &out
		if err := cmd.Run(); err != nil {
			msg := strings.TrimSpace(out.String())
			if msg == "" {
				msg = err.Error()
			}
			a.update(func(s *State) {
				s.Node.SetupBusy = false
				s.Node.SetupErr = i18n.T("settings.node.setupFailed", msg)
			})
			return
		}

		summary, found, _ := nodelocal.DiscoverNodeConfig("")
		a.mu.Lock()
		if a.nodeLaunch.Path == "" {
			a.nodeLaunch.Path = binPath
		}
		if found && summary.Source != nodelocal.ConfigSourceSystem {
			a.nodeLaunch.ConfigPath = summary.Path
		}
		a.mu.Unlock()

		_ = a.ensureNodeEndpoint(mode)
		a.update(func(s *State) {
			s.Node.SetupBusy = false
			s.Node.SetupErr = ""
			s.Node.SetupNotice = i18n.T("settings.node.setupDone")
			if found {
				s.Node.ConfigPath = summary.Path
				s.Node.ConfigSource = summary.Source
			}
		})
		if autostart {
			a.RestartNode()
		}
	}()
	return nil
}
