package views

import (
	"strconv"
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

type agentToolDraft struct {
	ToolID          string
	BuiltinKey      string
	Name            string
	ApprovalPolicy  string
	PolicyRulesJSON string
}

func (s *Shell) openAgentForm(detail hubclient.AgentDetail, st app.State) {
	s.adminAgentOpen = true
	s.adminAgentEditID = detail.ID
	s.adminAgentLoadedID = detail.ID
	s.adminAgentName = detail.Name
	s.adminAgentRole = strings.ToLower(strings.TrimSpace(detail.RoleType))
	if s.adminAgentRole == "" {
		s.adminAgentRole = "primary"
	}
	s.adminAgentModelID = detail.ModelID
	s.adminAgentSystemPrompt = detail.SystemPrompt
	s.adminAgentModelParams = compactJSONObject(detail.ModelParamsJSON)
	s.adminAgentMemoryPolicy = compactJSONObject(detail.MemoryPolicyJSON)
	s.adminAgentMaxSteps = "30"
	if detail.MaxSteps > 0 {
		s.adminAgentMaxSteps = strconv.Itoa(int(detail.MaxSteps))
	}
	s.adminAgentBudget = detail.DefaultBudgetUSD
	s.adminAgentDefault = detail.IsDefault
	s.adminAgentTools = make([]agentToolDraft, 0, len(detail.Tools))
	for _, tool := range detail.Tools {
		policy := strings.ToLower(strings.TrimSpace(tool.ApprovalPolicy))
		if policy == "" {
			policy = "require_approval"
		}
		s.adminAgentTools = append(s.adminAgentTools, agentToolDraft{
			ToolID:          tool.ToolID,
			BuiltinKey:      tool.BuiltinKey,
			Name:            tool.Name,
			ApprovalPolicy:  policy,
			PolicyRulesJSON: compactJSONObject(tool.PolicyRulesJSON),
		})
	}
}

func (s *Shell) closeAgentForm() {
	s.adminAgentOpen = false
	s.adminAgentEditID = ""
	s.adminAgentLoadedID = ""
	s.adminAgentTools = nil
}

// compactJSONObject hides an empty-object default in the form so optional
// JSON fields stay visually empty when nothing is configured.
func compactJSONObject(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" {
		return ""
	}
	return trimmed
}

