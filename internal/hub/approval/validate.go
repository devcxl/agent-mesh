package approval

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/devcxl/agent-mesh/internal/shellast"
)

// ============================================================================
// Modified Arguments Re-Validation (JSON Schema + Unbypassable Hard Policy)
// ============================================================================

var pathLikeFieldNames = map[string]struct{}{
	"path":          {},
	"file_path":     {},
	"filepath":      {},
	"target_path":   {},
	"dest_path":     {},
	"source_path":   {},
	"src_path":      {},
	"cwd":           {},
	"working_dir":   {},
	"worktree_path": {},
	"dir":           {},
	"directory":     {},
	"file":          {},
	"files":         {},
	"paths":         {},
	"destination":   {},
	"src":           {},
	"dest":          {},
}

var commandLikeFieldNames = map[string]struct{}{
	"command": {},
	"cmd":     {},
	"script":  {},
}

var dangerousExecutables = map[string]struct{}{
	"sudo":     {},
	"su":       {},
	"doas":     {},
	"mkfs":     {},
	"fdisk":    {},
	"parted":   {},
	"dd":       {},
	"shutdown": {},
	"reboot":   {},
	"halt":     {},
	"poweroff": {},
	"init":     {},
	"insmod":   {},
	"rmmod":    {},
	"modprobe": {},
	"nc":       {},
	"ncat":     {},
	"netcat":   {},
	"socat":    {},
	"eval":     {},
	"exec":     {},
	"source":   {},
}

