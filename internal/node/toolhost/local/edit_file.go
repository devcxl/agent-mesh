package local

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strings"
)

type editFileTool struct{}

func (t *editFileTool) Name() string { return "edit_file" }
func (t *editFileTool) Description() string {
	return "Replace exact text within a file confined to the worktree root."
}
func (t *editFileTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"},"old_string":{"type":"string"},"new_string":{"type":"string"},"replace_all":{"type":"boolean"}},"required":["path","old_string","new_string"]}`)
}

func (t *editFileTool) Execute(_ context.Context, env ExecEnv, rawArgs json.RawMessage) (*ToolResult, error) {
	if env.Root == nil {
		return nil, errors.New("root confiner is required")
	}
	var args struct {
		Path       string `json:"path"`
		OldString  string `json:"old_string"`
		NewString  string `json:"new_string"`
		ReplaceAll bool   `json:"replace_all"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, fmt.Errorf("decode edit_file args: %w", err)
	}
	if strings.TrimSpace(args.Path) == "" {
		return nil, errors.New("path is required")
	}
	if args.OldString == "" {
		return nil, errors.New("old_string must not be empty")
	}

	info, err := env.Root.Stat(args.Path)
	if err != nil {
		return nil, err
	}
	perm := info.Mode().Perm()
	if perm == 0 {
		perm = fs.FileMode(0o644)
	}

	raw, err := env.Root.ReadFile(args.Path)
	if err != nil {
		return nil, err
	}
	content := string(raw)
	count := strings.Count(content, args.OldString)
	if count == 0 {
		return nil, fmt.Errorf("old_string not found in %s", args.Path)
	}
	if count > 1 && !args.ReplaceAll {
		return nil, fmt.Errorf("old_string matched %d times in %s; set replace_all=true or provide more context", count, args.Path)
	}

	var updated string
	if args.ReplaceAll {
		updated = strings.ReplaceAll(content, args.OldString, args.NewString)
	} else {
		updated = strings.Replace(content, args.OldString, args.NewString, 1)
	}

	if err := env.Root.WriteFile(args.Path, []byte(updated), perm); err != nil {
		return nil, err
	}

	replacements := 1
	if args.ReplaceAll {
		replacements = count
	}
	msg := fmt.Sprintf("edited %s (%d replacement(s))", args.Path, replacements)
	res := FinalizeOutput(msg, env.Redactor, env.MaxOutputBytes)
	res.Metadata = map[string]any{"path": args.Path, "replacements": replacements}
	return res, nil
}
