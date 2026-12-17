package main

import (
	"bytes"
	"encoding/base64"
	"errors"
	"flag"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	enrollmentv1 "github.com/devcxl/agent-mesh/gen/proto/enrollment/v1"
	"github.com/devcxl/agent-mesh/internal/node/wgclient"
)

func TestParseHubURLAndInternalURL(t *testing.T) {
	loopbackHTTP, err := parseHubURL("http://127.0.0.1:8443/")
	if err != nil {
		t.Fatalf("loopback http rejected: %v", err)
	}
	if !loopbackHTTP.Loopback || loopbackHTTP.URL != "http://127.0.0.1:8443" || loopbackHTTP.Warning == "" {
		t.Fatalf("loopback http = %+v", loopbackHTTP)
	}
	for _, raw := range []string{"http://localhost:8443", "http://[::1]:8443"} {
		info, err := parseHubURL(raw)
		if err != nil || !info.Loopback || info.Warning == "" {
			t.Fatalf("loopback %s = %+v err=%v", raw, info, err)
		}
	}
	loopbackHTTPS, err := parseHubURL("https://localhost:8443")
	if err != nil || !loopbackHTTPS.Loopback || loopbackHTTPS.Warning != "" {
		t.Fatalf("loopback https = %+v err=%v", loopbackHTTPS, err)
	}
	remote, err := parseHubURL("https://hub.example.com/")
	if err != nil || remote.Loopback || remote.URL != "https://hub.example.com" {
		t.Fatalf("remote https = %+v err=%v", remote, err)
	}
	if _, err := parseHubURL("http://hub.example.com"); err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("remote http error = %v, want https requirement", err)
	}
	for _, bad := range []string{"ftp://hub.example.com", "https://user:pass@hub.example.com", "https://hub.example.com?x=1", "not-a-url"} {
		if _, err := parseHubURL(bad); err == nil {
			t.Fatalf("parseHubURL(%q) succeeded, want error", bad)
		}
	}
	if got, err := parseInternalURL("http://127.0.0.1:7443/"); err != nil || got != "http://127.0.0.1:7443" {
		t.Fatalf("parseInternalURL = %q, %v", got, err)
	}
	if _, err := parseInternalURL("ftp://x"); err == nil {
		t.Fatal("parseInternalURL accepted ftp")
	}
}

