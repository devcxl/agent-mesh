package local

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"strings"
)

type grepTool struct{}

func (t *grepTool) Name() string { return "grep" }
func (t *grepTool) Description() string {
	return "Search file contents matching a regex pattern strictly inside the worktree root."
}
func (t *grepTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"pattern":{"type":"string"},"path":{"type":"string"},"glob":{"type":"string"},"case_insensitive":{"type":"boolean"},"max_matches":{"type":"integer","minimum":1}},"required":["pattern"]}`)
}

func (t *grepTool) Execute(ctx context.Context, env ExecEnv, rawArgs json.RawMessage) (*ToolResult, error) {
	if env.Root == nil {
		return nil, errors.New("root confiner is required")
	}
	var args struct {
		Pattern         string `json:"pattern"`
		Path            string `json:"path"`
		Glob            string `json:"glob"`
		CaseInsensitive bool   `json:"case_insensitive"`
		MaxMatches      int    `json:"max_matches"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, fmt.Errorf("decode grep args: %w", err)
	}
	if args.Pattern == "" {
		return nil, errors.New("pattern is required")
	}

	expr := args.Pattern
	if args.CaseInsensitive {
		expr = "(?i)" + expr
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return nil, fmt.Errorf("invalid regex pattern: %w", err)
	}

	startRel := "."
	if strings.TrimSpace(args.Path) != "" {
		startRel, err = env.Root.CheckReadPath(args.Path)
		if err != nil {
			return nil, err
		}
	}

	maxMatches := args.MaxMatches
	if maxMatches <= 0 {
		maxMatches = 500
	}

	globPattern := strings.TrimSpace(args.Glob)
	rootFS := env.Root.FS()
	var linesOut []string

	err = fs.WalkDir(rootFS, startRel, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.IsDir() && d.Name() == ".git" {
			return fs.SkipDir
		}
		if d.IsDir() {
			return nil
		}
		if globPattern != "" && !matchGlob(globPattern, p) && !matchGlob(globPattern, path.Base(p)) {
			return nil
		}

		data, readErr := fs.ReadFile(rootFS, p)
		if readErr != nil {
			return nil
		}
		// Skip binary files
		sample := data
		if len(sample) > 512 {
			sample = sample[:512]
		}
		if bytes.IndexByte(sample, 0) >= 0 {
			return nil
		}

		scanner := bufio.NewScanner(bytes.NewReader(data))
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		lineNo := 0
		for scanner.Scan() {
			lineNo++
			line := scanner.Text()
			if re.MatchString(line) {
				linesOut = append(linesOut, fmt.Sprintf("%s:%d:%s", p, lineNo, line))
				if len(linesOut) >= maxMatches {
					return fs.SkipAll
				}
			}
		}
		return nil
	})
	if err != nil && !errors.Is(err, fs.SkipAll) {
		return nil, err
	}

	res := FinalizeOutput(strings.Join(linesOut, "\n"), env.Redactor, env.MaxOutputBytes)
	res.Metadata = map[string]any{"matches": len(linesOut)}
	return res, nil
}
