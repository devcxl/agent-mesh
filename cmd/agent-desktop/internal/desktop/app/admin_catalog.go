package app

import (
	"errors"
	"strings"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

// This file holds the catalog/vault/notification half of the admin console
// (issue #123 Phase A remainder). Writes never put plaintext secret material
// into State: the one-time value is passed straight from the form to the RPC.

// adminCatalogContext validates whether the signed-in user may mutate catalog
// entries in targetWorkspaceID (empty = global catalog, non-empty = workspace).
func (a *App) adminCatalogContext(targetWorkspaceID string) (AdminAPI, string, uint64, bool) {
	api, workspaceID, epoch, ok := a.adminContext()
	if !ok {
		return nil, workspaceID, epoch, false
	}
	targetWS := strings.TrimSpace(targetWorkspaceID)
	a.mu.Lock()
	system := a.state.SystemAdmin()
	wsAdmin := a.state.AdminWorkspaceAdmin()
	a.mu.Unlock()
	if targetWS == "" {
		if !system {
			a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.systemOnly") })
			return nil, workspaceID, epoch, false
		}
		return api, workspaceID, epoch, true
	}
	if !system && (!wsAdmin || targetWS != workspaceID) {
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.forbidden") })
		return nil, workspaceID, epoch, false
	}
	return api, workspaceID, epoch, true
}

// UpsertModelProvider creates or edits a model provider.
func (a *App) UpsertModelProvider(in hubclient.UpsertModelProviderInput) {
	in.ID = strings.TrimSpace(in.ID)
	in.WorkspaceID = strings.TrimSpace(in.WorkspaceID)
	in.Name = strings.TrimSpace(in.Name)
	in.BaseURL = strings.TrimSpace(in.BaseURL)
	in.ProviderType = strings.TrimSpace(in.ProviderType)
	in.SecretID = strings.TrimSpace(in.SecretID)
	in.ExtraHeadersJSON = strings.TrimSpace(in.ExtraHeadersJSON)
	if in.ID != "" && in.WorkspaceID == "" {
		a.mu.Lock()
		for _, p := range a.state.Admin.Providers {
			if p.ID == in.ID {
				in.WorkspaceID = strings.TrimSpace(p.WorkspaceID)
				break
			}
		}
		a.mu.Unlock()
	}
	api, workspaceID, epoch, ok := a.adminCatalogContext(in.WorkspaceID)
	if !ok {
		return
	}
	switch {
	case in.Name == "":
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.nameRequired") })
		return
	case !validProviderType(in.ProviderType):
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.providerType") })
		return
	case in.BaseURL == "":
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.baseURLRequired") })
		return
	}
	if err := hubclient.ValidateJSONObject(in.ExtraHeadersJSON); err != nil {
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.invalidJSON") })
		return
	}
	in.IdempotencyKey = newIdempotencyKey()
	a.update(func(s *State) { s.Admin.Err = ""; s.Admin.Notice = "" })
	go func() {
		ctx, cancel := a.actionContext(25 * time.Second)
		defer cancel()
		if _, err := api.UpsertModelProvider(ctx, workspaceID, in); err != nil {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.Err = adminCatalogError("admin.error.saveProvider", err)
			})
			return
		}
		a.updateAdmin(workspaceID, epoch, func(s *State) {
			s.Admin.Notice = i18n.T("admin.notice.providerSaved", in.Name)
		})
		a.RefreshAdmin()
	}()
}

// DeleteModelProvider deletes a provider (and its models by cascade).
func (a *App) DeleteModelProvider(providerID string) {
	providerID = strings.TrimSpace(providerID)
	if providerID == "" {
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.providerRequired") })
		return
	}
	targetWS := ""
	found := false
	a.mu.Lock()
	for _, p := range a.state.Admin.Providers {
		if p.ID == providerID {
			targetWS = strings.TrimSpace(p.WorkspaceID)
			found = true
			break
		}
	}
	if !found && !a.state.SystemAdmin() {
		targetWS = strings.TrimSpace(a.state.CurrentWorkspace)
	}
	a.mu.Unlock()
	api, workspaceID, epoch, ok := a.adminCatalogContext(targetWS)
	if !ok {
		return
	}
	key := newIdempotencyKey()
	a.update(func(s *State) { s.Admin.Err = ""; s.Admin.Notice = "" })
	go func() {
		ctx, cancel := a.actionContext(25 * time.Second)
		defer cancel()
		if _, err := api.DeleteModelProvider(ctx, targetWS, providerID, key); err != nil {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.Err = adminCatalogError("admin.error.deleteProvider", err)
			})
			return
		}
		a.updateAdmin(workspaceID, epoch, func(s *State) {
			s.Admin.Notice = i18n.T("admin.notice.providerDeleted")
		})
		a.RefreshAdmin()
	}()
}

