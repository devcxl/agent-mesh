package policy

import (
	"encoding/json"
	"errors"
	"io/fs"
	"path/filepath"
	"strings"
)

// DecisionKind represents the policy evaluation outcome for a tool call.
type DecisionKind string

const (
	DecisionAllow           DecisionKind = "Allow"
	DecisionRequireApproval DecisionKind = "RequireApproval"
	DecisionDeny            DecisionKind = "Deny"
)

// ApprovalPolicy mirrors agent_tools.approval_policy in PostgreSQL.
type ApprovalPolicy string

const (
	PolicyAuto            ApprovalPolicy = "auto"
	PolicyRuleBased       ApprovalPolicy = "rule_based"
	PolicyRequireApproval ApprovalPolicy = "require_approval"
	PolicyDeny            ApprovalPolicy = "deny"
)

// PolicyRules mirrors agent_tools.policy_rules JSONB configuration.
//
// Rules are supplied by the caller. agent-node builds its Engine with a nil tool
// map, so local tools fall back to the default rule_based policy: reads/writes
// confined to the workspace root and simple non-dangerous commands are allowed
// without approval, while dangerous commands and shell AST violations require
// approval. The enforcement below also supports explicit allow prefixes matching
// argv tokens, deny patterns applied to raw and canonical paths, and never
// auto-approves unknown (including MCP) tools.
type PolicyRules struct {
	AllowCmdPrefixes []string `json:"allow_cmd_prefixes,omitempty"`
	DenyPatterns     []string `json:"deny_patterns,omitempty"`
	AllowedPaths     []string `json:"allowed_paths,omitempty"`
}

// ToolPolicyConfig configures approval policy and rule parameters for a single tool.
type ToolPolicyConfig struct {
	ApprovalPolicy ApprovalPolicy `json:"approval_policy"`
	Rules          PolicyRules    `json:"rules"`
}

// Decision contains the policy verdict, human-readable reason, and triggered rule name.
type Decision struct {
	Kind        DecisionKind
	Reason      string
	Rule        string
	ASTAnalysis *ShellAnalysis
}

// Engine evaluates local tool invocations against shell AST rules, os.Root path confinement,
// and configured per-tool approval policies.
type Engine struct {
	root          *RootConfiner
	defaultPolicy ApprovalPolicy
	tools         map[string]ToolPolicyConfig
}

// NewEngine constructs a policy Engine.
func NewEngine(root *RootConfiner, defaultPolicy ApprovalPolicy, tools map[string]ToolPolicyConfig) *Engine {
	if defaultPolicy == "" {
		defaultPolicy = PolicyRuleBased
	}
	copied := make(map[string]ToolPolicyConfig, len(tools))
	for k, v := range tools {
		copied[k] = v
	}
	return &Engine{
		root:          root,
		defaultPolicy: defaultPolicy,
		tools:         copied,
	}
}

// Evaluate checks a tool invocation (read_file, glob, grep, edit_file, write_file, bash, fetch_attachment).
func (e *Engine) Evaluate(toolName string, rawArgs json.RawMessage) Decision {
	cfg, ok := e.tools[toolName]
	if !ok {
		cfg = ToolPolicyConfig{ApprovalPolicy: e.defaultPolicy}
	}
	if cfg.ApprovalPolicy == "" {
		cfg.ApprovalPolicy = e.defaultPolicy
	}

	if cfg.ApprovalPolicy == PolicyDeny {
		return Decision{
			Kind:   DecisionDeny,
			Reason: "tool execution is denied by policy",
			Rule:   "approval_policy=deny",
		}
	}

	switch toolName {
	case "read_file", "glob", "grep":
		return e.evaluatePathTool(toolName, rawArgs, cfg, false)
	case "edit_file", "write_file":
		return e.evaluatePathTool(toolName, rawArgs, cfg, true)
	case "fetch_attachment":
		return e.evaluateFetchAttachment(rawArgs, cfg)
	case "bash":
		return e.evaluateBash(rawArgs, cfg)
	default:
		// Non-local tools (MCP catalog entries, future tools) have no argument
		// schema the engine understands, so they can never be auto-approved. Still
		// apply deny_patterns to the raw arguments (and every decoded JSON string,
		// so \/etc\/passwd escapes cannot dodge the check) so a configured rule
		// cannot be bypassed by routing the same payload through an MCP tool.
		if d := checkDenyPatternsJSON(rawArgs, cfg.Rules.DenyPatterns); d != nil {
			return *d
		}
		return Decision{
			Kind:   DecisionRequireApproval,
			Reason: "unknown tool requires approval",
			Rule:   "unknown_tool",
		}
	}
}

