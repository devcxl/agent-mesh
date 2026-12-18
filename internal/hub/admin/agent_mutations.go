package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/types/known/timestamppb"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	"github.com/devcxl/agent-mesh/internal/hub/agentcfg"
	"github.com/devcxl/agent-mesh/internal/hub/audit"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

func agentIDFromRequest(raw string) (uuid.UUID, error) {
	parsed, err := uuid.Parse(strings.TrimSpace(raw))
	if err != nil || parsed == uuid.Nil {
		return uuid.Nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid agent_id"))
	}
	return parsed, nil
}

func modelIDFromRequest(raw string) (uuid.UUID, error) {
	parsed, err := uuid.Parse(strings.TrimSpace(raw))
	if err != nil || parsed == uuid.Nil {
		return uuid.Nil, connect.NewError(connect.CodeInvalidArgument, errors.New("valid model_id is required"))
	}
	return parsed, nil
}

func agentToolSpecs(in []*adminv1.AgentToolGrantInput) []agentcfg.ToolSpec {
	out := make([]agentcfg.ToolSpec, 0, len(in))
	for _, grant := range in {
		if grant == nil {
			continue
		}
		rules := json.RawMessage(grant.GetPolicyRulesJson())
		if typed := policyRulesJSONFromInput(grant.GetPolicyRules()); len(typed) > 0 {
			rules = typed
		}
		out = append(out, agentcfg.ToolSpec{
			ToolID:         grant.GetToolId(),
			BuiltinKey:     grant.GetBuiltinKey(),
			ApprovalPolicy: grant.GetApprovalPolicy(),
			PolicyRules:    rules,
		})
	}
	return out
}

func policyRulesJSONFromInput(rules *adminv1.ToolPolicyRules) json.RawMessage {
	if rules == nil {
		return nil
	}
	m := make(map[string]any)
	if v := rules.GetAllowCmdPrefixes(); len(v) > 0 {
		m["allow_cmd_prefixes"] = v
	}
	if v := rules.GetDenyCmdPrefixes(); len(v) > 0 {
		m["deny_cmd_prefixes"] = v
	}
	if v := rules.GetAllowPaths(); len(v) > 0 {
		m["allow_paths"] = v
	}
	if v := rules.GetDenyPaths(); len(v) > 0 {
		m["deny_paths"] = v
	}
	if v := rules.GetAllowDomains(); len(v) > 0 {
		m["allow_domains"] = v
	}
	if v := rules.GetDenyDomains(); len(v) > 0 {
		m["deny_domains"] = v
	}
	if v := rules.GetDenyPatterns(); len(v) > 0 {
		m["deny_patterns"] = v
	}
	if rules.RequireConfirmation != nil {
		m["require_confirmation"] = rules.GetRequireConfirmation()
	}
	if rules.MaxTimeoutSeconds != nil {
		m["max_timeout_seconds"] = rules.GetMaxTimeoutSeconds()
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil
	}
	return b
}

func policyRulesFromJSON(raw []byte) *adminv1.ToolPolicyRules {
	if len(raw) == 0 {
		return nil
	}
	type policyRulesDisk struct {
		AllowCmdPrefixes    []string `json:"allow_cmd_prefixes"`
		DenyCmdPrefixes     []string `json:"deny_cmd_prefixes"`
		AllowPaths          []string `json:"allow_paths"`
		DenyPaths           []string `json:"deny_paths"`
		AllowDomains        []string `json:"allow_domains"`
		DenyDomains         []string `json:"deny_domains"`
		DenyPatterns        []string `json:"deny_patterns"`
		RequireConfirmation *bool    `json:"require_confirmation"`
		MaxTimeoutSeconds   *int32   `json:"max_timeout_seconds"`
	}
	var disk policyRulesDisk
	if err := json.Unmarshal(raw, &disk); err != nil {
		return nil
	}
	if len(disk.AllowCmdPrefixes) == 0 && len(disk.DenyCmdPrefixes) == 0 &&
		len(disk.AllowPaths) == 0 && len(disk.DenyPaths) == 0 &&
		len(disk.AllowDomains) == 0 && len(disk.DenyDomains) == 0 &&
		len(disk.DenyPatterns) == 0 && disk.RequireConfirmation == nil && disk.MaxTimeoutSeconds == nil {
		return nil
	}
	return &adminv1.ToolPolicyRules{
		AllowCmdPrefixes:    disk.AllowCmdPrefixes,
		DenyCmdPrefixes:     disk.DenyCmdPrefixes,
		AllowPaths:          disk.AllowPaths,
		DenyPaths:           disk.DenyPaths,
		AllowDomains:        disk.AllowDomains,
		DenyDomains:         disk.DenyDomains,
		DenyPatterns:        disk.DenyPatterns,
		RequireConfirmation: disk.RequireConfirmation,
		MaxTimeoutSeconds:   disk.MaxTimeoutSeconds,
	}
}

