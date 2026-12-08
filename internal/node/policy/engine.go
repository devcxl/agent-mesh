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
		return Decision{Kind: DecisionRequireApproval, Reason: "write operation requires approval", Rule: "rule_based_write"}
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
		if dest == "" || len(cfg.Rules.AllowedPaths) > 0 {
			return Decision{Kind: DecisionAllow, Reason: "fetch_attachment permitted within worktree", Rule: "rule_based_fetch"}
		}
		return Decision{Kind: DecisionRequireApproval, Reason: "writing attachment to worktree requires approval", Rule: "rule_based_write"}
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

	if cfg.ApprovalPolicy == PolicyAuto {
		return Decision{
			Kind:        DecisionAllow,
			Reason:      "simple command allowed under auto policy",
			Rule:        "approval_policy=auto",
			ASTAnalysis: ast,
		}
	}

	if cfg.ApprovalPolicy == PolicyRuleBased {
		if matchesCommandPrefix(ast.NormalizedCommand, cfg.Rules.AllowCmdPrefixes) {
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

func matchesCommandPrefix(normalized string, prefixes []string) bool {
	for _, rawPrefix := range prefixes {
		prefix := strings.Join(strings.Fields(rawPrefix), " ")
		if prefix == "" {
			continue
		}
		if normalized == prefix || strings.HasPrefix(normalized, prefix+" ") {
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

func looksLikeExternalOrEscapePath(arg string, root *RootConfiner) bool {
	if arg == "" || strings.HasPrefix(arg, "-") {
		return false
	}
	if strings.HasPrefix(arg, "~/") || arg == "~" {
		return true
	}
	if strings.Contains(arg, "..") {
		if _, err := root.RelPath(arg); err != nil {
			return true
		}
	}
	if filepath.IsAbs(arg) {
		if _, err := root.CheckReadPath(arg); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return true
		}
		if _, err := root.RelPath(arg); err != nil {
			return true
		}
	}
	return false
}