func (e *Engine) evaluatePathTool(toolName string, rawArgs json.RawMessage, cfg ToolPolicyConfig, isWrite bool) Decision {
	var args struct {
		Path string `json:"path"`
	}
	if len(rawArgs) > 0 {
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return Decision{
				Kind:   DecisionDeny,
				Reason: "invalid JSON arguments: " + err.Error(),
				Rule:   "invalid_args",
			}
		}
	}

	targetPath := strings.TrimSpace(args.Path)
	if targetPath == "" {
		if toolName == "read_file" || toolName == "edit_file" || toolName == "write_file" {
			return Decision{
				Kind:   DecisionDeny,
				Reason: "path argument is required",
				Rule:   "missing_path",
			}
		}
		targetPath = "."
	}

	relPath, escapeDec := e.checkConfinement(targetPath, isWrite)
	if escapeDec != nil {
		return *escapeDec
	}

	if d := checkDenyPatterns(targetPath, cfg.Rules.DenyPatterns); d != nil {
		return *d
	}
	// Deny patterns are substring checks over user-controlled text, so a raw path
	// such as "docs/../secrets/db" can hide the banned component. Always apply them
	// to the canonical root-relative path (and its absolute form) as well.
	if d := checkCanonicalDenyPatterns(e.root, relPath, cfg.Rules.DenyPatterns); d != nil {
		return *d
	}

	if len(cfg.Rules.AllowedPaths) > 0 && !matchesAllowedPaths(relPath, cfg.Rules.AllowedPaths) {
		return Decision{
			Kind:   DecisionRequireApproval,
			Reason: "path is outside configured allowed_paths",
			Rule:   "allowed_paths",
		}
	}

	switch cfg.ApprovalPolicy {
	case PolicyAuto:
		return Decision{Kind: DecisionAllow, Reason: "auto policy within root", Rule: "approval_policy=auto"}
	case PolicyRequireApproval:
		return Decision{Kind: DecisionRequireApproval, Reason: "tool policy requires approval", Rule: "approval_policy=require_approval"}
	case PolicyRuleBased:
		if !isWrite {
			return Decision{Kind: DecisionAllow, Reason: "read-only tool confined within worktree root", Rule: "rule_based_read"}
		}
		if len(cfg.Rules.AllowedPaths) > 0 {
			return Decision{Kind: DecisionAllow, Reason: "write path matches allowed_paths within root", Rule: "allowed_paths"}
		}
		// Default rule_based policy: writes confined to the configured workspace
		// root are non-dangerous and execute without approval.
		return Decision{Kind: DecisionAllow, Reason: "write confined within worktree root", Rule: "rule_based_write"}
	default:
		return Decision{Kind: DecisionRequireApproval, Reason: "unknown approval policy", Rule: "fail_closed"}
	}
}

