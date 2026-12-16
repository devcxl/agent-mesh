package app

import (
	"strings"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

// LoadAgent fetches one workspace agent's full editable projection.
func (a *App) LoadAgent(agentID string) {
	api, workspaceID, epoch, ok := a.adminContext()
	if !ok {
		return
	}
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.agentRequired") })
		return
	}
	a.update(func(s *State) {
		s.Admin.AgentDetail = nil
		s.Admin.AgentDetailLoading = true
		s.Admin.AgentDetailErr = ""
	})
	go func() {
		ctx, cancel := a.actionContext(25 * time.Second)
		defer cancel()
		detail, err := api.GetAgent(ctx, workspaceID, agentID)
		if err != nil {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.AgentDetailLoading = false
				s.Admin.AgentDetailErr = i18n.T("admin.error.load", hubclient.DescribeError(err))
			})
			return
		}
		a.updateAdmin(workspaceID, epoch, func(s *State) {
			s.Admin.AgentDetail = &detail
			s.Admin.AgentDetailLoading = false
			s.Admin.AgentDetailErr = ""
		})
	}()
}

// SaveAgent creates (empty agentID) or updates a workspace agent. Updates send
// every editable field and replace the full tool grant set.
func (a *App) SaveAgent(agentID string, in hubclient.CreateAgentInput) {
	api, workspaceID, epoch, ok := a.adminContext()
	if !ok {
		return
	}
	agentID = strings.TrimSpace(agentID)
	in.Name = strings.TrimSpace(in.Name)
	in.RoleType = strings.ToLower(strings.TrimSpace(in.RoleType))
	if in.RoleType == "" {
		in.RoleType = "primary"
	}
	in.ModelID = strings.TrimSpace(in.ModelID)
	in.ModelParamsJSON = strings.TrimSpace(in.ModelParamsJSON)
	in.MemoryPolicyJSON = strings.TrimSpace(in.MemoryPolicyJSON)
	in.DefaultBudgetUSD = strings.TrimSpace(in.DefaultBudgetUSD)
	if in.MaxSteps == 0 && agentID == "" {
		in.MaxSteps = 30
	}
	switch {
	case in.Name == "":
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.agentNameRequired") })
		return
	case !validAgentRole(in.RoleType):
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.agentRole") })
		return
	case in.ModelID == "":
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.modelRequired") })
		return
	case in.MaxSteps < 1 || in.MaxSteps > 200:
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.maxSteps") })
		return
	}
	if err := hubclient.ValidateUSD(in.DefaultBudgetUSD); err != nil {
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.invalidUSD") })
		return
	}
	if err := hubclient.ValidateJSONObject(in.ModelParamsJSON); err != nil {
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.invalidJSON") })
		return
	}
	if err := hubclient.ValidateJSONObject(in.MemoryPolicyJSON); err != nil {
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.invalidJSON") })
		return
	}
	tools := make([]hubclient.AgentToolGrantInput, 0, len(in.Tools))
	for _, tool := range in.Tools {
		tool.ToolID = strings.TrimSpace(tool.ToolID)
		tool.BuiltinKey = strings.TrimSpace(tool.BuiltinKey)
		tool.ApprovalPolicy = strings.ToLower(strings.TrimSpace(tool.ApprovalPolicy))
		tool.PolicyRulesJSON = strings.TrimSpace(tool.PolicyRulesJSON)
		if tool.ApprovalPolicy == "" {
			tool.ApprovalPolicy = "require_approval"
		}
		if tool.ToolID == "" && tool.BuiltinKey == "" {
			a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.agentToolRequired") })
			return
		}
		if !validAgentApprovalPolicy(tool.ApprovalPolicy) {
			a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.agentApproval") })
			return
		}
		if err := hubclient.ValidateJSONObject(tool.PolicyRulesJSON); err != nil {
			a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.invalidJSON") })
			return
		}
		tools = append(tools, tool)
	}
	in.Tools = tools
	a.update(func(s *State) { s.Admin.Err = ""; s.Admin.Notice = "" })
	go func() {
		ctx, cancel := a.actionContext(25 * time.Second)
		defer cancel()
		var (
			detail hubclient.AgentDetail
			err    error
		)
		if agentID == "" {
			detail, err = api.CreateAgent(ctx, workspaceID, in)
		} else {
			detail, err = api.UpdateAgent(ctx, workspaceID, agentID, hubclient.UpdateAgentInput{
				Name:             in.Name,
				RoleType:         in.RoleType,
				ModelID:          in.ModelID,
				SystemPrompt:     in.SystemPrompt,
				ModelParamsJSON:  in.ModelParamsJSON,
				MemoryPolicyJSON: in.MemoryPolicyJSON,
				MaxSteps:         in.MaxSteps,
				DefaultBudgetUSD: in.DefaultBudgetUSD,
				IsDefault:        in.IsDefault,
				Tools:            in.Tools,
			})
		}
		if err != nil {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.Err = adminCatalogError("admin.error.saveAgent", err)
			})
			return
		}
		key := "admin.notice.agentCreated"
		if agentID != "" {
			key = "admin.notice.agentUpdated"
		}
		name := detail.Name
		if name == "" {
			name = in.Name
		}
		a.updateAdmin(workspaceID, epoch, func(s *State) {
			s.Admin.Notice = i18n.T(key, name)
		})
		a.RefreshAdmin()
	}()
}

// DeleteAgent deletes an unreferenced workspace agent. The caller confirms
// first in the UI.
func (a *App) DeleteAgent(agentID string) {
	api, workspaceID, epoch, ok := a.adminContext()
	if !ok {
		return
	}
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		a.update(func(s *State) { s.Admin.Err = i18n.T("admin.error.agentRequired") })
		return
	}
	a.update(func(s *State) { s.Admin.Err = ""; s.Admin.Notice = "" })
	go func() {
		ctx, cancel := a.actionContext(25 * time.Second)
		defer cancel()
		deleted, err := api.DeleteAgent(ctx, workspaceID, agentID)
		if err != nil {
			a.updateAdmin(workspaceID, epoch, func(s *State) {
				s.Admin.Err = adminCatalogError("admin.error.deleteAgent", err)
			})
			return
		}
		a.updateAdmin(workspaceID, epoch, func(s *State) {
			if deleted {
				s.Admin.Notice = i18n.T("admin.notice.agentDeleted")
			}
		})
		a.RefreshAdmin()
	}()
}

// RequestDeleteAgent opens the agent deletion confirmation.
func (a *App) RequestDeleteAgent(agentID string) {
	a.update(func(s *State) {
		s.Admin.Confirm = &AdminConfirm{Kind: AdminConfirmDeleteAgent, AgentID: agentID}
	})
}

func validAgentRole(value string) bool {
	switch value {
	case "primary", "subagent", "reviewer":
		return true
	default:
		return false
	}
}

func validAgentApprovalPolicy(value string) bool {
	switch value {
	case "auto", "rule_based", "require_approval", "deny":
		return true
	default:
		return false
	}
}
