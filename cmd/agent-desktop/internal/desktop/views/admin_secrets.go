package views

import (
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

// adminSecrets renders vault metadata for the current workspace plus, for a
// system owner/admin, global secrets. Plaintext is write-only: the form field
// is cleared on submit and app.State never holds the value.
func (s *Shell) adminSecrets(c *ui.Context, st app.State) {
	t := c.Theme()
	systemAdmin := st.SystemAdmin()

	ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
		ui.Column(c).Gap(2).Grow(1).Children(func() {
			ui.Text(c, i18n.T("admin.secrets.title")).FontSize(12).Bold()
			ui.Text(c, i18n.T("admin.secrets.help")).FontSize(9).TextColor(t.TextMuted).Wrap()
		})
		if !s.adminSecretOpen {
			ui.Button(c, i18n.T("admin.secrets.new")).OnClick(func() {
				s.adminSecretOpen = true
				s.adminSecretScope = 0
				s.adminSecretName = ""
				s.adminSecretType = 0
				s.adminSecretPlaintext = ""
				s.adminSecretExpiry = ""
			})
		}
	})
	if !systemAdmin {
		ui.Text(c, i18n.T("admin.secrets.globalReadOnly")).FontSize(9).TextColor(t.TextMuted).Wrap()
	}
	if s.adminSecretOpen {
		s.adminSecretForm(c, st, systemAdmin)
	}

	if st.Admin.SecretsLoading && len(st.Admin.Secrets) == 0 {
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Spinner(c)
			ui.Text(c, i18n.T("admin.loading")).FontSize(10).TextColor(t.TextMuted)
		})
		return
	}
	if st.Admin.SecretsErr != "" {
		ui.Text(c, st.Admin.SecretsErr).FontSize(10).TextColor(t.Danger).Wrap()
		return
	}
	if len(st.Admin.Secrets) == 0 {
		ui.Text(c, i18n.T("admin.secrets.empty")).FontSize(10).TextColor(t.TextMuted)
		return
	}
	secrets := st.Admin.Secrets
	list := s.adminListFor(&s.adminSecretList)
	list.Key = func(i int) any {
		if i >= 0 && i < len(secrets) {
			return secrets[i].ID
		}
		return i
	}
	ui.List(c, list, len(secrets), func(i int) {
		secret := secrets[i]
		ui.Box(c).Key("admin-secret-"+secret.ID).FillWidth().Padding(8, 10).Radius(8).
			Background(t.Surface).Border(1, t.Border).Children(func() {
			ui.Row(c).FillWidth().Gap(10).AlignItems(ui.Center).Children(func() {
				ui.Column(c).Gap(3).Grow(1).Children(func() {
					ui.Row(c).Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
						ui.Text(c, secret.Name).FontSize(11).Bold().SingleLine()
						ui.Badge(c, adminSecretScopeLabel(secret)).FontSize(9)
						ui.Badge(c, adminSecretTypeLabel(secret.SecretType)).FontSize(9)
					})
					meta := []string{i18n.T("admin.secrets.keyVersion") + ": " + secret.KeyVersion}
					if !secret.ExpiresAt.IsZero() {
						meta = append(meta, i18n.T("admin.secrets.expiry")+": "+i18n.FormatShortDateTime(secret.ExpiresAt))
					}
					if !secret.CreatedAt.IsZero() {
						meta = append(meta, i18n.T("admin.secrets.created")+": "+i18n.FormatShortDateTime(secret.CreatedAt))
					}
					ui.Text(c, strings.Join(meta, " · ")).FontSize(9).TextColor(t.TextMuted).Wrap()
				})
				if systemAdmin || !secret.IsGlobal() {
					ui.Button(c, i18n.T("admin.catalog.delete")).OnClick(func() {
						if s.Actions != nil {
							s.Actions.RequestDeleteSecret(secret.ID, secret.IsGlobal())
						}
					}).Label(i18n.T("admin.secrets.deleteLabel", secret.Name))
				}
			})
		})
	}).FillWidth().Padding(2)
}