func (e *Engine) evaluateFetchAttachment(rawArgs json.RawMessage, cfg ToolPolicyConfig) Decision {
	var args struct {
		AttachmentID string `json:"attachment_id"`
		DestPath     string `json:"dest_path"`
	}
	if len(rawArgs) > 0 {
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return Decision{
				Kind:   DecisionDeny,
				Reason: "invalid JSON arguments: " + err.Error(),
				Rule:   "invalid_args",
			}
		}
	}

	dest := strings.TrimSpace(args.DestPath)
	if dest != "" {
		relPath, escapeDec := e.checkConfinement(dest, true)
		if escapeDec != nil {
			return *escapeDec
		}
		if d := checkDenyPatterns(dest, cfg.Rules.DenyPatterns); d != nil {
			return *d
		}
		if d := checkCanonicalDenyPatterns(e.root, relPath, cfg.Rules.DenyPatterns); d != nil {
			return *d
		}
		if len(cfg.Rules.AllowedPaths) > 0 && !matchesAllowedPaths(relPath, cfg.Rules.AllowedPaths) {
			return Decision{
				Kind:   DecisionRequireApproval,
				Reason: "dest_path is outside configured allowed_paths",
				Rule:   "allowed_paths",
			}
		}
	}

	switch cfg.ApprovalPolicy {
	case PolicyAuto:
		return Decision{Kind: DecisionAllow, Reason: "auto policy", Rule: "approval_policy=auto"}
	case PolicyRequireApproval:
		return Decision{Kind: DecisionRequireApproval, Reason: "tool policy requires approval", Rule: "approval_policy=require_approval"}
	case PolicyRuleBased:
		// dest_path confinement (and deny_patterns/allowed_paths) was already
		// checked above; a destination inside the workspace root is allowed.
		return Decision{Kind: DecisionAllow, Reason: "fetch_attachment permitted within worktree", Rule: "rule_based_fetch"}
	default:
		return Decision{Kind: DecisionRequireApproval, Reason: "unknown approval policy", Rule: "fail_closed"}
	}
}

func (e *Engine) evaluateBash(rawArgs json.RawMessage, cfg ToolPolicyConfig) Decision {
	var args struct {
		Command string `json:"command"`
	}
	if len(rawArgs) > 0 {
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return Decision{
				Kind:   DecisionDeny,
				Reason: "invalid JSON arguments: " + err.Error(),
				Rule:   "invalid_args",
			}
		}
	}

	ast := AnalyzeShellCommand(args.Command)

	if d := checkDenyPatterns(args.Command, cfg.Rules.DenyPatterns); d != nil {
		d.ASTAnalysis = ast
		return *d
	}
	if ast.NormalizedCommand != "" {
		if d := checkDenyPatterns(ast.NormalizedCommand, cfg.Rules.DenyPatterns); d != nil {
			d.ASTAnalysis = ast
			return *d
		}
	}

	if cfg.ApprovalPolicy == PolicyRequireApproval {
		return Decision{
			Kind:        DecisionRequireApproval,
			Reason:      "bash policy requires approval",
			Rule:        "approval_policy=require_approval",
			ASTAnalysis: ast,
		}
	}

	// Shell AST guard: NEVER auto-approve chains, pipes, substitutions, redirects, or parse failures.
	if ast.RequiresApproval() {
		return Decision{
			Kind:        DecisionRequireApproval,
			Reason:      "shell AST guard blocked auto-approval: " + strings.Join(ast.Reasons, "; "),
			Rule:        "ast_guard",
			ASTAnalysis: ast,
		}
	}

	// Check for suspicious path arguments escaping root in simple commands.
	if e.root != nil {
		for _, arg := range ast.Args[1:] {
			if looksLikeExternalOrEscapePath(arg, e.root) {
				return Decision{
					Kind:        DecisionRequireApproval,
					Reason:      "command argument references path outside worktree root: " + arg,
					Rule:        "path_confinement",
					ASTAnalysis: ast,
				}
			}
		}
	}

	// Dangerous executables/subcommands always require human approval, even when
	// their arguments stay inside the workspace root.
	if d := classifyBashCommand(ast); d != nil {
		return *d
	}

	if cfg.ApprovalPolicy == PolicyAuto {
		return Decision{
			Kind:        DecisionAllow,
			Reason:      "simple command allowed under auto policy",
			Rule:        "approval_policy=auto",
			ASTAnalysis: ast,
		}
	}

	if cfg.ApprovalPolicy == PolicyRuleBased {
		if len(cfg.Rules.AllowCmdPrefixes) > 0 {
			if matchesCommandPrefix(ast.Args, cfg.Rules.AllowCmdPrefixes) {
				return Decision{
					Kind:        DecisionAllow,
					Reason:      "simple command matched allow_cmd_prefixes",
					Rule:        "allow_cmd_prefixes",
					ASTAnalysis: ast,
				}
			}
			return Decision{
				Kind:        DecisionRequireApproval,
				Reason:      "command did not match allow_cmd_prefixes",
				Rule:        "unlisted_command",
				ASTAnalysis: ast,
			}
		}
		// Default rule_based policy without an explicit prefix allowlist:
		// simple, non-dangerous commands confined to the workspace root
		// execute without approval.
		return Decision{
			Kind:        DecisionAllow,
			Reason:      "simple non-dangerous command within worktree root",
			Rule:        "rule_based_safe_command",
			ASTAnalysis: ast,
		}
	}

	return Decision{
		Kind:        DecisionRequireApproval,
		Reason:      "unknown approval policy",
		Rule:        "fail_closed",
		ASTAnalysis: ast,
	}
}