func TestValidateSetupOptions(t *testing.T) {
	base := func() *setupOptions {
		return &setupOptions{
			HubURL:      "https://hub.example.com",
			Workspace:   "11111111-1111-4111-8111-111111111111",
			MaxSessions: 4,
		}
	}
	if err := validateSetupOptions(base()); err != nil {
		t.Fatalf("valid options rejected: %v", err)
	}
	cases := []struct {
		name string
		edit func(*setupOptions)
		want string
	}{
		{"max low", func(o *setupOptions) { o.MaxSessions = 0 }, "max-sessions"},
		{"max high", func(o *setupOptions) { o.MaxSessions = maxSessionsCeiling + 1 }, "max-sessions"},
		{"bad workspace", func(o *setupOptions) { o.Workspace = "nope" }, "workspace"},
		{"conflicting worktree", func(o *setupOptions) { o.NoWorktree = true; o.Worktrees = []string{"/tmp"} }, "no-worktree"},
		{"empty worktree", func(o *setupOptions) { o.Worktrees = []string{"  "} }, "worktree"},
		{"remote http", func(o *setupOptions) { o.HubURL = "http://hub.example.com" }, "https"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := base()
			tc.edit(opts)
			err := validateSetupOptions(opts)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("validate error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestParseSetupOptionsFlagsAndHelp(t *testing.T) {
	opts, err := parseSetupOptions([]string{
		"--hub", "https://hub.example.com",
		"--enroll-token", "tok",
		"--workspace", "11111111-1111-4111-8111-111111111111",
		"--worktree", "/a", "--worktree", "/b",
		"--max-sessions", "7",
		"--no-run", "--no-worktree=false",
	}, io.Discard)
	if err != nil {
		t.Fatalf("parseSetupOptions: %v", err)
	}
	if opts.MaxSessions != 7 || len(opts.Worktrees) != 2 || !opts.NoRun || opts.NoWorktree {
		t.Fatalf("parsed opts = %+v", opts)
	}
	if opts.Name == "" || opts.Fingerprint == "" {
		t.Fatalf("defaults missing: %+v", opts)
	}
	if _, err := parseSetupOptions([]string{"--hub", "https://hub.example.com", "extra"}, io.Discard); err == nil {
		t.Fatal("unexpected positional arg accepted")
	} else {
		var argErr *setupArgumentError
		if !errors.As(err, &argErr) {
			t.Fatalf("want setupArgumentError, got %T %v", err, err)
		}
	}
	if _, err := parseSetupOptions([]string{"--help"}, io.Discard); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("--help error = %v, want flag.ErrHelp", err)
	}
}

func TestMeshHubInternalURL(t *testing.T) {
	got, err := meshHubInternalURL("10.66.0.0/16")
	if err != nil || got != "http://10.66.0.1:7443" {
		t.Fatalf("meshHubInternalURL = %q, %v", got, err)
	}
	if got, err := meshHubInternalURL(""); err != nil || got != "http://10.66.0.1:7443" {
		t.Fatalf("empty mesh cidr = %q, %v", got, err)
	}
	if _, err := meshHubInternalURL("bad"); err == nil {
		t.Fatal("invalid CIDR accepted")
	}
}

func TestBuildFreshConnectivity(t *testing.T) {
	joinKey := &enrollmentv1.JoinMeshResponse{}
	loopback, _ := parseHubURL("http://127.0.0.1:8443")
	plan, err := buildFreshConnectivity(loopback, &setupOptions{}, joinKey)
	if err != nil {
		t.Fatalf("loopback plan: %v", err)
	}
	if plan.HubURL != "http://127.0.0.1:7443" || plan.WGEnabled || plan.PublicHubURL != "http://127.0.0.1:8443" {
		t.Fatalf("loopback plan = %+v", plan)
	}
	plan, err = buildFreshConnectivity(loopback, &setupOptions{InternalURL: "http://127.0.0.1:9443"}, joinKey)
	if err != nil || plan.HubURL != "http://127.0.0.1:9443" {
		t.Fatalf("loopback override plan = %+v err=%v", plan, err)
	}

	remote, _ := parseHubURL("https://hub.example.com")
	hubKP, err := generateWireGuardKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	joinWG := &enrollmentv1.JoinMeshResponse{
		AssignedIp:   "10.66.0.2",
		MeshCidr:     "10.66.0.0/16",
		HubPublicKey: hubKP.PublicKey,
		HubEndpoint:  "hub.example.com:443",
	}
	plan, err = buildFreshConnectivity(remote, &setupOptions{}, joinWG)
	if err != nil {
		t.Fatalf("remote plan: %v", err)
	}
	if !plan.WGEnabled || plan.HubURL != "http://10.66.0.1:7443" || plan.FallbackURL != "https://hub.example.com" || plan.WGHubEndpoint != "hub.example.com:443" || plan.WGAssignedIP != "10.66.0.2" {
		t.Fatalf("remote plan = %+v", plan)
	}
	if plan.FallbackPath != wgclient.TunnelDefaultPath {
		t.Fatalf("fallback path = %q", plan.FallbackPath)
	}
	if _, err := buildFreshConnectivity(remote, &setupOptions{}, &enrollmentv1.JoinMeshResponse{}); err == nil || !strings.Contains(err.Error(), "WireGuard") {
		t.Fatalf("missing WG params error = %v", err)
	}
	plan, err = buildFreshConnectivity(remote, &setupOptions{InternalURL: "http://10.66.0.9:7443"}, joinWG)
	if err != nil || plan.HubURL != "http://10.66.0.9:7443" {
		t.Fatalf("remote internal override = %+v err=%v", plan, err)
	}
}

func TestGenerateWireGuardKeyPairFormat(t *testing.T) {
	kp, err := generateWireGuardKeyPair()
	if err != nil {
		t.Fatalf("generateWireGuardKeyPair: %v", err)
	}
	priv, err := base64.StdEncoding.DecodeString(kp.PrivateKey)
	if err != nil || len(priv) != 32 {
		t.Fatalf("private key not base64 32 bytes: len=%d err=%v", len(priv), err)
	}
	if priv[0]&7 != 0 || priv[31]&0x80 != 0 || priv[31]&0x40 == 0 {
		t.Fatalf("private key is not clamped like wg genkey: first=%02x last=%02x", priv[0], priv[31])
	}
	pub, err := base64.StdEncoding.DecodeString(kp.PublicKey)
	if err != nil || len(pub) != 32 {
		t.Fatalf("public key not base64 32 bytes: len=%d err=%v", len(pub), err)
	}
	derived, err := wgclient.PublicKeyFromPrivate(kp.PrivateKey)
	if err != nil || derived != kp.PublicKey {
		t.Fatalf("derived public key = %q, %v want %q", derived, err, kp.PublicKey)
	}
	if wgPath, err := exec.LookPath("wg"); err == nil {
		cmd := exec.Command(wgPath, "pubkey")
		cmd.Stdin = strings.NewReader(kp.PrivateKey + "\n")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("wg pubkey: %v\n%s", err, out)
		}
		if strings.TrimSpace(string(out)) != kp.PublicKey {
			t.Fatalf("wg pubkey = %q, want %q", strings.TrimSpace(string(out)), kp.PublicKey)
		}
	}
	reused, err := loadOrGenerateWireGuardKeyPair(kp.PrivateKey)
	if err != nil || reused != kp {
		t.Fatalf("reuse key = %+v err=%v", reused, err)
	}
	if _, err := loadOrGenerateWireGuardKeyPair("not-base64"); err == nil {
		t.Fatal("invalid private key accepted")
	}
}

func TestBuildSetupConfigClearsRemoteFieldsOnLocalAndPreservesCustom(t *testing.T) {
	existing := &NodeConfigFile{
		SystemPrompt:              setupStrPtr("custom prompt"),
		MCPConfig:                 setupStrPtr("/opt/mcp.json"),
		WGEnabled:                 setupBoolPtr(true),
		WGHubPublicKey:            setupStrPtr("old-hub-key"),
		WGHubEndpoint:             setupStrPtr("old:443"),
		WGAssignedIP:              setupStrPtr("10.66.0.9"),
		FallbackURL:               setupStrPtr("https://old.example.com"),
		FallbackAllowInsecureHTTP: setupBoolPtr(true),
	}
	info, _ := parseHubURL("http://127.0.0.1:8443")
	opts := &setupOptions{MaxSessions: 4}
	plan := connectivityPlan{HubURL: "http://127.0.0.1:7443", WGEnabled: false, PublicHubURL: info.URL}
	cfg := buildSetupConfig(existing, opts, info, plan, "dev", "ws", "/cfg/node.token", "/cfg/node.key", "/state", "", "2030-01-01T00:00:00Z", []ConfigWorktree{{Path: "/repo"}})
	if cfg.SystemPrompt == nil || *cfg.SystemPrompt != "custom prompt" || cfg.MCPConfig == nil {
		t.Fatalf("custom fields lost: %+v", cfg)
	}
	if cfg.WGEnabled == nil || *cfg.WGEnabled || cfg.WGHubPublicKey != nil || cfg.WGHubEndpoint != nil || cfg.WGAssignedIP != nil || cfg.FallbackURL != nil || cfg.FallbackAllowInsecureHTTP != nil {
		t.Fatalf("remote fields not cleared for local plan: %+v", cfg)
	}
	if cfg.PublicHubURL == nil || *cfg.PublicHubURL != info.URL || cfg.TokenFile == nil || *cfg.TokenFile != "/cfg/node.token" {
		t.Fatalf("managed fields wrong: %+v", cfg)
	}
}

func initGitTestRepo(t *testing.T, parent, name, branch string) (string, string) {
	t.Helper()
	dir := filepath.Join(parent, name)
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGitCmd("init", "-q", "-b", branch)
	runGitCmd("add", "README.md")
	runGitCmd("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-q", "-m", "init")
	return dir, runGitCmd("rev-parse", "HEAD")
}

func TestInferWorktrees(t *testing.T) {
	parent := t.TempDir()
	repo, head := initGitTestRepo(t, parent, "repo", "main")
	canonical, err := canonicalExistingPath(repo)
	if err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(repo, "sub")
	worktrees, err := inferWorktrees(nil, sub, "")
	if err != nil {
		t.Fatalf("auto detect: %v", err)
	}
	if len(worktrees) != 1 {
		t.Fatalf("auto detect count = %d", len(worktrees))
	}
	wt := worktrees[0]
	if wt.Path != canonical || wt.Branch != "main" || wt.BaseBranch != "main" || wt.BaseCommitSHA != head || wt.Name != "repo" {
		t.Fatalf("inferred worktree = %+v", wt)
	}
	// explicit path + base branch override + duplicate dedupe
	worktrees, err = inferWorktrees([]string{repo, repo}, "", "develop")
	if err != nil {
		t.Fatalf("explicit: %v", err)
	}
	if len(worktrees) != 1 || worktrees[0].BaseBranch != "develop" || worktrees[0].Path != canonical {
		t.Fatalf("explicit worktrees = %+v", worktrees)
	}
	if _, err := inferWorktrees([]string{sub}, "", ""); err == nil || !strings.Contains(err.Error(), "not a Git worktree root") {
		t.Fatalf("subdir explicit error = %v", err)
	}
	notRepo := filepath.Join(parent, "plain")
	if err := os.MkdirAll(notRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := inferWorktrees(nil, notRepo, ""); err == nil || !strings.Contains(err.Error(), "--worktree") || !strings.Contains(err.Error(), "--no-worktree") {
		t.Fatalf("non-repo auto error = %v", err)
	}
	if _, err := inferWorktrees([]string{notRepo}, "", ""); err == nil {
		t.Fatal("non-git explicit path accepted")
	}
	// base branch derives current branch when main/master are absent.
	trunk, _ := initGitTestRepo(t, parent, "trunk-repo", "trunk")
	wts, err := inferWorktrees([]string{trunk}, "", "")
	if err != nil || len(wts) != 1 || wts[0].BaseBranch != "trunk" || wts[0].Branch != "trunk" {
		t.Fatalf("trunk base = %+v err=%v", wts, err)
	}
}

func TestResolveJoinWorkspace(t *testing.T) {
	ws1 := "11111111-1111-4111-8111-111111111111"
	ws2 := "22222222-2222-4222-8222-222222222222"
	p := &setupPrompter{}
	got, err := resolveJoinWorkspace([]string{ws1}, "", p)
	if err != nil || got != ws1 {
		t.Fatalf("single workspace = %q, %v", got, err)
	}
	if _, err := resolveJoinWorkspace([]string{ws1}, ws2, p); err == nil {
		t.Fatal("ungranted requested workspace accepted")
	}
	if _, err := resolveJoinWorkspace(nil, "", p); err == nil || !strings.Contains(err.Error(), "workspace") {
		t.Fatalf("empty grants error = %v", err)
	}
	if _, err := resolveJoinWorkspace([]string{ws1, ws2}, "", p); err == nil || !strings.Contains(err.Error(), "multiple workspaces") {
		t.Fatalf("multi non-interactive error = %v", err)
	}
}

func TestSetupPrompterNonTTYPipeReadsEmailAndPassword(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "stdin-*")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.WriteString("owner@example.invalid\nsecret-pass\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	p := newSetupPrompter(f, &stdout, &stderr)
	if p.interactive {
		t.Skip("test stdin unexpectedly a TTY")
	}
	email, err := p.readLineVisible("Hub email: ")
	if err != nil || email != "owner@example.invalid" {
		t.Fatalf("email = %q err=%v", email, err)
	}
	pw, err := p.readPassword("Hub password: ")
	if err != nil || pw != "secret-pass" {
		t.Fatalf("password = %q err=%v", pw, err)
	}
	if strings.Contains(stderr.String(), "secret-pass") || strings.Contains(stdout.String(), "secret-pass") {
		t.Fatalf("prompter echoed password: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

func TestBuildSetupConfigPreservesMaxSessionsWhenUnset(t *testing.T) {
	existing := &NodeConfigFile{
		MaxSessions: setupIntPtr(9),
	}
	out := buildSetupConfig(existing, &setupOptions{MaxSessions: 4}, hubURLInfo{}, connectivityPlan{}, "", "", "", "", "", "", "", nil)
	if out.MaxSessions == nil || *out.MaxSessions != 9 {
		t.Fatalf("expected existing max_sessions=9 preserved, got %v", out.MaxSessions)
	}
	explicit := buildSetupConfig(existing, &setupOptions{MaxSessions: 6, MaxSessionsExplicit: true}, hubURLInfo{}, connectivityPlan{}, "", "", "", "", "", "", "", nil)
	if explicit.MaxSessions == nil || *explicit.MaxSessions != 6 {
		t.Fatalf("expected explicit max_sessions=6 applied, got %v", explicit.MaxSessions)
	}
}
