package sandbox

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseAppContainerMode(t *testing.T) {
	tests := []struct {
		in   string
		want AppContainerMode
		ok   bool
	}{
		{"", AppContainerAuto, true},
		{"auto", AppContainerAuto, true},
		{"AUTO", AppContainerAuto, true},
		{"require", AppContainerRequire, true},
		{"off", AppContainerOff, true},
		{"disabled", AppContainerOff, true},
		{"bogus", "", false},
	}
	for _, tc := range tests {
		got, err := ParseAppContainerMode(tc.in)
		if tc.ok && err != nil {
			t.Fatalf("ParseAppContainerMode(%q) unexpected error: %v", tc.in, err)
		}
		if !tc.ok && err == nil {
			t.Fatalf("ParseAppContainerMode(%q) expected error", tc.in)
		}
		if got != tc.want {
			t.Fatalf("ParseAppContainerMode(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestDecideWindowsLaunchFailsClosed(t *testing.T) {
	full := WindowsCapabilities{Platform: true, JobObjects: true, AppContainer: true, Elevated: true}
	noApp := WindowsCapabilities{Platform: true, JobObjects: true, AppContainer: false, Elevated: true}

	tests := []struct {
		name       string
		caps       WindowsCapabilities
		mode       AppContainerMode
		risk       ToolRisk
		fallback   bool
		wantAction LaunchAction
	}{
		{"off uses legacy even with appcontainer", full, AppContainerOff, ToolRiskHigh, false, LaunchViaLegacy},
		{"auto appcontainer high risk", full, AppContainerAuto, ToolRiskHigh, false, LaunchViaAppContainer},
		{"appcontainer without job objects blocks high risk", WindowsCapabilities{Platform: true, AppContainer: true, Elevated: true}, AppContainerAuto, ToolRiskHigh, false, LaunchBlocked},
		{"require appcontainer high risk", full, AppContainerRequire, ToolRiskHigh, false, LaunchViaAppContainer},
		{"auto missing high risk blocked", noApp, AppContainerAuto, ToolRiskHigh, true, LaunchBlocked},
		{"require missing high risk blocked", noApp, AppContainerRequire, ToolRiskHigh, true, LaunchBlocked},
		{"auto missing low risk no fallback blocked", noApp, AppContainerAuto, ToolRiskLow, false, LaunchBlocked},
		{"auto missing low risk with fallback legacy", noApp, AppContainerAuto, ToolRiskLow, true, LaunchViaLegacy},
		{"auto missing medium risk with fallback legacy", noApp, AppContainerAuto, ToolRiskMedium, true, LaunchViaLegacy},
		{"require missing low risk blocked", noApp, AppContainerRequire, ToolRiskLow, true, LaunchBlocked},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			plan := DecideWindowsLaunch(tc.caps, tc.mode, tc.risk, tc.fallback)
			if plan.Action != tc.wantAction {
				t.Fatalf("action = %q, want %q (decision %+v)", plan.Action, tc.wantAction, plan.Decision)
			}
			if plan.Action == LaunchBlocked && plan.Reason == "" {
				t.Fatal("blocked launch must explain why")
			}
		})
	}
}

func TestDecideWindowsLaunchHighRiskSurfacesApprovalWhenAppContainerMissing(t *testing.T) {
	noApp := WindowsCapabilities{Platform: true, JobObjects: true, AppContainer: false, Elevated: true}
	plan := DecideWindowsLaunch(noApp, AppContainerAuto, ToolRiskHigh, false)
	if plan.Action != LaunchBlocked {
		t.Fatalf("expected blocked, got %q", plan.Action)
	}
	if !plan.Decision.RequireApproval {
		t.Fatalf("policy must surface require_approval when AppContainer is missing: %+v", plan.Decision)
	}
}

func TestEvaluateWindowsLaunchPolicyOffTreatsAppContainerUnavailable(t *testing.T) {
	full := WindowsCapabilities{Platform: true, JobObjects: true, AppContainer: true, Elevated: true}
	decision := EvaluateWindowsLaunchPolicy(full, AppContainerOff, ToolRiskHigh)
	if decision.Mode != WindowsSandboxJobObject {
		t.Fatalf("off mode must report job_object, got %s", decision.Mode)
	}
	if !decision.RequireApproval {
		t.Fatalf("off mode must still require approval for high risk: %+v", decision)
	}
}

func TestBuildWindowsCommandLine(t *testing.T) {
	tests := []struct {
		argv []string
		want string
	}{
		{[]string{"sh", "-c", "echo hi"}, `sh -c "echo hi"`},
		{[]string{`C:\Program Files\Git\bin\sh.exe`, "-c", "pwd"}, `"C:\Program Files\Git\bin\sh.exe" -c pwd`},
		{[]string{"echo", `a"b`}, `echo a\"b`},
		{[]string{"", "x"}, `"" x`},
		{[]string{"a\\b"}, `a\b`},
	}
	for _, tc := range tests {
		if got := BuildWindowsCommandLine(tc.argv); got != tc.want {
			t.Fatalf("BuildWindowsCommandLine(%v) = %q, want %q", tc.argv, got, tc.want)
		}
	}
}

func TestEncodeEnvironmentBlock(t *testing.T) {
	block := EncodeEnvironmentBlock([]string{"A=1", "B=2"})
	if len(block) == 0 || block[len(block)-1] != 0 {
		t.Fatalf("environment block must end with a NUL: %v", block)
	}
	var entries []string
	var cur []uint16
	for _, r := range block {
		if r == 0 {
			if len(cur) > 0 {
				entries = append(entries, string(runeSlice(cur)))
				cur = nil
			}
			continue
		}
		cur = append(cur, r)
	}
	if !reflect.DeepEqual(entries, []string{"A=1", "B=2"}) {
		t.Fatalf("entries = %v", entries)
	}
}

func runeSlice(in []uint16) []rune {
	out := make([]rune, len(in))
	for i, v := range in {
		out[i] = rune(v)
	}
	return out
}

func TestBuildAppContainerGrantArgs(t *testing.T) {
	sid := "S-1-15-2-1234-5678"
	args, err := BuildAppContainerGrantArgs("/tmp/worktree", sid, false)
	if err != nil {
		t.Fatalf("modify grant: %v", err)
	}
	wantPath, _ := filepath.Abs("/tmp/worktree")
	if args[0] != wantPath {
		t.Fatalf("path = %q, want %q", args[0], wantPath)
	}
	if !reflect.DeepEqual(args[1:], []string{"/grant", "*" + sid + ":(OI)(CI)(M)", "/T"}) {
		t.Fatalf("unexpected grant args: %v", args)
	}

	readArgs, err := BuildAppContainerGrantArgs("/tmp/worktree", sid, true)
	if err != nil {
		t.Fatalf("read grant: %v", err)
	}
	if !strings.Contains(readArgs[2], "(RX)") {
		t.Fatalf("read-only grant must use RX: %v", readArgs)
	}

	if _, err := BuildAppContainerGrantArgs("/tmp/worktree", "S-1-5-18", false); err == nil {
		t.Fatal("non-AppContainer SID must be rejected")
	}
}

func TestResolveWorkDir(t *testing.T) {
	worktree := t.TempDir()
	absDir := t.TempDir()
	got, err := ResolveWorkDir(Config{WorktreeDir: worktree}, CommandSpec{Dir: "sub"})
	if err != nil || got != filepath.Join(worktree, "sub") {
		t.Fatalf("relative dir = %q, err %v", got, err)
	}
	got, err = ResolveWorkDir(Config{WorktreeDir: worktree}, CommandSpec{Dir: absDir})
	if err != nil || got != absDir {
		t.Fatalf("absolute dir = %q, err %v", got, err)
	}
	got, err = ResolveWorkDir(Config{WorktreeDir: worktree}, CommandSpec{})
	if err != nil || got != worktree {
		t.Fatalf("default dir = %q, err %v", got, err)
	}
}

func TestToolArgumentStrings(t *testing.T) {
	raw := json.RawMessage(`{"command":"echo hi","path":"C:\\Windows\\System32\\x","n":3,"list":["a","b"]}`)
	got := ToolArgumentStrings(raw)
	want := []string{"echo hi", "a", "b", `C:\Windows\System32\x`}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ToolArgumentStrings = %v, want %v", got, want)
	}
	if got := ToolArgumentStrings(json.RawMessage("not-json")); got != nil {
		t.Fatalf("invalid JSON should produce nil, got %v", got)
	}
}

func TestDefaultCommandBuilderResolvesArgv(t *testing.T) {
	prep, err := DefaultCommandBuilder().BuildCommand(Config{WorktreeDir: t.TempDir()}, CommandSpec{
		Command: "true",
		Args:    []string{"--flag"},
	})
	if err != nil {
		t.Skipf("true not available on this host: %v", err)
	}
	if len(prep.Args) != 2 || prep.Args[1] != "--flag" {
		t.Fatalf("unexpected argv: %v", prep.Args)
	}
	if !filepath.IsAbs(prep.Executable) {
		t.Fatalf("executable must be absolute: %q", prep.Executable)
	}
	if filepath.Base(prep.Args[0]) != filepath.Base(prep.Executable) {
		t.Fatalf("argv[0] must be the executable: %v", prep.Args)
	}
}