func (e *Engine) checkConfinement(targetPath string, isWrite bool) (string, *Decision) {
	if e.root == nil {
		clean := filepath.ToSlash(filepath.Clean(targetPath))
		if filepath.IsAbs(targetPath) || !filepath.IsLocal(filepath.FromSlash(clean)) {
			return "", &Decision{
				Kind:   DecisionDeny,
				Reason: ErrPathEscape.Error(),
				Rule:   "os_root_confinement",
			}
		}
		return clean, nil
	}

	var (
		rel string
		err error
	)
	if isWrite {
		rel, err = e.root.CheckWritePath(targetPath)
	} else {
		rel, err = e.root.CheckReadPath(targetPath)
		if errors.Is(err, fs.ErrNotExist) {
			// Still verify ancestor directories do not contain symlink escapes.
			if rel2, werr := e.root.CheckWritePath(targetPath); werr == nil {
				rel = rel2
				err = nil
			} else {
				err = werr
			}
		}
	}
	if err != nil {
		return "", &Decision{
			Kind:   DecisionDeny,
			Reason: err.Error(),
			Rule:   "os_root_confinement",
		}
	}
	return rel, nil
}

func checkDenyPatterns(input string, patterns []string) *Decision {
	lowerInput := strings.ToLower(input)
	for _, pat := range patterns {
		p := strings.TrimSpace(pat)
		if p == "" {
			continue
		}
		if strings.Contains(lowerInput, strings.ToLower(p)) {
			return &Decision{
				Kind:   DecisionDeny,
				Reason: "matched deny_patterns: " + p,
				Rule:   "deny_patterns",
			}
		}
	}
	return nil
}

// checkDenyPatternsJSON applies deny_patterns to the raw JSON text and to every
// decoded JSON string value/key. Decoding matters because a client can encode
// "/etc/passwd" as "\/etc\/passwd", which the raw substring check would miss.
func checkDenyPatternsJSON(raw json.RawMessage, patterns []string) *Decision {
	if len(patterns) == 0 || len(raw) == 0 {
		return nil
	}
	if d := checkDenyPatterns(string(raw), patterns); d != nil {
		return d
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil
	}
	var walk func(any) *Decision
	walk = func(v any) *Decision {
		switch value := v.(type) {
		case string:
			return checkDenyPatterns(value, patterns)
		case []any:
			for _, item := range value {
				if d := walk(item); d != nil {
					return d
				}
			}
		case map[string]any:
			for key, item := range value {
				if d := checkDenyPatterns(key, patterns); d != nil {
					return d
				}
				if d := walk(item); d != nil {
					return d
				}
			}
		}
		return nil
	}
	return walk(decoded)
}

// checkCanonicalDenyPatterns applies deny_patterns to the canonical root-relative
// path and, when available, its absolute form. Callers still check the raw input
// first so patterns written against the literal user string keep matching.
func checkCanonicalDenyPatterns(root *RootConfiner, relPath string, patterns []string) *Decision {
	if len(patterns) == 0 || relPath == "" || relPath == "." {
		return nil
	}
	if d := checkDenyPatterns(relPath, patterns); d != nil {
		return d
	}
	if root != nil && root.RootDir() != "" {
		if d := checkDenyPatterns(filepath.Join(root.RootDir(), filepath.FromSlash(relPath)), patterns); d != nil {
			return d
		}
	}
	return nil
}