func (s *Shell) adminSecretForm(c *ui.Context, st app.State, systemAdmin bool) {
	t := c.Theme()
	scopeLabels := []string{i18n.T("admin.secrets.scopeWorkspace"), i18n.T("admin.secrets.scopeGlobal")}
	if !systemAdmin {
		scopeLabels = scopeLabels[:1]
		s.adminSecretScope = 0
	}
	if s.adminSecretScope < 0 || s.adminSecretScope >= len(scopeLabels) {
		s.adminSecretScope = 0
	}
	ui.Box(c).FillWidth().Padding(12, 14).Radius(10).Background(t.Surface).
		Border(1, t.Border).Children(func() {
		ui.Column(c).Gap(8).Children(func() {
			ui.Text(c, i18n.T("admin.secrets.new")).FontSize(11).Bold()
			ui.Row(c).Gap(10).Wrap().Children(func() {
				ui.Field(c, i18n.T("admin.secrets.scope"), func() {
					label := scopeLabels[s.adminSecretScope]
					ui.Select(c, &label, scopeLabels).Width(150).OnChange(func() {
						s.adminSecretScope = adminLabelIndex(scopeLabels, label)
					})
				})
				ui.Field(c, i18n.T("admin.secrets.name"), func() {
					ui.TextInput(c, &s.adminSecretName).Width(220)
				})
				ui.Field(c, i18n.T("admin.secrets.type"), func() {
					label := adminSecretTypeLabels()[s.adminSecretType]
					ui.Select(c, &label, adminSecretTypeLabels()).Width(180).OnChange(func() {
						s.adminSecretType = adminLabelIndex(adminSecretTypeLabels(), label)
					})
				})
				ui.Field(c, i18n.T("admin.secrets.plaintext"), func() {
					ui.TextInput(c, &s.adminSecretPlaintext).Password().Width(240)
				})
				ui.Field(c, i18n.T("admin.secrets.expiry"), func() {
					ui.TextInput(c, &s.adminSecretExpiry).Placeholder("2027-01-31").Width(150)
				})
			})
			ui.Text(c, i18n.T("admin.secrets.plaintextHelp")).FontSize(9).TextColor(t.TextMuted).Wrap()
			ui.Row(c).Gap(8).Children(func() {
				ui.Button(c, i18n.T("admin.catalog.create")).OnClick(func() {
					if s.Actions == nil {
						return
					}
					global := s.adminSecretScope == 1 && systemAdmin
					s.Actions.CreateSecret(global, hubclient.CreateSecretInput{
						Name:           strings.TrimSpace(s.adminSecretName),
						SecretType:     adminSecretTypeValues()[s.adminSecretType],
						PlaintextValue: s.adminSecretPlaintext,
						ExpiresAt:      parseAdminExpiry(s.adminSecretExpiry),
					})
					// The write-only value must not linger in the form after
					// dispatch; no copy of it exists in app.State.
					s.adminSecretPlaintext = ""
					s.adminSecretOpen = false
				})
				ui.Button(c, i18n.T("common.cancel")).OnClick(func() {
					s.adminSecretPlaintext = ""
					s.adminSecretOpen = false
				})
			})
		})
	})
}

func adminSecretTypeValues() []string {
	return []string{"api_key", "oauth_token", "git_token", "ssh_key", "wg_preshared_key", "endpoint_token", "env_var"}
}

func adminSecretTypeLabels() []string {
	return []string{
		i18n.T("admin.secrets.type.api_key"),
		i18n.T("admin.secrets.type.oauth_token"),
		i18n.T("admin.secrets.type.git_token"),
		i18n.T("admin.secrets.type.ssh_key"),
		i18n.T("admin.secrets.type.wg_preshared_key"),
		i18n.T("admin.secrets.type.endpoint_token"),
		i18n.T("admin.secrets.type.env_var"),
	}
}

func adminSecretTypeLabel(secretType string) string {
	values := adminSecretTypeValues()
	labels := adminSecretTypeLabels()
	for i, value := range values {
		if value == strings.ToLower(strings.TrimSpace(secretType)) {
			return labels[i]
		}
	}
	return secretType
}

func adminSecretScopeLabel(secret hubclient.SecretMetadata) string {
	scope := i18n.T("admin.secrets.scopeWorkspace")
	if secret.IsGlobal() {
		scope = i18n.T("admin.secrets.scopeGlobal")
	}
	return i18n.T("admin.secrets.scopeValue", scope)
}

// parseAdminExpiry accepts YYYY-MM-DD and returns the UTC midnight; invalid or
// empty input means "no expiry".
func parseAdminExpiry(raw string) time.Time {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}
	}
	parsed, err := time.Parse("2006-01-02", trimmed)
	if err != nil {
		return time.Time{}
	}
	return parsed
}
