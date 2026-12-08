package builtin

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
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/devcxl/agent-mesh/internal/protocol"
)

func (e *Executor) registerAgentHandlers() {
	e.RegisterHandlerFunc("agent_list", handleAgentList)
	e.RegisterHandlerFunc("agent_create", handleAgentCreate)
	e.RegisterHandlerFunc("agent_update", handleAgentUpdate)
}

// AgentToolSpec specifies a tool grant requested for agent_create / agent_update.
type AgentToolSpec struct {
	ToolID         string          `json:"tool_id,omitempty"`
	BuiltinKey     string          `json:"builtin_key,omitempty"`
	ApprovalPolicy string          `json:"approval_policy,omitempty"`
	PolicyRules    json.RawMessage `json:"policy_rules,omitempty"`
}

// ResolvedAgentToolSpec holds a validated tool UUID and approval policy.
type ResolvedAgentToolSpec struct {
	ToolID         uuid.UUID
	ApprovalPolicy string
	PolicyRules    []byte
}

func approvalPolicyRank(policy string) (int, bool) {
	switch policy {
	case "deny":
		return 0, true
	case "require_approval":
		return 1, true
	case "rule_based":
		return 2, true
	case "auto":
		return 3, true
	default:
		return -1, false
	}
}

// ValidateAgentToolSubset enforces that requestedTools is a strict non-escalating subset
// of callerAllowed (both by tool membership and approval_policy strength).
func ValidateAgentToolSubset(callerAllowed map[uuid.UUID]AgentToolGrant, requested []ResolvedAgentToolSpec) error {
	for _, req := range requested {
		reqRank, ok := approvalPolicyRank(req.ApprovalPolicy)
		if !ok {
			return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid approval_policy %q", req.ApprovalPolicy))
		}
		if req.ApprovalPolicy == "deny" {
			continue
		}
		grant, allowed := callerAllowed[req.ToolID]
		if !allowed {
			return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("%w: tool %s is not in caller/session allowed tool set", ErrPrivilegeEscalation, req.ToolID))
		}
		callerRank, ok := approvalPolicyRank(grant.ApprovalPolicy)
		if !ok || callerRank == 0 {
			return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("%w: tool %s is denied for caller/session", ErrPrivilegeEscalation, req.ToolID))
		}
		if reqRank > callerRank {
			return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("%w: approval_policy %q exceeds caller policy %q for tool %s", ErrPrivilegeEscalation, req.ApprovalPolicy, grant.ApprovalPolicy, req.ToolID))
		}
	}
	return nil
}

type agentView struct {
	ID               string          `json:"id"`
	WorkspaceID      string          `json:"workspace_id,omitempty"`
	Name             string          `json:"name"`
	RoleType         string          `json:"role_type"`
	ModelID          string          `json:"model_id"`
	SystemPrompt     string          `json:"system_prompt"`
	ModelParams      json.RawMessage `json:"model_params"`
	MemoryPolicy     json.RawMessage `json:"memory_policy"`
	MaxSteps         int32           `json:"max_steps"`
	DefaultBudgetUSD string          `json:"default_budget_usd"`
	IsDefault        bool            `json:"is_default"`
	Tools            []agentToolView `json:"tools,omitempty"`
	CreatedAt        time.Time       `json:"created_at"`
	UpdatedAt        time.Time       `json:"updated_at"`
}

type agentToolView struct {
	ToolID         string          `json:"tool_id"`
	BuiltinKey     string          `json:"builtin_key,omitempty"`
	ApprovalPolicy string          `json:"approval_policy"`
	PolicyRules    json.RawMessage `json:"policy_rules"`
}

