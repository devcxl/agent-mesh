package local

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"
)

type globTool struct{}

func (t *globTool) Name() string { return "glob" }
func (t *globTool) Description() string {
	return "Find files matching a glob pattern strictly inside the confined worktree root."
}
func (t *globTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"pattern":{"type":"string"},"path":{"type":"string"}},"required":["pattern"]}`)
}

func (t *globTool) Execute(ctx context.Context, env ExecEnv, rawArgs json.RawMessage) (*ToolResult, error) {
	if env.Root == nil {
		return nil, errors.New("root confiner is required")
	}
	var args struct {
		Pattern string `json:"pattern"`
		Path    string `json:"path"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, fmt.Errorf("decode glob args: %w", err)
	}
	if strings.TrimSpace(args.Pattern) == "" {
		return nil, errors.New("pattern is required")
	}

	startRel := "."
	if strings.TrimSpace(args.Path) != "" {
		var err error
		startRel, err = env.Root.CheckReadPath(args.Path)
		if err != nil {
			return nil, err
		}
	}

	pattern := strings.TrimPrefix(path.Clean(strings.ReplaceAll(args.Pattern, "\\", "/")), "./")
	rootFS := env.Root.FS()
	var matches []string

	err := fs.WalkDir(rootFS, startRel, func(p string, d fs.DirEntry, walkErr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if walkErr != nil {
			return nil
		}
		if d.IsDir() && d.Name() == ".git" {
			return fs.SkipDir
		}
		if d.IsDir() {
			return nil
		}
		relToStart := p
		if startRel != "." {
			relToStart = strings.TrimPrefix(p, startRel+"/")
		}
		if matchGlob(pattern, relToStart) || matchGlob(pattern, p) {
			matches = append(matches, p)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	sort.Strings(matches)
	out := strings.Join(matches, "\n")
	res := FinalizeOutput(out, env.Redactor, env.MaxOutputBytes)
	res.Metadata = map[string]any{"count": len(matches)}
	return res, nil
}

func matchGlob(pattern, candidate string) bool {
	if !strings.Contains(pattern, "**") {
		if !strings.Contains(pattern, "/") {
			if ok, _ := path.Match(pattern, path.Base(candidate)); ok {
				return true
			}
		}
		ok, _ := path.Match(pattern, candidate)
		return ok
	}

	patSegs := strings.Split(pattern, "/")
	candSegs := strings.Split(candidate, "/")
	return matchSegments(patSegs, candSegs)
}

func matchSegments(pat, cand []string) bool {
	if len(pat) == 0 {
		return len(cand) == 0
	}
	if pat[0] == "**" {
		for i := 0; i <= len(cand); i++ {
			if matchSegments(pat[1:], cand[i:]) {
				return true
			}
		}
		return false
	}
	if len(cand) == 0 {
		return false
	}
	ok, _ := path.Match(pat[0], cand[0])
	if !ok {
		return false
	}
	return matchSegments(pat[1:], cand[1:])
}
