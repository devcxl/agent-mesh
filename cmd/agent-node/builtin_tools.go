package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	toolv1 "github.com/devcxl/agent-mesh/gen/proto/tool/v1"
	"github.com/devcxl/agent-mesh/gen/proto/tool/v1/toolv1connect"
	"github.com/devcxl/agent-mesh/internal/node/runtime"
	"github.com/devcxl/agent-mesh/internal/node/toolhost/local"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

const maxBuiltinIdempotencyKeyLen = 160

// builtinToolRef maps a model-facing tool name (the stable builtin_key) to the
// Hub execution target and per-agent approval policy returned by discovery.
type builtinToolRef struct {
	key            string
	approvalPolicy string
}

// builtinToolCatalog is the per-session set of Hub control-plane tools granted
// to the session's agent and workspace. It is built by newHubEngine per engine
// (and therefore per daemon worker), never shared across sessions.
type builtinToolCatalog struct {
	defs     []runtime.ToolDefinition
	refs     map[string]builtinToolRef
	policies map[string]string
}

// discoverBuiltinTools asks the Hub for enabled execution_target=hub builtin
// tools authorized for this session's agent/workspace. Tools colliding with an
// existing local/MCP tool name are skipped so existing tools keep their names
// and ordering. Discovery fails closed: any Hub error fails engine setup rather
// than silently advertising an incomplete surface.
func discoverBuiltinTools(
	ctx context.Context,
	client toolv1connect.BuiltinToolServiceClient,
	workspaceID, sessionID uuid.UUID,
	existingDefs []runtime.ToolDefinition,
) (builtinToolCatalog, error) {
	out := builtinToolCatalog{
		refs:     make(map[string]builtinToolRef),
		policies: make(map[string]string),
	}
	if client == nil {
		return out, nil
	}
	reserved := make(map[string]struct{}, len(existingDefs))
	for _, def := range existingDefs {
		if name := strings.TrimSpace(def.Name); name != "" {
			reserved[name] = struct{}{}
		}
	}

	resp, err := client.ListBuiltinCatalog(ctx, connect.NewRequest(&toolv1.ListBuiltinCatalogRequest{
		WorkspaceId:     workspaceID.String(),
		SessionId:       sessionID.String(),
		ExecutionTarget: toolv1.ExecutionTarget_EXECUTION_TARGET_HUB,
	}))
	if err != nil {
		return out, fmt.Errorf("list builtin control-plane catalog: %w", err)
	}

	for _, spec := range resp.Msg.GetTools() {
		if spec == nil || !spec.GetIsEnabled() ||
			spec.GetExecutionTarget() != toolv1.ExecutionTarget_EXECUTION_TARGET_HUB {
			continue
		}
		key := strings.TrimSpace(spec.GetBuiltinKey())
		if key == "" {
			continue
		}
		// The model calls the stable builtin_key so tool_approvals.tool_name and
		// ExecuteBuiltinRequest.builtin_key always match Hub authorization.
		name := key
		if _, collision := reserved[name]; collision {
			continue
		}
		policy := strings.TrimSpace(spec.GetApprovalPolicy())
		if policy == "deny" {
			continue
		}
		switch policy {
		case "auto", "rule_based", "require_approval":
		default:
			// Empty/unknown policy from the Hub must not widen execution: fail
			// closed into the node approval flow (Hub still checks tool_approvals).
			policy = "require_approval"
		}
		schema := strings.TrimSpace(spec.GetInputSchemaJson())
		if schema == "" || !json.Valid([]byte(schema)) {
			schema = "{}"
		}
		reserved[name] = struct{}{}
		out.defs = append(out.defs, runtime.ToolDefinition{
			Name:            name,
			Description:     spec.GetDescription(),
			InputSchemaJSON: schema,
		})
		out.refs[name] = builtinToolRef{key: key, approvalPolicy: policy}
		out.policies[name] = policy
	}
	return out, nil
}

// mergeToolDefs returns a new slice with base tools first (preserving their
// existing order) followed by discovered control-plane tools.
func mergeToolDefs(base, extra []runtime.ToolDefinition) []runtime.ToolDefinition {
	out := make([]runtime.ToolDefinition, 0, len(base)+len(extra))
	out = append(out, base...)
	out = append(out, extra...)
	return out
}

// builtinRequestIdempotencyKey follows the documented default
// builtin:<session_id>:<message_block_id>, falling back to a deterministic
// tool-call/argument hash when the block id is unavailable.
func builtinRequestIdempotencyKey(sessionID string, call runtime.ToolCall, builtinKey string) string {
	if blockID := strings.TrimSpace(call.MessageBlockID); blockID != "" {
		key := "builtin:" + sessionID + ":" + blockID
		if len(key) <= maxBuiltinIdempotencyKeyLen {
			return key
		}
	}
	if callID := strings.TrimSpace(call.ToolCallID); callID != "" {
		key := "builtin:" + sessionID + ":" + callID
		if len(key) <= maxBuiltinIdempotencyKeyLen {
			return key
		}
	}
	sum := sha256.Sum256([]byte(sessionID + "\x00" + builtinKey + "\x00" + call.ArgumentsJSON))
	return "builtin:" + sessionID + ":" + hex.EncodeToString(sum[:16])
}

func builtinFailureResult(ref builtinToolRef, code, message string) runtime.ToolResult {
	code = strings.TrimSpace(code)
	if code == "" {
		code = "error"
	}
	message = strings.TrimSpace(message)
	if message == "" {
		message = "builtin tool execution failed"
	}
	text := fmt.Sprintf("builtin tool %q failed (%s): %s", ref.key, code, message)
	finalized := local.FinalizeOutput(text, protocol.DefaultRedactor, local.DefaultMaxOutputBytes)
	return runtime.ToolResult{
		Content:    finalized.Content,
		FullOutput: finalized.FullOutput,
		Truncated:  finalized.Truncated,
		IsError:    true,
		Metadata: map[string]any{
			"builtin_key": ref.key,
			"error_code":  code,
		},
	}
}

func builtinConnectErrorResult(ref builtinToolRef, err error) runtime.ToolResult {
	code := "internal"
	message := err.Error()
	var connectErr *connect.Error
	if errors.As(err, &connectErr) {
		code = connectErr.Code().String()
		message = connectErr.Message()
	} else if c := connect.CodeOf(err); c != connect.CodeUnknown {
		code = c.String()
	}
	return builtinFailureResult(ref, code, message)
}