func handleAgentList(ctx context.Context, hctx HandlerContext, _ json.RawMessage) (HandlerResult, error) {
	rows, err := hctx.Tx.Query(ctx, `
		SELECT
			id, workspace_id, name, role_type, model_id, system_prompt,
			model_params, memory_policy, max_steps, default_budget_usd,
			is_default, created_at, updated_at
		FROM agents
		WHERE workspace_id = $1 OR workspace_id IS NULL
		ORDER BY (workspace_id IS NULL) ASC, name ASC, id ASC`,
		hctx.WorkspaceID,
	)
	if err != nil {
		return HandlerResult{}, err
	}
	defer rows.Close()

	var agents []agentView
	var agentIDs []uuid.UUID
	for rows.Next() {
		a, aid, err := scanAgentView(rows)
		if err != nil {
			return HandlerResult{}, err
		}
		agents = append(agents, a)
		agentIDs = append(agentIDs, aid)
	}
	if err := rows.Err(); err != nil {
		return HandlerResult{}, err
	}

	if len(agentIDs) > 0 {
		trows, err := hctx.Tx.Query(ctx, `
			SELECT at.agent_id, at.tool_id, COALESCE(t.builtin_key, ''), at.approval_policy, at.policy_rules
			FROM agent_tools at
			JOIN tools t ON t.id = at.tool_id
			WHERE at.agent_id = ANY($1::uuid[])
			ORDER BY at.agent_id ASC, at.tool_id ASC`,
			agentIDs,
		)
		if err != nil {
			return HandlerResult{}, err
		}
		defer trows.Close()

		byAgent := make(map[string][]agentToolView)
		for trows.Next() {
			var aid, tid uuid.UUID
			var bkey, policy string
			var rules []byte
			if err := trows.Scan(&aid, &tid, &bkey, &policy, &rules); err != nil {
				return HandlerResult{}, err
			}
			byAgent[aid.String()] = append(byAgent[aid.String()], agentToolView{
				ToolID:         tid.String(),
				BuiltinKey:     bkey,
				ApprovalPolicy: policy,
				PolicyRules:    json.RawMessage(rules),
			})
		}
		if err := trows.Err(); err != nil {
			return HandlerResult{}, err
		}
		for i := range agents {
			agents[i].Tools = byAgent[agents[i].ID]
		}
	}

	raw, err := json.Marshal(map[string]any{"agents": agents})
	if err != nil {
		return HandlerResult{}, err
	}
	return HandlerResult{ResultJSON: raw}, nil
}

type agentCreateArgs struct {
	Name             string          `json:"name"`
	RoleType         string          `json:"role_type,omitempty"`
	ModelID          string          `json:"model_id"`
	SystemPrompt     string          `json:"system_prompt,omitempty"`
	ModelParams      json.RawMessage `json:"model_params,omitempty"`
	MemoryPolicy     json.RawMessage `json:"memory_policy,omitempty"`
	MaxSteps         int32           `json:"max_steps,omitempty"`
	DefaultBudgetUSD string          `json:"default_budget_usd,omitempty"`
	IsDefault        bool            `json:"is_default,omitempty"`
	Tools            []AgentToolSpec `json:"tools,omitempty"`
}

func handleAgentCreate(ctx context.Context, hctx HandlerContext, argsJSON json.RawMessage) (HandlerResult, error) {
	var args agentCreateArgs
	if err := json.Unmarshal(argsJSON, &args); err != nil {
		return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, err)
	}

	name := strings.TrimSpace(args.Name)
	if name == "" || len(name) > 128 {
		return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, errors.New("name must be 1..128 characters"))
	}
	roleType := strings.TrimSpace(args.RoleType)
	if roleType == "" {
		roleType = "subagent"
	}
	if roleType != "primary" && roleType != "subagent" && roleType != "reviewer" {
		return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid role_type"))
	}

	modelID, err := uuid.Parse(strings.TrimSpace(args.ModelID))
	if err != nil || modelID == uuid.Nil {
		return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, errors.New("valid model_id is required"))
	}

	maxSteps := args.MaxSteps
	if maxSteps == 0 {
		maxSteps = 30
	}
	if maxSteps < 1 || maxSteps > 200 {
		return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, errors.New("max_steps must be between 1 and 200"))
	}

	budgetUSD := protocol.USDAmount(3 * protocol.MicrosPerUSD)
	if strings.TrimSpace(args.DefaultBudgetUSD) != "" {
		parsed, err := protocol.ParseUSD(strings.TrimSpace(args.DefaultBudgetUSD))
		if err != nil {
			return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid default_budget_usd: %w", err))
		}
		if parsed < 0 {
			return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, errors.New("default_budget_usd must be >= 0"))
		}
		budgetUSD = parsed
	}

	redactedPrompt, _ := protocol.DefaultRedactor.RedactText(args.SystemPrompt)
	modelParams, err := normalizeRedactedJSONBytes(args.ModelParams, "model_params")
	if err != nil {
		return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, err)
	}
	memoryPolicy, err := normalizeRedactedJSONBytes(args.MemoryPolicy, "memory_policy")
	if err != nil {
		return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, err)
	}

	resolvedTools, err := resolveAgentToolSpecsTx(ctx, hctx.Tx, hctx.WorkspaceID, args.Tools)
	if err != nil {
		return HandlerResult{}, err
	}
	if err := ValidateAgentToolSubset(hctx.AllowedTools, resolvedTools); err != nil {
		return HandlerResult{}, err
	}

	agentID := newUUIDv7()
	row := hctx.Tx.QueryRow(ctx, `
		INSERT INTO agents (
			id, workspace_id, name, role_type, model_id, system_prompt,
			model_params, memory_policy, max_steps, default_budget_usd, is_default
		) VALUES (
			$1, $2, $3, $4, $5, $6,
			$7, $8, $9, $10, $11
		)
		RETURNING
			id, workspace_id, name, role_type, model_id, system_prompt,
			model_params, memory_policy, max_steps, default_budget_usd,
			is_default, created_at, updated_at`,
		agentID, hctx.WorkspaceID, name, roleType, modelID, redactedPrompt,
		modelParams, memoryPolicy, maxSteps, budgetUSD.ToPGNumeric(), args.IsDefault,
	)
	view, _, err := scanAgentView(row)
	if err != nil {
		return HandlerResult{}, err
	}

	for _, rt := range resolvedTools {
		if _, err := hctx.Tx.Exec(ctx, `
			INSERT INTO agent_tools (agent_id, tool_id, approval_policy, policy_rules)
			VALUES ($1, $2, $3, $4)`,
			agentID, rt.ToolID, rt.ApprovalPolicy, rt.PolicyRules,
		); err != nil {
			return HandlerResult{}, err
		}
		view.Tools = append(view.Tools, agentToolView{
			ToolID:         rt.ToolID.String(),
			ApprovalPolicy: rt.ApprovalPolicy,
			PolicyRules:    json.RawMessage(rt.PolicyRules),
		})
	}

	raw, err := json.Marshal(map[string]any{"agent": view})
	if err != nil {
		return HandlerResult{}, err
	}
	return HandlerResult{ResultJSON: raw}, nil
}

