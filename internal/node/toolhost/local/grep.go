package local

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

		f, openErr := rootFS.Open(p)
		if openErr != nil {
			return nil
		}
		info, statErr := f.Stat()
		if statErr != nil || !info.Mode().IsRegular() {
			_ = f.Close()
			return nil
		}

		// Read a bounded header first so binary files are skipped without
		// loading the whole file into memory. Matches are then scanned as a
		// stream, keeping memory bounded regardless of file size.
		header := make([]byte, 512)
		n, readErr := io.ReadFull(f, header)
		if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
			_ = f.Close()
			return nil
		}
		header = header[:n]
		if bytes.IndexByte(header, 0) >= 0 {
			_ = f.Close()
			return nil
		}

		scanner := bufio.NewScanner(io.MultiReader(bytes.NewReader(header), f))
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		lineNo := 0
		stopped := false
		for scanner.Scan() {
			if lineNo&1023 == 0 && ctx.Err() != nil {
				_ = f.Close()
				return ctx.Err()
			}
			lineNo++
			line := scanner.Text()
			if re.MatchString(line) {
				linesOut = append(linesOut, fmt.Sprintf("%s:%d:%s", p, lineNo, line))
				if len(linesOut) >= maxMatches {
					stopped = true
					break
				}
			}
		}
		_ = f.Close()
		if stopped {
			return fs.SkipAll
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
