package local

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

type writeFileTool struct{}

func (t *writeFileTool) Name() string { return "write_file" }
func (t *writeFileTool) Description() string {
	return "Create or overwrite a file strictly confined within the worktree root."
}
func (t *writeFileTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"},"content":{"type":"string"}},"required":["path","content"]}`)
}

func (t *writeFileTool) Execute(_ context.Context, env ExecEnv, rawArgs json.RawMessage) (*ToolResult, error) {
	if env.Root == nil {
		return nil, errors.New("root confiner is required")
	}
	var args struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, fmt.Errorf("decode write_file args: %w", err)
	}
	if strings.TrimSpace(args.Path) == "" {
		return nil, errors.New("path is required")
	}

	data := []byte(args.Content)
	if err := env.Root.WriteFile(args.Path, data, 0o644); err != nil {
		return nil, err
	}

	msg := fmt.Sprintf("wrote %d bytes to %s", len(data), args.Path)
	res := FinalizeOutput(msg, env.Redactor, env.MaxOutputBytes)
	res.Metadata = map[string]any{"path": args.Path, "bytes": len(data)}
	return res, nil
}