// matchesCommandPrefix matches allow_cmd_prefixes per argv token. Comparing the
// space-joined command would let `"go test" evil` (argv[0] == "go test") satisfy
// the `go test` prefix even though the shell runs an entirely different binary.
func matchesCommandPrefix(args []string, prefixes []string) bool {
	if len(args) == 0 {
		return false
	}
	for _, rawPrefix := range prefixes {
		prefix := strings.Fields(rawPrefix)
		if len(prefix) == 0 || len(prefix) > len(args) {
			continue
		}
		matched := true
		for i, field := range prefix {
			if args[i] != field {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

func matchesAllowedPaths(relPath string, allowed []string) bool {
	normRel := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(relPath)), "./")
	for _, raw := range allowed {
		p := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(raw)), "./")
		if p == "." || p == "" {
			return true
		}
		if normRel == p || strings.HasPrefix(normRel, p+"/") {
			return true
		}
	}
	return false
}

// looksLikeExternalOrEscapePath reports whether a command argument embeds a path
// that leaves the worktree root. It understands value-carrying flags because
// `ls -la` style tokens are not paths, while `--file=/etc/passwd`, `-C/etc` and
// `--git-dir=/etc` are. Tilde expansion is always treated as external since the
// shell would resolve it to a home directory outside the worktree.
func looksLikeExternalOrEscapePath(arg string, root *RootConfiner) bool {
	for _, candidate := range pathCandidateValues(arg) {
		if pathEscapesRoot(candidate, root) {
			return true
		}
	}
	return false
}

// pathCandidateValues extracts the path-like values a single argv token carries:
//   - plain arguments ("src/main.go")
//   - long flags with values ("--file=/etc/passwd", "--git-dir=/etc")
//   - short flags with attached values ("-C/etc", "-C../..")
//
// Bare boolean flags ("--stat", "-la") yield no candidates.
func pathCandidateValues(arg string) []string {
	if arg == "" || arg == "-" || arg == "--" {
		return nil
	}
	if strings.HasPrefix(arg, "--") {
		name, value, found := strings.Cut(arg[2:], "=")
		if !found || name == "" || value == "" || strings.HasPrefix(name, "no-") {
			return nil
		}
		// Always inspect the value as a path candidate. Non-path values simply
		// fail the existence checks and are ignored; a symlink named like a bare
		// filename (--file=escape_file) still escapes and must be caught.
		return []string{value}
	}
	if strings.HasPrefix(arg, "-") {
		rest := arg[1:]
		// Single-dash flags may attach their value directly ("-C/etc"). The flag
		// name is conventionally one byte, so inspect the remainder.
		if len(rest) > 1 {
			candidate := rest[1:]
			if looksPathLike(candidate) {
				return []string{candidate}
			}
		}
		return nil
	}
	return []string{arg}
}

func looksPathLike(value string) bool {
	return strings.HasPrefix(value, "/") ||
		strings.HasPrefix(value, "~") ||
		strings.HasPrefix(value, ".") ||
		strings.Contains(value, "/")
}

func pathEscapesRoot(candidate string, root *RootConfiner) bool {
	if candidate == "" || candidate == "-" {
		return false
	}
	if strings.HasPrefix(candidate, "~") {
		return true
	}
	// The AST stage rejects globs, but keep this defensive: an unresolved glob
	// could expand to arbitrary paths at execution time.
	if strings.ContainsAny(candidate, "*?[") {
		return true
	}
	if _, err := root.RelPath(candidate); err != nil {
		return true
	}
	if filepath.IsAbs(candidate) {
		if _, err := root.CheckReadPath(candidate); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return true
		}
		return false
	}
	if _, err := root.CheckReadPath(candidate); err == nil {
		return false
	} else if !errors.Is(err, fs.ErrNotExist) {
		// Existing symlink (or other stat failure) that os.Root refuses to follow.
		return true
	}
	// The leaf does not exist; verify existing ancestors are not symlinks that
	// escape the root (e.g. a worktree directory linked to /etc).
	if _, err := root.CheckWritePath(candidate); err != nil {
		return true
	}
	return false
}
