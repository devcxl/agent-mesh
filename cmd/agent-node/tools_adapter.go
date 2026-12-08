package main

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/devcxl/agent-mesh/internal/node/runtime"
	"github.com/devcxl/agent-mesh/internal/node/toolhost/local"
	"github.com/devcxl/agent-mesh/internal/node/toolhost/mcp"
)

type toolExecutorAdapter struct {
	local    *local.Registry
	mcpHost  *mcp.Host
	mcpTools map[string]mcpToolRef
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
