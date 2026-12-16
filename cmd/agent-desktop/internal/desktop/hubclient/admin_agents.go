package hubclient

import (
	"context"
	"strings"
	"time"

	"connectrpc.com/connect"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	toolv1 "github.com/devcxl/agent-mesh/gen/proto/tool/v1"
)

// AgentToolGrant is one tool granted to an agent, with its approval policy.
type AgentToolGrant struct {
	ToolID          string
	BuiltinKey      string
	Name            string
	ApprovalPolicy  string
	PolicyRulesJSON string
}

// AgentDetail is the editable projection of a workspace agent.
type AgentDetail struct {
	ID               string
	WorkspaceID      string
	Name             string
	RoleType         string
	ModelID          string
	ModelDisplayName string
	SystemPrompt     string
	ModelParamsJSON  string
	MemoryPolicyJSON string
	MaxSteps         int32
	DefaultBudgetUSD string
	IsDefault        bool
	Tools            []AgentToolGrant
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// AgentToolGrantInput selects a tool by tool_id or builtin_key.
type AgentToolGrantInput struct {
	ToolID          string
	BuiltinKey      string
	ApprovalPolicy  string
	PolicyRulesJSON string
}

// CreateAgentInput is the create form payload. UpdateAgentInput is the same
// shape; updates always send every editable field and replace the tool set.
type CreateAgentInput struct {
	Name             string
	RoleType         string
	ModelID          string
	SystemPrompt     string
	ModelParamsJSON  string
	MemoryPolicyJSON string
	MaxSteps         int32
	DefaultBudgetUSD string
	IsDefault        bool
	Tools            []AgentToolGrantInput
}

// UpdateAgentInput is the edit form payload.
type UpdateAgentInput struct {
	Name             string
	RoleType         string
	ModelID          string
	SystemPrompt     string
	ModelParamsJSON  string
	MemoryPolicyJSON string
	MaxSteps         int32
	DefaultBudgetUSD string
	IsDefault        bool
	Tools            []AgentToolGrantInput
}

// BuiltinTool is one catalog entry for the agent tool picker.
type BuiltinTool struct {
	ID          string
	BuiltinKey  string
	Name        string
	Description string
	IsEnabled   bool
}

func agentToolGrantsFromProto(in []*adminv1.AgentToolGrant) []AgentToolGrant {
	out := make([]AgentToolGrant, 0, len(in))
	for _, grant := range in {
		if grant == nil {
			continue
		}
		out = append(out, AgentToolGrant{
			ToolID:          grant.GetToolId(),
			BuiltinKey:      grant.GetBuiltinKey(),
			Name:            grant.GetName(),
			ApprovalPolicy:  grant.GetApprovalPolicy(),
			PolicyRulesJSON: grant.GetPolicyRulesJson(),
		})
	}
	return out
}

func agentDetailFromProto(agent *adminv1.AgentDetail) AgentDetail {
	if agent == nil {
		return AgentDetail{}
	}
	return AgentDetail{
		ID:               agent.GetId(),
		WorkspaceID:      agent.GetWorkspaceId(),
		Name:             agent.GetName(),
		RoleType:         agent.GetRoleType(),
		ModelID:          agent.GetModelId(),
		ModelDisplayName: agent.GetModelDisplayName(),
		SystemPrompt:     agent.GetSystemPrompt(),
		ModelParamsJSON:  agent.GetModelParamsJson(),
		MemoryPolicyJSON: agent.GetMemoryPolicyJson(),
		MaxSteps:         agent.GetMaxSteps(),
		DefaultBudgetUSD: agent.GetDefaultBudgetUsd(),
		IsDefault:        agent.GetIsDefault(),
		Tools:            agentToolGrantsFromProto(agent.GetTools()),
		CreatedAt:        timestampTime(agent.GetCreatedAt()),
		UpdatedAt:        timestampTime(agent.GetUpdatedAt()),
	}
}

func agentToolInputsToProto(in []AgentToolGrantInput) []*adminv1.AgentToolGrantInput {
	out := make([]*adminv1.AgentToolGrantInput, 0, len(in))
	for _, tool := range in {
		out = append(out, &adminv1.AgentToolGrantInput{
			ToolId:          strings.TrimSpace(tool.ToolID),
			BuiltinKey:      strings.TrimSpace(tool.BuiltinKey),
			ApprovalPolicy:  strings.TrimSpace(tool.ApprovalPolicy),
			PolicyRulesJson: strings.TrimSpace(tool.PolicyRulesJSON),
		})
	}
	return out
}

// GetAgent returns one workspace agent with its editable tool grants.
func (c *Client) GetAgent(ctx context.Context, workspaceID, agentID string) (AgentDetail, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return AgentDetail{}, err
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[adminv1.GetAgentResponse], error) {
		return c.admin.GetAgent(ctx, c.withAuth(connect.NewRequest(&adminv1.GetAgentRequest{
			WorkspaceId: workspaceID,
			AgentId:     agentID,
		})))
	})
	if err != nil {
		return AgentDetail{}, mapCatalogError(err)
	}
	return agentDetailFromProto(resp.GetAgent()), nil
}

