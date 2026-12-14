package main

import (
	"context"
	"encoding/json"
	"strings"

	"connectrpc.com/connect"

	toolv1 "github.com/devcxl/agent-mesh/gen/proto/tool/v1"
	"github.com/devcxl/agent-mesh/gen/proto/tool/v1/toolv1connect"
	"github.com/devcxl/agent-mesh/internal/node/runtime"
	"github.com/devcxl/agent-mesh/internal/node/toolhost/local"
	"github.com/devcxl/agent-mesh/internal/node/toolhost/mcp"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

type toolExecutorAdapter struct {
	local         *local.Registry
	mcpHost       *mcp.Host
	mcpTools      map[string]mcpToolRef
	builtins      map[string]builtinToolRef
	builtinClient toolv1connect.BuiltinToolServiceClient
	sessionID     string
	fencingFn     func() int64
}

func (t *toolExecutorAdapter) Execute(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
	if ref, ok := t.mcpTools[call.ToolName]; ok {
		res, err := t.mcpHost.CallTool(ctx, ref.server, ref.tool, json.RawMessage(call.ArgumentsJSON))
		if err != nil {
			return runtime.ToolResult{}, err
		}
		var parts []string
		for _, c := range res.Content {
			if c.Text != "" {
				parts = append(parts, c.Text)
			}
		}
		return runtime.ToolResult{
			Content: strings.Join(parts, "\n"),
			IsError: res.IsError,
		}, nil
	}
	if ref, ok := t.builtins[call.ToolName]; ok {
		return t.executeBuiltin(ctx, ref, call), nil
	}
	execCtx := ctx
	if call.Approved {
		execCtx = local.WithApproved(ctx)
	}
	res, err := t.local.Execute(execCtx, call.ToolName, json.RawMessage(call.ArgumentsJSON))
	if err != nil {
		return runtime.ToolResult{}, err
	}
	return runtime.ToolResult{
		Content:    res.Content,
		FullOutput: res.FullOutput,
		Truncated:  res.Truncated,
	}, nil
}

// executeBuiltin routes one model tool call to Hub BuiltinToolService with the
// session, persisted tool_use block id, fencing token, and deterministic
// idempotency key. Hub enforces agent_tools authorization and approval
// consumption; failures become bounded IsError tool results instead of
// aborting the turn.
func (t *toolExecutorAdapter) executeBuiltin(ctx context.Context, ref builtinToolRef, call runtime.ToolCall) runtime.ToolResult {
	if t.builtinClient == nil {
		return builtinFailureResult(ref, "unavailable", "builtin tool client is not configured")
	}
	args := strings.TrimSpace(call.ArgumentsJSON)
	if args == "" {
		args = "{}"
	}
	fence := int64(0)
	if t.fencingFn != nil {
		fence = t.fencingFn()
	}
	resp, err := t.builtinClient.ExecuteBuiltin(ctx, connect.NewRequest(&toolv1.ExecuteBuiltinRequest{
		SessionId:      t.sessionID,
		MessageBlockId: strings.TrimSpace(call.MessageBlockID),
		BuiltinKey:     ref.key,
		ArgumentsJson:  args,
		IdempotencyKey: builtinRequestIdempotencyKey(t.sessionID, call, ref.key),
		FencingToken:   fence,
	}))
	if err != nil {
		return builtinConnectErrorResult(ref, err)
	}
	msg := resp.Msg
	if !msg.GetSuccess() {
		return builtinFailureResult(ref, msg.GetErrorCode(), msg.GetErrorMessage())
	}
	raw := strings.TrimSpace(msg.GetResultJson())
	if raw == "" {
		raw = "{}"
	}
	finalized := local.FinalizeOutput(raw, protocol.DefaultRedactor, local.DefaultMaxOutputBytes)
	metadata := map[string]any{
		"builtin_key":  ref.key,
		"deduplicated": msg.GetDeduplicated(),
	}
	if id := strings.TrimSpace(msg.GetAttachmentId()); id != "" {
		metadata["attachment_id"] = id
	}
	return runtime.ToolResult{
		Content:    finalized.Content,
		FullOutput: finalized.FullOutput,
		Truncated:  finalized.Truncated,
		IsError:    false,
		Metadata:   metadata,
	}
}
