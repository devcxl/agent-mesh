// Package agentcfg holds the agent definition validation and tool-grant
// resolution shared by the builtin control-plane tools (agent_create /
// agent_update) and the admin console RPCs.
package agentcfg

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/devcxl/agent-mesh/internal/protocol"
)

const (
	// DefaultMaxSteps is used when a create request omits max_steps.
	DefaultMaxSteps int32 = 30
	// MinMaxSteps and MaxMaxSteps bound agents.max_steps.
	MinMaxSteps int32 = 1
	MaxMaxSteps int32 = 200
	// DefaultBudgetUSD is the default per-session budget for a new agent.
	DefaultBudgetUSD = protocol.USDAmount(3 * protocol.MicrosPerUSD)
)

// ToolSpec specifies a tool grant requested for agent_create / agent_update or
// the admin agent RPCs.
type ToolSpec struct {
	ToolID         string          `json:"tool_id,omitempty"`
	BuiltinKey     string          `json:"builtin_key,omitempty"`
	ApprovalPolicy string          `json:"approval_policy,omitempty"`
	PolicyRules    json.RawMessage `json:"policy_rules,omitempty"`
}

// ResolvedToolSpec holds a validated tool UUID and approval policy.
type ResolvedToolSpec struct {
	ToolID         uuid.UUID
	ApprovalPolicy string
	PolicyRules    []byte
}

// ApprovalPolicyRank orders approval policies from strictest to loosest.
func ApprovalPolicyRank(policy string) (int, bool) {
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

// NormalizeName trims and validates an agent name.
func NormalizeName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" || len(name) > 128 {
		return "", errors.New("name must be 1..128 characters")
	}
	return name, nil
}

// NormalizeRoleType validates role_type, using fallback when raw is empty.
func NormalizeRoleType(raw, fallback string) (string, error) {
	roleType := strings.TrimSpace(raw)
	if roleType == "" {
		roleType = fallback
	}
	switch roleType {
	case "primary", "subagent", "reviewer":
		return roleType, nil
	default:
		return "", errors.New("invalid role_type")
	}
}

// ValidateMaxSteps bounds max_steps to 1..200.
func ValidateMaxSteps(maxSteps int32) error {
	if maxSteps < MinMaxSteps || maxSteps > MaxMaxSteps {
		return fmt.Errorf("max_steps must be between %d and %d", MinMaxSteps, MaxMaxSteps)
	}
	return nil
}

// ParseBudget parses a fixed-point USD string and rejects negative values.
func ParseBudget(raw string) (protocol.USDAmount, error) {
	parsed, err := protocol.ParseUSD(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("invalid default_budget_usd: %w", err)
	}
	if parsed < 0 {
		return 0, errors.New("default_budget_usd must be >= 0")
	}
	return parsed, nil
}

// NormalizeRedactedJSON validates a JSON object and applies the shared
// redactor. An empty value normalizes to "{}".
func NormalizeRedactedJSON(raw json.RawMessage, field string) ([]byte, error) {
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

// ResolveToolSpecsTx resolves requested tool specs to enabled, workspace-visible
// tools and validates each approval policy. Duplicate tool grants collapse to
// the first entry.
func ResolveToolSpecsTx(
	ctx context.Context,
	tx pgx.Tx,
	workspaceID uuid.UUID,
	specs []ToolSpec,
) ([]ResolvedToolSpec, error) {
	out := make([]ResolvedToolSpec, 0, len(specs))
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
		if _, ok := ApprovalPolicyRank(policy); !ok {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid approval_policy %q", policy))
		}
		rules, err := NormalizeRedactedJSON(s.PolicyRules, "policy_rules")
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		out = append(out, ResolvedToolSpec{
			ToolID:         toolID,
			ApprovalPolicy: policy,
			PolicyRules:    rules,
		})
	}
	return out, nil
}
