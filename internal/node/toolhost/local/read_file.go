package local

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

type readFileTool struct{}

func (t *readFileTool) Name() string { return "read_file" }
func (t *readFileTool) Description() string {
	return "Read a file strictly confined within the worktree root."
}
func (t *readFileTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"},"offset":{"type":"integer","minimum":1},"limit":{"type":"integer","minimum":1}},"required":["path"]}`)
}

func (t *readFileTool) Execute(_ context.Context, env ExecEnv, rawArgs json.RawMessage) (*ToolResult, error) {
	if env.Root == nil {
		return nil, errors.New("root confiner is required")
	}
	var args struct {
		Path   string `json:"path"`
		Offset int    `json:"offset"`
		Limit  int    `json:"limit"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, fmt.Errorf("decode read_file args: %w", err)
	}
	if strings.TrimSpace(args.Path) == "" {
		return nil, errors.New("path is required")
	}

	data, err := env.Root.ReadFile(args.Path)
	if err != nil {
		return nil, err
	}

	text := string(data)
	if args.Offset > 0 || args.Limit > 0 {
		lines := strings.Split(text, "\n")
		start := 0
		if args.Offset > 1 {
			start = args.Offset - 1
		}
		if start >= len(lines) {
			text = ""
		} else {
			end := len(lines)
			if args.Limit > 0 && start+args.Limit < end {
				end = start + args.Limit
			}
			text = strings.Join(lines[start:end], "\n")
		}
	}

	res := FinalizeOutput(text, env.Redactor, env.MaxOutputBytes)
	res.Metadata = map[string]any{"path": args.Path, "bytes": len(data)}
	return res, nil
}
