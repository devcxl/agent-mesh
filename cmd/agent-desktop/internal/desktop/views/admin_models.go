package views

import (
	"strconv"
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

// adminModels renders workspace and global model providers and models. Reads
// are open to workspace admins; global writes require a system owner/admin,
// while workspace-scoped entries are writable by workspace owners/admins.
func (s *Shell) adminModels(c *ui.Context, st app.State) {
	t := c.Theme()
	systemAdmin := st.SystemAdmin()
	canCreate := st.AdminCanCreateCatalog()

	ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
		ui.Column(c).Gap(2).Grow(1).Children(func() {
			ui.Text(c, i18n.T("admin.models.title")).FontSize(12).Bold()
			ui.Text(c, i18n.T("admin.models.help")).FontSize(9).TextColor(t.TextMuted).Wrap()
		})
		if canCreate && !s.adminProviderOpen {
			ui.Button(c, i18n.T("admin.models.newProvider")).OnClick(func() {
				s.openProviderForm(hubclient.ModelProvider{}, st)
			})
		}
		if canCreate && !s.adminModelOpen {
			ui.Button(c, i18n.T("admin.models.newModel")).OnClick(func() {
				s.openModelForm(hubclient.Model{}, st)
			})
		}
	})

	if !systemAdmin {
		ui.Box(c).FillWidth().Padding(8, 10).Radius(8).Background(t.Surface).
			Border(1, t.Border).Children(func() {
			ui.Text(c, i18n.T("admin.catalog.readOnly")).FontSize(10).TextColor(t.TextMuted).Wrap()
		})
	}
	if s.adminProviderOpen && canCreate {
		s.adminProviderForm(c, st)
	}
	if s.adminModelOpen && canCreate {
		s.adminModelForm(c, st)
	}

	s.adminProvidersList(c, st)
	s.adminModelsList(c, st)
}

func (s *Shell) adminProvidersList(c *ui.Context, st app.State) {
	t := c.Theme()
	ui.Text(c, i18n.T("admin.models.providers")).FontSize(11).Bold()
	if st.Admin.ProvidersLoading && len(st.Admin.Providers) == 0 {
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Spinner(c)
			ui.Text(c, i18n.T("admin.loading")).FontSize(10).TextColor(t.TextMuted)
		})
		return
	}
	if st.Admin.ProvidersErr != "" {
		ui.Text(c, st.Admin.ProvidersErr).FontSize(10).TextColor(t.Danger).Wrap()
		return
	}
	if len(st.Admin.Providers) == 0 {
		ui.Text(c, i18n.T("admin.models.emptyProviders")).FontSize(10).TextColor(t.TextMuted)
		return
	}
	providers := st.Admin.Providers
	list := s.adminListFor(&s.adminProviderList)
	list.Key = func(i int) any {
		if i >= 0 && i < len(providers) {
			return providers[i].ID
		}
		return i
	}
	ui.List(c, list, len(providers), func(i int) {
		provider := providers[i]
		ui.Box(c).Key("admin-provider-"+provider.ID).FillWidth().Padding(8, 10).Radius(8).
			Background(t.Surface).Border(1, t.Border).Children(func() {
			ui.Row(c).FillWidth().Gap(10).AlignItems(ui.Center).Children(func() {
				ui.Column(c).Gap(3).Grow(1).Children(func() {
					ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
						ui.Text(c, provider.Name).FontSize(11).Bold().SingleLine()
						ui.Badge(c, adminCatalogScopeLabel(provider.WorkspaceID)).FontSize(9)
						ui.Badge(c, adminProviderTypeLabel(provider.ProviderType)).FontSize(9)
						ui.Badge(c, adminEnabledLabel(provider.IsEnabled)).FontSize(9)
					})
					meta := []string{provider.BaseURL}
					if provider.SecretID != "" {
						meta = append(meta, i18n.T("admin.models.colSecret")+": "+adminSecretName(st, provider.SecretID))
					}
					ui.Text(c, strings.Join(meta, " · ")).FontSize(9).TextColor(t.TextMuted).SingleLine()
				})
				if st.AdminCanWriteCatalogItem(provider.WorkspaceID) {
					ui.Row(c).Gap(6).Wrap().Children(func() {
						ui.Button(c, i18n.T("admin.catalog.edit")).OnClick(func() {
							s.openProviderForm(provider, st)
							s.adminModelOpen = false
						}).Label(i18n.T("admin.models.editProviderLabel", provider.Name))
						ui.Button(c, i18n.T("admin.catalog.delete")).OnClick(func() {
							if s.Actions != nil {
								s.Actions.RequestDeleteProvider(provider.ID)
							}
						}).Label(i18n.T("admin.models.deleteProviderLabel", provider.Name))
					})
				}
			})
		})
	}).FillWidth().Padding(2)
}