// UpsertModel creates or edits a catalog model.
func (a *App) UpsertModel(in hubclient.UpsertModelInput) {
	in.ID = strings.TrimSpace(in.ID)
	in.WorkspaceID = strings.TrimSpace(in.WorkspaceID)
	in.ProviderID = strings.TrimSpace(in.ProviderID)
	in.ModelCode = strings.TrimSpace(in.ModelCode)
	in.DisplayName = strings.TrimSpace(in.DisplayName)
	in.CapabilitiesJSON = strings.TrimSpace(in.CapabilitiesJSON)
	if in.WorkspaceID == "" && in.ProviderID != "" {
		a.mu.Lock()
		for _, p := range a.state.Admin.Providers {
			if p.ID == in.ProviderID {
				in.WorkspaceID = strings.TrimSpace(p.WorkspaceID)
				break
			}
		}
		a.mu.Unlock()
	}
	api, workspaceID, epoch, ok := a.adminCatalogContext(in.WorkspaceID)
	if !ok {
		return
	}
	in.Pricing = hubclient.ModelPricing{
		InputUSD:      strings.TrimSpace(in.Pricing.InputUSD),
		OutputUSD:     strings.TrimSpace(in.Pricing.OutputUSD),
		CacheReadUSD:  strings.TrimSpace(in.Pricing.CacheReadUSD),
		CacheWriteUSD: strings.TrimSpace(in.Pricing.CacheWriteUSD),
	}
	switch {
	case in.ProviderID == "":
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.providerRequired") })
		return
	case in.ModelCode == "":
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.modelCodeRequired") })
		return
	case in.DisplayName == "":
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.displayNameRequired") })
		return
	case in.ContextWindow <= 0 || in.MaxOutputTokens <= 0:
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.tokenLimits") })
		return
	}
	if err := hubclient.ValidateJSONObject(in.CapabilitiesJSON); err != nil {
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.invalidJSON") })
		return
	}
	for _, raw := range []string{in.Pricing.InputUSD, in.Pricing.OutputUSD, in.Pricing.CacheReadUSD, in.Pricing.CacheWriteUSD} {
		if err := hubclient.ValidateUSD(raw); err != nil {
			a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.invalidUSD") })
			return
		}
	}
	in.IdempotencyKey = newIdempotencyKey()
	a.update(func(s *State) { s.Admin.Err = ""; s.Admin.Notice = "" })
	go func() {
		ctx, cancel := a.actionContext(25 * time.Second)
		defer cancel()
		if _, err := api.UpsertModel(ctx, workspaceID, in); err != nil {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.Err = adminCatalogError("admin.error.saveModel", err)
			})
			return
		}
		a.updateAdmin(workspaceID, epoch, func(s *State) {
			s.Admin.Notice = i18n.T("admin.notice.modelSaved", in.DisplayName)
		})
		a.RefreshAdmin()
	}()
}

// DeleteModel deletes one catalog model.
func (a *App) DeleteModel(modelID string) {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.modelRequired") })
		return
	}
	targetWS := ""
	found := false
	a.mu.Lock()
	for _, m := range a.state.Admin.Models {
		if m.ID == modelID {
			targetWS = strings.TrimSpace(m.WorkspaceID)
			found = true
			break
		}
	}
	if !found && !a.state.SystemAdmin() {
		targetWS = strings.TrimSpace(a.state.CurrentWorkspace)
	}
	a.mu.Unlock()
	api, workspaceID, epoch, ok := a.adminCatalogContext(targetWS)
	if !ok {
		return
	}
	key := newIdempotencyKey()
	a.update(func(s *State) { s.Admin.Err = ""; s.Admin.Notice = "" })
	go func() {
		ctx, cancel := a.actionContext(25 * time.Second)
		defer cancel()
		if _, err := api.DeleteModel(ctx, targetWS, modelID, key); err != nil {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.Err = adminCatalogError("admin.error.deleteModel", err)
			})
			return
		}
		a.updateAdmin(workspaceID, epoch, func(s *State) {
			s.Admin.Notice = i18n.T("admin.notice.modelDeleted")
		})
		a.RefreshAdmin()
	}()
}

