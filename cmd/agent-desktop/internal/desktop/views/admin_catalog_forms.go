package views

import (
	"strconv"
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

func (s *Shell) openProviderForm(provider hubclient.ModelProvider) {
	s.adminProviderOpen = true
	s.adminProviderEditID = provider.ID
	s.adminProviderName = provider.Name
	s.adminProviderType = adminProviderTypeIndex(provider.ProviderType)
	s.adminProviderBaseURL = provider.BaseURL
	s.adminProviderSecret = 0
	s.adminProviderHeaders = ""
	if strings.TrimSpace(provider.ExtraHeadersJSON) != "" && provider.ExtraHeadersJSON != "{}" {
		s.adminProviderHeaders = provider.ExtraHeadersJSON
	}
	s.adminProviderEnabled = provider.ID == "" || provider.IsEnabled
}

func (s *Shell) openModelForm(model hubclient.Model, st app.State) {
	s.adminModelOpen = true
	s.adminModelEditID = model.ID
	s.adminModelProvider = adminProviderIndex(st.Admin.Providers, model.ProviderID)
	s.adminModelCode = model.ModelCode
	s.adminModelDisplay = model.DisplayName
	s.adminModelContext = ""
	s.adminModelMaxOutput = ""
	if model.ContextWindow > 0 {
		s.adminModelContext = strconv.Itoa(int(model.ContextWindow))
	}
	if model.MaxOutputTokens > 0 {
		s.adminModelMaxOutput = strconv.Itoa(int(model.MaxOutputTokens))
	}
	s.adminModelCapabilities = ""
	if caps := strings.TrimSpace(model.CapabilitiesJSON); caps != "" && caps != "{}" {
		s.adminModelCapabilities = caps
	}
	s.adminModelPricingInput = model.Pricing.InputUSD
	s.adminModelPricingOutput = model.Pricing.OutputUSD
	s.adminModelPricingRead = model.Pricing.CacheReadUSD
	s.adminModelPricingWrite = model.Pricing.CacheWriteUSD
	s.adminModelEnabled = model.ID == "" || model.IsEnabled
}

func (s *Shell) adminProviderForm(c *ui.Context, st app.State) {
	t := c.Theme()
	title := i18n.T("admin.models.newProvider")
	if s.adminProviderEditID != "" {
		title = i18n.T("admin.models.editProvider")
	}
	secrets := adminGlobalSecrets(st)
	secretLabels := make([]string, 0, len(secrets)+1)
	secretLabels = append(secretLabels, i18n.T("admin.models.secretNone"))
	for _, secret := range secrets {
		secretLabels = append(secretLabels, secret.Name)
	}
	if s.adminProviderSecret < 0 || s.adminProviderSecret >= len(secretLabels) {
		s.adminProviderSecret = 0
	}
	if s.adminProviderSecret == 0 && s.adminProviderEditID != "" {
		// Preserve the existing reference even when the picker cannot resolve
		// it (for example, a global secret hidden by RBAC).
		for i, secret := range secrets {
			if secret.ID == s.adminProviderEditSecretID(st) {
				s.adminProviderSecret = i + 1
				break
			}
		}
	}

	ui.Box(c).FillWidth().Padding(12, 14).Radius(10).Background(t.Surface).
		Border(1, t.Border).Children(func() {
		ui.Column(c).Gap(8).Children(func() {
			ui.Text(c, title).FontSize(11).Bold()
			ui.Row(c).Gap(10).Wrap().Children(func() {
				ui.Field(c, i18n.T("admin.models.providerName"), func() {
					ui.TextInput(c, &s.adminProviderName).Width(220)
				})
				ui.Field(c, i18n.T("admin.models.providerType"), func() {
					label := adminProviderTypeLabels()[s.adminProviderType]
					ui.Select(c, &label, adminProviderTypeLabels()).Width(180).OnChange(func() {
						s.adminProviderType = adminProviderTypeIndexForLabel(label)
					})
				})
				ui.Field(c, i18n.T("admin.models.baseURL"), func() {
					ui.TextInput(c, &s.adminProviderBaseURL).Placeholder("https://api.example.com").Width(300)
				})
				ui.Field(c, i18n.T("admin.models.secret"), func() {
					label := secretLabels[s.adminProviderSecret]
					ui.Select(c, &label, secretLabels).Width(200).OnChange(func() {
						s.adminProviderSecret = adminLabelIndex(secretLabels, label)
					})
				})
			})
			ui.Field(c, i18n.T("admin.models.extraHeaders"), func() {
				ui.TextInput(c, &s.adminProviderHeaders).Placeholder("{}").Width(420)
			})
			ui.Toggle(c, &s.adminProviderEnabled, i18n.T("admin.catalog.enabled"))
			ui.Row(c).Gap(8).Children(func() {
				ui.Button(c, i18n.T("admin.catalog.save")).OnClick(func() {
					if s.Actions == nil {
						return
					}
					secretID := ""
					if s.adminProviderSecret > 0 && s.adminProviderSecret-1 < len(secrets) {
						secretID = secrets[s.adminProviderSecret-1].ID
					}
					s.Actions.UpsertModelProvider(hubclient.UpsertModelProviderInput{
						ID:               s.adminProviderEditID,
						Name:             strings.TrimSpace(s.adminProviderName),
						ProviderType:     adminProviderTypeValues()[s.adminProviderType],
						BaseURL:          strings.TrimSpace(s.adminProviderBaseURL),
						SecretID:         secretID,
						ExtraHeadersJSON: strings.TrimSpace(s.adminProviderHeaders),
						IsEnabled:        s.adminProviderEnabled,
					})
					s.adminProviderOpen = false
					s.adminProviderEditID = ""
				})
				ui.Button(c, i18n.T("common.cancel")).OnClick(func() {
					s.adminProviderOpen = false
					s.adminProviderEditID = ""
				})
			})
		})
	})
}

// adminProviderEditSecretID resolves the stored secret reference for the
// provider currently being edited.
func (s *Shell) adminProviderEditSecretID(st app.State) string {
	for _, provider := range st.Admin.Providers {
		if provider.ID == s.adminProviderEditID {
			return provider.SecretID
		}
	}
	return ""
}

func (s *Shell) adminModelForm(c *ui.Context, st app.State) {
	t := c.Theme()
	title := i18n.T("admin.models.newModel")
	if s.adminModelEditID != "" {
		title = i18n.T("admin.models.editModel")
	}
	providers := st.Admin.Providers
	providerLabels := make([]string, 0, len(providers))
	for _, provider := range providers {
		providerLabels = append(providerLabels, provider.Name)
	}
	if len(providerLabels) == 0 {
		providerLabels = []string{i18n.T("admin.catalog.none")}
	}
	if s.adminModelProvider < 0 || s.adminModelProvider >= len(providerLabels) {
		s.adminModelProvider = 0
	}

	ui.Box(c).FillWidth().Padding(12, 14).Radius(10).Background(t.Surface).
		Border(1, t.Border).Children(func() {
		ui.Column(c).Gap(8).Children(func() {
			ui.Text(c, title).FontSize(11).Bold()
			ui.Row(c).Gap(10).Wrap().Children(func() {
				ui.Field(c, i18n.T("admin.models.modelProvider"), func() {
					label := providerLabels[s.adminModelProvider]
					ui.Select(c, &label, providerLabels).Width(200).OnChange(func() {
						s.adminModelProvider = adminLabelIndex(providerLabels, label)
					})
				})
				ui.Field(c, i18n.T("admin.models.modelCode"), func() {
					ui.TextInput(c, &s.adminModelCode).Placeholder("gpt-4.1").Width(200)
				})
				ui.Field(c, i18n.T("admin.models.displayName"), func() {
					ui.TextInput(c, &s.adminModelDisplay).Width(200)
				})
				ui.Field(c, i18n.T("admin.models.contextWindow"), func() {
					ui.TextInput(c, &s.adminModelContext).Placeholder("8192").Width(120)
				})
				ui.Field(c, i18n.T("admin.models.maxOutput"), func() {
					ui.TextInput(c, &s.adminModelMaxOutput).Placeholder("2048").Width(120)
				})
			})
			ui.Field(c, i18n.T("admin.models.capabilities"), func() {
				ui.TextInput(c, &s.adminModelCapabilities).Placeholder("{}").Width(420)
			})
			ui.Row(c).Gap(10).Wrap().Children(func() {
				ui.Field(c, i18n.T("admin.models.pricingInput"), func() {
					ui.TextInput(c, &s.adminModelPricingInput).Placeholder("0.000000").Width(140)
				})
				ui.Field(c, i18n.T("admin.models.pricingOutput"), func() {
					ui.TextInput(c, &s.adminModelPricingOutput).Placeholder("0.000000").Width(140)
				})
				ui.Field(c, i18n.T("admin.models.pricingCacheRead"), func() {
					ui.TextInput(c, &s.adminModelPricingRead).Placeholder("0.000000").Width(140)
				})
				ui.Field(c, i18n.T("admin.models.pricingCacheWrite"), func() {
					ui.TextInput(c, &s.adminModelPricingWrite).Placeholder("0.000000").Width(140)
				})
			})
			ui.Toggle(c, &s.adminModelEnabled, i18n.T("admin.catalog.enabled"))
			ui.Row(c).Gap(8).Children(func() {
				ui.Button(c, i18n.T("admin.catalog.save")).OnClick(func() {
					if s.Actions == nil {
						return
					}
					providerID := ""
					if s.adminModelProvider >= 0 && s.adminModelProvider < len(providers) {
						providerID = providers[s.adminModelProvider].ID
					}
					s.Actions.UpsertModel(hubclient.UpsertModelInput{
						ID:               s.adminModelEditID,
						ProviderID:       providerID,
						ModelCode:        strings.TrimSpace(s.adminModelCode),
						DisplayName:      strings.TrimSpace(s.adminModelDisplay),
						ContextWindow:    parsePositiveInt(s.adminModelContext),
						MaxOutputTokens:  parsePositiveInt(s.adminModelMaxOutput),
						CapabilitiesJSON: strings.TrimSpace(s.adminModelCapabilities),
						Pricing: hubclient.ModelPricing{
							InputUSD:      strings.TrimSpace(s.adminModelPricingInput),
							OutputUSD:     strings.TrimSpace(s.adminModelPricingOutput),
							CacheReadUSD:  strings.TrimSpace(s.adminModelPricingRead),
							CacheWriteUSD: strings.TrimSpace(s.adminModelPricingWrite),
						},
						IsEnabled: s.adminModelEnabled,
					})
					s.adminModelOpen = false
					s.adminModelEditID = ""
				})
				ui.Button(c, i18n.T("common.cancel")).OnClick(func() {
					s.adminModelOpen = false
					s.adminModelEditID = ""
				})
			})
		})
	})
}
