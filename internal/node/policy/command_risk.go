package policy

import (
	"path/filepath"
	"strings"
)

// dangerousCommandExecutables lists executables that must never be auto-approved
// even when their arguments stay inside the worktree root. They can escalate
// privileges, alter host state, touch the network, or run a nested command that
// bypasses the shell AST guard.
var dangerousCommandExecutables = map[string]struct{}{
	// privilege / host administration
	"sudo": {}, "su": {}, "doas": {}, "pkexec": {}, "chroot": {},
	"mount": {}, "umount": {}, "losetup": {}, "swapon": {}, "swapoff": {},
	"shutdown": {}, "reboot": {}, "halt": {}, "poweroff": {}, "init": {},
	"systemctl": {}, "service": {},
	"insmod": {}, "rmmod": {}, "modprobe": {},
	"fdisk": {}, "parted": {}, "dd": {},
	// process control
	"kill": {}, "pkill": {}, "killall": {},
	// network / remote access
	"curl": {}, "wget": {}, "nc": {}, "ncat": {}, "netcat": {}, "socat": {},
	"ssh": {}, "scp": {}, "sftp": {}, "telnet": {}, "rsync": {},
	// destructive file operations
	"rm": {}, "unlink": {}, "shred": {}, "truncate": {},
	"chmod": {}, "chown": {}, "chgrp": {},
	// shell wrappers / interpreters that hide a nested command from the AST check
	"eval": {}, "exec": {}, "source": {}, ".": {},
	"bash": {}, "sh": {}, "zsh": {}, "dash": {}, "fish": {}, "ksh": {}, "csh": {}, "tcsh": {},
	"pwsh": {}, "powershell": {}, "cmd": {},
	"env": {}, "xargs": {}, "nohup": {}, "timeout": {}, "setsid": {},
	"command": {}, "builtin": {}, "parallel": {},
}

// classifyBashCommand returns a RequireApproval decision when a simple command
// is considered dangerous despite staying within the worktree root. A nil
// result means the command may be evaluated by the configured approval policy.
func classifyBashCommand(ast *ShellAnalysis) *Decision {
	if ast == nil || len(ast.Args) == 0 {
		return nil
	}
	exe := ast.Args[0]
	base := strings.ToLower(filepath.Base(strings.ReplaceAll(exe, `\`, "/")))
	base = strings.TrimSuffix(base, ".exe")

	if _, dangerous := dangerousCommandExecutables[base]; dangerous {
		return &Decision{
			Kind:        DecisionRequireApproval,
			Reason:      "dangerous command requires approval: " + exe,
			Rule:        "dangerous_command",
			ASTAnalysis: ast,
		}
	}
	if strings.HasPrefix(base, "mkfs") {
		return &Decision{
			Kind:        DecisionRequireApproval,
			Reason:      "dangerous command requires approval: " + exe,
			Rule:        "dangerous_command",
			ASTAnalysis: ast,
		}
	}

	switch base {
	case "find":
		for _, arg := range ast.Args[1:] {
			lower := strings.ToLower(arg)
			switch lower {
			case "-delete", "-exec", "-execdir", "-ok", "-okdir":
				return &Decision{
					Kind:        DecisionRequireApproval,
					Reason:      "find with " + arg + " requires approval",
					Rule:        "dangerous_command",
					ASTAnalysis: ast,
				}
			}
		}
	case "git":
		if dec := classifyGitCommand(ast); dec != nil {
			return dec
		}
	}
	return nil
}

func classifyGitCommand(ast *ShellAnalysis) *Decision {
	sub := ""
	rest := ast.Args[1:]
	// Skip common global options that take a value or are boolean.
	for i := 0; i < len(rest); i++ {
		arg := rest[i]
		if arg == "--" {
			break
		}
		if strings.HasPrefix(arg, "-") {
			// Options with separate values: -C <dir>, -c <name=value>, --git-dir <dir>, --work-tree <dir>
			switch arg {
			case "-C", "-c", "--git-dir", "--work-tree", "--namespace":
				i++
			}
			continue
		}
		sub = strings.ToLower(arg)
		rest = rest[i+1:]
		break
	}
	if sub == "" {
		return nil
	}
	dangerous := false
	switch sub {
	case "push", "filter-branch", "filter-repo":
		dangerous = true
	case "reset":
		for _, arg := range rest {
			if arg == "--hard" || arg == "--merge" || arg == "--keep" {
				dangerous = true
				break
			}
		}
	case "clean":
		for _, arg := range rest {
			lower := strings.ToLower(arg)
			if lower == "--dry-run" || lower == "--force" {
				dangerous = dangerous || lower == "--force"
				continue
			}
			if strings.HasPrefix(lower, "-") && !strings.HasPrefix(lower, "--") && strings.ContainsRune(lower, 'f') {
				dangerous = true
				break
			}
		}
	}
	if !dangerous {
		return nil
	}
	return &Decision{
		Kind:        DecisionRequireApproval,
		Reason:      "dangerous git subcommand requires approval: " + sub,
		Rule:        "dangerous_command",
		ASTAnalysis: ast,
	}
}