// CreateSecret stores a write-only secret. global selects the system scope and
// therefore requires a system admin. plaintext is never stored in State.
func (a *App) CreateSecret(global bool, in hubclient.CreateSecretInput) {
	api, current, epoch, ok := a.adminContext()
	if !ok {
		return
	}
	scope := current
	if global {
		a.mu.Lock()
		system := a.state.SystemAdmin()
		a.mu.Unlock()
		if !system {
			a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.globalSecretForbidden") })
			return
		}
		scope = ""
	}
	in.Name = strings.TrimSpace(in.Name)
	in.SecretType = strings.TrimSpace(in.SecretType)
	switch {
	case in.Name == "":
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.nameRequired") })
		return
	case !validSecretType(in.SecretType):
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.secretType") })
		return
	case strings.TrimSpace(in.PlaintextValue) == "":
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.secretValueRequired") })
		return
	}
	in.IdempotencyKey = newIdempotencyKey()
	a.update(func(s *State) { s.Admin.Err = ""; s.Admin.Notice = "" })
	go func() {
		ctx, cancel := a.actionContext(25 * time.Second)
		defer cancel()
		if _, err := api.CreateSecret(ctx, scope, in); err != nil {
			a.updateAdmin(current, epoch, func(s *State) {
				s.Admin.Err = adminCatalogError("admin.error.createSecret", err)
			})
			return
		}
		a.updateAdmin(current, epoch, func(s *State) {
			s.Admin.Notice = i18n.T("admin.notice.secretCreated", in.Name)
		})
		a.RefreshAdmin()
	}()
}

// DeleteSecret deletes a workspace secret or, when global is true, a global
// secret (system admin only).
func (a *App) DeleteSecret(secretID string, global bool) {
	api, current, epoch, ok := a.adminContext()
	if !ok {
		return
	}
	secretID = strings.TrimSpace(secretID)
	if secretID == "" {
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.secretRequired") })
		return
	}
	scope := current
	if global {
		a.mu.Lock()
		system := a.state.SystemAdmin()
		a.mu.Unlock()
		if !system {
			a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.globalSecretForbidden") })
			return
		}
		scope = ""
	}
	key := newIdempotencyKey()
	a.update(func(s *State) { s.Admin.Err = ""; s.Admin.Notice = "" })
	go func() {
		ctx, cancel := a.actionContext(25 * time.Second)
		defer cancel()
		if _, err := api.DeleteSecret(ctx, scope, secretID, key); err != nil {
			a.updateAdmin(current, epoch, func(s *State) {
				s.Admin.Err = adminCatalogError("admin.error.deleteSecret", err)
			})
			return
		}
		a.updateAdmin(current, epoch, func(s *State) {
			s.Admin.Notice = i18n.T("admin.notice.secretDeleted")
		})
		a.RefreshAdmin()
	}()
}

// CreateNotificationChannel registers a generic per-user channel. The
// write-only secret plaintext is sent once and never retained.
func (a *App) CreateNotificationChannel(in hubclient.CreateNotificationChannelInput) {
	api, workspaceID, epoch, ok := a.adminContext()
	if !ok {
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	in.ChannelType = strings.TrimSpace(in.ChannelType)
	in.ConfigJSON = strings.TrimSpace(in.ConfigJSON)
	in.SecretID = strings.TrimSpace(in.SecretID)
	switch {
	case in.Name == "":
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.nameRequired") })
		return
	case !validChannelType(in.ChannelType):
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.channelType") })
		return
	}
	if err := hubclient.ValidateJSONObject(in.ConfigJSON); err != nil {
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.invalidJSON") })
		return
	}
	if in.SecretID != "" && in.SecretPlaintext != "" {
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.secretEither") })
		return
	}
	in.IdempotencyKey = newIdempotencyKey()
	a.update(func(s *State) { s.Admin.Err = ""; s.Admin.Notice = "" })
	go func() {
		ctx, cancel := a.actionContext(25 * time.Second)
		defer cancel()
		if _, err := api.CreateNotificationChannel(ctx, workspaceID, in); err != nil {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.Err = adminCatalogError("admin.error.createChannel", err)
			})
			return
		}
		a.updateAdmin(workspaceID, epoch, func(s *State) {
			s.Admin.Notice = i18n.T("admin.notice.channelCreated", in.Name)
		})
		a.RefreshAdmin()
	}()
}