// ValidateModifiedArguments enforces tools.input_schema compliance and unbypassable hard policy
// constraints (forbidden paths, dangerous shell AST patterns, schema type mismatches).
func ValidateModifiedArguments(toolName string, inputSchemaRaw, execConfigRaw, modifiedArgsRaw []byte) error {
	trimmed := bytes.TrimSpace(modifiedArgsRaw)
	if len(trimmed) == 0 {
		return errors.New("modified_arguments_json must not be empty")
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err != nil {
		return fmt.Errorf("modified_arguments_json is invalid JSON: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return errors.New("modified_arguments_json must contain a single JSON value")
	}
	argsObj, ok := parsed.(map[string]any)
	if !ok {
		return errors.New("modified_arguments_json must be a JSON object")
	}

	// 1. Validate against tools.input_schema when present and non-empty.
	if len(bytes.TrimSpace(inputSchemaRaw)) > 0 {
		decSchema := json.NewDecoder(bytes.NewReader(inputSchemaRaw))
		decSchema.UseNumber()
		var schemaObj map[string]any
		if err := decSchema.Decode(&schemaObj); err != nil {
			// Fail closed: a corrupted tool schema must not silently bypass
			// argument validation for a human-modified approval.
			return fmt.Errorf("tool input_schema is invalid JSON: %w", err)
		}
		if len(schemaObj) > 0 {
			if err := validateJSONAgainstSchema("$", argsObj, schemaObj); err != nil {
				return fmt.Errorf("modified_arguments_json schema validation failed: %w", err)
			}
		}
	}

	// 2. Enforce optional execution_config deny_patterns if configured on the tool.
	if len(bytes.TrimSpace(execConfigRaw)) > 0 {
		var execCfg struct {
			DenyPatterns []string `json:"deny_patterns"`
		}
		if err := json.Unmarshal(execConfigRaw, &execCfg); err == nil && len(execCfg.DenyPatterns) > 0 {
			lowerRaw := strings.ToLower(string(trimmed))
			for _, pat := range execCfg.DenyPatterns {
				p := strings.ToLower(strings.TrimSpace(pat))
				if p != "" && strings.Contains(lowerRaw, p) {
					return fmt.Errorf("modified_arguments_json violates tool deny_patterns (%q)", pat)
				}
			}
		}
	}

	// 3. Enforce unbypassable hard policy constraints across all arguments.
	return enforceHardPolicyConstraints(strings.ToLower(strings.TrimSpace(toolName)), argsObj)
}

func enforceHardPolicyConstraints(toolName string, args map[string]any) error {
	return walkHardPolicyValue("", toolName, args)
}

func walkHardPolicyValue(fieldName, toolName string, val any) error {
	switch v := val.(type) {
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if err := walkHardPolicyValue(strings.ToLower(strings.TrimSpace(k)), toolName, v[k]); err != nil {
				return err
			}
		}
	case []any:
		for _, item := range v {
			if err := walkHardPolicyValue(fieldName, toolName, item); err != nil {
				return err
			}
		}
	case string:
		if strings.ContainsRune(v, '\x00') {
			return errors.New("hard policy violation: NUL byte in argument")
		}
		if _, isPath := pathLikeFieldNames[fieldName]; isPath {
			if err := validateHardPath(fieldName, v); err != nil {
				return err
			}
		}
		if _, isCmd := commandLikeFieldNames[fieldName]; isCmd || ((toolName == "bash" || toolName == "shell" || toolName == "local_cli") && fieldName == "command") {
			if err := validateHardShellCommand(v); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateHardPath(field, p string) error {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return nil
	}
	if strings.ContainsRune(trimmed, '\x00') {
		return fmt.Errorf("hard policy violation: NUL byte in %s", field)
	}
	if strings.HasPrefix(trimmed, "~") {
		return fmt.Errorf("hard policy violation: home directory expansion forbidden in %s (%q)", field, trimmed)
	}
	if strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, `\`) || hasWindowsDrivePrefix(trimmed) {
		return fmt.Errorf("hard policy violation: absolute path forbidden in %s (%q)", field, trimmed)
	}

	slash := strings.ReplaceAll(trimmed, `\`, "/")
	for _, seg := range strings.Split(slash, "/") {
		if seg == ".." {
			return fmt.Errorf("hard policy violation: path traversal '..' forbidden in %s (%q)", field, trimmed)
		}
	}
	clean := filepath.ToSlash(filepath.Clean(slash))
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return fmt.Errorf("hard policy violation: path traversal forbidden in %s (%q)", field, trimmed)
	}

	if isSensitiveForbiddenPath(slash) || isSensitiveForbiddenPath(clean) {
		return fmt.Errorf("hard policy violation: forbidden sensitive path in %s (%q)", field, trimmed)
	}
	return nil
}

// hasTraversalSegment reports whether p contains a ".." path segment. Substring matching
// would reject legitimate arguments such as Go's "./..." wildcard.
func hasTraversalSegment(p string) bool {
	normalized := strings.ReplaceAll(p, `\`, "/")
	for _, seg := range strings.Split(normalized, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func hasWindowsDrivePrefix(p string) bool {
	if len(p) < 2 {
		return false
	}
	c := p[0]
	return ((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) && p[1] == ':'
}

func isSensitiveForbiddenPath(slashPath string) bool {
	lower := strings.ToLower(strings.TrimSpace(slashPath))
	if lower == "" {
		return false
	}
	for _, prefix := range []string{"/etc/", "/proc/", "/sys/", "/dev/", "/root/", "etc/", "proc/", "sys/", "dev/"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	if strings.Contains(lower, "/.ssh/") || strings.HasPrefix(lower, ".ssh/") || lower == ".ssh" {
		return true
	}
	if strings.Contains(lower, "/.git/config") || lower == ".git/config" || strings.Contains(lower, "/.git/hooks") || strings.HasPrefix(lower, ".git/hooks") {
		return true
	}

	for _, seg := range strings.Split(lower, "/") {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".env" || strings.HasPrefix(seg, ".env.") {
			return true
		}
		if strings.HasSuffix(seg, ".pem") || strings.HasSuffix(seg, ".key") || seg == "id_rsa" || seg == "id_ed25519" {
			return true
		}
	}
	return false
}

func validateHardShellCommand(cmd string) error {
	trimmed := strings.TrimSpace(cmd)
	if trimmed == "" {
		return errors.New("hard policy violation: shell command must not be empty")
	}

	ast := shellast.AnalyzeShellCommand(trimmed)
	if ast.ParseErr != nil {
		return fmt.Errorf("hard policy violation: unparseable shell command: %w", ast.ParseErr)
	}
	if ast.RequiresApproval() {
		return fmt.Errorf("hard policy violation: dangerous shell AST pattern (%s)", strings.Join(ast.Reasons, "; "))
	}

	baseExe := strings.ToLower(filepath.Base(strings.ReplaceAll(ast.Command, `\`, "/")))
	if _, forbidden := dangerousExecutables[baseExe]; forbidden {
		return fmt.Errorf("hard policy violation: forbidden executable %q", ast.Command)
	}

	if baseExe == "rm" {
		hasRecursiveOrForce := false
		for _, arg := range ast.Args[1:] {
			la := strings.ToLower(arg)
			if la == "--recursive" || la == "--force" || (strings.HasPrefix(la, "-") && !strings.HasPrefix(la, "--") && (strings.ContainsRune(la, 'r') || strings.ContainsRune(la, 'f'))) {
				hasRecursiveOrForce = true
				break
			}
		}
		if hasRecursiveOrForce {
			for _, arg := range ast.Args[1:] {
				if strings.HasPrefix(arg, "-") {
					continue
				}
				if arg == "/" || arg == "/*" || arg == "~" || strings.HasPrefix(arg, "~/") || strings.Contains(arg, "..") || arg == "." || arg == "*" {
					return fmt.Errorf("hard policy violation: destructive rm target %q", arg)
				}
			}
		}
	}

	for _, arg := range ast.Args[1:] {
		if strings.HasPrefix(arg, "~") || hasTraversalSegment(arg) || isSensitiveForbiddenPath(arg) {
			return fmt.Errorf("hard policy violation: forbidden path argument %q", arg)
		}
		if strings.HasPrefix(arg, "/") && !strings.HasPrefix(arg, "/tmp/") {
			return fmt.Errorf("hard policy violation: absolute path argument %q", arg)
		}
	}

	return nil
}

func validateJSONAgainstSchema(path string, val any, schema map[string]any) error {
	if len(schema) == 0 {
		return nil
	}

	if rawType, hasType := schema["type"]; hasType {
		if !matchesSchemaType(val, rawType) {
			return fmt.Errorf("%s: value %T does not match schema type %v", path, val, rawType)
		}
	}

	if rawEnum, hasEnum := schema["enum"]; hasEnum {
		if enumSlice, ok := rawEnum.([]any); ok && len(enumSlice) > 0 {
			matched := false
			for _, candidate := range enumSlice {
				if jsonValuesEqual(val, candidate) {
					matched = true
					break
				}
			}
			if !matched {
				return fmt.Errorf("%s: value %v is not in enum %v", path, val, enumSlice)
			}
		}
	}

	switch typed := val.(type) {
	case map[string]any:
		if reqRaw, ok := schema["required"].([]any); ok {
			for _, r := range reqRaw {
				reqKey, ok := r.(string)
				if !ok {
					continue
				}
				if _, exists := typed[reqKey]; !exists {
					return fmt.Errorf("%s.%s: missing required property", path, reqKey)
				}
			}
		}
		props, _ := schema["properties"].(map[string]any)
		for k, propVal := range typed {
			if props != nil {
				if propSchemaRaw, exists := props[k]; exists {
					if propSchema, ok := propSchemaRaw.(map[string]any); ok {
						if err := validateJSONAgainstSchema(path+"."+k, propVal, propSchema); err != nil {
							return err
						}
					}
					continue
				}
			}
			if addRaw, hasAdd := schema["additionalProperties"]; hasAdd {
				switch addCfg := addRaw.(type) {
				case bool:
					if !addCfg {
						return fmt.Errorf("%s.%s: additional property is not allowed", path, k)
					}
				case map[string]any:
					if err := validateJSONAgainstSchema(path+"."+k, propVal, addCfg); err != nil {
						return err
					}
				}
			}
		}

	case []any:
		if minItems, ok := asInt64(schema["minItems"]); ok && int64(len(typed)) < minItems {
			return fmt.Errorf("%s: array length %d < minItems %d", path, len(typed), minItems)
		}
		if maxItems, ok := asInt64(schema["maxItems"]); ok && int64(len(typed)) > maxItems {
			return fmt.Errorf("%s: array length %d > maxItems %d", path, len(typed), maxItems)
		}
		if itemSchema, ok := schema["items"].(map[string]any); ok {
			for idx, item := range typed {
				if err := validateJSONAgainstSchema(fmt.Sprintf("%s[%d]", path, idx), item, itemSchema); err != nil {
					return err
				}
			}
		}

	case string:
		runeLen := int64(utf8.RuneCountInString(typed))
		if minLen, ok := asInt64(schema["minLength"]); ok && runeLen < minLen {
			return fmt.Errorf("%s: string length %d < minLength %d", path, runeLen, minLen)
		}
		if maxLen, ok := asInt64(schema["maxLength"]); ok && runeLen > maxLen {
			return fmt.Errorf("%s: string length %d > maxLength %d", path, runeLen, maxLen)
		}
		if pat, ok := schema["pattern"].(string); ok && pat != "" {
			re, err := regexp.Compile(pat)
			if err == nil && !re.MatchString(typed) {
				return fmt.Errorf("%s: string does not match pattern %q", path, pat)
			}
		}

	case json.Number, float64, int64:
		num, ok := asFloat64(typed)
		if ok {
			if minVal, ok := asFloat64(schema["minimum"]); ok && num < minVal {
				return fmt.Errorf("%s: value %v < minimum %v", path, num, minVal)
			}
			if maxVal, ok := asFloat64(schema["maximum"]); ok && num > maxVal {
				return fmt.Errorf("%s: value %v > maximum %v", path, num, maxVal)
			}
			if exMin, ok := asFloat64(schema["exclusiveMinimum"]); ok && num <= exMin {
				return fmt.Errorf("%s: value %v <= exclusiveMinimum %v", path, num, exMin)
			}
			if exMax, ok := asFloat64(schema["exclusiveMaximum"]); ok && num >= exMax {
				return fmt.Errorf("%s: value %v >= exclusiveMaximum %v", path, num, exMax)
			}
		}
	}

	return nil
}

func matchesSchemaType(val any, rawType any) bool {
	switch t := rawType.(type) {
	case string:
		return matchesSingleType(val, t)
	case []any:
		for _, item := range t {
			if ts, ok := item.(string); ok && matchesSingleType(val, ts) {
				return true
			}
		}
		return false
	default:
		return true
	}
}

func matchesSingleType(val any, want string) bool {
	switch want {
	case "null":
		return val == nil
	case "boolean":
		_, ok := val.(bool)
		return ok
	case "string":
		_, ok := val.(string)
		return ok
	case "object":
		_, ok := val.(map[string]any)
		return ok
	case "array":
		_, ok := val.([]any)
		return ok
	case "number":
		_, ok := asFloat64(val)
		return ok
	case "integer":
		switch n := val.(type) {
		case json.Number:
			s := n.String()
			if !strings.ContainsAny(s, ".eE") {
				_, err := strconv.ParseInt(s, 10, 64)
				return err == nil
			}
			f, err := n.Float64()
			return err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && math.Trunc(f) == f
		case float64:
			return !math.IsNaN(n) && !math.IsInf(n, 0) && math.Trunc(n) == n
		case int64, int:
			return true
		default:
			return false
		}
	default:
		return true
	}
}

func asInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	case float64:
		if math.Trunc(n) == n {
			return int64(n), true
		}
		return 0, false
	case int64:
		return n, true
	case int:
		return int64(n), true
	default:
		return 0, false
	}
}

func asFloat64(v any) (float64, bool) {
	switch n := v.(type) {
	case json.Number:
		f, err := n.Float64()
		return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	case float64:
		return n, !math.IsNaN(n) && !math.IsInf(n, 0)
	case int64:
		return float64(n), true
	case int:
		return float64(n), true
	default:
		return 0, false
	}
}

func jsonValuesEqual(a, b any) bool {
	fa, aNum := asFloat64(a)
	fb, bNum := asFloat64(b)
	if aNum && bNum {
		return fa == fb
	}
	ba, errA := json.Marshal(a)
	bb, errB := json.Marshal(b)
	if errA != nil || errB != nil {
		return false
	}
	return bytes.Equal(ba, bb)
}