func (s *Shell) adminAgentForm(c *ui.Context, st app.State) {
	t := c.Theme()
	title := i18n.T("admin.agents.new")
	if s.adminAgentEditID != "" {
		title = i18n.T("admin.agents.edit")
	}
	if s.adminAgentEditID != "" && s.adminAgentLoadedID != s.adminAgentEditID &&
		st.Admin.AgentDetail != nil && st.Admin.AgentDetail.ID == s.adminAgentEditID {
		s.openAgentForm(*st.Admin.AgentDetail, st)
	}
	if s.adminAgentEditID != "" && s.adminAgentLoadedID != s.adminAgentEditID {
		ui.Box(c).FillWidth().Padding(12, 14).Radius(10).Background(t.Surface).
			Border(1, t.Border).Children(func() {
			ui.Column(c).Gap(8).Children(func() {
				ui.Text(c, title).FontSize(11).Bold()
				if st.Admin.AgentDetailErr != "" {
					ui.Text(c, st.Admin.AgentDetailErr).FontSize(10).TextColor(t.Danger).Wrap()
				} else {
					ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
						ui.Spinner(c)
						ui.Text(c, i18n.T("admin.loading")).FontSize(10).TextColor(t.TextMuted)
					})
				}
				ui.Button(c, i18n.T("common.cancel")).OnClick(func() { s.closeAgentForm() })
			})
		})
		return
	}

	roleValues := agentRoleValues()
	roleLabels := agentRoleLabels()
	roleLabel := agentRoleLabel(s.adminAgentRole)
	if adminLabelIndex(roleLabels, roleLabel) < 0 {
		roleLabel = roleLabels[0]
	}

	modelLabels := make([]string, 0, len(st.Admin.Models)+1)
	modelIDs := make([]string, 0, len(st.Admin.Models)+1)
	foundModel := false
	for _, model := range st.Admin.Models {
		label := model.DisplayName
		if label == "" {
			label = model.ModelCode
		}
		if label == "" {
			label = model.ID
		}
		modelLabels = append(modelLabels, label)
		modelIDs = append(modelIDs, model.ID)
		if model.ID == s.adminAgentModelID {
			foundModel = true
		}
	}
	if s.adminAgentModelID != "" && !foundModel {
		modelLabels = append(modelLabels, s.adminAgentModelID)
		modelIDs = append(modelIDs, s.adminAgentModelID)
	}
	if len(modelLabels) == 0 {
		modelLabels = append(modelLabels, i18n.T("admin.catalog.none"))
		modelIDs = append(modelIDs, "")
	}
	modelLabel := modelLabels[0]
	for i, id := range modelIDs {
		if id == s.adminAgentModelID {
			modelLabel = modelLabels[i]
			break
		}
	}

	toolOptions := make([]string, 0, len(st.Admin.BuiltinTools))
	toolKeys := make([]string, 0, len(st.Admin.BuiltinTools))
	for _, tool := range st.Admin.BuiltinTools {
		if tool.BuiltinKey == "" {
			continue
		}
		label := tool.BuiltinKey
		if tool.Name != "" {
			label = tool.Name + " (" + tool.BuiltinKey + ")"
		}
		toolOptions = append(toolOptions, label)
		toolKeys = append(toolKeys, tool.BuiltinKey)
	}
	if len(toolOptions) == 0 {
		toolOptions = append(toolOptions, i18n.T("admin.catalog.none"))
		toolKeys = append(toolKeys, "")
	}

	ui.Box(c).FillWidth().Padding(12, 14).Radius(10).Background(t.Surface).
		Border(1, t.Border).Children(func() {
		ui.Column(c).Gap(8).Children(func() {
			ui.Text(c, title).FontSize(11).Bold()
			ui.Row(c).Gap(10).Wrap().Children(func() {
				ui.Field(c, i18n.T("admin.agents.name"), func() {
					ui.TextInput(c, &s.adminAgentName).Width(200)
				})
				ui.Field(c, i18n.T("admin.agents.role"), func() {
					ui.Select(c, &roleLabel, roleLabels).Width(140).OnChange(func() {
						idx := adminLabelIndex(roleLabels, roleLabel)
						if idx >= 0 && idx < len(roleValues) {
							s.adminAgentRole = roleValues[idx]
						}
					})
				})
				ui.Field(c, i18n.T("admin.agents.model"), func() {
					ui.Select(c, &modelLabel, modelLabels).Width(240).OnChange(func() {
						idx := adminLabelIndex(modelLabels, modelLabel)
						if idx >= 0 && idx < len(modelIDs) {
							s.adminAgentModelID = modelIDs[idx]
						}
					})
				})
			})
			ui.Field(c, i18n.T("admin.agents.systemPrompt"), func() {
				ui.TextArea(c, &s.adminAgentSystemPrompt).Height(80).FillWidth()
			})
			ui.Row(c).Gap(10).Wrap().Children(func() {
				ui.Field(c, i18n.T("admin.agents.modelParams"), func() {
					ui.TextInput(c, &s.adminAgentModelParams).Placeholder("{}").Width(240)
				})
				ui.Field(c, i18n.T("admin.agents.memoryPolicy"), func() {
					ui.TextInput(c, &s.adminAgentMemoryPolicy).Placeholder("{}").Width(240)
				})
				ui.Field(c, i18n.T("admin.agents.maxSteps"), func() {
					ui.TextInput(c, &s.adminAgentMaxSteps).Placeholder("30").Width(100)
				})
				ui.Field(c, i18n.T("admin.agents.budgetLabel"), func() {
					ui.TextInput(c, &s.adminAgentBudget).Placeholder("3.000000").Width(140)
				})
			})
			ui.Toggle(c, &s.adminAgentDefault, i18n.T("admin.agents.isDefault"))

			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, i18n.T("admin.agents.toolsTitle")).FontSize(10).Bold().Grow(1)
				ui.Button(c, i18n.T("admin.agents.addTool")).OnClick(func() {
					draft := agentToolDraft{ApprovalPolicy: "require_approval"}
					if len(toolKeys) > 0 && toolKeys[0] != "" {
						draft.BuiltinKey = toolKeys[0]
					}
					s.adminAgentTools = append(s.adminAgentTools, draft)
				})
			})
			if st.Admin.BuiltinToolsErr != "" {
				ui.Text(c, st.Admin.BuiltinToolsErr).FontSize(9).TextColor(t.Danger).Wrap()
			}
			if len(s.adminAgentTools) == 0 {
				ui.Text(c, i18n.T("admin.agents.noTools")).FontSize(9).TextColor(t.TextMuted)
			}
			for i := range s.adminAgentTools {
				idx := i
				draft := &s.adminAgentTools[idx]
				rowLabels := append([]string(nil), toolOptions...)
				rowKeys := append([]string(nil), toolKeys...)
				selectedLabel := rowLabels[0]
				matched := false
				if draft.BuiltinKey != "" {
					for j, key := range rowKeys {
						if key == draft.BuiltinKey {
							selectedLabel = rowLabels[j]
							matched = true
							break
						}
					}
					if !matched {
						rowLabels = append(rowLabels, draft.BuiltinKey)
						rowKeys = append(rowKeys, draft.BuiltinKey)
						selectedLabel = draft.BuiltinKey
						matched = true
					}
				} else if draft.ToolID != "" {
					label := i18n.T("admin.agents.customTool", shortID(draft.ToolID))
					rowLabels = append(rowLabels, label)
					rowKeys = append(rowKeys, "")
					selectedLabel = label
				}
				policyLabels := agentApprovalPolicyLabels()
				policyLabel := agentApprovalPolicyLabel(draft.ApprovalPolicy)
				if adminLabelIndex(policyLabels, policyLabel) < 0 {
					policyLabel = policyLabels[2]
				}
				ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
					ui.Select(c, &selectedLabel, rowLabels).Width(240).OnChange(func() {
						pick := adminLabelIndex(rowLabels, selectedLabel)
						if pick < 0 || pick >= len(rowKeys) {
							return
						}
						if idx >= len(s.adminAgentTools) {
							return
						}
						key := rowKeys[pick]
						s.adminAgentTools[idx].BuiltinKey = key
						if key != "" {
							s.adminAgentTools[idx].ToolID = ""
						}
					})
					ui.Select(c, &policyLabel, policyLabels).Width(170).OnChange(func() {
						if idx >= len(s.adminAgentTools) {
							return
						}
						pick := adminLabelIndex(policyLabels, policyLabel)
						if pick >= 0 && pick < len(agentApprovalPolicyValues()) {
							s.adminAgentTools[idx].ApprovalPolicy = agentApprovalPolicyValues()[pick]
						}
					})
					ui.TextInput(c, &s.adminAgentTools[idx].PolicyRulesJSON).Placeholder(i18n.T("admin.agents.policyRules")).Width(180)
					ui.Button(c, i18n.T("admin.agents.removeTool")).OnClick(func() {
						if idx < len(s.adminAgentTools) {
							s.adminAgentTools = append(s.adminAgentTools[:idx], s.adminAgentTools[idx+1:]...)
						}
					}).Label(i18n.T("admin.agents.removeToolLabel", idx+1))
				})
			}

			ui.Row(c).Gap(8).Children(func() {
				ui.Button(c, i18n.T("admin.catalog.save")).OnClick(func() {
					if s.Actions == nil {
						return
					}
					tools := make([]hubclient.AgentToolGrantInput, 0, len(s.adminAgentTools))
					for _, tool := range s.adminAgentTools {
						tools = append(tools, hubclient.AgentToolGrantInput{
							ToolID:          strings.TrimSpace(tool.ToolID),
							BuiltinKey:      strings.TrimSpace(tool.BuiltinKey),
							ApprovalPolicy:  strings.TrimSpace(tool.ApprovalPolicy),
							PolicyRulesJSON: strings.TrimSpace(tool.PolicyRulesJSON),
						})
					}
					s.Actions.SaveAgent(s.adminAgentEditID, hubclient.CreateAgentInput{
						Name:             strings.TrimSpace(s.adminAgentName),
						RoleType:         s.adminAgentRole,
						ModelID:          s.adminAgentModelID,
						SystemPrompt:     s.adminAgentSystemPrompt,
						ModelParamsJSON:  strings.TrimSpace(s.adminAgentModelParams),
						MemoryPolicyJSON: strings.TrimSpace(s.adminAgentMemoryPolicy),
						MaxSteps:         parsePositiveInt(s.adminAgentMaxSteps),
						DefaultBudgetUSD: strings.TrimSpace(s.adminAgentBudget),
						IsDefault:        s.adminAgentDefault,
						Tools:            tools,
					})
					s.closeAgentForm()
				})
				ui.Button(c, i18n.T("common.cancel")).OnClick(func() { s.closeAgentForm() })
			})
		})
	})
}

