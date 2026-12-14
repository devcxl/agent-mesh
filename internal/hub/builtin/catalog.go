package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	toolv1 "github.com/devcxl/agent-mesh/gen/proto/tool/v1"
	"github.com/devcxl/agent-mesh/internal/db"
)

// BuiltinToolDef defines a global built-in tool entry for idempotent DB catalog sync.
type BuiltinToolDef struct {
	BuiltinKey      string
	Name            string
	Description     string
	ExecutionTarget string // "hub" | "node" | "endpoint"
	RiskLevel       string // "safe" | "moderate" | "high"
	InputSchema     json.RawMessage
	ExecutionConfig json.RawMessage
	IsEnabled       bool
}

// DefaultCatalog returns the canonical global built-in tools registered by the Hub.
func DefaultCatalog() []BuiltinToolDef {
	objSchema := func(props string, required ...string) json.RawMessage {
		reqBytes, _ := json.Marshal(required)
		if len(required) == 0 {
			reqBytes = []byte("[]")
		}
		return json.RawMessage(fmt.Sprintf(`{"type":"object","properties":%s,"required":%s,"additionalProperties":false}`, props, string(reqBytes)))
	}
	emptyCfg := json.RawMessage(`{}`)

	return []BuiltinToolDef{
		// Hub control-plane task board tools
		{
			BuiltinKey:      "task_list",
			Name:            "task_list",
			Description:     "List tasks on the current workspace Kanban board.",
			ExecutionTarget: "hub",
			RiskLevel:       "safe",
			InputSchema:     objSchema(`{"column_id":{"type":"string"},"tag_ids":{"type":"array","items":{"type":"string"}},"include_archived":{"type":"boolean"},"page_size":{"type":"integer"},"page_token":{"type":"string"}}`),
			ExecutionConfig: emptyCfg,
			IsEnabled:       true,
		},
		{
			BuiltinKey:      "task_create",
			Name:            "task_create",
			Description:     "Create a new task card on the workspace Kanban board.",
			ExecutionTarget: "hub",
			RiskLevel:       "moderate",
			InputSchema:     objSchema(`{"column_id":{"type":"string"},"title":{"type":"string"},"description":{"type":"string"},"priority":{"type":"string"},"position":{"type":"string"},"assignee_agent_id":{"type":"string"},"worktree_id":{"type":"string"},"preferred_device_id":{"type":"string"},"parent_task_id":{"type":"string"},"metadata_json":{"type":"string"},"tag_ids":{"type":"array","items":{"type":"string"}}}`),
			ExecutionConfig: emptyCfg,
			IsEnabled:       true,
		},
		{
			BuiltinKey:      "task_update",
			Name:            "task_update",
			Description:     "Update fields on an existing workspace task card.",
			ExecutionTarget: "hub",
			RiskLevel:       "moderate",
			InputSchema:     objSchema(`{"task_id":{"type":"string"},"title":{"type":"string"},"description":{"type":"string"},"priority":{"type":"string"},"assignee_agent_id":{"type":"string"},"worktree_id":{"type":"string"},"preferred_device_id":{"type":"string"},"metadata_json":{"type":"string"},"review_note":{"type":"string"}}`, "task_id"),
			ExecutionConfig: emptyCfg,
			IsEnabled:       true,
		},
		{
			BuiltinKey:      "task_move",
			Name:            "task_move",
			Description:     "Move a task card to a target column or position.",
			ExecutionTarget: "hub",
			RiskLevel:       "moderate",
			InputSchema:     objSchema(`{"task_id":{"type":"string"},"target_column_id":{"type":"string"},"position":{"type":"string"},"wip_override_confirmed":{"type":"boolean"}}`, "task_id", "target_column_id"),
			ExecutionConfig: emptyCfg,
			IsEnabled:       true,
		},
		{
			BuiltinKey:      "task_archive",
			Name:            "task_archive",
			Description:     "Archive or unarchive a task card.",
			ExecutionTarget: "hub",
			RiskLevel:       "moderate",
			InputSchema:     objSchema(`{"task_id":{"type":"string"},"unarchive":{"type":"boolean"}}`, "task_id"),
			ExecutionConfig: emptyCfg,
			IsEnabled:       true,
		},
		{
			BuiltinKey:      "task_start_session",
			Name:            "task_start_session",
			Description:     "Start and claim an execution session for a task card.",
			ExecutionTarget: "hub",
			RiskLevel:       "moderate",
			InputSchema:     objSchema(`{"task_id":{"type":"string"},"agent_id":{"type":"string"},"worktree_id":{"type":"string"},"preferred_device_id":{"type":"string"},"max_budget_usd":{"type":"string"}}`, "task_id"),
			ExecutionConfig: emptyCfg,
			IsEnabled:       true,
		},
		// Hub control-plane agent & session tools
		{
			BuiltinKey:      "agent_list",
			Name:            "agent_list",
			Description:     "List visible workspace and global agents.",
			ExecutionTarget: "hub",
			RiskLevel:       "safe",
			InputSchema:     objSchema(`{}`),
			ExecutionConfig: emptyCfg,
			IsEnabled:       true,
		},
		{
			BuiltinKey:      "agent_create",
			Name:            "agent_create",
			Description:     "Create a workspace-scoped agent with a subset of caller-allowed tools.",
			ExecutionTarget: "hub",
			RiskLevel:       "high",
			InputSchema:     objSchema(`{"name":{"type":"string"},"role_type":{"type":"string"},"model_id":{"type":"string"},"system_prompt":{"type":"string"},"max_steps":{"type":"integer"},"default_budget_usd":{"type":"string"},"tools":{"type":"array"}}`, "name", "model_id"),
			ExecutionConfig: emptyCfg,
			IsEnabled:       true,
		},
		{
			BuiltinKey:      "agent_update",
			Name:            "agent_update",
			Description:     "Update a workspace-scoped agent without privilege escalation.",
			ExecutionTarget: "hub",
			RiskLevel:       "high",
			InputSchema:     objSchema(`{"agent_id":{"type":"string"},"name":{"type":"string"},"role_type":{"type":"string"},"model_id":{"type":"string"},"system_prompt":{"type":"string"},"max_steps":{"type":"integer"},"default_budget_usd":{"type":"string"},"tools":{"type":"array"}}`, "agent_id"),
			ExecutionConfig: emptyCfg,
			IsEnabled:       true,
		},
		{
			BuiltinKey:      "session_list",
			Name:            "session_list",
			Description:     "List sessions in the current workspace.",
			ExecutionTarget: "hub",
			RiskLevel:       "safe",
			InputSchema:     objSchema(`{"status":{"type":"string"},"parent_session_id":{"type":"string"},"task_id":{"type":"string"},"page_size":{"type":"integer"},"page_token":{"type":"string"}}`),
			ExecutionConfig: emptyCfg,
			IsEnabled:       true,
		},
		{
			BuiltinKey:      "session_create",
			Name:            "session_create",
			Description:     "Create a bounded child session under the current session.",
			ExecutionTarget: "hub",
			RiskLevel:       "moderate",
			InputSchema:     objSchema(`{"agent_id":{"type":"string"},"worktree_id":{"type":"string"},"device_id":{"type":"string"},"title":{"type":"string"},"model_override_id":{"type":"string"},"max_budget_usd":{"type":"string"}}`, "agent_id", "max_budget_usd"),
			ExecutionConfig: emptyCfg,
			IsEnabled:       true,
		},
		{
			BuiltinKey:      "session_cancel",
			Name:            "session_cancel",
			Description:     "Cancel a descendant session in the current session's call_chain.",
			ExecutionTarget: "hub",
			RiskLevel:       "moderate",
			InputSchema:     objSchema(`{"session_id":{"type":"string"},"reason":{"type":"string"}}`, "session_id"),
			ExecutionConfig: emptyCfg,
			IsEnabled:       true,
		},
		// Hub memory tools (handlers registered in Wave 6 #23 via RegisterHandler)
		{
			BuiltinKey:      "memory_search",
			Name:            "memory_search",
			Description:     "Search long-term workspace and global memories.",
			ExecutionTarget: "hub",
			RiskLevel:       "safe",
			InputSchema:     objSchema(`{"query":{"type":"string"},"memory_type":{"type":"string"},"limit":{"type":"integer"}}`, "query"),
			ExecutionConfig: emptyCfg,
			IsEnabled:       true,
		},
		{
			BuiltinKey:      "memory_write",
			Name:            "memory_write",
			Description:     "Persist a long-term memory entry.",
			ExecutionTarget: "hub",
			RiskLevel:       "moderate",
			InputSchema:     objSchema(`{"memory_type":{"type":"string"},"content":{"type":"string"},"importance":{"type":"integer"},"supersedes_id":{"type":"string"}}`, "memory_type", "content"),
			ExecutionConfig: emptyCfg,
			IsEnabled:       true,
		},
		// Node-local built-in tools (intersected with devices.supported_builtin_keys)
		{
			BuiltinKey:      "read_file",
			Name:            "read_file",
			Description:     "Read file contents inside the confined worktree root.",
			ExecutionTarget: "node",
			RiskLevel:       "safe",
			InputSchema:     objSchema(`{"path":{"type":"string"},"offset":{"type":"integer"},"limit":{"type":"integer"}}`, "path"),
			ExecutionConfig: emptyCfg,
			IsEnabled:       true,
		},
		{
			BuiltinKey:      "edit_file",
			Name:            "edit_file",
			Description:     "Apply targeted text replacements to a file inside the worktree root.",
			ExecutionTarget: "node",
			RiskLevel:       "moderate",
			InputSchema:     objSchema(`{"path":{"type":"string"},"old_string":{"type":"string"},"new_string":{"type":"string"}}`, "path", "old_string", "new_string"),
			ExecutionConfig: emptyCfg,
			IsEnabled:       true,
		},
		{
			BuiltinKey:      "write_file",
			Name:            "write_file",
			Description:     "Create or overwrite a file inside the confined worktree root.",
			ExecutionTarget: "node",
			RiskLevel:       "moderate",
			InputSchema:     objSchema(`{"path":{"type":"string"},"content":{"type":"string"}}`, "path", "content"),
			ExecutionConfig: emptyCfg,
			IsEnabled:       true,
		},
		{
			BuiltinKey:      "glob",
			Name:            "glob",
			Description:     "Find files matching a glob pattern inside the worktree root.",
			ExecutionTarget: "node",
			RiskLevel:       "safe",
			InputSchema:     objSchema(`{"pattern":{"type":"string"}}`, "pattern"),
			ExecutionConfig: emptyCfg,
			IsEnabled:       true,
		},
		{
			BuiltinKey:      "grep",
			Name:            "grep",
			Description:     "Search file contents inside the worktree root.",
			ExecutionTarget: "node",
			RiskLevel:       "safe",
			InputSchema:     objSchema(`{"pattern":{"type":"string"},"path":{"type":"string"}}`, "pattern"),
			ExecutionConfig: emptyCfg,
			IsEnabled:       true,
		},
		{
			BuiltinKey:      "bash",
			Name:            "bash",
			Description:     "Execute a command in the zero-egress node sandbox.",
			ExecutionTarget: "node",
			RiskLevel:       "high",
			InputSchema:     objSchema(`{"command":{"type":"string"},"timeout_seconds":{"type":"integer"}}`, "command"),
			ExecutionConfig: emptyCfg,
			IsEnabled:       true,
		},
		{
			BuiltinKey:      "fetch_attachment",
			Name:            "fetch_attachment",
			Description:     "Fetch a verified workspace attachment to the local node sandbox.",
			ExecutionTarget: "node",
			RiskLevel:       "safe",
			InputSchema:     objSchema(`{"attachment_id":{"type":"string"}}`, "attachment_id"),
			ExecutionConfig: emptyCfg,
			IsEnabled:       true,
		},
	}
}