// DeleteNotificationChannel deletes one channel.
func (a *App) DeleteNotificationChannel(channelID string) {
	api, workspaceID, epoch, ok := a.adminContext()
	if !ok {
		return
	}
	channelID = strings.TrimSpace(channelID)
	if channelID == "" {
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.channelRequired") })
		return
	}
	key := newIdempotencyKey()
	a.update(func(s *State) { s.Admin.Err = ""; s.Admin.Notice = "" })
	go func() {
		ctx, cancel := a.actionContext(25 * time.Second)
		defer cancel()
		if _, err := api.DeleteNotificationChannel(ctx, workspaceID, channelID, key); err != nil {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.Err = adminCatalogError("admin.error.deleteChannel", err)
			})
			return
		}
		a.updateAdmin(workspaceID, epoch, func(s *State) {
			s.Admin.Notice = i18n.T("admin.notice.channelDeleted")
			if s.Admin.NotificationTest != nil && s.Admin.NotificationTest.ChannelID == channelID {
				s.Admin.NotificationTest = nil
			}
		})
		a.RefreshAdmin()
	}()
}

// TestNotificationChannel sends a test message and records delivered/error in
// State. A transport-level failure is an action error instead.
func (a *App) TestNotificationChannel(channelID, title, body string) {
	api, workspaceID, epoch, ok := a.adminContext()
	if !ok {
		return
	}
	channelID = strings.TrimSpace(channelID)
	if channelID == "" {
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.channelRequired") })
		return
	}
	a.update(func(s *State) {
		s.Admin.Err = ""
		s.Admin.Notice = ""
		s.Admin.NotificationTest = &AdminNotificationTest{ChannelID: channelID}
	})
	go func() {
		ctx, cancel := a.actionContext(25 * time.Second)
		defer cancel()
		result, err := api.TestNotificationChannel(ctx, workspaceID, channelID, title, body)
		if err != nil {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.NotificationTest = nil
				s.Admin.Err = adminCatalogError("admin.error.testChannel", err)
			})
			return
		}
		testedAt := result.TestedAt
		if testedAt.IsZero() {
			testedAt = a.now()
		}
		a.updateAdmin(workspaceID, epoch, func(s *State) {
			s.Admin.NotificationTest = &AdminNotificationTest{
				ChannelID:    channelID,
				Delivered:    result.Delivered,
				ErrorMessage: result.ErrorMessage,
				TestedAt:     testedAt,
			}
		})
	}()
}

// RequestDeleteProvider opens the provider deletion confirmation.
func (a *App) RequestDeleteProvider(providerID string) {
	a.update(func(s *State) {
		s.Admin.Confirm = &AdminConfirm{Kind: AdminConfirmDeleteProvider, ProviderID: providerID}
	})
}

// RequestDeleteModel opens the model deletion confirmation.
func (a *App) RequestDeleteModel(modelID string) {
	a.update(func(s *State) {
		s.Admin.Confirm = &AdminConfirm{Kind: AdminConfirmDeleteModel, ModelID: modelID}
	})
}

// RequestDeleteSecret opens the secret deletion confirmation. global selects
// the system scope shown in the dialog.
func (a *App) RequestDeleteSecret(secretID string, global bool) {
	a.update(func(s *State) {
		s.Admin.Confirm = &AdminConfirm{Kind: AdminConfirmDeleteSecret, SecretID: secretID, SecretGlobal: global}
	})
}

// RequestDeleteChannel opens the channel deletion confirmation.
func (a *App) RequestDeleteChannel(channelID string) {
	a.update(func(s *State) {
		s.Admin.Confirm = &AdminConfirm{Kind: AdminConfirmDeleteChannel, ChannelID: channelID}
	})
}

func adminCatalogError(key string, err error) string {
	switch {
	case errors.Is(err, hubclient.ErrPermissionDenied):
		return i18n.T("admin.error.forbidden")
	case errors.Is(err, hubclient.ErrInvalidJSON):
		return i18n.T("admin.error.invalidJSON")
	case errors.Is(err, hubclient.ErrInvalidUSD):
		return i18n.T("admin.error.invalidUSD")
	case errors.Is(err, hubclient.ErrDependentInUse):
		return i18n.T("admin.error.dependentInUse")
	case errors.Is(err, hubclient.ErrConflict):
		return i18n.T("admin.error.conflict")
	}
	return i18n.T(key, hubclient.DescribeError(err))
}

func validProviderType(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "anthropic", "openai_compatible", "google", "ollama", "typesafe", "opencode":
		return true
	default:
		return false
	}
}

func validSecretType(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "api_key", "oauth_token", "git_token", "ssh_key", "wg_preshared_key", "endpoint_token", "env_var":
		return true
	default:
		return false
	}
}

func validChannelType(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "webhook", "ntfy", "bark", "telegram", "slack", "feishu", "wecom", "email":
		return true
	default:
		return false
	}
}
