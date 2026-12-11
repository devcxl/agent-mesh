package views

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

// policyPanel configures the workspace classifier policy (issue #20). It is
// intentionally compact: the editable form sits above the two library panes so
// an operator can save a policy without losing the suggestion inbox.
func (s *Shell) policyPanel(c *ui.Context, st app.State, readOnly bool) {
	t := c.Theme()
	policy := st.Tags.Policy
	if !s.policySeen || s.policyVersion != policy.Policy.Version {
		s.policyEnabled = true
		s.policyOnCreate = true
		s.policyOnUpdate = true
		s.policyAllowNew = true
		s.policyAutoApply = false
		s.policyConfidence = "0.600"
		s.policyMaxTags = "5"
		s.policyKind = "llm_structured"
		s.policyStrategy = "json_multi_label"
		s.policyNotes = ""
		if policy.Exists {
			s.policyEnabled = policy.Policy.Enabled
			s.policyOnCreate = policy.Policy.ClassifyOnCreate
			s.policyOnUpdate = policy.Policy.ClassifyOnUpdate
			s.policyAllowNew = policy.Policy.AllowNewTagSuggestions
			s.policyAutoApply = policy.Policy.AutoApply
			if policy.Policy.MinConfidence != "" {
				s.policyConfidence = policy.Policy.MinConfidence
			}
			if policy.Policy.MaxTags > 0 {
				s.policyMaxTags = fmt.Sprint(policy.Policy.MaxTags)
			}
			if policy.Policy.ClassifierKind != "" {
				s.policyKind = policy.Policy.ClassifierKind
			}
			if policy.Policy.Strategy != "" {
				s.policyStrategy = policy.Policy.Strategy
			}
			s.policyNotes = policy.Policy.CustomInstructions
		}
		s.policySeen = true
		s.policyVersion = policy.Policy.Version
	}

	ui.Box(c).FillWidth().Padding(8, 10).Radius(8).Background(t.Surface).Border(1, t.Border).Children(func() {
		ui.Column(c).Gap(6).Children(func() {
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
				ui.Text(c, i18n.T("tags.policy.title")).FontSize(12).Bold()
				if policy.Exists {
					ui.Text(c, i18n.T("tags.policy.version", policy.Policy.Version)).FontSize(10).TextColor(t.TextMuted)
					if policy.Policy.ModelID != "" {
						ui.Text(c, i18n.T("tags.policy.model", shortID(policy.Policy.ModelID))).FontSize(10).TextColor(t.TextMuted)
					} else {
						ui.Text(c, i18n.T("tags.policy.noModel")).FontSize(10).TextColor(t.Warning)
					}
				} else {
					ui.Text(c, i18n.T("tags.policy.none")).FontSize(10).TextColor(t.TextMuted)
				}
				if policy.Loading {
					ui.Spinner(c)
				}
				ui.Box(c).Grow(1)
				ui.Button(c, i18n.T("tags.policy.refresh")).OnClick(func() {
					if s.Actions != nil {
						s.Actions.RefreshTaggingPolicy()
					}
				})
				save := ui.PrimaryButton(c, i18n.T("tags.policy.save")).Disabled(readOnly)
				save.OnClick(func() {
					if s.Actions == nil {
						return
					}
					maxTags, _ := strconv.Atoi(strings.TrimSpace(s.policyMaxTags))
					s.Actions.SaveTaggingPolicy(hubclient.TaggingPolicyInput{
						Enabled:                s.policyEnabled,
						ClassifyOnCreate:       s.policyOnCreate,
						ClassifyOnUpdate:       s.policyOnUpdate,
						AllowNewTagSuggestions: s.policyAllowNew,
						AutoApply:              s.policyAutoApply,
						MinConfidence:          s.policyConfidence,
						MaxTags:                int32(maxTags),
						ClassifierKind:         s.policyKind,
						Strategy:               s.policyStrategy,
						CustomInstructions:     s.policyNotes,
						ExpectedVersion:        policy.Policy.Version,
					})
				})
			})
			ui.Text(c, i18n.T("tags.policy.help")).FontSize(10).TextColor(t.TextMuted).Wrap()
			if policy.Err != "" {
				ui.Text(c, policy.Err).FontSize(10).TextColor(t.Danger).Wrap()
			}
			if policy.Notice != "" {
				ui.Text(c, policy.Notice).FontSize(10).TextColor(noticeColor(policy.Notice, t)).Wrap()
			}
			ui.Row(c).Gap(4).Wrap().Children(func() {
				s.policyToggle(c, i18n.T("tags.policy.enabledName"), &s.policyEnabled, readOnly)
				s.policyToggle(c, i18n.T("tags.policy.createName"), &s.policyOnCreate, readOnly)
				s.policyToggle(c, i18n.T("tags.policy.updateName"), &s.policyOnUpdate, readOnly)
				s.policyToggle(c, i18n.T("tags.policy.allowNewName"), &s.policyAllowNew, readOnly)
				s.policyToggle(c, i18n.T("tags.policy.autoApplyName"), &s.policyAutoApply, readOnly)
			})
			ui.Row(c).Gap(10).AlignItems(ui.Center).Wrap().Children(func() {
				ui.Field(c, i18n.T("tags.policy.minConfidence"), func() {
					ui.TextInput(c, &s.policyConfidence).Width(90).Disabled(readOnly)
				})
				ui.Field(c, i18n.T("tags.policy.maxTags"), func() {
					ui.TextInput(c, &s.policyMaxTags).Width(60).Disabled(readOnly)
				})
				ui.Text(c, i18n.T("tags.policy.kind")).FontSize(10).TextColor(t.TextMuted)
				for _, kind := range []string{"typesafe_systemone", "llm_structured"} {
					s.policyChoice(c, kind, s.policyKind == kind, readOnly, func() { s.policyKind = kind })
				}
				ui.Text(c, i18n.T("tags.policy.strategy")).FontSize(10).TextColor(t.TextMuted)
				for _, strategy := range []string{"per_tag_noul", "single_choice", "json_multi_label"} {
					s.policyChoice(c, strategy, s.policyStrategy == strategy, readOnly, func() { s.policyStrategy = strategy })
				}
			})
			ui.Field(c, i18n.T("tags.policy.instructions"), func() {
				ui.TextInput(c, &s.policyNotes).Placeholder(i18n.T("tags.policy.instructionsPlaceholder")).Width(520).Disabled(readOnly)
			})
		})
	})
}

func (s *Shell) policyToggle(c *ui.Context, name string, value *bool, readOnly bool) {
	t := c.Theme()
	state := i18n.T("tags.policy.off")
	if *value {
		state = i18n.T("tags.policy.on")
	}
	label := i18n.T("tags.policy.toggle", name, state)
	chip := ui.Box(c).Padding(2, 8).Radius(9).Background(t.Background).Border(1, t.Border)
	if *value {
		chip.Background(t.Accent)
	}
	if !readOnly {
		chip.OnClick(func() { *value = !*value })
	}
	chip.Children(func() {
		color := t.TextMuted
		if *value {
			color = t.AccentText
		}
		ui.Text(c, label).FontSize(10).TextColor(color)
	})
}

func (s *Shell) policyChoice(c *ui.Context, label string, selected, readOnly bool, apply func()) {
	t := c.Theme()
	chip := ui.Box(c).Padding(2, 8).Radius(9).Background(t.Background).Border(1, t.Border)
	if selected {
		chip.Background(t.Accent)
	}
	if !readOnly {
		chip.OnClick(apply)
	}
	chip.Children(func() {
		color := t.TextMuted
		if selected {
			color = t.AccentText
		}
		ui.Text(c, label).FontSize(10).TextColor(color)
	})
}