type agentUpdateArgs struct {
	AgentID          string           `json:"agent_id"`
	Name             *string          `json:"name,omitempty"`
	RoleType         *string          `json:"role_type,omitempty"`
	ModelID          *string          `json:"model_id,omitempty"`
	SystemPrompt     *string          `json:"system_prompt,omitempty"`
	ModelParams      *json.RawMessage `json:"model_params,omitempty"`
	MemoryPolicy     *json.RawMessage `json:"memory_policy,omitempty"`
	MaxSteps         *int32           `json:"max_steps,omitempty"`
	DefaultBudgetUSD *string          `json:"default_budget_usd,omitempty"`
	IsDefault        *bool            `json:"is_default,omitempty"`
	Tools            *[]AgentToolSpec `json:"tools,omitempty"`
}

func handleAgentUpdate(ctx context.Context, hctx HandlerContext, argsJSON json.RawMessage) (HandlerResult, error) {
	var args agentUpdateArgs
	if err := json.Unmarshal(argsJSON, &args); err != nil {
		return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, err)
	}

	targetID, err := uuid.Parse(strings.TrimSpace(args.AgentID))
	if err != nil || targetID == uuid.Nil {
		return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, errors.New("valid agent_id is required"))
	}

	var (
		curWorkspaceID *uuid.UUID
		curName        string
		curRoleType    string
		curModelID     uuid.UUID
		curPrompt      string
		curParams      []byte
		curMemPolicy   []byte
		curMaxSteps    int32
		curBudget      pgtype.Numeric
		curIsDefault   bool
	)
	err = hctx.Tx.QueryRow(ctx, `
		SELECT
			workspace_id, name, role_type, model_id, system_prompt,
			model_params, memory_policy, max_steps, default_budget_usd, is_default
		FROM agents
		WHERE id = $1
		FOR UPDATE`,
		targetID,
	).Scan(
		&curWorkspaceID, &curName, &curRoleType, &curModelID, &curPrompt,
		&curParams, &curMemPolicy, &curMaxSteps, &curBudget, &curIsDefault,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return HandlerResult{}, connect.NewError(connect.CodeNotFound, errors.New("agent not found"))
		}
		return HandlerResult{}, err
	}

	// Strictly forbid mutating global (workspace_id IS NULL) agents via scoped RPCs.
	if curWorkspaceID == nil {
		return HandlerResult{}, connect.NewError(connect.CodePermissionDenied, errors.New("cannot mutate global (workspace_id IS NULL) agent via workspace-scoped RPC"))
	}
	if *curWorkspaceID != hctx.WorkspaceID {
		return HandlerResult{}, connect.NewError(connect.CodePermissionDenied, errors.New("agent belongs to another workspace"))
	}

	// Verify existing agent's tools do not exceed caller's allowed tools (prevents hijacking a higher-privileged agent).
	existingTools, _, err := loadAgentToolsTx(ctx, hctx.Tx, targetID)
	if err != nil {
		return HandlerResult{}, err
	}
	existingSpecs := make([]ResolvedAgentToolSpec, 0, len(existingTools))
	for _, g := range existingTools {
		existingSpecs = append(existingSpecs, ResolvedAgentToolSpec{
			ToolID:         g.ToolID,
			ApprovalPolicy: g.ApprovalPolicy,
			PolicyRules:    g.PolicyRules,
		})
	}
	if err := ValidateAgentToolSubset(hctx.AllowedTools, existingSpecs); err != nil {
		return HandlerResult{}, err
	}

	if args.Name != nil {
		trimmed := strings.TrimSpace(*args.Name)
		if trimmed == "" || len(trimmed) > 128 {
			return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, errors.New("name must be 1..128 characters"))
		}
		curName = trimmed
	}
	if args.RoleType != nil {
		rt := strings.TrimSpace(*args.RoleType)
		if rt != "primary" && rt != "subagent" && rt != "reviewer" {
			return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid role_type"))
		}
		curRoleType = rt
	}
	if args.ModelID != nil {
		mid, err := uuid.Parse(strings.TrimSpace(*args.ModelID))
		if err != nil || mid == uuid.Nil {
			return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid model_id"))
		}
		curModelID = mid
	}
	if args.SystemPrompt != nil {
		curPrompt, _ = protocol.DefaultRedactor.RedactText(*args.SystemPrompt)
	}
	if args.ModelParams != nil {
		curParams, err = normalizeRedactedJSONBytes(*args.ModelParams, "model_params")
		if err != nil {
			return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, err)
		}
	}
	if args.MemoryPolicy != nil {
		curMemPolicy, err = normalizeRedactedJSONBytes(*args.MemoryPolicy, "memory_policy")
		if err != nil {
			return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, err)
		}
	}
	if args.MaxSteps != nil {
		if *args.MaxSteps < 1 || *args.MaxSteps > 200 {
			return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, errors.New("max_steps must be between 1 and 200"))
		}
		curMaxSteps = *args.MaxSteps
	}
	if args.DefaultBudgetUSD != nil {
		amt, err := protocol.ParseUSD(strings.TrimSpace(*args.DefaultBudgetUSD))
		if err != nil {
			return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid default_budget_usd: %w", err))
		}
		if amt < 0 {
			return HandlerResult{}, connect.NewError(connect.CodeInvalidArgument, errors.New("default_budget_usd must be >= 0"))
		}
		curBudget = amt.ToPGNumeric()
	}
	if args.IsDefault != nil {
		curIsDefault = *args.IsDefault
	}

	var resolvedTools []ResolvedAgentToolSpec
	if args.Tools != nil {
		resolvedTools, err = resolveAgentToolSpecsTx(ctx, hctx.Tx, hctx.WorkspaceID, *args.Tools)
		if err != nil {
			return HandlerResult{}, err
		}
		if err := ValidateAgentToolSubset(hctx.AllowedTools, resolvedTools); err != nil {
			return HandlerResult{}, err
		}
	}

	row := hctx.Tx.QueryRow(ctx, `
		UPDATE agents
		SET name               = $3,
			role_type          = $4,
			model_id           = $5,
			system_prompt      = $6,
			model_params       = $7,
			memory_policy      = $8,
			max_steps          = $9,
			default_budget_usd = $10,
			is_default         = $11
		WHERE id = $1 AND workspace_id = $2
		RETURNING
			id, workspace_id, name, role_type, model_id, system_prompt,
			model_params, memory_policy, max_steps, default_budget_usd,
			is_default, created_at, updated_at`,
		targetID, hctx.WorkspaceID, curName, curRoleType, curModelID, curPrompt,
		curParams, curMemPolicy, curMaxSteps, curBudget, curIsDefault,
	)
	view, _, err := scanAgentView(row)
	if err != nil {
		return HandlerResult{}, err
	}

	if args.Tools != nil {
		if _, err := hctx.Tx.Exec(ctx, `DELETE FROM agent_tools WHERE agent_id = $1`, targetID); err != nil {
			return HandlerResult{}, err
		}
		for _, rt := range resolvedTools {
			if _, err := hctx.Tx.Exec(ctx, `
				INSERT INTO agent_tools (agent_id, tool_id, approval_policy, policy_rules)
				VALUES ($1, $2, $3, $4)`,
				targetID, rt.ToolID, rt.ApprovalPolicy, rt.PolicyRules,
			); err != nil {
				return HandlerResult{}, err
			}
			view.Tools = append(view.Tools, agentToolView{
				ToolID:         rt.ToolID.String(),
				ApprovalPolicy: rt.ApprovalPolicy,
				PolicyRules:    json.RawMessage(rt.PolicyRules),
			})
		}
	} else {
		for _, g := range existingTools {
			view.Tools = append(view.Tools, agentToolView{
				ToolID:         g.ToolID.String(),
				BuiltinKey:     g.BuiltinKey,
				ApprovalPolicy: g.ApprovalPolicy,
				PolicyRules:    g.PolicyRules,
			})
		}
	}

	raw, err := json.Marshal(map[string]any{"agent": view})
	if err != nil {
		return HandlerResult{}, err
	}
	return HandlerResult{ResultJSON: raw}, nil
}

