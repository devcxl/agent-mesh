package app

import (
	"context"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

// loadAccount hydrates the settings profile from GetMe. Failures are not
// fatal: the account section shows what it has and Settings can retry.
func (a *App) loadAccount(ctx context.Context) {
	a.mu.Lock()
	api := a.account
	a.mu.Unlock()
	if api == nil {
		return
	}
	profile, err := api.GetMe(ctx)
	if err != nil {
		a.logger.Warn("get profile failed", "err", err)
		return
	}
	a.setAccount(profile)
}

func (a *App) setAccount(profile hubclient.UserProfile) {
	a.update(func(s *State) {
		account := Account{
			ID:          profile.ID,
			Email:       profile.Email,
			DisplayName: profile.DisplayName,
			SystemRole:  profile.SystemRole,
		}
		for _, membership := range profile.Memberships {
			account.Memberships = append(account.Memberships, Membership{
				WorkspaceID: membership.WorkspaceID,
				Role:        membership.Role,
			})
		}
		s.Account = account
		if account.DisplayName != "" {
			s.UserName = account.DisplayName
		}
		s.Admin.Enabled = s.AdminAllowed()
		if !s.Admin.Enabled {
			clearAdminSecret(&s.Admin)
		}
	})
}

// RefreshAccountAsync reloads the profile without blocking the UI thread.
func (a *App) RefreshAccountAsync() {
	go func() {
		ctx, cancel := a.actionContext(20 * time.Second)
		defer cancel()
		a.loadAccount(ctx)
	}()
}

// RefreshPasskeysAsync loads the signed-in user's passkeys for Settings.
func (a *App) RefreshPasskeysAsync() {
	a.mu.Lock()
	api := a.passkeys
	offline := a.state.Offline
	a.mu.Unlock()
	if api == nil {
		a.update(func(s *State) {
			s.Passkeys.Loading = false
			s.Passkeys.Err = i18n.T("settings.passkeys.unavailable")
		})
		return
	}
	if offline {
		a.update(func(s *State) { s.Passkeys.Err = i18n.T("settings.passkeys.offline") })
		return
	}
	a.update(func(s *State) {
		s.Passkeys.Loading = true
		s.Passkeys.Err = ""
	})
	go func() {
		ctx, cancel := a.actionContext(20 * time.Second)
		defer cancel()
		items, err := api.ListPasskeys(ctx)
		if err != nil {
			a.update(func(s *State) {
				s.Passkeys.Loading = false
				s.Passkeys.Err = i18n.T("settings.passkeys.loadFailed", hubclient.DescribeError(err))
			})
			a.logger.Warn("list passkeys failed", "err", err)
			return
		}
		a.update(func(s *State) {
			s.Passkeys.Loading = false
			s.Passkeys.Err = ""
			s.Passkeys.Items = passkeysFromHub(items)
			s.Passkeys.LoadedAt = a.now()
		})
	}()
}

// DeletePasskeyAsync removes one passkey and reloads the list.
func (a *App) DeletePasskeyAsync(passkeyID string) {
	a.mu.Lock()
	api := a.passkeys
	a.mu.Unlock()
	if api == nil || passkeyID == "" {
		return
	}
	key := newIdempotencyKey()
	go func() {
		ctx, cancel := a.actionContext(20 * time.Second)
		defer cancel()
		if err := api.DeletePasskey(ctx, passkeyID, key); err != nil {
			a.update(func(s *State) {
				s.Passkeys.Err = i18n.T("settings.passkeys.deleteFailed", hubclient.DescribeError(err))
			})
			a.logger.Warn("delete passkey failed", "passkey", passkeyID, "err", err)
			return
		}
		a.update(func(s *State) {
			s.Passkeys.Err = ""
			s.Passkeys.Items = removePasskey(s.Passkeys.Items, passkeyID)
		})
	}()
}

func passkeysFromHub(items []hubclient.Passkey) []Passkey {
	out := make([]Passkey, 0, len(items))
	for _, item := range items {
		out = append(out, Passkey{
			ID:             item.ID,
			Label:          item.Label,
			Transports:     append([]string(nil), item.Transports...),
			BackupEligible: item.BackupEligible,
			BackupState:    item.BackupState,
			CreatedAt:      item.CreatedAt,
			LastUsedAt:     item.LastUsedAt,
		})
	}
	return out
}

func removePasskey(items []Passkey, id string) []Passkey {
	out := items[:0]
	for _, item := range items {
		if item.ID != id {
			out = append(out, item)
		}
	}
	return out
}