func (s *Shell) adminModelsList(c *ui.Context, st app.State) {
	t := c.Theme()
	ui.Text(c, i18n.T("admin.models.models")).FontSize(11).Bold()
	if st.Admin.ModelsLoading && len(st.Admin.Models) == 0 {
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Spinner(c)
			ui.Text(c, i18n.T("admin.loading")).FontSize(10).TextColor(t.TextMuted)
		})
		return
	}
	if st.Admin.ModelsErr != "" {
		ui.Text(c, st.Admin.ModelsErr).FontSize(10).TextColor(t.Danger).Wrap()
		return
	}
	if len(st.Admin.Models) == 0 {
		ui.Text(c, i18n.T("admin.models.emptyModels")).FontSize(10).TextColor(t.TextMuted)
		return
	}
	models := st.Admin.Models
	list := s.adminListFor(&s.adminModelList)
	list.Key = func(i int) any {
		if i >= 0 && i < len(models) {
			return models[i].ID
		}
		return i
	}
	ui.List(c, list, len(models), func(i int) {
		model := models[i]
		ui.Box(c).Key("admin-model-"+model.ID).FillWidth().Padding(8, 10).Radius(8).
			Background(t.Surface).Border(1, t.Border).Children(func() {
			ui.Row(c).FillWidth().Gap(10).AlignItems(ui.Center).Children(func() {
				display := model.DisplayName
				if display == "" {
					display = model.ModelCode
				}
				ui.Column(c).Gap(3).Grow(1).Children(func() {
					ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
						ui.Text(c, display).FontSize(11).Bold().SingleLine()
						ui.Badge(c, adminCatalogScopeLabel(model.WorkspaceID)).FontSize(9)
						ui.Badge(c, model.ModelCode).FontSize(9)
						ui.Badge(c, adminProviderName(st, model.ProviderID)).FontSize(9)
						ui.Badge(c, adminEnabledLabel(model.IsEnabled)).FontSize(9)
					})
					meta := []string{
						i18n.T("admin.models.colContext") + ": " + strconv.Itoa(int(model.ContextWindow)),
						i18n.T("admin.models.colMaxOutput") + ": " + strconv.Itoa(int(model.MaxOutputTokens)),
					}
					if pricing := adminPricingLabel(model.Pricing); pricing != "" {
						meta = append(meta, pricing)
					}
					ui.Text(c, strings.Join(meta, " · ")).FontSize(9).TextColor(t.TextMuted).Wrap()
				})
				if st.AdminCanWriteCatalogItem(model.WorkspaceID) {
					ui.Row(c).Gap(6).Wrap().Children(func() {
						ui.Button(c, i18n.T("admin.catalog.edit")).OnClick(func() {
							s.openModelForm(model, st)
							s.adminProviderOpen = false
						}).Label(i18n.T("admin.models.editModelLabel", display))
						ui.Button(c, i18n.T("admin.catalog.delete")).OnClick(func() {
							if s.Actions != nil {
								s.Actions.RequestDeleteModel(model.ID)
							}
						}).Label(i18n.T("admin.models.deleteModelLabel", display))
					})
				}
			})
		})
	}).FillWidth().Padding(2)
}

func adminProviderTypeValues() []string {
	return []string{"anthropic", "openai_compatible", "google", "ollama", "typesafe", "opencode"}
}

func adminProviderTypeLabels() []string {
	return []string{
		i18n.T("admin.models.providerType.anthropic"),
		i18n.T("admin.models.providerType.openai_compatible"),
		i18n.T("admin.models.providerType.google"),
		i18n.T("admin.models.providerType.ollama"),
		i18n.T("admin.models.providerType.typesafe"),
		i18n.T("admin.models.providerType.opencode"),
	}
}

func adminProviderTypeIndex(value string) int {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "anthropic":
		return 0
	case "google":
		return 2
	case "ollama":
		return 3
	case "typesafe":
		return 4
	case "opencode":
		return 5
	default:
		return 1
	}
}

func adminProviderTypeIndexForLabel(label string) int {
	return adminLabelIndex(adminProviderTypeLabels(), label)
}

func adminProviderTypeLabel(value string) string {
	labels := adminProviderTypeLabels()
	idx := adminProviderTypeIndex(value)
	if idx >= 0 && idx < len(labels) {
		return labels[idx]
	}
	return value
}

// adminProviderIndex maps a provider id to the model form's select index.
func adminProviderIndex(providers []hubclient.ModelProvider, providerID string) int {
	for i, provider := range providers {
		if provider.ID == providerID {
			return i
		}
	}
	return 0
}

func adminProviderName(st app.State, providerID string) string {
	for _, provider := range st.Admin.Providers {
		if provider.ID == providerID {
			return provider.Name
		}
	}
	return shortID(providerID)
}

func adminEnabledLabel(enabled bool) string {
	if enabled {
		return i18n.T("admin.catalog.enabled")
	}
	return i18n.T("admin.catalog.disabled")
}

func adminPricingLabel(pricing hubclient.ModelPricing) string {
	if strings.TrimSpace(pricing.InputUSD) == "" && strings.TrimSpace(pricing.OutputUSD) == "" {
		return ""
	}
	return i18n.T("admin.models.pricingValue", pricing.InputUSD, pricing.OutputUSD)
}

func adminCatalogScopeLabel(workspaceID string) string {
	if strings.TrimSpace(workspaceID) != "" {
		return i18n.T("admin.models.scope.workspace")
	}
	return i18n.T("admin.models.scope.global")
}

func adminScopedSecrets(st app.State, globalOnly bool) []hubclient.SecretMetadata {
	var out []hubclient.SecretMetadata
	for _, secret := range st.Admin.Secrets {
		if globalOnly && !secret.IsGlobal() {
			continue
		}
		if !globalOnly && !secret.IsGlobal() && secret.WorkspaceID != st.CurrentWorkspace {
			continue
		}
		out = append(out, secret)
	}
	return out
}

func adminSecretName(st app.State, secretID string) string {
	for _, secret := range st.Admin.Secrets {
		if secret.ID == secretID {
			return secret.Name
		}
	}
	return shortID(secretID)
}

func adminLabelIndex(labels []string, label string) int {
	for i, candidate := range labels {
		if candidate == label {
			return i
		}
	}
	return 0
}