func agentRoleValues() []string {
	return []string{"primary", "subagent", "reviewer"}
}

func agentRoleLabels() []string {
	return []string{
		i18n.T("admin.agents.role.primary"),
		i18n.T("admin.agents.role.subagent"),
		i18n.T("admin.agents.role.reviewer"),
	}
}

func agentRoleLabel(role string) string {
	values := agentRoleValues()
	labels := agentRoleLabels()
	for i, value := range values {
		if strings.EqualFold(strings.TrimSpace(role), value) {
			return labels[i]
		}
	}
	return labels[0]
}

func agentApprovalPolicyValues() []string {
	return []string{"auto", "rule_based", "require_approval", "deny"}
}

func agentApprovalPolicyLabels() []string {
	return []string{
		i18n.T("admin.agents.approval.auto"),
		i18n.T("admin.agents.approval.rule_based"),
		i18n.T("admin.agents.approval.require_approval"),
		i18n.T("admin.agents.approval.deny"),
	}
}

func agentApprovalPolicyLabel(policy string) string {
	values := agentApprovalPolicyValues()
	labels := agentApprovalPolicyLabels()
	for i, value := range values {
		if strings.EqualFold(strings.TrimSpace(policy), value) {
			return labels[i]
		}
	}
	return labels[2]
}