// SyncGlobalCatalog idempotently upserts global builtin tools (workspace_id IS NULL)
// inside db.WithSystemTx as required by migration 00008 FORCE RLS policies.
func SyncGlobalCatalog(ctx context.Context, pool *pgxpool.Pool, defs ...BuiltinToolDef) error {
	if pool == nil {
		return db.ErrNilPool
	}
	if len(defs) == 0 {
		defs = DefaultCatalog()
	}

	return db.WithSystemTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		return SyncGlobalCatalogTx(ctx, tx, defs...)
	})
}

// SyncGlobalCatalogTx upserts global builtin tools inside an existing system tx.
func SyncGlobalCatalogTx(ctx context.Context, tx pgx.Tx, defs ...BuiltinToolDef) error {
	for _, d := range defs {
		key := strings.TrimSpace(d.BuiltinKey)
		if key == "" {
			return errors.New("builtin: builtin_key must not be empty")
		}
		name := strings.TrimSpace(d.Name)
		if name == "" {
			name = key
		}
		target := strings.TrimSpace(d.ExecutionTarget)
		if target != "hub" && target != "node" && target != "endpoint" {
			return fmt.Errorf("builtin: invalid execution_target %q for %s", d.ExecutionTarget, key)
		}
		risk := strings.TrimSpace(d.RiskLevel)
		if risk != "safe" && risk != "moderate" && risk != "high" {
			return fmt.Errorf("builtin: invalid risk_level %q for %s", d.RiskLevel, key)
		}
		schema := d.InputSchema
		if len(schema) == 0 || !json.Valid(schema) {
			schema = json.RawMessage(`{}`)
		}
		cfg := d.ExecutionConfig
		if len(cfg) == 0 || !json.Valid(cfg) {
			cfg = json.RawMessage(`{}`)
		}

		id, err := uuid.NewV7()
		if err != nil {
			id = uuid.New()
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO tools (
				id, workspace_id, name, description, tool_type, risk_level,
				input_schema, execution_config, is_enabled, execution_target, builtin_key
			) VALUES (
				$1, NULL, $2, $3, 'builtin', $4,
				$5, $6, $7, $8, $9
			)
			ON CONFLICT (builtin_key) WHERE builtin_key IS NOT NULL DO UPDATE
			SET name             = EXCLUDED.name,
				description      = EXCLUDED.description,
				tool_type        = 'builtin',
				risk_level       = EXCLUDED.risk_level,
				input_schema     = EXCLUDED.input_schema,
				execution_config = EXCLUDED.execution_config,
				is_enabled       = EXCLUDED.is_enabled,
				execution_target = EXCLUDED.execution_target`,
			id, name, d.Description, risk, schema, cfg, d.IsEnabled, target, key,
		); err != nil {
			return fmt.Errorf("upsert global builtin %q: %w", key, err)
		}
	}
	return nil
}

// FilterCatalogForDevice intersects execution_target='node' tools with supportedKeys when
// querying for a device/session. Hub and endpoint tools are preserved untouched.
func FilterCatalogForDevice(tools []*toolv1.BuiltinToolSpec, supportedKeys []string) []*toolv1.BuiltinToolSpec {
	allowed := make(map[string]struct{}, len(supportedKeys))
	for _, k := range supportedKeys {
		if trimmed := strings.TrimSpace(k); trimmed != "" {
			allowed[trimmed] = struct{}{}
		}
	}

	out := make([]*toolv1.BuiltinToolSpec, 0, len(tools))
	for _, t := range tools {
		if t.GetExecutionTarget() == toolv1.ExecutionTarget_EXECUTION_TARGET_NODE {
			if _, ok := allowed[t.GetBuiltinKey()]; !ok {
				continue
			}
		}
		out = append(out, t)
	}
	return out
}

// ListBuiltinCatalog lists enabled builtin tools visible to the caller, intersecting node
// tools with devices.supported_builtin_keys when queried for a device or session.
func (e *Executor) ListBuiltinCatalog(
	ctx context.Context,
	req *connect.Request[toolv1.ListBuiltinCatalogRequest],
) (*connect.Response[toolv1.ListBuiltinCatalogResponse], error) {
	scope, ok := e.scopeExtractor(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("authenticated principal required"))
	}

	var reqWS *uuid.UUID
	if rawWS := strings.TrimSpace(req.Msg.GetWorkspaceId()); rawWS != "" {
		parsed, err := uuid.Parse(rawWS)
		if err != nil || parsed == uuid.Nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid workspace_id"))
		}
		if scope.WorkspaceID != nil && *scope.WorkspaceID != parsed {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("X-Workspace-Id header does not match request workspace_id"))
		}
		reqWS = &parsed
	} else if scope.WorkspaceID != nil {
		reqWS = scope.WorkspaceID
	}

	if scope.UserID == nil && scope.DeviceID != nil && scope.WorkspaceID == nil && reqWS != nil {
		scope.WorkspaceID = reqWS
	}

	var targetFilter *string
	if req.Msg.GetExecutionTarget() != toolv1.ExecutionTarget_EXECUTION_TARGET_UNSPECIFIED {
		t, err := executionTargetFromProto(req.Msg.GetExecutionTarget())
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		targetFilter = &t
	}

	// Optional session scope (body field preferred, legacy X-Session-Id header
	// accepted) narrows the catalog to tools granted to that session's agent and
	// verifies the session belongs to the caller's workspace/device.
	var sessionScopeID *uuid.UUID
	if rawSess := strings.TrimSpace(req.Msg.GetSessionId()); rawSess != "" {
		parsed, err := uuid.Parse(rawSess)
		if err != nil || parsed == uuid.Nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid session_id"))
		}
		sessionScopeID = &parsed
	}
	var sessionHeaderID *uuid.UUID
	if rawSess := strings.TrimSpace(req.Header().Get("X-Session-Id")); rawSess != "" {
		parsed, err := uuid.Parse(rawSess)
		if err != nil || parsed == uuid.Nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid X-Session-Id header"))
		}
		sessionHeaderID = &parsed
	}
	if sessionScopeID != nil && sessionHeaderID != nil && *sessionScopeID != *sessionHeaderID {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("session_id does not match X-Session-Id header"))
	}
	if sessionScopeID == nil {
		sessionScopeID = sessionHeaderID
	}
	if sessionScopeID != nil && reqWS == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("workspace_id is required when session_id is specified"))
	}

	var tools []*toolv1.BuiltinToolSpec
	var deviceSupported []string
	filterByDevice := false

	readFn := func(ctx context.Context, tx pgx.Tx) error {
		var sessionAgentID *uuid.UUID
		var targetDeviceID *uuid.UUID
		if sessionScopeID != nil {
			var (
				sessWSID  uuid.UUID
				sessAgent uuid.UUID
				sessDevID *uuid.UUID
			)
			err := tx.QueryRow(ctx, `
				SELECT workspace_id, agent_id, device_id
				FROM sessions
				WHERE id = $1`,
				*sessionScopeID,
			).Scan(&sessWSID, &sessAgent, &sessDevID)
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("session not found in workspace"))
			}
			if err != nil {
				return err
			}
			if reqWS == nil || sessWSID != *reqWS {
				return connect.NewError(connect.CodePermissionDenied, errors.New("session workspace mismatch"))
			}
			if scope.UserID == nil && scope.DeviceID != nil {
				if sessDevID == nil || *sessDevID != *scope.DeviceID {
					return connect.NewError(connect.CodePermissionDenied, errors.New("session is bound to another device"))
				}
			}
			sessionAgentID = &sessAgent
			targetDeviceID = sessDevID
		} else if scope.DeviceID != nil {
			targetDeviceID = scope.DeviceID
		}

		rows, err := tx.Query(ctx, `
			SELECT
				t.id, t.name, t.description, t.risk_level,
				t.input_schema, t.execution_config, t.is_enabled, t.execution_target, t.builtin_key,
				COALESCE((
					SELECT at.approval_policy
					FROM agent_tools at
					WHERE at.tool_id = t.id AND at.agent_id = $3::uuid
					LIMIT 1
				), '') AS approval_policy
			FROM tools t
			WHERE t.builtin_key IS NOT NULL
			  AND t.is_enabled = true
			  AND (t.workspace_id IS NULL OR ($1::uuid IS NOT NULL AND t.workspace_id = $1::uuid))
			  AND ($2::varchar IS NULL OR t.execution_target = $2::varchar)
			  AND ($3::uuid IS NULL OR EXISTS (
					SELECT 1 FROM agent_tools at
					WHERE at.tool_id = t.id
					  AND at.agent_id = $3::uuid
					  AND at.approval_policy <> 'deny'
			  ))
			ORDER BY t.builtin_key ASC, t.id ASC`,
			reqWS, targetFilter, sessionAgentID,
		)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var (
				id                             uuid.UUID
				name, desc, risk, target, bkey string
				approvalPolicy                 string
				schemaBytes, cfgBytes          []byte
				isEnabled                      bool
			)
			if err := rows.Scan(&id, &name, &desc, &risk, &schemaBytes, &cfgBytes, &isEnabled, &target, &bkey, &approvalPolicy); err != nil {
				return err
			}
			tools = append(tools, &toolv1.BuiltinToolSpec{
				Id:                  id.String(),
				BuiltinKey:          bkey,
				Name:                name,
				Description:         desc,
				ExecutionTarget:     executionTargetToProto(target),
				RiskLevel:           riskLevelToProto(risk),
				InputSchemaJson:     string(schemaBytes),
				ExecutionConfigJson: string(cfgBytes),
				IsEnabled:           isEnabled,
				ApprovalPolicy:      approvalPolicy,
			})
		}
		if err := rows.Err(); err != nil {
			return err
		}

		if targetDeviceID != nil {
			filterByDevice = true
			if err := tx.QueryRow(ctx,
				`SELECT supported_builtin_keys FROM devices WHERE id = $1`,
				*targetDeviceID,
			).Scan(&deviceSupported); err != nil {
				if !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
				deviceSupported = nil
			}
		}
		return nil
	}

	var txErr error
	if scope.UserID == nil && scope.DeviceID != nil && scope.WorkspaceID == nil {
		txErr = db.WithSystemTx(ctx, e.pool, func(ctx context.Context, tx pgx.Tx) error {
			var devStatus string
			if err := tx.QueryRow(ctx, `SELECT status FROM devices WHERE id = $1`, *scope.DeviceID).Scan(&devStatus); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return connect.NewError(connect.CodePermissionDenied, errors.New("device not found"))
				}
				return err
			}
			if devStatus == "revoked" {
				return connect.NewError(connect.CodePermissionDenied, errors.New("device is revoked"))
			}
			return readFn(ctx, tx)
		})
	} else {
		txErr = db.WithScopeReadOnlyTx(ctx, e.pool, scope, readFn)
	}
	if txErr != nil {
		return nil, mapBuiltinError(txErr)
	}

	if filterByDevice {
		tools = FilterCatalogForDevice(tools, slices.Clone(deviceSupported))
	}

	return connect.NewResponse(&toolv1.ListBuiltinCatalogResponse{
		Tools: tools,
	}), nil
}

func executionTargetFromProto(t toolv1.ExecutionTarget) (string, error) {
	switch t {
	case toolv1.ExecutionTarget_EXECUTION_TARGET_HUB:
		return "hub", nil
	case toolv1.ExecutionTarget_EXECUTION_TARGET_NODE:
		return "node", nil
	case toolv1.ExecutionTarget_EXECUTION_TARGET_ENDPOINT:
		return "endpoint", nil
	default:
		return "", errors.New("invalid execution_target")
	}
}

func executionTargetToProto(t string) toolv1.ExecutionTarget {
	switch t {
	case "hub":
		return toolv1.ExecutionTarget_EXECUTION_TARGET_HUB
	case "node":
		return toolv1.ExecutionTarget_EXECUTION_TARGET_NODE
	case "endpoint":
		return toolv1.ExecutionTarget_EXECUTION_TARGET_ENDPOINT
	default:
		return toolv1.ExecutionTarget_EXECUTION_TARGET_UNSPECIFIED
	}
}

func riskLevelToProto(r string) toolv1.RiskLevel {
	switch r {
	case "safe":
		return toolv1.RiskLevel_RISK_LEVEL_SAFE
	case "moderate":
		return toolv1.RiskLevel_RISK_LEVEL_MODERATE
	case "high":
		return toolv1.RiskLevel_RISK_LEVEL_HIGH
	default:
		return toolv1.RiskLevel_RISK_LEVEL_UNSPECIFIED
	}
}