// CreateAgent creates a workspace-scoped agent.
func (c *Client) CreateAgent(ctx context.Context, workspaceID string, in CreateAgentInput) (AgentDetail, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return AgentDetail{}, err
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[adminv1.CreateAgentResponse], error) {
		return c.admin.CreateAgent(ctx, c.withAuth(connect.NewRequest(&adminv1.CreateAgentRequest{
			WorkspaceId:      workspaceID,
			Name:             strings.TrimSpace(in.Name),
			RoleType:         strings.TrimSpace(in.RoleType),
			ModelId:          strings.TrimSpace(in.ModelID),
			SystemPrompt:     in.SystemPrompt,
			ModelParamsJson:  strings.TrimSpace(in.ModelParamsJSON),
			MemoryPolicyJson: strings.TrimSpace(in.MemoryPolicyJSON),
			MaxSteps:         in.MaxSteps,
			DefaultBudgetUsd: strings.TrimSpace(in.DefaultBudgetUSD),
			IsDefault:        in.IsDefault,
			Tools:            agentToolInputsToProto(in.Tools),
		})))
	})
	if err != nil {
		return AgentDetail{}, mapCatalogError(err)
	}
	return agentDetailFromProto(resp.GetAgent()), nil
}

// UpdateAgent updates a workspace-scoped agent, replacing its tool grants.
func (c *Client) UpdateAgent(ctx context.Context, workspaceID, agentID string, in UpdateAgentInput) (AgentDetail, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return AgentDetail{}, err
	}
	name := strings.TrimSpace(in.Name)
	roleType := strings.TrimSpace(in.RoleType)
	modelID := strings.TrimSpace(in.ModelID)
	systemPrompt := in.SystemPrompt
	modelParams := strings.TrimSpace(in.ModelParamsJSON)
	memoryPolicy := strings.TrimSpace(in.MemoryPolicyJSON)
	maxSteps := in.MaxSteps
	budget := strings.TrimSpace(in.DefaultBudgetUSD)
	isDefault := in.IsDefault
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[adminv1.UpdateAgentResponse], error) {
		return c.admin.UpdateAgent(ctx, c.withAuth(connect.NewRequest(&adminv1.UpdateAgentRequest{
			WorkspaceId:      workspaceID,
			AgentId:          agentID,
			Name:             &name,
			RoleType:         &roleType,
			ModelId:          &modelID,
			SystemPrompt:     &systemPrompt,
			ModelParamsJson:  &modelParams,
			MemoryPolicyJson: &memoryPolicy,
			MaxSteps:         &maxSteps,
			DefaultBudgetUsd: &budget,
			IsDefault:        &isDefault,
			Tools:            agentToolInputsToProto(in.Tools),
			ReplaceTools:     true,
		})))
	})
	if err != nil {
		return AgentDetail{}, mapCatalogError(err)
	}
	return agentDetailFromProto(resp.GetAgent()), nil
}

// DeleteAgent deletes an unreferenced workspace agent.
func (c *Client) DeleteAgent(ctx context.Context, workspaceID, agentID string) (bool, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return false, err
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[adminv1.DeleteAgentResponse], error) {
		return c.admin.DeleteAgent(ctx, c.withAuth(connect.NewRequest(&adminv1.DeleteAgentRequest{
			WorkspaceId: workspaceID,
			AgentId:     agentID,
		})))
	})
	if err != nil {
		return false, mapCatalogError(err)
	}
	return resp.GetDeleted(), nil
}

// ListBuiltinCatalog lists the builtin tools available to the tool picker.
func (c *Client) ListBuiltinCatalog(ctx context.Context, workspaceID string) ([]BuiltinTool, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return nil, err
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[toolv1.ListBuiltinCatalogResponse], error) {
		return c.tools.ListBuiltinCatalog(ctx, c.withAuth(connect.NewRequest(&toolv1.ListBuiltinCatalogRequest{
			WorkspaceId: strings.TrimSpace(workspaceID),
		})))
	})
	if err != nil {
		return nil, mapCatalogError(err)
	}
	out := make([]BuiltinTool, 0, len(resp.GetTools()))
	for _, tool := range resp.GetTools() {
		if tool == nil {
			continue
		}
		out = append(out, BuiltinTool{
			ID:          tool.GetId(),
			BuiltinKey:  tool.GetBuiltinKey(),
			Name:        tool.GetName(),
			Description: tool.GetDescription(),
			IsEnabled:   tool.GetIsEnabled(),
		})
	}
	return out, nil
}