func ensureModelExistsTx(ctx context.Context, tx pgx.Tx, workspaceID, modelID uuid.UUID) error {
	var exists bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM models
			WHERE id = $1 AND (workspace_id IS NULL OR workspace_id = $2)
		)`, modelID, workspaceID).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("model_id not found in workspace or global catalog"))
	}
	return nil
}

func isPGCode(err error, code string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == code
}

func mapAgentWriteError(err error, action string) error {
	if err == nil {
		return nil
	}
	var connectErr *connect.Error
	if errors.As(err, &connectErr) {
		return connectErr
	}
	if isPGCode(err, "23505") {
		return connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("agent %s conflict: name already exists in workspace", action))
	}
	if isPGCode(err, "23503") {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("agent %s rejected: referenced record or model is missing", action))
	}
	return err
}

func loadAgentDetailTx(ctx context.Context, tx pgx.Tx, workspaceID, agentID uuid.UUID) (*adminv1.AgentDetail, error) {
	var (
		id, modelID            uuid.UUID
		wsID                   uuid.UUID
		name, roleType, prompt string
		modelDisplay           string
		modelParams, memPolicy []byte
		maxSteps               int32
		budget                 pgtype.Numeric
		isDefault              bool
		createdAt, updatedAt   time.Time
	)
	err := tx.QueryRow(ctx, `
		SELECT
			a.id, a.workspace_id, a.name, a.role_type, a.model_id,
			COALESCE(m.display_name, ''), a.system_prompt, a.model_params,
			a.memory_policy, a.max_steps, a.default_budget_usd, a.is_default,
			a.created_at, a.updated_at
		FROM agents a
		LEFT JOIN models m ON m.id = a.model_id
		WHERE a.id = $1 AND a.workspace_id = $2`,
		agentID, workspaceID,
	).Scan(
		&id, &wsID, &name, &roleType, &modelID,
		&modelDisplay, &prompt, &modelParams,
		&memPolicy, &maxSteps, &budget, &isDefault,
		&createdAt, &updatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("agent not found in workspace"))
		}
		return nil, err
	}
	amt, err := protocol.FromPGNumeric(budget)
	if err != nil {
		return nil, fmt.Errorf("convert agent default_budget_usd: %w", err)
	}

	rows, err := tx.Query(ctx, `
		SELECT at.tool_id, COALESCE(t.builtin_key, ''), COALESCE(t.name, ''),
		       at.approval_policy, at.policy_rules
		FROM agent_tools at
		LEFT JOIN tools t ON t.id = at.tool_id
		WHERE at.agent_id = $1
		ORDER BY COALESCE(t.builtin_key, '') ASC, COALESCE(t.name, '') ASC, at.tool_id ASC`,
		agentID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	detail := &adminv1.AgentDetail{
		Id:               id.String(),
		WorkspaceId:      wsID.String(),
		Name:             name,
		RoleType:         roleType,
		ModelId:          modelID.String(),
		ModelDisplayName: modelDisplay,
		SystemPrompt:     prompt,
		ModelParamsJson:  string(modelParams),
		MemoryPolicyJson: string(memPolicy),
		MaxSteps:         maxSteps,
		DefaultBudgetUsd: amt.String(),
		IsDefault:        isDefault,
		CreatedAt:        timestamppb.New(createdAt),
		UpdatedAt:        timestamppb.New(updatedAt),
	}
	for rows.Next() {
		var (
			toolID               uuid.UUID
			builtinKey, toolName string
			approvalPolicy       string
			policyRules          []byte
		)
		if err := rows.Scan(&toolID, &builtinKey, &toolName, &approvalPolicy, &policyRules); err != nil {
			return nil, err
		}
		detail.Tools = append(detail.Tools, &adminv1.AgentToolGrant{
			ToolId:          toolID.String(),
			BuiltinKey:      builtinKey,
			Name:            toolName,
			ApprovalPolicy:  approvalPolicy,
			PolicyRulesJson: string(policyRules),
			PolicyRules:     policyRulesFromJSON(policyRules),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return detail, nil
}

func replaceAgentToolsTx(ctx context.Context, tx pgx.Tx, agentID uuid.UUID, tools []agentcfg.ResolvedToolSpec) error {
	if _, err := tx.Exec(ctx, `DELETE FROM agent_tools WHERE agent_id = $1`, agentID); err != nil {
		return err
	}
	for _, tool := range tools {
		if _, err := tx.Exec(ctx, `
			INSERT INTO agent_tools (agent_id, tool_id, approval_policy, policy_rules)
			VALUES ($1, $2, $3, $4)`,
			agentID, tool.ToolID, tool.ApprovalPolicy, tool.PolicyRules,
		); err != nil {
			return err
		}
	}
	return nil
}

func recordAgentAudit(
	ctx context.Context,
	tx pgx.Tx,
	userID, workspaceID, agentID uuid.UUID,
	eventType, summary string,
	payload any,
) error {
	ws := workspaceID
	rid := agentID
	return audit.RecordTx(ctx, tx, audit.Event{
		WorkspaceID:  &ws,
		Source:       audit.SourceCatalog,
		EventType:    eventType,
		Actor:        audit.UserActor(userID),
		ResourceType: "agent",
		ResourceID:   &rid,
		Summary:      summary,
		Payload:      payload,
	})
}

// GetAgent returns one workspace agent with its editable tool grants.
func (s *Service) GetAgent(
	ctx context.Context,
	req *connect.Request[adminv1.GetAgentRequest],
) (*connect.Response[adminv1.GetAgentResponse], error) {
	p, err := requireUserPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	wsID, err := resolveWorkspaceID(p, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	agentID, err := agentIDFromRequest(req.Msg.GetAgentId())
	if err != nil {
		return nil, err
	}

	var detail *adminv1.AgentDetail
	txErr := s.withWorkspaceRead(ctx, *p.UserID, wsID, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		detail, err = loadAgentDetailTx(ctx, tx, wsID, agentID)
		return err
	})
	if txErr != nil {
		return nil, adminTxError(txErr, "get agent failed")
	}
	return connect.NewResponse(&adminv1.GetAgentResponse{Agent: detail}), nil
}

// CreateAgent creates a workspace-scoped agent and its tool grants.
func (s *Service) CreateAgent(
	ctx context.Context,
	req *connect.Request[adminv1.CreateAgentRequest],
) (*connect.Response[adminv1.CreateAgentResponse], error) {
	p, err := requireUserPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	wsID, err := resolveWorkspaceID(p, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	name, err := agentcfg.NormalizeName(req.Msg.GetName())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	roleType, err := agentcfg.NormalizeRoleType(req.Msg.GetRoleType(), "primary")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	modelID, err := modelIDFromRequest(req.Msg.GetModelId())
	if err != nil {
		return nil, err
	}
	maxSteps := req.Msg.GetMaxSteps()
	if maxSteps == 0 {
		maxSteps = agentcfg.DefaultMaxSteps
	}
	if err := agentcfg.ValidateMaxSteps(maxSteps); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	budget := agentcfg.DefaultBudgetUSD
	if strings.TrimSpace(req.Msg.GetDefaultBudgetUsd()) != "" {
		budget, err = agentcfg.ParseBudget(req.Msg.GetDefaultBudgetUsd())
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
	}
	prompt, _ := protocol.DefaultRedactor.RedactText(req.Msg.GetSystemPrompt())
	modelParams, err := agentcfg.NormalizeRedactedJSON(json.RawMessage(req.Msg.GetModelParamsJson()), "model_params")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	memoryPolicy, err := agentcfg.NormalizeRedactedJSON(json.RawMessage(req.Msg.GetMemoryPolicyJson()), "memory_policy")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	specs := agentToolSpecs(req.Msg.GetTools())

	var detail *adminv1.AgentDetail
	txErr := s.withWorkspaceWrite(ctx, *p.UserID, wsID, func(ctx context.Context, tx pgx.Tx) error {
		if err := ensureModelExistsTx(ctx, tx, wsID, modelID); err != nil {
			return err
		}
		resolvedTools, err := agentcfg.ResolveToolSpecsTx(ctx, tx, wsID, specs)
		if err != nil {
			return err
		}
		if req.Msg.GetIsDefault() {
			if _, err := tx.Exec(ctx, `UPDATE agents SET is_default = false WHERE workspace_id = $1 AND is_default = true`, wsID); err != nil {
				return err
			}
		}
		var agentID uuid.UUID
		err = tx.QueryRow(ctx, `
			INSERT INTO agents (
				workspace_id, name, role_type, model_id, system_prompt,
				model_params, memory_policy, max_steps, default_budget_usd, is_default
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
			RETURNING id`,
			wsID, name, roleType, modelID, prompt,
			modelParams, memoryPolicy, maxSteps, budget.ToPGNumeric(), req.Msg.GetIsDefault(),
		).Scan(&agentID)
		if err != nil {
			return mapAgentWriteError(err, "create")
		}
		if err := replaceAgentToolsTx(ctx, tx, agentID, resolvedTools); err != nil {
			return err
		}
		if err := recordAgentAudit(ctx, tx, *p.UserID, wsID, agentID, "agent.created", "agent created", map[string]any{
			"name":       name,
			"role_type":  roleType,
			"is_default": req.Msg.GetIsDefault(),
			"tool_count": len(resolvedTools),
		}); err != nil {
			return err
		}
		detail, err = loadAgentDetailTx(ctx, tx, wsID, agentID)
		return err
	})
	if txErr != nil {
		return nil, adminTxError(txErr, "create agent failed")
	}
	return connect.NewResponse(&adminv1.CreateAgentResponse{Agent: detail}), nil
}

// UpdateAgent partially updates a workspace-scoped agent.
func (s *Service) UpdateAgent(
	ctx context.Context,
	req *connect.Request[adminv1.UpdateAgentRequest],
) (*connect.Response[adminv1.UpdateAgentResponse], error) {
	p, err := requireUserPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	wsID, err := resolveWorkspaceID(p, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	agentID, err := agentIDFromRequest(req.Msg.GetAgentId())
	if err != nil {
		return nil, err
	}

	var detail *adminv1.AgentDetail
	txErr := s.withWorkspaceWrite(ctx, *p.UserID, wsID, func(ctx context.Context, tx pgx.Tx) error {
		var (
			curName, curRole, curPrompt string
			curModelID                  uuid.UUID
			curParams, curMemPolicy     []byte
			curMaxSteps                 int32
			curBudget                   pgtype.Numeric
			curDefault                  bool
		)
		err := tx.QueryRow(ctx, `
			SELECT name, role_type, model_id, system_prompt, model_params,
			       memory_policy, max_steps, default_budget_usd, is_default
			FROM agents
			WHERE id = $1 AND workspace_id = $2
			FOR UPDATE`,
			agentID, wsID,
		).Scan(
			&curName, &curRole, &curModelID, &curPrompt, &curParams,
			&curMemPolicy, &curMaxSteps, &curBudget, &curDefault,
		)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("agent not found in workspace"))
			}
			return err
		}

		changed := make([]string, 0, 8)
		if req.Msg.Name != nil {
			name, err := agentcfg.NormalizeName(req.Msg.GetName())
			if err != nil {
				return connect.NewError(connect.CodeInvalidArgument, err)
			}
			if name != curName {
				changed = append(changed, "name")
			}
			curName = name
		}
		if req.Msg.RoleType != nil {
			roleType, err := agentcfg.NormalizeRoleType(req.Msg.GetRoleType(), "")
			if err != nil {
				return connect.NewError(connect.CodeInvalidArgument, err)
			}
			if roleType != curRole {
				changed = append(changed, "role_type")
			}
			curRole = roleType
		}
		if req.Msg.ModelId != nil {
			modelID, err := modelIDFromRequest(req.Msg.GetModelId())
			if err != nil {
				return err
			}
			if err := ensureModelExistsTx(ctx, tx, wsID, modelID); err != nil {
				return err
			}
			if modelID != curModelID {
				changed = append(changed, "model_id")
			}
			curModelID = modelID
		}
		if req.Msg.SystemPrompt != nil {
			prompt, _ := protocol.DefaultRedactor.RedactText(req.Msg.GetSystemPrompt())
			if prompt != curPrompt {
				changed = append(changed, "system_prompt")
			}
			curPrompt = prompt
		}
		if req.Msg.ModelParamsJson != nil {
			params, err := agentcfg.NormalizeRedactedJSON(json.RawMessage(req.Msg.GetModelParamsJson()), "model_params")
			if err != nil {
				return connect.NewError(connect.CodeInvalidArgument, err)
			}
			if string(params) != string(curParams) {
				changed = append(changed, "model_params")
			}
			curParams = params
		}
		if req.Msg.MemoryPolicyJson != nil {
			policy, err := agentcfg.NormalizeRedactedJSON(json.RawMessage(req.Msg.GetMemoryPolicyJson()), "memory_policy")
			if err != nil {
				return connect.NewError(connect.CodeInvalidArgument, err)
			}
			if string(policy) != string(curMemPolicy) {
				changed = append(changed, "memory_policy")
			}
			curMemPolicy = policy
		}
		if req.Msg.MaxSteps != nil {
			if err := agentcfg.ValidateMaxSteps(req.Msg.GetMaxSteps()); err != nil {
				return connect.NewError(connect.CodeInvalidArgument, err)
			}
			if req.Msg.GetMaxSteps() != curMaxSteps {
				changed = append(changed, "max_steps")
			}
			curMaxSteps = req.Msg.GetMaxSteps()
		}
		if req.Msg.DefaultBudgetUsd != nil {
			budget, err := agentcfg.ParseBudget(req.Msg.GetDefaultBudgetUsd())
			if err != nil {
				return connect.NewError(connect.CodeInvalidArgument, err)
			}
			curBudget = budget.ToPGNumeric()
			changed = append(changed, "default_budget_usd")
		}
		if req.Msg.IsDefault != nil {
			if req.Msg.GetIsDefault() != curDefault {
				changed = append(changed, "is_default")
			}
			curDefault = req.Msg.GetIsDefault()
		}

		var resolvedTools []agentcfg.ResolvedToolSpec
		if req.Msg.GetReplaceTools() {
			resolvedTools, err = agentcfg.ResolveToolSpecsTx(ctx, tx, wsID, agentToolSpecs(req.Msg.GetTools()))
			if err != nil {
				return err
			}
			changed = append(changed, "tools")
		}
		if curDefault {
			if _, err := tx.Exec(ctx, `
				UPDATE agents SET is_default = false
				WHERE workspace_id = $1 AND is_default = true AND id <> $2`,
				wsID, agentID,
			); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `
			UPDATE agents
			SET name = $3,
			    role_type = $4,
			    model_id = $5,
			    system_prompt = $6,
			    model_params = $7,
			    memory_policy = $8,
			    max_steps = $9,
			    default_budget_usd = $10,
			    is_default = $11
			WHERE id = $1 AND workspace_id = $2`,
			agentID, wsID, curName, curRole, curModelID, curPrompt,
			curParams, curMemPolicy, curMaxSteps, curBudget, curDefault,
		); err != nil {
			return mapAgentWriteError(err, "update")
		}
		if req.Msg.GetReplaceTools() {
			if err := replaceAgentToolsTx(ctx, tx, agentID, resolvedTools); err != nil {
				return err
			}
		}
		if err := recordAgentAudit(ctx, tx, *p.UserID, wsID, agentID, "agent.updated", "agent updated", map[string]any{
			"changed_fields": changed,
		}); err != nil {
			return err
		}
		detail, err = loadAgentDetailTx(ctx, tx, wsID, agentID)
		return err
	})
	if txErr != nil {
		return nil, adminTxError(txErr, "update agent failed")
	}
	return connect.NewResponse(&adminv1.UpdateAgentResponse{Agent: detail}), nil
}

// DeleteAgent deletes an unreferenced workspace-scoped agent.
func (s *Service) DeleteAgent(
	ctx context.Context,
	req *connect.Request[adminv1.DeleteAgentRequest],
) (*connect.Response[adminv1.DeleteAgentResponse], error) {
	p, err := requireUserPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	wsID, err := resolveWorkspaceID(p, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	agentID, err := agentIDFromRequest(req.Msg.GetAgentId())
	if err != nil {
		return nil, err
	}

	txErr := s.withWorkspaceWrite(ctx, *p.UserID, wsID, func(ctx context.Context, tx pgx.Tx) error {
		var name string
		err := tx.QueryRow(ctx, `
			SELECT name FROM agents WHERE id = $1 AND workspace_id = $2 FOR UPDATE`,
			agentID, wsID,
		).Scan(&name)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("agent not found in workspace"))
			}
			return err
		}
		var referenced bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS(SELECT 1 FROM sessions WHERE agent_id = $1)
			    OR EXISTS(SELECT 1 FROM agent_delegations WHERE source_agent_id = $1 OR target_agent_id = $1)`,
			agentID,
		).Scan(&referenced); err != nil {
			return err
		}
		if referenced {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("agent is referenced by sessions or delegations and cannot be deleted"))
		}
		if _, err := tx.Exec(ctx, `DELETE FROM agents WHERE id = $1 AND workspace_id = $2`, agentID, wsID); err != nil {
			if isPGCode(err, "23503") {
				return connect.NewError(connect.CodeFailedPrecondition, errors.New("agent is referenced by other records and cannot be deleted"))
			}
			return err
		}
		return recordAgentAudit(ctx, tx, *p.UserID, wsID, agentID, "agent.deleted", "agent deleted", map[string]any{
			"name": name,
		})
	})
	if txErr != nil {
		return nil, adminTxError(txErr, "delete agent failed")
	}
	return connect.NewResponse(&adminv1.DeleteAgentResponse{Deleted: true}), nil
}