func resolveAgentToolSpecsTx(ctx context.Context, tx pgx.Tx, workspaceID uuid.UUID, specs []AgentToolSpec) ([]ResolvedAgentToolSpec, error) {
	out := make([]ResolvedAgentToolSpec, 0, len(specs))
	seen := make(map[uuid.UUID]struct{}, len(specs))
	for _, s := range specs {
		var toolID uuid.UUID
		if rawID := strings.TrimSpace(s.ToolID); rawID != "" {
			parsed, err := uuid.Parse(rawID)
			if err != nil || parsed == uuid.Nil {
				return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid tool_id"))
			}
			var tWS *uuid.UUID
			err = tx.QueryRow(ctx, `SELECT id, workspace_id FROM tools WHERE id = $1 AND is_enabled = true`, parsed).Scan(&toolID, &tWS)
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("tool %s not found", parsed))
				}
				return nil, err
			}
			if tWS != nil && *tWS != workspaceID {
				return nil, connect.NewError(connect.CodePermissionDenied, errors.New("tool belongs to another workspace"))
			}
		} else if key := strings.TrimSpace(s.BuiltinKey); key != "" {
			err := tx.QueryRow(ctx, `
				SELECT id FROM tools
				WHERE builtin_key = $1 AND is_enabled = true AND (workspace_id IS NULL OR workspace_id = $2)
				LIMIT 1`,
				key, workspaceID,
			).Scan(&toolID)
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("builtin tool %q not found", key))
				}
				return nil, err
			}
		} else {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("each tool entry requires tool_id or builtin_key"))
		}

		if _, dup := seen[toolID]; dup {
			continue
		}
		seen[toolID] = struct{}{}

		policy := strings.TrimSpace(s.ApprovalPolicy)
		if policy == "" {
			policy = "require_approval"
		}
		if _, ok := approvalPolicyRank(policy); !ok {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid approval_policy %q", policy))
		}
		rules, err := normalizeRedactedJSONBytes(s.PolicyRules, "policy_rules")
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		out = append(out, ResolvedAgentToolSpec{
			ToolID:         toolID,
			ApprovalPolicy: policy,
			PolicyRules:    rules,
		})
	}
	return out, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanAgentView(row rowScanner) (agentView, uuid.UUID, error) {
	var (
		id, modelID      uuid.UUID
		wsID             *uuid.UUID
		name, roleType   string
		prompt           string
		params, memPol   []byte
		maxSteps         int32
		budget           pgtype.Numeric
		isDefault        bool
		created, updated time.Time
	)
	if err := row.Scan(
		&id, &wsID, &name, &roleType, &modelID, &prompt,
		&params, &memPol, &maxSteps, &budget, &isDefault, &created, &updated,
	); err != nil {
		return agentView{}, uuid.Nil, err
	}
	amt, err := protocol.FromPGNumeric(budget)
	if err != nil {
		return agentView{}, uuid.Nil, err
	}
	wsStr := ""
	if wsID != nil {
		wsStr = wsID.String()
	}
	return agentView{
		ID:               id.String(),
		WorkspaceID:      wsStr,
		Name:             name,
		RoleType:         roleType,
		ModelID:          modelID.String(),
		SystemPrompt:     prompt,
		ModelParams:      json.RawMessage(params),
		MemoryPolicy:     json.RawMessage(memPol),
		MaxSteps:         maxSteps,
		DefaultBudgetUSD: amt.String(),
		IsDefault:        isDefault,
		CreatedAt:        created,
		UpdatedAt:        updated,
	}, id, nil
}

func normalizeRedactedJSONBytes(raw json.RawMessage, field string) ([]byte, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return []byte("{}"), nil
	}
	if !json.Valid([]byte(trimmed)) {
		return nil, fmt.Errorf("%s must be valid JSON", field)
	}
	redacted, _ := protocol.DefaultRedactor.RedactJSON([]byte(trimmed))
	if !json.Valid(redacted) {
		return nil, fmt.Errorf("%s failed redaction validation", field)
	}
	return redacted, nil
}
